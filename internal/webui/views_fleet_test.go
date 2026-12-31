package webui_test

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func staticSource(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(webui.StaticFS(), name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fleetFixture: node-1 online and running the fixture's dossier, node-2 offline, one pool with a quota reading and one without.
func fleetFixture(node1Online bool) domain.NowView {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	frac := 0.35
	est := domain.BasisEstimated
	model := "opus"
	dos := domain.ID("d-run")
	return domain.NowView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Inbox:   domain.Measured([]domain.InboxGroup{}, at),
		Waiting: domain.Measured([]domain.DossierWait{}, at),
		ActiveRuns: domain.Measured([]domain.ActiveRun{
			{Run: domain.Run{ID: "run-1", DossierID: &dos, Role: domain.RunWorker, Runtime: "claude-code", Model: &model, NodeID: "node-1", QueuedAt: at.Add(-8 * time.Minute)}, Handle: "O1.KR1.W1", Title: "Fleet fixture item", Stage: domain.StageWork},
		}, at),
		Repositories: domain.Measured([]domain.RepositoryStatus{{RepoID: "repo-core", LastSuccess: domain.Measured(at.Add(-2*time.Minute), at)}}, at),
		Nodes: domain.Measured([]domain.NodeStatus{
			{ID: "node-1", Owner: "alice", Runtimes: []string{"claude-code"}, LastHeartbeat: domain.Measured(at.Add(-26*time.Second), at), Healthy: node1Online,
				Version: "v0.1.0", UpgradePolicy: "notify",
				CurrentRun: &domain.NodeCurrentRun{DossierID: dos, Handle: "O1.KR1.W1", Stage: domain.StageWork, Runtime: "claude-code", Model: &model}},
			{ID: "node-2", Owner: "bob", Runtimes: []string{"codex"}, LastHeartbeat: domain.Unavailable[time.Time]("no heartbeat received", at), Healthy: false},
			{ID: "node-3", Owner: "carol", Runtimes: []string{"gemini"}, LastHeartbeat: domain.Measured(at.Add(-4*time.Second), at), Healthy: true,
				Version: "v0.2.0", UpgradePolicy: "pinned v0.2.0"},
		}, at),
		Pools: domain.Measured([]domain.PoolSnapshot{
			{ID: "pool-1", NodeID: "node-1", Runtime: "claude-code", Circuit: domain.CircuitClosed, RemainingFraction: domain.Reading[float64]{Value: &frac, Freshness: &at, Basis: &est},
				RemainingUnits: domain.Unavailable[int]("units unavailable", at), UpdatedAt: at},
			{ID: "pool-2", NodeID: "node-3", Runtime: "gemini", Circuit: domain.CircuitClosed, RemainingFraction: domain.Unavailable[float64]("quota unavailable", at),
				RemainingUnits: domain.Unavailable[int]("units unavailable", at), UpdatedAt: at},
		}, at),
		DetectorAlerts: domain.Measured(0, at), NodeHealth: domain.Measured(2, at),
		TargetVersion: "v0.2.0",
		Quota:         domain.Reading[float64]{Value: &frac, Freshness: &at, Basis: &est},
		Budget:        domain.Measured(12.5, at), Coverage: []domain.CoverageGap{{Area: "quota", Item: "pool-2", Reason: "quota_unavailable"}},
	}
}

// fleetShell serves the Fleet page's fixed endpoints plus view. extra handlers are registered first,
// so one that mocks a specific response (e.g. a shaped /api/v1/views/efficiency for the spend line)
// takes precedence over the benign defaults below.
func fleetShell(t *testing.T, view *atomic.Pointer[domain.NowView], extra ...func(*http.ServeMux)) *httptest.Server {
	mux := http.NewServeMux()
	for _, fn := range extra {
		fn(mux)
	}
	// register is a no-op when extra already claimed the pattern (http.ServeMux panics on a second
	// registration of the same exact pattern; recovering keeps the caller's handler in place).
	register := func(pattern string, h http.HandlerFunc) {
		defer func() { _ = recover() }()
		mux.HandleFunc(pattern, h)
	}
	register("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	register("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	register("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, view.Load()) })
	register("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	// fleet.js never fetches this view itself (TestFleetDoesNotRequestEfficiencyView); this benign
	// handler only guards other pages' own shell requests reusing fleetShell from tripping
	// AssertClean on an unmocked 404.
	register("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, domain.EfficiencyView{ContractVersion: domain.ReadContractVersion, AsOf: view.Load().AsOf})
	})
	// The L3 presence section (fleet.js) reads this for its members rows; a benign empty view keeps
	// a test that does not care about L3 presence from tripping AssertClean on an unmocked 404.
	register("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, domain.TeamView{ContractVersion: domain.ReadContractVersion, AsOf: view.Load().AsOf})
	})
	register("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestFleetPageIsInfrastructureOnlyAndStacksOnPhone(t *testing.T) {
	t.Parallel()
	js, css := staticSource(t, "views/fleet.js"), staticSource(t, "css/fleet.css")
	for _, bad := range []string{"innerHTML", "Loading", "inbox", "Objective", "getGoals", "getMine"} {
		if strings.Contains(js, bad) {
			t.Errorf("fleet.js contains %q", bad)
		}
	}
	// The sentence is the first thing the page builds.
	if !regexp.MustCompile(`root\.replaceChildren\(\s*el\("p", \{ class: "fleet-sentence"`).MatchString(js) {
		t.Error("the first content element must be the fleet sentence")
	}
	phone := regexp.MustCompile(`@media \(max-width: 640px\) \{\n((?:[^\n]*\n)*?)\}\n`).FindStringSubmatch(css)
	if phone == nil || !strings.Contains(phone[1], ".fleet-band-heartbeat") {
		t.Error("fleet.css lacks a phone rule for the node band")
	}
	if strings.Contains(js, "<table") || strings.Contains(js, `el("table"`) {
		t.Error("fleet.js must not build any table element")
	}
	if strings.Contains(css, "anywhere") || strings.Contains(css, "break-all") {
		t.Error("label cells must not break words mid-syllable")
	}
	if node, err := exec.LookPath("node"); err == nil {
		if out, err := exec.Command(node, "--check", filepath.Join("static", "views", "fleet.js")).CombinedOutput(); err != nil {
			t.Errorf("node --check: %v\n%s", err, out)
		}
	}

	t.Run("browser", func(t *testing.T) {
		chromeBin := cdp.RequireChromium(t)
		view := fleetFixture(true)
		var served atomic.Pointer[domain.NowView]
		served.Store(&view)
		srv := fleetShell(t, &served)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
		browser.Navigate(t, srv.URL+"/#/fleet")
		browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
		browser.AssertClean(t)

		got := browser.EvalString(t, `(() => {
			const page = document.querySelector('.page[data-view="fleet"]');
			const first = page.firstElementChild.textContent;
			const online = [...page.querySelectorAll('.fleet-online > .blk')].map((b) => b.dataset.key).join(",");
			const link = page.querySelector('.fleet-online a')?.getAttribute("href");
			const forbidden = page.querySelectorAll('[data-section="objectives"], [data-section="inbox"], [data-kr-id]').length;
			const tables = page.querySelectorAll("table").length;
			return [first, online, link, forbidden, tables, document.documentElement.scrollWidth <= 390, document.body.innerText.includes("Loading")].join("|");
		})()`)
		if !strings.HasPrefix(got, "2 nodes online, 1 running, quota unknown on 1 pool|") {
			t.Errorf("sentence = %q, want it to begin with the node, running and quota counts", got)
		}
		if !strings.Contains(got, "node-1,node-3|#/work/O1.KR1.W1|0|0|true|false") {
			t.Errorf("fleet page layout = %q", got)
		}
	})
}

func TestFleetUpdatesRowsInPlace(t *testing.T) {
	t.Parallel()
	js := staticSource(t, "views/fleet.js")
	for _, want := range []string{"tick(", "pulse(", "flip(", "enter(", "leave(", "cached(", "whenSlow(", "skeleton(", "pullToRefresh("} {
		if !strings.Contains(js, want) {
			t.Errorf("fleet.js does not use %s", want)
		}
	}
	if n := strings.Count(js, "setInterval("); n != 1 {
		t.Errorf("relative times need exactly one timer, found %d", n)
	}
	if strings.Contains(js, "tbody.replaceChildren") || strings.Contains(js, "replaceChildren(...rows") {
		t.Error("row lists must be patched by key, not replaced")
	}

	t.Run("browser", func(t *testing.T) {
		chromeBin := cdp.RequireChromium(t)
		view := fleetFixture(true)
		var served atomic.Pointer[domain.NowView]
		served.Store(&view)
		srv := fleetShell(t, &served)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Call(t, "Page.enable", nil, nil)
		browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `(() => {
			let offset = 0;
			const origNow = Date.now.bind(Date);
			Date.now = () => origNow() + offset;
			const intervals = [];
			const origSetInterval = window.setInterval.bind(window);
			window.setInterval = (fn, ms, ...args) => {
				const id = origSetInterval(fn, ms, ...args);
				if (ms === 1000) intervals.push(() => fn(...args));
				return id;
			};
			window.__tickFleetClock = (ms) => { offset += ms; for (const fn of intervals) fn(); };
		})()`}, nil)
		browser.Navigate(t, srv.URL+"/#/fleet")
		browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
		browser.EvalString(t, `(() => { window.__beat = document.querySelector('[data-key="node-1"] time'); window.__beatText = window.__beat.textContent; window.__beat.__same = true; return ""; })()`)
		browser.Eval(t, `window.__tickFleetClock(2000)`)
		if got := browser.EvalString(t, `String(document.querySelector('[data-key="node-1"] time') === window.__beat && document.querySelector('[data-key="node-1"] time').textContent !== window.__beatText)`); got != "true" {
			t.Errorf("heartbeat time was replaced or did not advance in place")
		}

		down := fleetFixture(false)
		served.Store(&down)
		got := browser.EvalString(t, fmt.Sprintf(`(async () => {
			const page = document.querySelector('.page[data-view="fleet"]');
			const m = await import(%q);
			await m.update(page, {});
			const online = [...page.querySelectorAll('.fleet-online > .blk:not([data-leaving])')].map((b) => b.dataset.key);
			const offline = page.querySelector('.fleet-offline-label').textContent;
			const blocks = page.querySelectorAll('.fleet-online > .blk:not([data-leaving]), .fleet-offline-body > .blk:not([data-leaving])').length;
			return [online.join(","), offline.includes("node-1"), offline.includes("node-2"), blocks].join("|");
		})()`, bundledModuleURL(t, browser, "/views/fleet.js")))
		if got != "node-3|true|true|3" {
			t.Errorf("node going offline: %q, want node-1 to leave the online area and both offline nodes named in the collapsed line", got)
		}

		broken := fleetFixture(false)
		broken.Pools = domain.Unavailable[[]domain.PoolSnapshot]("pool feed down", broken.AsOf)
		served.Store(&broken)
		got = browser.EvalString(t, fmt.Sprintf(`(async () => {
			const page = document.querySelector('.page[data-view="fleet"]');
			await (await import(%q)).update(page, {});
			const area = page.querySelector('[data-section="nodes"]');
			const note = area.querySelector('.fleet-pools-note');
			return [note.querySelectorAll("button").length, note.textContent.includes("pool feed down"), area.querySelectorAll('.blk:not([data-leaving])').length].join("|");
		})()`, bundledModuleURL(t, browser, "/views/fleet.js")))
		if got != "1|true|3" {
			t.Errorf("failed pools read: %q, want Retry and the reason noted with node blocks intact", got)
		}
		browser.AssertClean(t)
	})
}

// TestFleetDoesNotRequestEfficiencyView: Fleet's budget line never fetches the Efficiency view --
// a page whose own job is infrastructure, not cost accounting, reads only the Now view it already
// loaded (SPEC §5.2 item 6). Any dollar figure for a capped budget must come from that view or be
// omitted (TestFleetSpendLineOmitsCappedReference); it is never worth a second network round trip.
func TestFleetDoesNotRequestEfficiencyView(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	view.BudgetCapped = true
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	var called atomic.Bool
	srv := fleetShell(t, &served, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
			called.Store(true)
			writeTestJSON(w, http.StatusOK, domain.EfficiencyView{ContractVersion: domain.ReadContractVersion, AsOf: view.AsOf})
		})
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.Wait(t, `document.querySelector('.fleet-budget').dataset.mode !== 'loading'`)
	browser.AssertClean(t)

	if called.Load() {
		t.Error("fleet.js requested /api/v1/views/efficiency; the Now view it already loads must be the only source")
	}
}

