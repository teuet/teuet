package webui_test

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// markFirst marks rows as L0 does: every running item of a Key Result, then the next in order up to eight.
func markFirst(view domain.BoardView) domain.BoardView {
	for _, lane := range view.Lanes {
		for k := range lane.KeyResults {
			kr := &lane.KeyResults[k]
			free := 8 - kr.Tree.Running
			for i := range kr.Rows {
				c := &kr.Rows[i]
				running := c.State == domain.DossierRunning
				if c.State != domain.DossierCancelled && (running || free > 0) {
					c.First = true
					if !running {
						free--
					}
				}
			}
		}
	}
	return view
}

// TestWorkKeyResultShowsItsFirstItems: a Key Result builds only the rows L0 marked first, a button below
// them shows and hides the rest and remembers it, an item among the rest opens them, and "Expand all"
// means every row of every Key Result or back to the first ones.
func TestWorkKeyResultShowsItsFirstItems(t *testing.T) {
	t.Parallel()
	running := func(ns ...int) []wItem { return numbered(domain.DossierRunning, domain.PipelineRunning, ns...) }
	board := func(big []wItem) domain.BoardView {
		v := markFirst(workBoard([]wObj{{title: "Objective", krs: []wKR{
			{title: "Big", items: big, cancelled: 2},
			{title: "Small", items: landed(5)},
			{title: "Long", items: landed(40)},
		}}, {title: "Below", krs: []wKR{{title: "A", items: landed(8)}, {title: "B", items: landed(8)}, {title: "C", items: landed(8)}, {title: "D", items: landed(8)}}}}))
		v.Lanes[0].KeyResults[0].FoldedHandles = []string{"W6"}
		return v
	}
	view := board(cat(landed(19), running(20), numbered(domain.DossierConfirmed, "", 21, 22, 23, 24, 25, 26, 27, 28, 29, 30)))
	h := newWorkShell(t, view)
	b, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return b.EvalString(t, `String((() => { `+expr+` })())`) }
	const big, more = `document.querySelector('[data-key="kr:kr-1-1"]')`, `document.querySelector('[data-key="kr:kr-1-1"] .kr-more')`
	labels := `[...` + big + `.querySelectorAll(".kr-rows .w-row:not([data-leaving])")].map((r) => r.dataset.key.split(".").pop()).join()`
	state := func() string {
		return js(`const m = ` + more + `; return [` + big + `.querySelectorAll(".kr-rows .w-row").length, m.hidden, m.textContent, m.getAttribute("aria-expanded")].join()`)
	}
	setViewport(t, b, 1280, 900, false)
	b.Navigate(t, h.srv.URL+"/#/work")
	b.Wait(t, `document.querySelectorAll(".kr-rows .w-row").length === 53 && !document.querySelector(".kr-rows-tail .skeleton")`)
	b.AssertClean(t)

	if got := js(`return ` + labels); got != "W1,W2,W3,W4,W5,W6,W7,W20" {
		t.Errorf("first rows = %s, want the running W20 after the first seven", got)
	}
	if got := state(); got != "8,false,Show 22 more,false" {
		t.Errorf("default = %s", got)
	}
	if got := js(`return [...document.querySelectorAll(".kr-stats .changed")].map((n) => n.checkVisibility()).join()`); !strings.HasPrefix(got, "false,false,false") {
		t.Errorf("change counts of Key Results without changes = %s, want none in sight", got)
	}
	if got := js(`const m = document.querySelector('[data-key="kr:kr-1-2"] .kr-more'); return [m.hidden, m.tagName].join()`); got != "true,BUTTON" {
		t.Errorf("button of a Key Result with five items = %s, want hidden", got)
	}
	if got := js(`const c = ` + big + `.querySelector(".kr-cancel-toggle"), h = ` + big + `.querySelector(".kr-number-history"), cl = getComputedStyle(c).paddingLeft, hl = getComputedStyle(h).paddingLeft; return [h.hidden, parseFloat(hl) > 0, hl === cl].join()`); got != "false,true,true" {
		t.Errorf("number-history inset = %s, want visible with same left inset as cancelled line", got)
	}

	// j walks the rows that are shown: after the last of them comes the next Key Result.
	const current = `document.querySelector(".row-selected")?.dataset.key`
	for i := 0; i < 30 && b.EvalString(t, `String(`+current+`)`) != "w:d-O1.KR1.W20"; i++ {
		key(t, b, "j")
	}
	key(t, b, "j")
	if got := b.EvalString(t, `String(`+current+`)`); got != "w:d-O1.KR2.W1" {
		t.Errorf("j after W20 stands on %s, want the first row of the next Key Result", got)
	}

	// The keyboard opens the rest; the choice survives a reload.
	b.Eval(t, more+`.focus()`)
	b.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "text": "\r"}, nil)
	b.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
	b.Wait(t, big+`.querySelectorAll(".kr-rows .w-row").length === 30`)
	if got := state(); got != "30,false,Show fewer,true" {
		t.Errorf("opened = %s", got)
	}
	b.Navigate(t, h.srv.URL+"/#/work")
	b.Wait(t, big+`?.querySelectorAll(".kr-rows .w-row").length === 30`)

	// Closing keeps the button, and so the reader, at the same place on the screen.
	b.Eval(t, more+`.scrollIntoView({ block: "center" })`)
	time.Sleep(300 * time.Millisecond) // the Objective head settles after the scroll
	top := js(`return Math.round(` + more + `.getBoundingClientRect().top)`)
	b.Eval(t, more+`.focus({ preventScroll: true }); `+more+`.click()`)
	if got := state(); got != "8,false,Show 22 more,false" {
		t.Errorf("closed = %s", got)
	}
	time.Sleep(300 * time.Millisecond)
	if got := js(`return [Math.round(` + more + `.getBoundingClientRect().top), document.activeElement === ` + more + `].join()`); got != top+",true" {
		t.Errorf("button after closing at %s, want top %s with focus", got, top)
	}

	// An item starts above the reader: its row joins the first ones and the page does not move.
	const long = `document.querySelector('[data-key="kr:kr-1-3"] .kr-band')`
	b.Eval(t, long+`.scrollIntoView({ block: "start" })`)
	top = js(`return Math.round(` + long + `.getBoundingClientRect().top)`)
	h.serve(board(cat(landed(19), running(20, 21, 22, 23, 24, 25, 26, 27, 28), numbered(domain.DossierConfirmed, "", 29, 30))))
	h.push()
	b.Wait(t, labels+` === "W20,W21,W22,W23,W24,W25,W26,W27,W28"`)
	b.Wait(t, `!document.querySelector("[data-leaving]") && document.getAnimations().length === 0`)
	if got := js(`return Math.round(` + long + `.getBoundingClientRect().top)`); got != top {
		t.Errorf("Key Result below moved from %s to %s while items started above it", top, got)
	}
	if got := state(); got != "9,false,Show 21 more,false" {
		t.Errorf("after nine items run = %s", got)
	}

	// A link to an item among the rest opens them first.
	b.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W12")
	b.WaitSelector(t, `[data-key="kr:kr-1-1"] .w-row[data-key="w:d-O1.KR1.W12"][aria-current="true"]`)
	if got := state(); got != "30,false,Show fewer,true" {
		t.Errorf("after a link to W12 = %s", got)
	}

	// Closing the Key Result completely still works, and hides the button with the rows.
	b.Eval(t, big+`.querySelector(".kr-band").click()`)
	b.Wait(t, big+`.getAttribute("aria-expanded") === "false" && `+more+`.getClientRects().length === 0`)

	// Expand all: every row of every Key Result; Collapse all: back to the first ones, none shut.
	label := func() string { return b.EvalString(t, `document.querySelector(".work-expand").textContent`) }
	b.Click(t, ".work-expand")
	b.Wait(t, `document.querySelectorAll(".kr-rows .w-row").length === 107`)
	if got := label() + " " + js(`return localStorage.getItem("teuet.work.fold")`); !strings.HasPrefix(got, "Collapse all ") || strings.Count(got, `"all"`) != 7 {
		t.Errorf("after Expand all: %s", got)
	}
	b.Click(t, ".work-expand")
	b.Wait(t, `document.querySelectorAll(".kr-rows .w-row").length === 54`)
	if got := label() + " " + js(`return [localStorage.getItem("teuet.work.fold"), document.querySelectorAll('.kr[aria-expanded="true"]').length].join()`); got != "Expand all {},7" {
		t.Errorf("after Collapse all: %s", got)
	}
	b.AssertClean(t)
}
