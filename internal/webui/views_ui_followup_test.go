package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// jsStr renders s as a double-quoted JS string literal for splicing into an EvalString expression.
func jsStr(s string) string { return fmt.Sprintf("%q", s) }

// The tests below reproduce defects found reviewing the deployed page (not only a test fixture):
// Fleet's phone layout collapsing to one letter per line under a long model list, Work's phone
// stage track losing its column labels and over-truncating titles, desktop titles stopping short
// of the width they have, Fleet's model lists staying unreachable behind an ellipsis, a run row's
// stage cell carrying a stray leading separator, the Fleet headline's missing cost line, and raw
// node instance ids leaking into visible text. Fixtures below are shaped like the live capture
// (long unwrapped model lists, an idle node, a never-connected member) with every name invented.

// liveShapedModelCapabilities is long and unstructured like a real capability list ("fable (strong ·
// medium/high/xhigh), claude-opus-5-5 (high · low/medium/high), ..."): long enough that an
// unbounded tail column would blow out the shared Fleet grid (goal 1), and long enough that
// truncating it would hide real model names (goal 4).
func liveShapedModelCapabilities() []domain.ModelCapability {
	return []domain.ModelCapability{
		{Name: "fable", Tier: domain.TierStrong, Efforts: []domain.EffortProfile{{Name: "medium"}, {Name: "high", Tier: domain.TierStrong}, {Name: "xhigh"}}},
		{Name: "claude-opus-5-5", Tier: domain.TierHigh, Efforts: []domain.EffortProfile{{Name: "low"}, {Name: "medium"}, {Name: "high"}}},
		{Name: "gpt-6.3-astra", Tier: domain.TierHigh, Efforts: []domain.EffortProfile{{Name: "low"}, {Name: "medium"}, {Name: "high"}}},
		{Name: "grok-4.7-build-fast", Tier: domain.TierHigh},
	}
}

// liveShapedFleet builds a NowView shaped like the live capture behind this review: one node
// with no active run (idle), a pool whose model list is long and unwrapped, and a node whose
// instance id looks like a real heartbeated process id (changes every restart).
func liveShapedFleet() domain.NowView {
	at := time.Date(2026, 12, 18, 21, 30, 0, 0, time.UTC)
	frac := 0.12
	measured := domain.BasisMeasured
	caps := liveShapedModelCapabilities()
	models := make([]string, len(caps))
	for i, c := range caps {
		models[i] = c.Name
	}
	return domain.NowView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Inbox: domain.Measured([]domain.InboxGroup{}, at), Waiting: domain.Measured([]domain.DossierWait{}, at),
		ActiveRuns:   domain.Measured([]domain.ActiveRun{}, at),
		Repositories: domain.Measured([]domain.RepositoryStatus{}, at),
		Nodes: domain.Measured([]domain.NodeStatus{
			{ID: "node-1", Owner: "alice", Runtimes: []string{"claude", "agy", "codex"}, LastHeartbeat: domain.Measured(at.Add(-3*time.Second), at), Healthy: true,
				Instance: "EYL7EK5J3ZR4UUP4OIGR6S7ASS", Build: "(devel)", Version: "v0.3.0", UpgradePolicy: "notify"},
		}, at),
		Pools: domain.Measured([]domain.PoolSnapshot{
			{ID: "pool-1", NodeID: "node-1", Runtime: "claude", Models: models, ModelCapabilities: caps,
				Circuit: domain.CircuitClosed, RemainingFraction: domain.Reading[float64]{Value: &frac, Freshness: &at, Basis: &measured},
				RemainingUnits: domain.Unavailable[int]("units unavailable", at), UpdatedAt: at},
		}, at),
		DetectorAlerts: domain.Measured(0, at), NodeHealth: domain.Measured(1, at),
		TargetVersion: "v0.3.0",
	}
}