// TestInsightsRangeHasSingleActive: Insights' window picker ("7d"/"14d"/"28d"/"90d") shows exactly
// one range as active at a time, and that range's button is the only one aria-pressed and the only
// one in the default Tab order -- so Tab can never land on, and draw a focus ring on, a window that
// is not the active one (which would otherwise look like a second selected range alongside the
// genuinely active one's own highlight).
func TestInsightsRangeHasSingleActive(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		return liveShapedEfficiency(newGovMockState().efficiency)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const buttons = [...document.querySelectorAll('.insights-window-switch button')];
		const active = buttons.filter((b) => b.getAttribute('aria-checked') === 'true');
		const tabbable = buttons.filter((b) => b.tabIndex === 0);
		return String(active.length === 1 && tabbable.length === 1 && active[0] === tabbable[0]);
	})()`)
	if got != "true" {
		t.Error("insights range picker: want exactly one window both aria-checked and in the default Tab order")
	}
}

// TestFleetNodeHeaderNoRepeatedName: a node whose id is system-generated ("id-" prefixed) is named
// "<owner> node" (nodeLabel); the owner span beside it must not repeat the owner a second time --
// never "selftest node selftest" or "alice node alice" -- it shows only when it says something
// the name did not already say.
func TestFleetNodeHeaderNoRepeatedName(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	at := view.AsOf
	testNode := domain.NodeStatus{
		ID: "id-SELFTESTNODE00000000000A", Owner: "selftest", Runtimes: []string{"claude-code"},
		LastHeartbeat: domain.Measured(at.Add(-5*time.Second), at), Healthy: true,
	}
	nodes := append(append([]domain.NodeStatus{}, *view.Nodes.Value...), testNode)
	view.Nodes = domain.Measured(nodes, at)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-key="id-SELFTESTNODE00000000000A"]`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const band = document.querySelector('[data-key="id-SELFTESTNODE00000000000A"] .fleet-band');
		return [band.querySelector('.fleet-band-name').textContent, band.querySelector('.fleet-band-owner').textContent].join('|');
	})()`)
	if got != "selftest node|" {
		t.Errorf("node header = %q, want the name once (\"selftest node\") and no repeated owner", got)
	}
}

// TestInsightsNeverSelectsDisabledWindow: when the chosen or default window (TestInsightsRangeShowsDataSince
// covers which windows get disabled) reaches further back than the recorded history, the page must
// never leave that disabled window aria-pressed or active -- it falls back to the largest still-enabled
// window instead (7d, here, under a 13-day history) and says why in that button's own title (L3 screenshot review).
func TestInsightsNeverSelectsDisabledWindow(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := mock.efficiency
	since := eff.AsOf.Add(-13 * 24 * time.Hour)
	eff.HistorySince = ptrTime(since)
	base := mock.handler(t)
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, eff)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"]`)
	browser.AssertClean(t)

	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	active := js(`return document.querySelector('.insights-window-switch button[aria-checked="true"]')?.dataset.days`)
	if active != "7" {
		t.Errorf("active window = %sd, want the largest window the 13-day history supports (7d)", active)
	}
	if pressed := js(`return document.querySelector('[data-days="28"]').getAttribute("aria-checked")`); pressed != "false" {
		t.Errorf("the default 28d window is disabled and must not be aria-checked, got %s", pressed)
	}
	if disabled := js(`return document.querySelector('[data-days="7"]').disabled`); disabled != "false" {
		t.Error("the auto-selected 7d window must not itself be disabled")
	}
	if title := js(`return document.querySelector('[data-days="7"]').title`); title != "" {
		t.Errorf("the auto-selected 7d window with 13d history must have no limited-to-history title, got %q", title)
	}
	browser.AssertClean(t)
}

