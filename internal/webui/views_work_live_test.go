package webui_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// numbered is a run of items with explicit ordinals, so a later board can add one between neighbours.
func numbered(state domain.DossierState, verify domain.PipelineStatus, ns ...int) []wItem {
	items := make([]wItem, len(ns))
	for i, n := range ns {
		items[i] = wItem{state: state, verify: verify, n: n, title: fmt.Sprintf("Item %d", n)}
	}
	return items
}

func cat(lists ...[]wItem) []wItem {
	var out []wItem
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// liveBoards: O1 is long (so the page scrolls); O2 sits below the fold with four live items. The second board lands three of
// them, moves W5 from Verify running to passed and adds W4 between W3 and W5.
func liveBoards() (before, after domain.BoardView) {
	o1 := wObj{title: "Long objective", krs: []wKR{{title: "One", items: landed(30)}, {title: "Two", items: landed(30)}, {title: "Three", items: landed(12)}}}
	mk := func(live, landedLater []wItem, extra []wItem) domain.BoardView {
		return workBoard([]wObj{o1, {title: "Live objective", krs: []wKR{{title: "Busy", items: cat(numbered(domain.DossierConfirmed, "", 1, 2, 3), extra, live, landedLater, numbered(domain.DossierConfirmed, "", 9, 10, 11))}}}})
	}
	running := func(n int) []wItem { return numbered(domain.DossierRunning, domain.PipelineRunning, n) }
	before = mk(cat(running(5), running(6), running(7), running(8)), nil, nil)
	passed := numbered(domain.DossierRunning, domain.PipelinePassed, 5)
	after = mk(cat(passed, numbered(domain.DossierConfirmed, "", 6, 7, 8)), nil, numbered(domain.DossierRunning, domain.PipelineRunning, 4))
	return before, after
}

// recorder intercepts Element.prototype.animate and observes the KR figure so it captures every finite animation
// (stage cell, new row, count emphasis, meter scaleX, and any transform animation anywhere).
const liveRecorder = `
window.__rec = { cell: [], cellRing: false, row: [], rowWash: false, count: [], meter: [], seq: [], transform: 0 };
const origAnimate = Element.prototype.animate;
Element.prototype.animate = function(frames, opts) {
  const list = Array.isArray(frames) ? frames : [frames];
  const dur = typeof opts === "number" ? opts : opts?.duration;
  if (this.matches?.('[data-key="w:d-O2.KR1.W5"] .cell[data-stage="verify"]')) window.__rec.cell.push(dur);
  if (this.matches?.('[data-key="w:d-O2.KR1.W4"]')) window.__rec.row.push(dur);
  if (this.matches?.('[data-key="kr:kr-2-1"] .kr-figure .n-a')) window.__rec.count.push(dur);
  if (this.matches?.('[data-key="kr:kr-2-1"] .kr-bar-fill')) window.__rec.meter.push([dur, list.map((k) => k?.transform || "").join("->")]);
  if (list.some((k) => k && k.transform && k.transform !== "none")) window.__rec.transform++;
  return origAnimate.apply(this, arguments);
};
new MutationObserver(() => {
  const n = document.querySelector('[data-key="kr:kr-2-1"] .kr-figure .n-a');
  if (n && window.__rec.seq[window.__rec.seq.length - 1] !== n.textContent) window.__rec.seq.push(n.textContent);
  const cell = document.querySelector('[data-key="w:d-O2.KR1.W5"] .cell[data-stage="verify"]');
  if (cell?.classList.contains("m-pulse")) window.__rec.cellRing = true;
  const row = document.querySelector('[data-key="w:d-O2.KR1.W4"]');
  if (row?.classList.contains("m-new")) window.__rec.rowWash = true;
}).observe(document, { childList: true, subtree: true, characterData: true, attributes: true, attributeFilter: ["class"] });
`

func runLiveUpdate(t *testing.T, reduce bool) {
	before, after := liveBoards()
	h := newWorkShell(t, before)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1440, 900, false)
	if reduce {
		browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
	}
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 82`)
	browser.Eval(t, liveRecorder)
	// Tag every row, scroll to 1500px, select and focus the row under the pointer.
	browser.Eval(t, `(() => {
		document.querySelectorAll(".w-row").forEach((r) => { r._tag = true; });
		window.__keys = [...document.querySelectorAll(".w-row")].map((r) => r.dataset.key);
		window.__order = [...document.querySelectorAll('[data-key="kr:kr-2-1"] .w-row')].map((r) => r.dataset.key);
	})()`)
	// Scroll O2 into view so its live items, KR figure and bar are on screen while O1 sits above the fold.
	browser.Eval(t, `document.querySelector('.o-block[data-key="o:o2"]').scrollIntoView({ behavior: "instant", block: "start" })`)
	browser.Wait(t, `(() => { const r = document.querySelector('[data-key="w:d-O2.KR1.W5"]').getBoundingClientRect(); return window.scrollY > 1000 && r.top > 0 && r.bottom < innerHeight; })()`)
	// The Objective header's sticky-compact IntersectionObserver fires after the scroll; wait for the compact header before
	// recording the anchor baseline, or its first firing reads as a false "the page moved".
	browser.Wait(t, `document.querySelector(".o-block.is-compact > .o-head")?.getBoundingClientRect().height === 48`)
	// The anchor is measured from the tree's own top, not the viewport: the Now strip above it is allowed to
	// change height as what's in flight changes (that is its whole job); the tree below it must not jump.
	browser.Eval(t, `(() => {
		const sel = document.querySelector('[data-key="w:d-O2.KR1.W1"]');
		sel.focus();
		sel.click();
		window.__sel = sel;
		window.__anchorTop = sel.getBoundingClientRect().top - document.querySelector(".work-tree").getBoundingClientRect().top;
	})()`)

	h.serve(after)
	h.push()
	browser.Wait(t, `document.querySelector('[data-key="w:d-O2.KR1.W4"]')`)
	final := after.Lanes[1].KeyResults[0].Tree
	want := fmt.Sprintf("%d/%d", final.Landed, final.Scope)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-2-1"] .kr-figure').textContent === "`+want+`"`)
	// Settled means the end state is on screen and every finite animation (400ms ticks, 600ms ring) has finished; reduced motion has none.
	browser.Wait(t, `document.querySelector('[data-key="w:d-O2.KR1.W5"] .cell[data-stage="verify"]').dataset.status === "passed"`)
	browser.Wait(t, `document.getAnimations().every((a) => a.playState !== "running" || a.effect.getComputedTiming().iterations === Infinity)`)
	// The page may still be settling layout (e.g. the browser's own scroll anchoring reacting to the new row), so wait for two
	// consecutive animation frames with no further layout change before measuring anything position-dependent.
	browser.Eval(t, `(() => {
		window.__settled = false;
		let stable = 0, last = null;
		const check = () => {
			const h = document.documentElement.scrollHeight;
			stable = last !== null && h === last ? stable + 1 : 0;
			last = h;
			if (stable >= 2) { window.__settled = true; return; }
			requestAnimationFrame(check);
		};
		requestAnimationFrame(check);
	})()`)
	browser.Wait(t, `window.__settled`)

	// The page was patched, not repainted.
	if bad := js(`const bad = [];
		for (const k of window.__keys) if (!document.querySelector('[data-key="' + k + '"]')?._tag) bad.push("row replaced: " + k);
		const anchorTop = window.__sel.getBoundingClientRect().top - document.querySelector(".work-tree").getBoundingClientRect().top;
		if (Math.abs(anchorTop - window.__anchorTop) > 4) bad.push("anchor row moved " + (anchorTop - window.__anchorTop) + "px");
		if (document.activeElement !== window.__sel) bad.push("focus moved");
		if (document.querySelector('.w-row[aria-current="true"]') !== window.__sel) bad.push("selection moved");
		const now = [...document.querySelectorAll('[data-key="kr:kr-2-1"] .w-row')].map((r) => r.dataset.key);
		if (now.filter((k) => window.__order.includes(k)).join() !== window.__order.join()) bad.push("order changed");
		const at = now.indexOf("w:d-O2.KR1.W4");
		if (now[at - 1] !== "w:d-O2.KR1.W3" || now[at + 1] !== "w:d-O2.KR1.W5") bad.push("W4 not between W3 and W5: " + now.join());
		if (document.querySelector('[data-key="w:d-O2.KR1.W5"] .cell[data-stage="verify"]').dataset.status !== "passed") bad.push("cell not passed");
		return bad.join("; ")`); bad != "" {
		t.Errorf("live update did not keep the page: %s", bad)
	}
	if reduce {
		if n := browser.EvalInt(t, `window.__rec.transform`); n != 0 {
			t.Errorf("reduced motion ran %d transform animations", n)
		}
		return
	}
	rec := func(name string) string { return browser.EvalString(t, `JSON.stringify(window.__rec.`+name+`)`) }
	if got := rec("cell"); !strings.Contains(got, "160") {
		t.Errorf("changed cell animations = %s, want a 160ms stage change", got)
	}
	if got := rec("cellRing"); got != "true" {
		t.Errorf("changed cell ring = %s, want true (m-pulse 480ms)", got)
	}
	if got := rec("row"); !strings.Contains(got, "200") {
		t.Errorf("new row animations = %s, want a 200ms enter", got)
	}
	if got := rec("rowWash"); got != "false" {
		t.Errorf("new row wash = %s, want false (no green/highlight wash)", got)
	}
	if got := rec("seq"); got != `["9"]` && got != `["6","9"]` {
		t.Errorf("KR figure went %s, want direct jump to 9 with no intermediate values", got)
	}
	if got := rec("count"); !strings.Contains(got, "160") {
		t.Errorf("KR figure emphasis animations = %s, want 160ms", got)
	}
	if got := rec("meter"); !strings.Contains(got, "280") || !strings.Contains(got, "scaleX(") {
		t.Errorf("KR bar meter animations = %s, want 280ms scaleX", got)
	}
}