// TestFleetPhoneNoHorizontalScrollAndMinCellWidth (goal 1): at 390px, a long unwrapped-looking
// model list must not squeeze the shared row grid's main column down to nothing -- "idle" renders
// as one word, not one letter per line -- and the page itself never grows past the viewport.
func TestFleetPhoneNoHorizontalScrollAndMinCellWidth(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := liveShapedFleet()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-node .fleet-row`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const scrollW = document.documentElement.scrollWidth;
		const clientW = document.documentElement.clientWidth;
		const idle = [...document.querySelectorAll('.fleet-node .fleet-row')].find((r) => r.textContent.trim() === "idle");
		const idleW = idle ? idle.getBoundingClientRect().width : 0;
		const cells = [...document.querySelectorAll('.fleet-node .fleet-row > *')]
			.filter((c) => c.textContent.trim() && !c.matches('.fleet-sep, .fleet-worker-since'));
		const narrow = cells.filter((c) => c.getBoundingClientRect().width < 80).map((c) => c.textContent.trim());
		return [scrollW - clientW, idleW, narrow.join(",")].join("|");
	})()`)
	parts := strings.SplitN(got, "|", 3)
	if overhang, err := strconv.Atoi(parts[0]); err != nil || overhang != 0 {
		t.Errorf("document.scrollWidth - clientWidth = %s, want 0 (no horizontal scroll)", parts[0])
	}
	if idleW, err := strconv.ParseFloat(parts[1], 64); err != nil {
		t.Fatalf("could not parse idle row width %q: %v", parts[1], err)
	} else if idleW != 0 && idleW < 80 {
		t.Errorf("idle row width = %gpx, want >= 80 (not one letter per line)", idleW)
	}
	if narrow := parts[2]; narrow != "" {
		t.Errorf("text cells narrower than 80px: %s", narrow)
	}
}

// TestFleetModelListFullyReachable (goal 4): a pool's model list is never truncated behind an
// ellipsis with no way to see the rest -- it wraps, and every model name stays in the rendered text.
func TestFleetModelListFullyReachable(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := liveShapedFleet()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-pool-models`)
	browser.AssertClean(t)

	models := browser.EvalString(t, `document.querySelector('.fleet-pool-models').textContent`)
	for _, name := range []string{"fable (strong · medium/high/xhigh)", "claude-opus-5-5", "gpt-6.3-astra", "grok-4.7-build-fast"} {
		if !strings.Contains(models, name) {
			t.Errorf("model list missing %q in %q", name, models)
		}
	}
	got := browser.EvalString(t, `(() => {
		const el = document.querySelector('.fleet-pool-models');
		const clipped = el.scrollWidth > el.clientWidth + 1;
		const ellipsis = el.textContent.includes("…");
		return [clipped, ellipsis].join("|");
	})()`)
	if got != "false|false" {
		t.Errorf("model list clipped|ellipsis = %s, want false|false (wrapped, not truncated)", got)
	}
}

// TestFleetShowsNoRawInstanceIds (goal 7): a node's heartbeated process instance id -- opaque and
// different on every restart -- never appears in visible text, only in a title tooltip; the
// collapsed "no L3" line names the member in a plain sentence, not a log-line fragment.
func TestFleetShowsNoRawInstanceIds(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := liveShapedFleet()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	team := domain.TeamView{ContractVersion: domain.ReadContractVersion, AsOf: view.AsOf, Members: []domain.TeamMemberStatus{
		{Member: domain.TeamMember{ID: "ws"}, OnlineNodes: 0, L3LastSeen: domain.Unavailable[time.Time]("never_seen", view.AsOf)},
	}}
	srv := fleetShell(t, &served, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, team) })
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-band-instance`)
	browser.Wait(t, `document.querySelector('.fleet-l3.muted') !== null`)
	browser.AssertClean(t)

	const raw = "EYL7EK5J3ZR4UUP4OIGR6S7ASS"
	got := browser.EvalString(t, `(() => {
		const visible = !document.body.innerText.includes(`+jsStr(raw)+`);
		const inTitle = document.querySelector('.fleet-band-instance').title.includes(`+jsStr(raw)+`);
		const collapsed = document.querySelector('.fleet-l3.muted').textContent;
		return [visible, inTitle, collapsed].join("|");
	})()`)
	parts := strings.SplitN(got, "|", 3)
	if parts[0] != "true" {
		t.Errorf("raw instance id %q leaked into visible text", raw)
	}
	if parts[1] != "true" {
		t.Error("raw instance id not reachable from the node band's title tooltip")
	}
	if strings.Contains(parts[2], "No L3 ever seen, no node run:") {
		t.Errorf("collapsed L3 line still reads as a log line: %q", parts[2])
	}
	if !strings.Contains(parts[2], "ws") {
		t.Errorf("collapsed L3 line = %q, want it to name the member", parts[2])
	}
}