// TestFleetRunStageHasNoOrphanSeparator: a run item with no title must never render its stage with
// a leading "·" and nothing of its own before it (L3 screenshot review: "· Build") -- the stage
// reads as a plain word, separated from the title only when there actually is one.
func TestFleetKeyboardOpensRunningItem(t *testing.T) {
	t.Parallel()
	view := compactFixture()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.Wait(t, `document.querySelectorAll(".fleet-worker a").length === 2`)
	for _, move := range []string{"j", "j", "k"} {
		key(t, browser, move)
	}
	if got := browser.EvalString(t, `document.querySelector(".fleet-worker.row-selected a")?.hash || ""`); got != "#/work/O4.KR2.W11" {
		t.Fatalf("j,j,k marked %q, want first worker's item", got)
	}
	browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "key": "Enter", "windowsVirtualKeyCode": 13}, nil)
	browser.Wait(t, `location.hash === "#/work/O4.KR2.W11"`)
}

func TestFleetRunStageHasNoOrphanSeparator(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	runs := append([]domain.ActiveRun{}, *view.ActiveRuns.Value...)
	runs[0].Title = ""
	view.ActiveRuns = domain.Measured(runs, view.AsOf)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-item`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `document.querySelector('.fleet-item .fleet-stage').textContent`)
	if strings.Contains(got, "·") {
		t.Errorf("stage text = %q, want no leading separator when there is no title", got)
	}
	if strings.TrimSpace(got) == "" {
		t.Error("the stage word itself must still print")
	}
}

// Advance on each clock read to expose double sampling, and let the test run Fleet's
// interval explicitly so the first-frame assertion always precedes any live tick.
func controlFleetClock(t *testing.T, browser *cdp.Page, lang string) {
	t.Helper()
	browser.Call(t, "Page.enable", nil, nil)
	browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": fmt.Sprintf(`
		localStorage.setItem("teuet.lang", %q);
		let wall = Date.now();
		Date.now = () => wall++;
		const interval = window.setInterval;
		window.setInterval = (fn, delay, ...args) => {
			if (delay !== 1000) return interval(fn, delay, ...args);
			window.tickFleetAt = (viewTime) => {
				Date.now = () => wall;
				wall += viewTime - document.querySelector('.page[data-view="fleet"]')._now();
				fn();
			};
			return 0;
		};
	`, lang)}, nil)
}

func TestFleetRetryClockBoundaries(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	future := view.AsOf.Add(7 * time.Minute)
	pool := &(*view.Pools.Value)[1]
	pool.Circuit, pool.RetryAt = domain.CircuitOpen, &future
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)

	for _, locale := range []struct {
		lang, prefix, seven, minute, seconds, second, due string
	}{
		{"en", "circuit open, ", "retry in 7m", "retry in 1m", "retry in 59s", "retry in 1s", "retry due"},
		{"zh", "熔断已触发，", "7 分钟后重试", "1 分钟后重试", "59 秒后重试", "1 秒后重试", "已到重试时间"},
	} {
		for _, width := range []int{1280, 390} {
			t.Run(fmt.Sprintf("%s/%d", locale.lang, width), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				browser := cdp.Start(t, ctx, chromeBin)
				browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
					"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": width == 390,
				}, nil)
				controlFleetClock(t, browser, locale.lang)
				browser.Navigate(t, srv.URL+"/#/fleet")
				browser.WaitSelector(t, `[data-key="pool-2"] .fleet-pool-tail .pill`)
				browser.Eval(t, `window.retryPill = document.querySelector('[data-key="pool-2"] .fleet-pool-tail .pill'); true`)
				assertRetry := func(step, want string) {
					t.Helper()
					got := browser.EvalString(t, `document.querySelector('[data-key="pool-2"] .fleet-pool-tail .pill').textContent`)
					if got != locale.prefix+want {
						t.Errorf("%s: got %q, want %q", step, got, locale.prefix+want)
					}
				}
				assertRetry("first frame", locale.seven)
				for _, step := range []struct {
					elapsed int
					want    string
				}{
					{360000, locale.minute},
					{360001, locale.seconds},
					{419999, locale.second},
					{420000, locale.due},
					{420001, locale.due},
				} {
					browser.Eval(t, fmt.Sprintf("tickFleetAt(%d)", view.AsOf.UnixMilli()+int64(step.elapsed)))
					assertRetry(fmt.Sprintf("after %d ms", step.elapsed), step.want)
				}
				browser.Eval(t, fmt.Sprintf(`(async () => {
					await (await import(%q)).update(document.querySelector('.page[data-view="fleet"]'));
				})()`, bundledModuleURL(t, browser, "/views/fleet.js")))
				assertRetry("unchanged view refreshed at as_of", locale.seven)
				if !browser.Eval(t, fmt.Sprintf(`
					retryPill === document.querySelector('[data-key="pool-2"] .fleet-pool-tail .pill') &&
					innerWidth === %d && document.documentElement.scrollWidth <= innerWidth
				`, width)).(bool) {
					t.Error("retry chip was replaced or Fleet did not fit the viewport")
				}
				browser.AssertClean(t)
			})
		}
	}
}

// TestFleetCircuitRetryWording: a pool's open-circuit chip must never say "retry {time} ago" for a
// retry_at already in the past -- that misreports a wait that is already over. It reads "retry due"
// instead, and keeps "retry in {time}" for a retry_at that is genuinely still ahead (L3 screenshot review).
func TestFleetCircuitRetryWording(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	at := view.AsOf
	past, future := at.Add(-7*time.Minute), at.Add(7*time.Minute)
	pools := append([]domain.PoolSnapshot{}, *view.Pools.Value...)
	pools[0].Circuit, pools[0].RetryAt = domain.CircuitOpen, &past
	pools[1].Circuit, pools[1].RetryAt = domain.CircuitOpen, &future
	view.Pools = domain.Measured(pools, at)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	controlFleetClock(t, browser, "en")
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-pool-tail .pill`)

	got := browser.EvalString(t, `[...document.querySelectorAll('.fleet-pool-tail .pill')].map((pill) => pill.textContent).join('|')`)
	if want := "circuit open, retry due|circuit open, retry in 7m"; got != want {
		t.Errorf("past and future retry chips = %q, want %q", got, want)
	}
	browser.AssertClean(t)
}