// No wall-clock sleeps: every step waits on a DOM or animation condition with the page's 8s deadline, so a loaded machine only
// slows the test. Verified with -count=20 and with -cpu 1.
func TestWorkLiveUpdateMorphsInPlace(t *testing.T) {
	t.Parallel()
	t.Run("motion", func(t *testing.T) { runLiveUpdate(t, false) })
	t.Run("reduced", func(t *testing.T) { runLiveUpdate(t, true) })
}

func TestWorkRefreshesDuringSteadyEvents(t *testing.T) {
	before, after := liveBoards()
	h := newWorkShell(t, before)
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Call(t, "Page.enable", nil, nil)
	browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `(() => {
		const fetch = window.fetch.bind(window);
		window.healthReads = 0;
		window.fetch = (url, ...args) => {
			if (url === "/api/v1/health") window.healthReads++;
			if (!String(url).startsWith("/api/v1/events/stream")) return fetch(url, ...args);
			return Promise.resolve(new Response(new ReadableStream({ start(stream) {
				window.pushEvent = id => stream.enqueue(new TextEncoder().encode(
					'id: ' + id + '\ndata: {}\n\n'));
			} })));
		};
	})()`}, nil)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-key="w:d-O2.KR1.W5"]`)
	browser.Wait(t, `typeof window.pushEvent === "function"`)
	reads := browser.EvalInt(t, `window.healthReads`)
	h.serve(after)
	browser.Eval(t, holdClock)
	// Move the page clock through the first refresh window with an event every 250 ms.
	browser.Eval(t, `(async () => {
		for (let id = 1; id <= 8; id++) {
			window.pushEvent(id);
			await window.__clock.advance(0);
			await window.__clock.advance(250);
		}
	})()`)
	if got := browser.EvalInt(t, `window.healthReads`) - reads; got != 1 {
		t.Fatalf("refreshes started during the first batch of SSE events = %d, want 1", got)
	}
	browser.WaitSelector(t, `[data-key="w:d-O2.KR1.W4"]`)
}

// timing is injected before the page's own scripts: when the skeleton, the first row and each Objective's first rows appeared,
// and whether the word "Loading" was on screen with the skeleton.
const timingRecorder = `
window.__t = { batch: 0, first: {} };
window.__go = (hash) => { Object.assign(window.__t, { t0: performance.now(), sk: 0, row: 0, first: {} }); location.hash = hash; };
new MutationObserver(() => {
  const t = window.__t;
  t.batch++;
  if (!t.sk && document.querySelector('[data-skeleton="tree"]')) { t.sk = performance.now(); t.loading = /Loading/i.test(document.body.innerText); t.rowsWithSkeleton = document.querySelectorAll(".w-row").length; }
  if (!t.row && document.querySelector(".w-row")) t.row = performance.now();
  for (const c of document.querySelectorAll(".o-block")) if (!(c.dataset.key in t.first) && c.querySelector(".w-row")) t.first[c.dataset.key] = t.batch;
}).observe(document, { childList: true, subtree: true });
`

func TestWorkPaintsFromCacheOrSkeleton(t *testing.T) {
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1440, 900, false)
	browser.Call(t, "Page.enable", nil, nil)
	browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": timingRecorder}, nil)
	num := func(expr string) float64 { return float64(browser.EvalInt(t, `Math.round(`+expr+`)`)) }

	// No cache: the board is held open, a skeleton with the tree's geometry appears within 250ms of the navigation and no page says "Loading".
	release := h.holdBoard()
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `window.__t.sk`)
	browser.Eval(t, `window.__go("#/work?r=1")`)
	browser.Wait(t, `window.__t.sk`)
	if os.Getenv("TEUET_PERF") == "1" {
		if at := num(`window.__t.sk - window.__t.t0`); at > 250 {
			t.Errorf("skeleton appeared %vms after navigating, want within 250ms", at)
		}
	}
	if got := browser.EvalString(t, `[window.__t.loading, window.__t.rowsWithSkeleton, document.querySelectorAll('[data-skeleton="tree"] .skeleton-block').length, document.querySelectorAll('[data-skeleton="tree"] .skeleton-row').length].join()`); got != "false,0,2,16" {
		t.Errorf("skeleton = %s, want false,0,2,16", got)
	}
	release()
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40 && !document.querySelector("[data-skeleton]")`)
	browser.AssertClean(t)

	// With a cached view the tree is on screen within 300ms of the navigation while the board request is still open.
	release = h.holdBoard()
	defer release()
	hits := h.boards.Load()
	browser.Eval(t, `window.__go("#/work?r=2")`)
	browser.Wait(t, `window.__t.row`)
	if os.Getenv("TEUET_PERF") == "1" {
		if at := num(`window.__t.row - window.__t.t0`); at > 300 {
			t.Errorf("cached rows appeared %vms after navigating, want within 300ms", at)
		}
	}
	browser.Wait(t, `document.querySelector("#view-root [data-updating]")`)
	waitUntil(t, "cached page to ask for a fresh board", func() bool { return h.boards.Load() > hits })
	if got := browser.EvalString(t, `document.querySelectorAll(".w-row").length + "|" + document.querySelectorAll("[data-skeleton]").length`); got != "40|0" {
		t.Errorf("cached paint = %s, want 40 rows and no skeleton", got)
	}
}