// TestFleetHeadlineShowsCostFromTeamView (goal 6): Fleet's headline renders the cost-per-confirmed-item
// line from the Team view's own payload, with the effective window stated in the text.
func TestFleetHeadlineShowsCostFromTeamView(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	cost := 7.14
	measured := domain.BasisMeasured
	team := domain.TeamView{ContractVersion: domain.ReadContractVersion, AsOf: view.AsOf,
		CostPerConfirmedItem: domain.Reading[float64]{Value: &cost, Freshness: &view.AsOf, Basis: &measured}, CostWindowDays: 7}
	srv := fleetShell(t, &served, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, team) })
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.Wait(t, `document.querySelector('.fleet-cost') !== null && document.querySelector('.fleet-cost').textContent !== ""`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `document.querySelector('.fleet-cost').textContent`)
	if want := "Cost / confirmed item (last 7 days): $7.14"; got != want {
		t.Errorf("fleet cost headline = %q, want %q", got, want)
	}
}

// TestFleetRunStageHasNoLeadingSeparatorLive (goal 5): a run row's stage cell carries only the
// stage word, never a leading "· " of its own, whether or not the item has a title.
func TestFleetRunStageHasNoLeadingSeparatorLive(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	dos := domain.ID("d-no-title")
	existing := []domain.ActiveRun{}
	if view.ActiveRuns.Value != nil {
		existing = *view.ActiveRuns.Value
	}
	view.ActiveRuns = domain.Measured(append(append([]domain.ActiveRun{}, existing...),
		domain.ActiveRun{Run: domain.Run{ID: "run-2", DossierID: &dos, Role: domain.RunWorker, Runtime: "claude", NodeID: "node-1", QueuedAt: view.AsOf.Add(-2 * time.Minute)},
			Handle: "O1.KR1.W2", Title: "", Stage: domain.StageWork}), view.AsOf)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-worker`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const bad = [...document.querySelectorAll('.fleet-stage')].filter((s) => /^\s*·/.test(s.textContent));
		return bad.map((s) => s.textContent).join(",");
	})()`)
	if got != "" {
		t.Errorf("stage cell(s) carry a leading separator: %q", got)
	}
}

// liveShapedWorkBoard builds a Work tree with one landed item whose title is long enough (> 20
// characters) that the phone layout review's "~20 chars" truncation point would clip it, so the
// two-line-before-truncating wrap this test checks for actually has something to show.
func liveShapedWorkBoard() domain.BoardView {
	return workBoard([]wObj{
		{title: "The portal reads as a polished product", krs: []wKR{
			{title: "Every view answers one question and this long key result title wraps to two lines", items: []wItem{
				{state: domain.DossierConfirmed, title: "final UI (A): phone layout Fleet/Work, title truncation, model lists"},
			}},
		}},
	})
}

