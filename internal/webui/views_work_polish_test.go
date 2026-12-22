package webui_test

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// An Objective with an empty Key Result still prints one honest measure (KRs achieved, never a percent); the
// empty KR itself says "No work yet" instead of folding into the Objective's own figure (SPEC §2.1, §2.3, §2.6).
func TestWorkOutlineSpacingAndConsistentObjectiveMeasure(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Hollow objective", krs: []wKR{{title: "Done", items: landed(3), cancelled: 10, closed: true}, {title: "Empty"}}},
		{title: "Full objective", krs: []wKR{{title: "Busy", items: append(landed(1), wItem{state: domain.DossierRunning})}}},
	})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 5`)

	// Rail: the handle pill and the mono KRs-achieved figure do not run together.
	if got := js(`const g = document.querySelector('.work-rail [data-target="o:o1"]'), h = g.querySelector(".rail-handle").getBoundingClientRect(), n = g.querySelector(".rail-num").getBoundingClientRect();
		return n.top - h.bottom >= 1 || Math.abs(n.left - h.left) >= 1`); got != "true" {
		t.Errorf("rail handle/figure do not overlap: %s", got)
	}

	// The hollow Objective's one empty KR says so, and never pulls the Objective's own KRs-achieved figure down
	// to item share: 1/2 KRs achieved regardless of which KR is empty.
	if got := js(`const o = document.querySelector('.work-tree [data-key="o:o1"]');
		return [o.querySelector(".o-num").textContent + o.querySelector(".o-unit").textContent, o.textContent.includes("%"),
			document.querySelector('[data-key="kr:kr-1-2"] .kr-nowork').hidden, document.querySelector('[data-key="kr:kr-1-2"] .kr-figure').hidden].join()`); got != "1/2KRs,false,false,true" {
		t.Errorf("hollow objective = %s", got)
	}
	if got := js(`const o = document.querySelector('.work-tree [data-key="o:o2"]');
		return o.querySelector(".o-num").textContent + o.querySelector(".o-unit").textContent`); got != "0/1KRs" {
		t.Errorf("full objective = %s, want 0/1KRs", got)
	}

	// Phone: the meta row wraps instead of clipping its chips. The Objective header never
	// advertises a cancelled count (SPEC §2.6, requirement 3): o-suffix stays empty even though
	// this Objective's "Done" KR holds 10 cancelled dossiers.
	setViewport(t, browser, 390, 844, true)
	browser.Wait(t, `getComputedStyle(document.querySelector(".work-rail")).display === "flex"`)
	if got := js(`const m = document.querySelector('.work-tree [data-key="o:o1"] .o-meta'), s = m.querySelector(".o-suffix");
		return [s.textContent, m.scrollWidth <= m.clientWidth, s.getBoundingClientRect().right <= m.getBoundingClientRect().right].join()`); got != ",true,true" {
		t.Errorf("phone meta row = %s", got)
	}
}