// A 135-item board shows its first Objective before its last: the rest arrive in idle slices.
func TestWorkFirstObjectiveRendersFirst(t *testing.T) {
	t.Parallel()
	objs := make([]wObj, 5)
	for i := range objs {
		objs[i] = wObj{title: fmt.Sprintf("Objective %d", i+1), krs: []wKR{{title: "A", items: landed(14)}, {title: "B", items: landed(13)}}}
	}
	h := newWorkShell(t, workBoard(objs))
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1440, 900, false)
	browser.Call(t, "Page.enable", nil, nil)
	browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": timingRecorder}, nil)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 135`)
	first, last := browser.EvalInt(t, `window.__t.first["o:o1"]`), browser.EvalInt(t, `window.__t.first["o:o5"]`)
	if first >= last {
		t.Errorf("first Objective's rows appeared in batch %d, last Objective's in batch %d", first, last)
	}
}

func center(t *testing.T, b *cdp.Page, selector string) (float64, float64) {
	t.Helper()
	var x, y float64
	if _, err := fmt.Sscanf(b.EvalString(t, `(() => { const r = document.querySelector(`+fmt.Sprintf("%q", selector)+`).getBoundingClientRect(); return (r.left + r.width / 2) + " " + (r.top + r.height / 2); })()`), "%g %g", &x, &y); err != nil {
		t.Fatalf("center of %s: %v", selector, err)
	}
	return x, y
}