// TestWorkPhoneShowsStageLabelsAndWrappedTitles (goal 2): at 390px the stage track carries a
// distinct compact column label per stage in both languages (never just six bare dots or
// duplicate Chinese 审), a live row with a retry count keeps all six stages in one line with
// the count beside the title, tree item titles wrap to two lines, and goal map titles wrap in
// full without clipping.
func TestWorkPhoneShowsStageLabelsAndWrappedTitles(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "The portal reads as a polished product", krs: []wKR{
			{title: "Every view answers one question and this long key result title wraps to two lines", items: []wItem{
				{state: domain.DossierConfirmed, title: "final UI (A): phone layout Fleet/Work, title truncation, model lists"},
				{state: domain.DossierRunning, title: "Retry-heavy work item whose six stages must stay on one line on a phone"},
			}},
		}},
	})
	view.Lanes[0].KeyResults[0].Rows[1].Pipeline[0].Attempts = 2
	view.Status = []domain.StatusLine{{
		Group:     domain.StatusRunning,
		DossierID: "d-1-1-2",
		Handle:    "O1.KR1.W2",
		Title:     "A long title in the goal map that must wrap onto a second line instead of cutting short",
		Why:       "running",
		Stage:     domain.StageWork,
		Since:     view.AsOf.Add(-3 * time.Minute),
	}}
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 844, true)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	for _, lang := range []string{"en", "zh"} {
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.WaitSelector(t, `[data-view="work"] .w-row`)
		if lang == "zh" {
			browser.Eval(t, `localStorage.setItem("teuet.lang", "zh"); location.reload()`)
			browser.Wait(t, `document.documentElement.lang === "zh" && document.querySelectorAll('[data-view="work"] .w-row').length === 2`)
		}
		browser.AssertClean(t)

		if got := js(`const heads = [...document.querySelectorAll('.o-stages .w-head')];
			if (heads.length !== 6) return "count " + heads.length;
			if (getComputedStyle(heads[0]).fontSize !== "0px") return "full word not hidden";
			const raw = heads.map((h) => getComputedStyle(h, "::after").content);
			if (raw.some((s) => s === '""' || s === "none")) return "empty compact label";
			if (new Set(raw).size !== 6) return "duplicate labels: " + raw.join(",");
			return "ok"`); got != "ok" {
			t.Errorf("%s phone compact stage labels: %s", lang, got)
		}
		if got := js(`const live = document.querySelector('.w-row[data-landed="false"]');
			const cells = [...live.querySelectorAll('.w-track .cell')];
			const heads = [...document.querySelectorAll('.o-stages .w-head')];
			const center = (el) => { const r = el.getBoundingClientRect(); return r.left + r.width / 2; };
			const offsets = cells.map((cell, i) => Math.round(center(heads[i]) - center(cell)));
			if (offsets.some((x) => Math.abs(x) > 1)) return "label offsets: " + offsets.join(",");
			const tops = cells.map((c) => Math.round(c.getBoundingClientRect().top));
			if (Math.max(...tops) - Math.min(...tops) > 2) return "stages wrapped: " + tops.join(",");
			const reruns = live.querySelector('.w-reruns').getBoundingClientRect();
			const title = live.querySelector('.w-title').getBoundingClientRect();
			if (Math.abs(reruns.top - title.top) > 4 || reruns.left < title.right - 1) return "reruns not beside title";
			return "ok"`); got != "ok" {
			t.Errorf("%s live row with retry count: %s", lang, got)
		}
		if got := js(`const title = document.querySelector('.w-title');
			const cs = getComputedStyle(title);
			return [cs.whiteSpace, cs.webkitLineClamp].join("|")`); got != "normal|2" {
			t.Errorf("%s item title wrap style = %q, want \"normal|2\"", lang, got)
		}
		if got := js(`const title = document.querySelector('.map-block[data-large=true] strong');
			const cs = getComputedStyle(title);
			const lines = Math.round(title.getBoundingClientRect().height / parseFloat(cs.lineHeight));
			const unclipped = title.scrollHeight <= title.clientHeight + 1 && title.scrollWidth <= title.clientWidth + 1;
			return [cs.whiteSpace, cs.webkitLineClamp, lines > 1, unclipped].join("|")`); got != "normal|none|true|true" {
			t.Errorf("%s map title wrap style|multiline|unclipped = %q, want \"normal|none|true|true\"", lang, got)
		}
		if got := js(`return document.documentElement.scrollWidth <= document.documentElement.clientWidth`); got != "true" {
			t.Errorf("%s phone work page scrolls sideways", lang)
		}
		if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && !t.Failed() {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("work-%s-390.png", lang)), browser.Screenshot(t), 0o644); err != nil {
				t.Fatal(err)
			}
			setViewport(t, browser, 1280, 900, false)
			browser.Wait(t, `innerWidth === 1280`)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("work-%s-1280.png", lang)), browser.Screenshot(t), 0o644); err != nil {
				t.Fatal(err)
			}
			setViewport(t, browser, 390, 844, true)
		}
	}
}

