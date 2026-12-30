package webui_test

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestSystemTokensDefineBandRailAndElevation pins the WP-0A token vocabulary (SPEC 2.2) that the containment
// rule, the KR meter and the shell's Activity count all build on: the band/rail/elevation tokens exist in both
// themes, --band reads as its own surface, and --ink-2 clears AA-plus contrast on it.
func TestSystemTokensDefineBandRailAndElevation(t *testing.T) {
	b, err := fs.ReadFile(webui.StaticFS(), "styles.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	for _, want := range []string{
		"--band:", "--band-done:", "--ok-quiet:", "--ink-2:", "--rail-idle:",
		"--r-block:", "--r-band:", "--rail:", "--h-o:", "--h-kr:", "--h-w:", "--h-w-live:",
		"--col-state:", "--col-track:", "--e-stuck:", "--e-raised:",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css lacks %s", want)
		}
	}
	for _, sel := range []string{`[data-theme="dark"]`, `[data-theme="light"]`} {
		if !strings.Contains(css, sel) {
			t.Errorf("styles.css lacks %s", sel)
		}
	}

	tok := func(name string, nth int) string {
		m := regexp.MustCompile(name+`:\s*(#[0-9a-fA-F]{6})`).FindAllStringSubmatch(css, -1)
		if len(m) <= nth {
			t.Fatalf("%s #%d not found", name, nth)
		}
		return m[nth][1]
	}
	// nth 0 is the light definition, nth 1 the first dark one (prefers-color-scheme); each token appears again
	// in the explicit [data-theme="dark"] block with the same value.
	if band, surface, bg := tok("--band", 0), tok("--surface", 0), tok("--bg", 0); band == surface || band == bg {
		t.Errorf("--band (%s) must differ from --surface (%s) and --bg (%s)", band, surface, bg)
	}
	if r := contrast(tok("--ink-2", 0), tok("--band", 0)); r < 7 {
		t.Errorf("light --ink-2 on --band contrast %.2f < 7", r)
	}
	if r := contrast(tok("--ink-2", 1), tok("--band", 1)); r < 7 {
		t.Errorf("dark --ink-2 on --band contrast %.2f < 7", r)
	}
}

// ---- probe page for the shared block()/meter()/stateChip() primitives ------------------------------------------------

const systemProbeHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><link rel="stylesheet" href="/styles.css"></head>
<body><main id="root"></main><script type="module" src="/system-probe.js"></script></body></html>`

const systemProbeJS = `
import { block, meter, stateChip } from "/lib/components.js";
const b = block({ rail: "ok", band: document.createTextNode("KR band"), body: document.createTextNode("rows") });
b.id = "blk1";
b.style.height = "60px";
const m = meter([
  { state: "landed_open", landed: 2, scope: 2, title: "KR1" },
  { state: "in_progress", landed: 1, scope: 2, title: "KR2" },
  { state: "no_work", landed: 0, scope: 3, title: "KR3" },
]);
m.id = "meter1";
const chip = stateChip("achieved", "Achieved");
chip.id = "chip1";
document.getElementById("root").append(b, m, chip);
`

func systemProbeServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/probe.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, systemProbeHTML)
	})
	mux.HandleFunc("/system-probe.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = io.WriteString(w, systemProbeJS)
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestSharedBlockMeterAndStateChipPrimitives exercises the three shared primitives wave 1 builds on: block()'s
// band and rail, meter()'s equal segments and proportional fill, and stateChip()'s tone.
func TestSharedBlockMeterAndStateChipPrimitives(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := systemProbeServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/probe.html")
	browser.WaitSelector(t, "#blk1")

	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	varColor := func(name string) string {
		return js(`const p = document.createElement("span"); p.style.color = "` + name + `"; document.body.appendChild(p);
			const c = getComputedStyle(p).color; p.remove(); return c`)
	}
	varBackground := func(name string) string {
		return js(`const p = document.createElement("span"); p.style.background = "` + name + `"; document.body.appendChild(p);
			const c = getComputedStyle(p).backgroundColor; p.remove(); return c`)
	}

	// block(): the band's computed background equals --band; the rail is 3px wide and spans the full height.
	if got, want := js(`return getComputedStyle(document.querySelector("#blk1 .blk-band")).backgroundColor`), varBackground("var(--band)"); got != want {
		t.Errorf("block() band background = %q, want %q (--band)", got, want)
	}
	if got := js(`const blk = document.querySelector("#blk1"), rail = blk.querySelector(".blk-rail");
		const bR = blk.getBoundingClientRect(), rR = rail.getBoundingClientRect();
		return [Math.round(rR.width), Math.abs(rR.height - bR.height) <= 2].join(",")`); got != "3,true" {
		t.Errorf("block() rail geometry = %s, want 3,true", got)
	}

	// meter(): three equal-width segments, 3px gaps, 8px tall.
	if got := js(`const segs = [...document.querySelectorAll("#meter1 .meter-seg")];
		const widths = segs.map((s) => s.getBoundingClientRect().width);
		const equal = Math.max(...widths) - Math.min(...widths) <= 2;
		const gap = Math.round(segs[1].getBoundingClientRect().left - segs[0].getBoundingClientRect().right);
		return [segs.length, equal, gap, getComputedStyle(document.getElementById("meter1")).height].join(",")`); got != "3,true,3,8px" {
		t.Errorf("meter() geometry = %s, want 3,true,3,8px", got)
	}
	// The in-progress segment (1 landed of 2) carries --fill: 0.5; its fill is half its own width.
	if got := js(`const seg = document.querySelector('#meter1 .meter-seg[data-state="in_progress"]');
		const fill = seg.querySelector(".meter-fill");
		const sw = seg.getBoundingClientRect().width, fw = fill.getBoundingClientRect().width;
		return [getComputedStyle(seg).getPropertyValue("--fill").trim(), Math.abs(fw - sw / 2) <= 1].join(",")`); got != "0.5,true" {
		t.Errorf("meter() --fill segment = %s, want 0.5,true", got)
	}

	// stateChip("achieved", ...) uses --ok-text.
	if got, want := js(`return getComputedStyle(document.getElementById("chip1")).color`), varColor("var(--ok-text)"); got != want {
		t.Errorf("stateChip('achieved', ...) color = %q, want %q (--ok-text)", got, want)
	}
	browser.AssertClean(t)
}

// ---- the real shell: search button, Activity count, per-route scroll restoration -------------------------------------

func systemShellServer(t *testing.T, owner, l3 *atomic.Int32) *httptest.Server {
	t.Helper()
	board := portalFixture()
	now := fleetFixture(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		view := board
		for i := range owner.Load() + l3.Load() {
			line := domain.StatusLine{Group: domain.StatusNeedsYou, Ref: domain.ID(fmt.Sprintf("line-%d", i)), Title: "x", Why: "finding", Since: view.AsOf}
			if i < owner.Load() {
				line.Why, line.Ask = "ask", &domain.Ask{ID: line.Ref, Kind: domain.AskIrreversibleRisk}
			}
			view.Status = append(slices.Clone(view.Status), line)
		}
		writeTestJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, now) })
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, boardDossier(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")))
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		ownerItems := make([]map[string]any, owner.Load())
		for i := range ownerItems {
			ownerItems[i] = map[string]any{"kind": "ask", "ask_id": fmt.Sprintf("ask-%d", i), "ask_kind": "irreversible_risk", "title": "x", "question": "Proceed?", "options": []string{}}
		}
		l3Items := make([]map[string]any, l3.Load())
		for i := range l3Items {
			l3Items[i] = map[string]any{"kind": "confirm", "title": "y"}
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"items": ownerItems, "owner": ownerItems, "l3": l3Items})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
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

// TestShellSearchButtonActivityCountAndScrollRestore pins WP-0A's shell polish: a top-bar button opens the
// command palette, the Activity tab carries a count only for what needs the owner (never L3's own count, which
// would read as a second "needs you" badge next to a Decisions page that says "Nothing needs you"), and Back
// restores the scroll position of the route it returns to.
func TestShellSearchButtonActivityCountAndScrollRestore(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	var owner, l3 atomic.Int32
	owner.Store(2)
	srv := systemShellServer(t, &owner, &l3)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 1280, 600, false) // short enough that Work's 40 rows clear 1200px of scroll
	browser.Navigate(t, srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	// A button in the top bar opens the command palette.
	browser.Eval(t, `document.getElementById("btn-search").click()`)
	browser.WaitSelector(t, "#palette")
	browser.Eval(t, `document.getElementById("btn-search").click()`)
	browser.Wait(t, `!document.getElementById("palette")`)

	// The Activity tab shows 2 while something needs the owner.
	browser.Wait(t, `document.querySelector('.nav-tab[data-view="activity"]').textContent.includes("2")`)

	refresh := func() {
		// Attention rewrites the title even when the count stays the same. Mark it after the
		// click's synchronous route update so only the later attention render clears the marker.
		browser.Eval(t, `(() => {
			window.previousWork = document.querySelector('#view-root > [data-view="work"]');
			document.getElementById("btn-refresh").click();
			window.attentionMarker = document.querySelector("title").appendChild(document.createComment("attention refresh"));
		})()`)
		browser.Wait(t, `!window.attentionMarker.isConnected`)
		// A new Work page can paint cached rows while its board request is still pending.
		browser.Wait(t, `(() => {
			const work = document.querySelector('#view-root > [data-view="work"]');
			return work && work !== window.previousWork && !work.hasAttribute("data-updating") &&
				!work.querySelector(".work-failed") && work.querySelectorAll(".w-row").length === 40;
		})()`)
	}

	// With nothing needing the owner, the tab carries no count even while L3 is still holding items: the badge
	// is the Needs-you read alone, never L3's own count.
	owner.Store(0)
	l3.Store(5)
	refresh()
	browser.Wait(t, `document.querySelector('.nav-tab[data-view="activity"]').textContent.trim() === "Activity"`)

	// With both at zero, the tab carries no count.
	l3.Store(0)
	refresh()
	browser.Wait(t, `document.querySelector('.nav-tab[data-view="activity"]').textContent.trim() === "Activity"`)

	// Scroll Work to 1200px, move to Fleet (which starts at the top), then Back restores Work's 1200px.
	browser.Eval(t, `window.scrollTo(0, 1200)`)
	browser.Wait(t, `Math.abs(window.scrollY - 1200) < 2`)
	browser.Eval(t, `location.hash = "#/fleet"`)
	browser.Wait(t, `location.hash === "#/fleet" && document.querySelector(".fleet-sentence")`)
	if got := browser.EvalInt(t, `Math.round(window.scrollY)`); got > 4 {
		t.Errorf("Fleet started scrolled %dpx, want the top", got)
	}
	browser.Eval(t, `history.back()`)
	browser.Wait(t, `location.hash === "#/work"`)
	browser.Wait(t, `Math.abs(window.scrollY - 1200) <= 4`)
}