func mouse(t *testing.T, b *cdp.Page, x, y float64) {
	t.Helper()
	b.Call(t, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
}

func key(t *testing.T, b *cdp.Page, k string) {
	t.Helper()
	b.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": k, "text": k}, nil)
	b.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": k}, nil)
}

// TestWorkRowHoverPrefetchesOnce runs against the real lib/item-detail.js so row-hover prefetch exercises its
// production loadEntry cache rather than workDetailStub.
func TestWorkRowHoverPrefetchesOnce(t *testing.T) {
	t.Parallel()
	h := newWorkShellWith(t, portalFixture(), false)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1440, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.Eval(t, holdClock)
	browser.Eval(t, `document.querySelector('.w-row[data-state="running"]').scrollIntoView({block: "center"})`)
	browser.Wait(t, `(() => { const r = document.querySelector('.w-row[data-state="running"]').getBoundingClientRect(); return r.top >= 0 && r.bottom <= innerHeight; })()`)
	x, y := center(t, browser, `.w-row[data-state="running"] .w-title`)
	before := h.items.Load()
	mouse(t, browser, x, y)
	browser.Wait(t, `window.__clock.timers.size > 0`)
	browser.Eval(t, `window.__clock.advance(150)`)
	waitUntil(t, "hover to fetch item view", func() bool { return h.items.Load() > before })
	mouse(t, browser, 5, 5)
	browser.Eval(t, `window.__clock.advance(50)`)
	mouse(t, browser, x, y)
	browser.Eval(t, `window.__clock.advance(250)`)
	if got := h.items.Load() - before; got != 1 {
		t.Errorf("two hovers issued %d item-view requests, want 1", got)
	}
	mouse(t, browser, 5, 5)
	browser.Eval(t, `window.__clock.advance(150)`)
	browser.AssertClean(t)
}

func TestWorkHoverPreviewAndKeys(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1440, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	// Focus rings: a 2px outline on a keyboard-focused row and cell, and the preview shows for a focused cell.
	if got := js(`const row = document.querySelector(".w-row"); row.focus();
		const a = getComputedStyle(row).outlineWidth;
		const cell = document.querySelector('.w-row[data-needs="true"] .cell[data-stage="verify"]'); cell.focus();
		return [a, getComputedStyle(cell).outlineWidth].join()`); got != "2px,2px" {
		t.Errorf("focus outlines = %s, want 2px,2px", got)
	}
	browser.Wait(t, `document.querySelectorAll('[role="tooltip"]').length === 1`)
	if got := js(`return document.querySelector('[role="tooltip"]').textContent`); !strings.Contains(got, "Verify") || !strings.Contains(got, "pending") {
		t.Errorf("focus preview = %q, want the stage and its status", got)
	}
	browser.Eval(t, `document.activeElement.blur()`)
	browser.Wait(t, `document.querySelectorAll('[role="tooltip"]').length === 0`)

	// Hover a cell for 150ms (on the page's controlled clock): one preview naming the stage and status; 150ms after the pointer leaves it is gone.
	browser.Eval(t, holdClock)
	browser.Eval(t, `document.querySelector('.w-row[data-needs="true"]').scrollIntoView({block: "center"})`)
	browser.Wait(t, `(() => { const r = document.querySelector('.w-row[data-needs="true"]').getBoundingClientRect(); return r.top >= 0 && r.bottom <= innerHeight; })()`)
	x, y := center(t, browser, `.w-row[data-needs="true"] .cell[data-stage="confirm"]`)
	mouse(t, browser, x, y)
	browser.Wait(t, `window.__clock.timers.size > 0`)
	browser.Eval(t, `window.__clock.advance(149)`)
	if got := js(`return document.querySelectorAll('[role="tooltip"]').length`); got != "0" {
		t.Errorf("%s tooltip(s) before 150ms hover delay", got)
	}
	browser.Eval(t, `window.__clock.advance(1)`)
	if got := js(`const tips = document.querySelectorAll('[role="tooltip"]'); return tips.length + "|" + (tips[0] && tips[0].textContent)`); !strings.HasPrefix(got, "1|Confirm · waiting on human") {
		t.Errorf("hover preview = %q, want one tooltip starting Confirm · waiting on human", got)
	}
	mouse(t, browser, 5, 5)
	browser.Wait(t, `window.__clock.timers.size > 0`)
	browser.Eval(t, `window.__clock.advance(150)`)
	if got := js(`return document.querySelectorAll('[role="tooltip"]').length`); got != "0" {
		t.Errorf("%s tooltip(s) 150ms after the pointer left", got)
	}

	// Selection keeps the row flat: a bar inside its left edge, no drop shadow.
	browser.Eval(t, `document.querySelector('.w-row[data-needs="true"]').click()`)
	if got := js(`const on = document.querySelector('.w-row[aria-current="true"]');
		const off = document.querySelector('.w-row:not([aria-current])');
		const bar = getComputedStyle(on, "::after");
		const probe = document.createElement("span");
		probe.style.color = "var(--accent)";
		on.append(probe);
		const accent = getComputedStyle(probe).color;
		probe.remove();
		return [bar.width, bar.backgroundColor === accent, getComputedStyle(off, "::after").content,
			getComputedStyle(on).boxShadow, getComputedStyle(off).boxShadow].join()`); got != "3px,true,none,none,none" {
		t.Errorf("selection bar and row shadows = %s, want 3px accent bar only on the selected row and no shadows", got)
	}

	// Keys: a approves the delivered item through act() with no modal; r opens the reason field; neither fires while typing.
	key(t, browser, "a")
	browser.Wait(t, `window.__acts && window.__acts.length === 1`)
	if got := js(`return JSON.stringify(window.__acts[0]) + "|" + document.querySelectorAll("#modal-root:not(.hidden), dialog[open]").length`); got != `["approve","O1.KR2.W8",""]|0` {
		t.Errorf("a = %s, want one approve and no modal", got)
	}
	key(t, browser, "r")
	browser.Wait(t, `document.activeElement && document.activeElement.classList.contains("w-reason-input")`)
	key(t, browser, "a")
	key(t, browser, "r")
	if got := js(`return window.__acts.length + "|" + document.querySelectorAll(".w-reason").length`); got != "1|1" {
		t.Errorf("keys while typing = %s, want 1|1", got)
	}
	browser.Eval(t, `document.querySelector(".w-reason").remove()`)

	browser.Eval(t, `window.scrollTo(0, 0)`)
	// The sticky Objective header is 96px, and compresses to 48px (it keeps the stage labels) once its block is 100px past the top bar.
	browser.Wait(t, `document.querySelector(".o-head").getBoundingClientRect().height === 96`)
	browser.Eval(t, `window.scrollTo(0, window.scrollY + document.querySelector(".o-block").getBoundingClientRect().top - 48 + 100)`)
	browser.Wait(t, `document.querySelector(".o-head").getBoundingClientRect().height === 48`)
	if got := js(`return parseFloat(getComputedStyle(document.querySelector(".o-block .o-title")).fontSize) > parseFloat(getComputedStyle(document.querySelector(".kr-title")).fontSize)`); got != "true" {
		t.Error("compressed Objective title is not larger than a KR title")
	}

	// A rail entry brings its Objective into view; a KR's own meter segment on the block brings that KR into view, both with the 480ms ring, which goes within 500ms.
	browser.Eval(t, `window.scrollTo(0, 0)`)
	browser.Eval(t, `document.querySelector('[data-key="o:o1"] .o-meter-row .meter-seg:nth-child(3)').click()`)
	browser.Wait(t, `(() => { const h = document.querySelector('[data-key="kr:kr-1-3"] .kr-band'); const r = h.getBoundingClientRect(); return r.top > 0 && r.bottom < innerHeight && h.classList.contains("m-pulse"); })()`)
	browser.Eval(t, `window.__clock.advance(500)`)
	if got := js(`return document.querySelectorAll(".m-pulse").length`); got != "0" {
		t.Errorf("ring still on %s node(s) after 500ms", got)
	}
	browser.AssertClean(t)

	// Phone: a 100px pull from the top refreshes once; the same pull when scrolled to 300px refreshes nothing.
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, h.srv.URL+"/?r=3#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40 && window.scrollY === 0 && !document.querySelector('#view-root [data-updating]')`)
	pull := `(() => {
		const row = document.querySelector(".w-row");
		const fire = (type, y) => row.dispatchEvent(new PointerEvent(type, { bubbles: true, pointerType: "touch", pointerId: 9, clientX: 200, clientY: y }));
		fire("pointerdown", 300); fire("pointermove", 350); fire("pointermove", 400); fire("pointerup", 400);
		return document.querySelector('[data-pull]')?.dataset.pull ?? "";
	})()`
	boards := h.boards.Load()
	browser.Eval(t, pull)
	waitUntil(t, "pull from top to refresh board", func() bool { return h.boards.Load() > boards })
	browser.Wait(t, `!document.querySelector('[data-pull]')`)
	if got := h.boards.Load() - boards; got != 1 {
		t.Errorf("pull from the top refreshed %d times, want 1", got)
	}
	browser.Wait(t, `(window.scrollTo(0, 300), window.scrollY === 300)`)
	boards = h.boards.Load()
	if got := browser.EvalString(t, pull); got != "" {
		t.Errorf("pull at scroll 300 entered gesture state %q", got)
	}
	if got := h.boards.Load() - boards; got != 0 {
		t.Errorf("pull at scroll 300 refreshed %d times, want 0", got)
	}
}

func TestWorkNowSkipsClippedRows(t *testing.T) {
	t.Parallel()
	board := func(n int) domain.BoardView {
		items := make([]wItem, n)
		for i := range items {
			items[i] = wItem{state: domain.DossierRunning, verify: domain.PipelineRunning}
		}
		return workBoard([]wObj{{title: "Work", krs: []wKR{{title: "Busy", items: items}}}})
	}
	h := newWorkShell(t, board(6))
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".now-row").length === 6 && document.querySelectorAll(".w-row").length === 6`)
	browser.Eval(t, `(() => {
		window.__clipped = [];
		const animate = Element.prototype.animate;
		Element.prototype.animate = function(...args) {
			if (this.matches(".now-row") && this.getBoundingClientRect().top >= this.closest(".now-groups").getBoundingClientRect().bottom)
				window.__clipped.push(this.dataset.key);
			return animate.apply(this, args);
		};
	})()`)
	h.serve(board(7))
	h.push()
	browser.Wait(t, `document.querySelectorAll(".now-row").length === 7`)
	if browser.EvalString(t, `String((() => {
		const row = document.querySelector(".now-row:last-child").getBoundingClientRect();
		return row.top >= document.querySelector(".now-groups").getBoundingClientRect().bottom && row.bottom < innerHeight;
	})())`) != "true" {
		t.Fatal("expected the new row to be inside the window but below the Now scroll area")
	}
	h.serve(board(6))
	h.push()
	browser.Wait(t, `document.querySelectorAll(".now-row").length === 6`)
	if got := browser.EvalString(t, `window.__clipped.join(",")`); got != "" {
		t.Errorf("clipped Now rows animated on entry or exit: %s", got)
	}
}

// TestWorkMotionRules verifies the Work view's finite-motion contract in a real browser:
// nothing moves forever (including skeletons and data-updating), off-screen rows never animate,
// hidden-page changes play nothing, selection is 120ms, leaving/moved rows are 160ms/240ms,
// a newer snapshot ends running animations cleanly, and one update animates at most 40 nodes.
func TestWorkMotionRules(t *testing.T) {
	t.Parallel()
	before, after := liveBoards()
	h := newWorkShell(t, before)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1440, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 82`)

	// 1. Nothing moves forever and data-updating never dims the screen.
	if got := js(`
		const bad = [];
		const work = document.querySelector(".work");
		work.dataset.updating = "true";
		if (getComputedStyle(document.querySelector(".work-main")).opacity !== "1") bad.push("updating-dims");
		delete work.dataset.updating;
		const sk = document.createElement("div"); sk.className = "skeleton skeleton-row";
		const dot = document.createElement("i"); dot.className = "m-pending-dot";
		work.append(sk, dot);
		if (getComputedStyle(sk, "::after").animationName !== "none") bad.push("skeleton-shimmer");
		if (getComputedStyle(dot).animationName !== "none") bad.push("pending-dot-pulse");
		sk.remove(); dot.remove();
		return bad.join("; ");
	`); got != "" {
		t.Errorf("calm/static checks failed: %s", got)
	}

	// Instrument Element.prototype.animate to record every animation with its node and duration.
	browser.Eval(t, `(() => {
		window.__m = { anims: [], nodes: new Set() };
		const orig = Element.prototype.animate;
		Element.prototype.animate = function(frames, opts) {
			const dur = typeof opts === "number" ? opts : opts?.duration;
			window.__m.anims.push({ cls: this.className, key: this.dataset?.key || this.closest?.("[data-key]")?.dataset?.key || "", dur, frames, pseudo: opts?.pseudoElement });
			window.__m.nodes.add(this);
			return orig.apply(this, arguments);
		};
	})()`)

	// 2. Selection animates the bar in 120ms without moving the row.
	browser.Eval(t, `document.querySelector('[data-key="w:d-O1.KR1.W1"]').click()`)
	if got := js(`
		const selection = window.__m.anims.filter(a => a.key === "w:d-O1.KR1.W1");
		if (selection.length !== 1 || selection[0].dur !== 120 || selection[0].pseudo !== "::after") return JSON.stringify(selection);
		return getComputedStyle(document.querySelector('[data-key="w:d-O1.KR1.W1"]'), "::after").width;
	`); got != "3px" {
		t.Errorf("selection = %s, want only the 3px bar animated for 120ms", got)
	}

	// 3. Off-screen rows (O2 below the fold while scrolled to top) are NOT animated.
	browser.Eval(t, `window.scrollTo(0, 0); window.__m.anims = []; window.__m.nodes.clear();`)
	h.serve(after)
	h.push()
	browser.Wait(t, `document.querySelector('[data-key="w:d-O2.KR1.W4"]')`)
	if got := js(`return JSON.stringify(window.__m.anims.filter((a) => a.key.startsWith("w:d-O2") || a.key === "kr:kr-2-1"))`); got != "[]" {
		t.Errorf("off-screen O2 update animated: %s, want []", got)
	}

	// 4. Hidden page plays nothing (both while hidden and on the catch-up paint after returning).
	browser.Eval(t, `document.querySelector('.o-block[data-key="o:o2"]').scrollIntoView({ behavior: "instant", block: "start" })`)
	browser.Wait(t, `document.querySelector('[data-key="w:d-O2.KR1.W4"]').getBoundingClientRect().top < innerHeight`)
	browser.Eval(t, `(() => {
		window.__m.anims = []; window.__m.nodes.clear();
		window.__vis = "hidden";
		Object.defineProperty(document, "visibilityState", { configurable: true, get: () => window.__vis });
		document.dispatchEvent(new Event("visibilitychange"));
	})()`)
	h.serve(before)
	h.push()
	browser.Wait(t, `!document.querySelector('[data-key="w:d-O2.KR1.W4"]')`)
	if got := js(`return window.__m.anims.length`); got != "0" {
		t.Errorf("update while hidden played %s animations, want 0", got)
	}
	browser.Eval(t, `window.__vis = "visible"; document.dispatchEvent(new Event("visibilitychange"));`)
	h.serve(after)
	h.push()
	browser.Wait(t, `document.querySelector('[data-key="w:d-O2.KR1.W4"]')`)
	if got := js(`return window.__m.anims.length`); got != "0" {
		t.Errorf("catch-up update after hidden played %s animations, want 0", got)
	}

	// 5. Leaving row (160ms) and moved rows (240ms) animate when visible, and a newer snapshot ends running animations cleanly.
	browser.Eval(t, `window.__m.anims = []; window.__m.nodes.clear();`)
	reordered := workBoard([]wObj{
		{title: "Long objective", krs: []wKR{{title: "One", items: landed(30)}, {title: "Two", items: landed(30)}, {title: "Three", items: landed(12)}}},
		{title: "Live objective", krs: []wKR{{title: "Busy", items: cat(
			numbered(domain.DossierConfirmed, "", 3, 2, 1),
			numbered(domain.DossierRunning, domain.PipelinePassed, 5),
			numbered(domain.DossierConfirmed, "", 6, 7, 8, 9, 10, 11),
		)}}},
	})
	h.serve(reordered)
	h.push()
	browser.Wait(t, `window.__m.anims.some((a) => a.dur === 160) && window.__m.anims.some((a) => a.dur === 240)`)
	// Immediately push another snapshot while animations are running; leaving rows and rings must settle cleanly.
	h.serve(after)
	h.push()
	browser.Wait(t, `document.querySelector('[data-key="w:d-O2.KR1.W4"]') && document.querySelectorAll('[data-leaving]').length === 0`)

	// 6. One 40-node budget covers all kinds together in one visible update.
	var bigBefore, bigAfter []wItem
	for i := 1; i <= 50; i++ {
		bigBefore = append(bigBefore, wItem{state: domain.DossierRunning, verify: domain.PipelineRunning, n: i, title: fmt.Sprintf("Big %d", i)})
		bigAfter = append(bigAfter, wItem{state: domain.DossierRunning, verify: domain.PipelinePassed, n: i, title: fmt.Sprintf("Big %d", i)})
	}
	setViewport(t, browser, 1440, 4000, false)
	h.serve(workBoard([]wObj{{title: "Budget", krs: []wKR{{title: "Many", items: bigBefore}}}}))
	h.push()
	browser.Wait(t, `document.querySelectorAll('.w-row').length === 50`)
	browser.Eval(t, `window.scrollTo(0, 0); window.__m.anims = []; window.__m.nodes.clear();`)
	h.serve(workBoard([]wObj{{title: "Budget", krs: []wKR{{title: "Many", items: bigAfter}}}}))
	h.push()
	browser.Wait(t, `document.querySelectorAll('.cell[data-stage="verify"][data-status="passed"]').length === 50`)
	if got := browser.EvalInt(t, `window.__m.nodes.size`); got == 0 || got > 40 {
		t.Errorf("50 visible updates animated %d nodes, want 1..40", got)
	}
	browser.AssertClean(t)
}