// TestDesktopTitlesUseAvailableWidth (goal 3): at 1280px, a long KR title -- and the detail
// panel's O/KR context titles -- wrap onto a second line before truncating, using the row's
// free vertical space, rather than cutting a single nowrap line short.
func TestDesktopTitlesUseAvailableWidth(t *testing.T) {
	t.Parallel()
	longKR := "Every figure is honest: computed once in L0, truncation and missing data are shown with a reason, waits name who or what they are waiting on"
	view := workBoard([]wObj{
		{title: "You can see and steer the whole fleet from one trustworthy portal", krs: []wKR{
			{title: longKR, items: landed(3)},
		}},
	})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-view="work"] .kr-title`)
	browser.AssertClean(t)

	if got := browser.EvalString(t, `(() => {
		const title = document.querySelector('.kr-title');
		const cs = getComputedStyle(title);
		const lines = Math.round(title.getBoundingClientRect().height / parseFloat(cs.lineHeight));
		return [cs.whiteSpace, cs.webkitLineClamp, lines].join("|");
	})()`); got != "normal|2|2" {
		t.Errorf("kr-title wrap style|rendered lines = %q, want \"normal|2|2\" (wraps to two lines before truncating)", got)
	}

	// The detail panel's O/KR context titles share the same defect; checked here in isolation
	// against the real detail.css (the components_test.go probe pattern) rather than through the
	// full item-detail.js click-through flow, which needs a board/dossier fixture of its own.
	mux := http.NewServeMux()
	mux.HandleFunc("/probe.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, ipCtxProbeHTML)
	})
	mux.Handle("/", webui.Handler())
	probeSrv := httptest.NewServer(mux)
	defer probeSrv.Close()
	browser.Navigate(t, probeSrv.URL+"/probe.html")
	browser.WaitSelector(t, `.ip-ctx-title`)

	got := browser.EvalString(t, `(() => {
		const results = [];
		for (const title of document.querySelectorAll('.ip-ctx-title')) {
			const cs = getComputedStyle(title);
			const lines = Math.round(title.getBoundingClientRect().height / parseFloat(cs.lineHeight));
			results.push([cs.whiteSpace, cs.webkitLineClamp, lines].join("|"));
		}
		return results.join(",");
	})()`)
	for _, line := range strings.Split(got, ",") {
		if line != "normal|2|2" {
			t.Errorf("detail panel context title wrap style|rendered lines = %q, want \"normal|2|2\"", line)
		}
	}
}

// ipCtxProbeHTML renders the detail panel's O/KR context-line markup in isolation against the
// real detail.css, the same probe pattern components_test.go uses: a layout defect in a shared
// stylesheet rule is a CSS regression test, not something that needs the full item-detail.js
// click-through flow wired up.
const ipCtxProbeHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8">
<link rel="stylesheet" href="/styles.css"><link rel="stylesheet" href="/css/detail.css"></head>
<body><div class="item-panel" style="position:static"><div class="ip-head"><div class="ip-context">
<a class="ip-ctx-link ip-ctx-o" data-ctx="o"><span class="ip-ctx-pill mono">O4</span><span class="ip-ctx-title">The portal reads as a polished product where each view answers one calm question</span></a>
<a class="ip-ctx-link ip-ctx-kr" data-ctx="kr"><span class="ip-ctx-pill mono">KR1</span><span class="ip-ctx-title">All views share one calm instrument design system, are accessible, and are fully usable on a phone</span></a>
</div></div></div></body></html>`
