package webui_test

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// markFirst marks rows as L0 does: every running item of a Key Result, then the next in display order up to eight.
func markFirst(view domain.BoardView) domain.BoardView {
	for _, lane := range view.Lanes {
		for k := range lane.KeyResults {
			kr := &lane.KeyResults[k]
			rank := 0
			for _, state := range []string{"running", "person", "blocked", "queued", "landed"} {
				for i := range kr.Rows {
					c := &kr.Rows[i]
					if c.DisplayState == state {
						rank++
						c.DisplayRank = rank
						c.First = rank <= max(8, kr.Counts.Running)
					}
				}
			}
		}
	}
	return view
}

func TestWorkDisplayStates(t *testing.T) {
	items := append(landed(661), wItem{state: domain.DossierOpen}, wItem{state: domain.DossierOpen},
		wItem{state: domain.DossierDelivered, needs: true}, wItem{state: domain.DossierRunning})
	view := workBoard([]wObj{{title: "Release", krs: []wKR{{title: "Ship", items: items}}}})
	lane := &view.Lanes[0]
	kr := &lane.KeyResults[0]
	kr.Counts = domain.BoardCounts{Running: 1, Person: 1, Blocked: 1, Queued: 1, Landed: 661}
	lane.Counts = kr.Counts
	for i := range kr.Rows {
		c := &kr.Rows[i]
		c.DisplayRank, c.DisplayState = i+5, "landed"
		if i >= 661 {
			c.DisplayRank = 665 - i
			c.DisplayState = []string{"queued", "blocked", "person", "running"}[i-661]
		}
		c.First = c.DisplayRank <= 8
	}
	blocked := &kr.Rows[662]
	blocked.Headline.Kind = "waitingOn"
	blocked.Headline.BlockedBy = []string{kr.Rows[661].Handle}
	view.Holds = []domain.BoardHold{{
		From:  domain.BoardItem{DossierID: kr.Rows[661].DossierID, KRID: kr.Progress.KeyResult.ID},
		To:    []domain.BoardItem{{DossierID: blocked.DossierID, KRID: kr.Progress.KeyResult.ID}},
		Count: 1,
	}}
	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".w-row").length === 8`)
	if got := page.EvalString(t, `(() => {
		const rows = [...document.querySelectorAll(".w-row")];
		const marks = n => [...n.querySelectorAll(".rail-glyph")].map(g => g.dataset.state).join();
		return [rows.map(marks).join(), marks(document.querySelector(".o-counts")), marks(document.querySelector(".kr-state")),
			rows[2].innerText.includes("W662"), rows[3].innerText.includes("Holds 1"), rows[4].innerText.includes("Landed"),
			document.querySelector(".kr-more").textContent].join("|");
	})()`); got != "running,needs,blocked,queued,done,done,done,done|running,needs,blocked|running,needs,blocked|true|true|true|Show 657 more" {
		t.Errorf("display order, counts and dependencies = %s", got)
	}
	page.AssertClean(t)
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

	if got := js(`return ` + labels); got != "W20,W1,W2,W3,W4,W5,W6,W7" {
		t.Errorf("first rows = %s, want the running W20 before the first seven", got)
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
	for i := 0; i < 30 && b.EvalString(t, `String(`+current+`)`) != "w:d-O1.KR1.W7"; i++ {
		key(t, b, "j")
	}
	key(t, b, "j")
	if got := b.EvalString(t, `String(`+current+`)`); got != "w:d-O1.KR2.W1" {
		t.Errorf("j after W7 stands on %s, want the first row of the next Key Result", got)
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
	b.Wait(t, big+`.querySelectorAll(".kr-rows .w-row").length === 8`)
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