// TestFleetHeadlineCostWithoutEfficiencyFetch: the fleet headline's confirmed-item cost figure
// (lost when W71 removed the efficiency fetch) must come back from the Team view payload Fleet
// already fetches for L3 presence, never from a new /api/v1/views/efficiency request.
func TestFleetHeadlineCostWithoutEfficiencyFetch(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	cost, measured := 5.07, domain.BasisMeasured
	var efficiencyCalled atomic.Bool
	srv := fleetShell(t, &served, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, http.StatusOK, domain.TeamView{
				ContractVersion: domain.ReadContractVersion, AsOf: view.AsOf,
				CostPerConfirmedItem: domain.Reading[float64]{Value: &cost, Basis: &measured, Freshness: &view.AsOf},
				CostWindowDays:       28,
			})
		})
		mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
			efficiencyCalled.Store(true)
			writeTestJSON(w, http.StatusOK, domain.EfficiencyView{ContractVersion: domain.ReadContractVersion, AsOf: view.AsOf})
		})
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.Wait(t, `document.querySelector('.fleet-cost').dataset.mode === 'value'`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `document.querySelector('.fleet-cost').textContent`)
	if !strings.Contains(got, "$5.07") || !strings.Contains(got, "28") {
		t.Errorf("fleet headline cost = %q, want the $5.07/28d figure from the Team view payload", got)
	}
	if efficiencyCalled.Load() {
		t.Error("fleet.js requested /api/v1/views/efficiency for its headline cost figure; it must come from the Team view payload already fetched")
	}
}

func TestFleetRepositoryScannedLabel(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	at := view.AsOf
	view.Repositories = domain.Measured([]domain.RepositoryStatus{
		{RepoID: "repo-scanned", Name: "alpha", LastSuccess: domain.Measured(at.Add(-2*time.Minute), at)},
		{RepoID: "repo-unscanned", Name: "beta", LastSuccess: domain.Unavailable[time.Time]("no_successful_scan", at)},
	}, at)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-section="repositories"] .fleet-repo`)

	rows := browser.EvalString(t, `[...document.querySelectorAll('[data-section="repositories"] .fleet-repo')].map((r) => r.textContent).join('\n')`)
	lines := strings.Split(rows, "\n")
	if len(lines) != 2 {
		t.Fatalf("repository rows = %d (%q), want 2", len(lines), rows)
	}
	if !strings.Contains(lines[0], "scanned") {
		t.Errorf("scanned repository row = %q, want \"scanned\"", lines[0])
	}
	if strings.Contains(lines[1], "scanned") {
		t.Errorf("unscanned repository row = %q, must not say \"scanned\" when last_success is unavailable", lines[1])
	}
	browser.AssertClean(t)
}
