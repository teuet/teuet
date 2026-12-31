package webui_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkTitleVisibility(t *testing.T) {
	t.Parallel()
	goal := strings.Repeat("Release readiness ", 10)
	result := "Verify " + strings.Repeat("abcdef", 24)
	h := newWorkShell(t, workBoard([]wObj{
		{title: goal, krs: []wKR{{title: result, items: []wItem{{state: domain.DossierRunning}}}}},
		{title: goal, krs: []wKR{{title: "Done", items: landed(8)}}},
	}))
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".map-title strong").length === 3 && document.querySelectorAll(".w-row").length === 9`)
	if got := browser.EvalString(t, `[...document.querySelectorAll(".map-title strong")]
		.filter(n => n.scrollWidth > n.clientWidth || n.scrollHeight > n.clientHeight)
		.map(n => n.closest("a, summary").dataset.kr || n.closest(".map-well").dataset.objective).join(",")`); got != "" {
		t.Errorf("clipped phone map titles: %s", got)
	}

	setViewport(t, browser, 920, 900, false)
	browser.Eval(t, holdClock)
	browser.Eval(t, `document.querySelector(".o-title").focus()`)
	browser.WaitSelector(t, ".w-tip")
	// Tab through the meter to the band before the previous tooltip's close timer runs.
	for range 2 {
		browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "key": "Tab", "windowsVirtualKeyCode": 9}, nil)
		browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "windowsVirtualKeyCode": 9}, nil)
		if browser.Eval(t, `document.activeElement === document.querySelector(".kr-band")`) == true {
			break
		}
	}
	if got := browser.EvalString(t, `document.activeElement.className`); got != "kr-band" {
		t.Fatalf("Tab reached %q, want the first key result band", got)
	}
	browser.Eval(t, `window.__clock.advance(100)`)
	if got := browser.EvalString(t, `document.querySelector(".w-tip")?.textContent || ""`); got != result {
		t.Errorf("after Tab and the previous title's close timer, got %q, want the full key result", got)
	}
	browser.Eval(t, `document.activeElement.blur()`)
	browser.Eval(t, `window.__clock.advance(100)`)
	browser.Eval(t, `document.querySelector(".kr-band").dispatchEvent(new PointerEvent("pointerdown", {bubbles: true, pointerType: "touch"}))`)
	browser.Eval(t, `window.__clock.advance(400)`)
	if got := browser.EvalString(t, `(() => {
		const tip = document.querySelector(".w-tip");
		if (!tip || tip.textContent !== `+strconv.Quote(result)+`) return "missing full title";
		return String(tip.scrollWidth - tip.clientWidth);
	})()`); got != "0" {
		t.Errorf("touch tooltip horizontal overflow in pixels: %s", got)
	}
}

// TestWorkKeyboardKeysFocusAndFullTitles verifies Work can be used without a mouse:
//  1. j/k move through item rows only (skipping rail entries and empty KRs), Enter opens the marked row,
//     and o folds/unfolds the marked row's KR first, then the selected item's KR.
//  2. Clicking Refresh when the address has not changed updates the open view in place and keeps focus;
//     a live update keeps focus on a .map-summary link and keeps aria-current on the j/k marked row.
//  3. At <= 640px, long Objective and Key Result titles wrap completely (in tree and goal map);
//     on a wide screen, full truncated titles are reachable by keyboard focus and touch.
func TestWorkKeyboardKeysFocusAndFullTitles(t *testing.T) {
	t.Parallel()
	longObj := "Deliver a complete, self-contained portal experience where every goal title can be read without a mouse on any screen size"
	longKR := "Ensure every key result title wraps cleanly on phones and stays reachable by keyboard and touch on wider displays without clipping"

	board := func(itemTitle string) domain.BoardView {
		v := workBoard([]wObj{
			{title: longObj, krs: []wKR{
				{title: "Empty KR with no items"},
				{title: longKR, items: []wItem{
					{state: domain.DossierRunning, title: itemTitle},
					{state: domain.DossierConfirmed, title: "Second item"},
				}},
			}},
			{title: "Second objective", krs: []wKR{
				{title: "Second KR", items: landed(1)},
			}},
		})
		v.Status = []domain.StatusLine{
			{Group: "needs_you", Why: "ask", Handle: "O1.KR2.W1", Title: "Needs owner decision"},
			{Group: "supervisor", Why: "ask", Handle: "O2.KR1.W1", Title: "With supervisor"},
		}
		return v
	}

	h := newWorkShell(t, board("First running item"))
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 3 && document.querySelectorAll(".map-summary a").length === 2`)
	browser.AssertClean(t)

	// 1a. First j marks the first item row (never a rail entry or empty KR), and Enter opens it.
	key(t, browser, "j")
	if got := js(`const r = document.querySelector(".row-selected"); return r ? r.className + "|" + r.dataset.key + "|" + r.getAttribute("aria-current") : "none"`); !strings.HasPrefix(got, "w-row") || !strings.Contains(got, "|w:d-O1.KR2.W1|true") {
		t.Errorf("first j marked %q, want first item row w:d-O1.KR2.W1 with aria-current=true", got)
	}

	// 1b. Live update keeps aria-current="true" on the marked row.
	h.serve(board("First running item updated"))
	h.push()
	browser.Wait(t, `document.querySelector('.w-row[data-key="w:d-O1.KR2.W1"] .w-title')?.textContent === "First running item updated"`)
	if got := js(`const r = document.querySelector('.w-row[data-key="w:d-O1.KR2.W1"]'); return [r.classList.contains("row-selected"), r.getAttribute("aria-current")].join("|")`); got != "true|true" {
		t.Errorf("marked row after live update = %q, want true|true", got)
	}

	// 1c. o folds and unfolds the marked row's KR even when no item is selected in the panel.
	key(t, browser, "o")
	browser.Wait(t, `document.querySelector('.kr[data-key="kr:kr-1-2"]').getAttribute("aria-expanded") === "false"`)
	key(t, browser, "o")
	browser.Wait(t, `document.querySelector('.kr[data-key="kr:kr-1-2"]').getAttribute("aria-expanded") === "true"`)

	pressSpecial := func(name string, vk int, text string) {
		down := map[string]any{"type": "rawKeyDown", "key": name, "code": name, "windowsVirtualKeyCode": vk}
		if text != "" {
			down["type"] = "keyDown"
			down["text"] = text
		}
		browser.Call(t, "Input.dispatchKeyEvent", down, nil)
		browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": name, "code": name, "windowsVirtualKeyCode": vk}, nil)
	}

	// 1d. Enter on the marked row opens that item; then moving j to O2's row and pressing o folds O2's KR
	// (marked row wins over selected item), and after Esc (no marked row) o folds the selected item's KR.
	pressSpecial("Enter", 13, "\r")
	browser.Wait(t, `location.hash === "#/work/O1.KR2.W1"`)
	// Move j to row 2 (O1.KR2.W2), then row 3 (O2.KR1.W1).
	key(t, browser, "j")
	key(t, browser, "j")
	if got := js(`return document.querySelector(".row-selected")?.dataset.key || ""`); got != "w:d-O2.KR1.W1" {
		t.Fatalf("after j,j marked = %q, want w:d-O2.KR1.W1", got)
	}
	key(t, browser, "o")
	browser.Wait(t, `document.querySelector('.kr[data-key="kr:kr-2-1"]').getAttribute("aria-expanded") === "false"`)
	key(t, browser, "o")
	browser.Wait(t, `document.querySelector('.kr[data-key="kr:kr-2-1"]').getAttribute("aria-expanded") === "true"`)

	// Clear the j/k mark with Esc; o now falls back to the selected item (O1.KR2.W1).
	pressSpecial("Escape", 27, "")
	browser.Wait(t, `!document.querySelector(".row-selected")`)
	key(t, browser, "o")
	browser.Wait(t, `document.querySelector('.kr[data-key="kr:kr-1-2"]').getAttribute("aria-expanded") === "false"`)
	key(t, browser, "o")
	browser.Wait(t, `document.querySelector('.kr[data-key="kr:kr-1-2"]').getAttribute("aria-expanded") === "true"`)

	// 2a. Clicking Refresh when the address has not changed updates Work in place and keeps focus on #btn-refresh.
	boardsBefore := h.boards.Load()
	browser.Eval(t, `(() => {
		window.__workPage = document.querySelector('#view-root > [data-view="work"]');
		document.getElementById("account-menu").open = true;
		const btn = document.getElementById("btn-refresh");
		btn.focus();
		btn.click();
	})()`)
	waitUntil(t, "refresh board fetch", func() bool { return h.boards.Load() > boardsBefore })
	browser.Wait(t, `!document.querySelector('#view-root > [data-view="work"]')?.hasAttribute("data-updating")`)
	if got := js(`return [document.querySelector('#view-root > [data-view="work"]') === window.__workPage, document.activeElement?.id || ""].join("|")`); got != "true|btn-refresh" {
		t.Errorf("after Refresh samePage|activeId = %q, want true|btn-refresh", got)
	}
	browser.Eval(t, `document.getElementById("account-menu").open = false`)

	// 2b. A focused link in .map-summary keeps focus across a live update (including the second link sharing href).
	browser.Eval(t, `document.querySelector('.map-summary a[data-group="supervisor"]').focus()`)
	h.serve(board("First running item v3"))
	h.push()
	browser.Wait(t, `document.querySelector('.w-row[data-key="w:d-O1.KR2.W1"] .w-title')?.textContent === "First running item v3"`)
	if got := js(`return document.activeElement?.closest(".map-summary a")?.dataset.group || "lost:" + (document.activeElement?.tagName || "")`); got != "supervisor" {
		t.Errorf("map-summary focus after live update = %q, want supervisor", got)
	}

	// 3a. Wide screen (1280px): truncated Objective and KR titles are reachable by keyboard focus and touch.
	// Focus .o-title via keyboard -> tooltip with full title appears.
	browser.Eval(t, `document.querySelector(".o-title").focus()`)
	browser.Wait(t, `Boolean(document.querySelector(".w-tip"))`)
	if got := js(`return document.querySelector(".w-tip")?.textContent || ""`); !strings.Contains(got, longObj) {
		t.Errorf("keyboard focus on truncated .o-title tooltip = %q, want full title", got)
	}
	browser.Eval(t, `document.querySelector(".o-title").blur()`)
	browser.Wait(t, `!document.querySelector(".w-tip")`)

	// Focus .kr-band via keyboard -> tooltip with full KR title appears when truncated.
	// Make the viewport slightly narrower (920px) so longKR truncates past 2 lines inside .kr-band.
	setViewport(t, browser, 920, 900, false)
	browser.Wait(t, `(() => { const el = document.querySelector('[data-key="kr:kr-1-2"] .kr-title'); return el.scrollHeight > el.clientHeight + 1; })()`)
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-2"] .kr-band').focus()`)
	browser.Wait(t, `Boolean(document.querySelector(".w-tip"))`)
	if got := js(`return document.querySelector(".w-tip")?.textContent || ""`); !strings.Contains(got, longKR) {
		t.Errorf("keyboard focus on truncated .kr-band tooltip = %q, want full KR title", got)
	}
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-2"] .kr-band').blur()`)
	browser.Wait(t, `!document.querySelector(".w-tip")`)

	// Touch hold on .kr-band reveals full KR title on a wide screen.
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-2"] .kr-band').dispatchEvent(new PointerEvent("pointerdown", { bubbles: true, pointerType: "touch" }))`)
	browser.Wait(t, `Boolean(document.querySelector(".w-tip"))`)
	if got := js(`return document.querySelector(".w-tip")?.textContent || ""`); !strings.Contains(got, longKR) {
		t.Errorf("touch hold on truncated .kr-band tooltip = %q, want full KR title", got)
	}
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-2"] .kr-band').dispatchEvent(new PointerEvent("pointerup", { bubbles: true, pointerType: "touch" }))`)
	browser.Wait(t, `!document.querySelector(".w-tip")`)

	// 3b. Phone (390px <= 640px): long Objective and KR titles wrap completely in the tree without clipping.
	setViewport(t, browser, 390, 844, true)
	browser.Wait(t, `window.matchMedia("(max-width: 640px)").matches`)
	if got := js(`
		const bad = [];
		for (const sel of ['.o-title', '[data-key="kr:kr-1-2"] .kr-title']) {
			const el = document.querySelector(sel);
			if (!el) { bad.push("missing:" + sel); continue; }
			const cs = getComputedStyle(el);
			if (cs.whiteSpace !== "normal") bad.push("nowrap:" + sel + "=" + cs.whiteSpace);
			if (el.scrollWidth > el.clientWidth + 1) bad.push("xclip:" + sel);
			if (el.scrollHeight > el.clientHeight + 1) bad.push("yclip:" + sel);
		}
		return bad.join("; ");
	`); got != "" {
		t.Errorf("phone (390px) wrapped titles check failed: %s", got)
	}
	browser.AssertClean(t)
}
