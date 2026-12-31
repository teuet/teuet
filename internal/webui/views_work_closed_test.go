package webui_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestWorkFinishedObjectivesKeepPlaceAndColour: a closed and a done Objective stay where L0 lists them, with no
// switch to another list, look like a running one in both themes, and say their state as a count with a word.
func TestWorkFinishedObjectivesKeepPlaceAndColour(t *testing.T) {
	t.Parallel()
	view := closeObjective(workBoard([]wObj{
		{title: "Closed first", krs: []wKR{{title: "Shut", items: landed(2)}}},
		{title: "Still moving", krs: []wKR{
			{title: "Quiet", items: append(landed(1), wItem{state: domain.DossierOpen})},
			{title: "Live", items: []wItem{{state: domain.DossierRunning, verify: domain.PipelineRunning}}},
			{title: "Held", items: append(landed(3), slices.Repeat([]wItem{{state: domain.DossierOpen}}, 6)...), paused: true},
		}},
		{title: "Done last", krs: []wKR{{title: "Met", items: landed(3), closed: true}}},
	}), 0)
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 900, false)
	for lang, want := range map[string]string{
		"en": "2/2 closed|4/12 in progress|3/3 done|2/2 Confirmed · not yet achieved|3/9 Paused|3/3 ✓ Achieved 12-14",
		"zh": "2/2 已关闭|4/12 进行中|3/3 已完成|2/2 已确认 · 尚未达成|3/9 已暂停|3/3 ✓ 已达成 12-14",
	} {
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
		browser.Navigate(t, "about:blank")
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 17`)
		if got := browser.EvalString(t, `(() => {
			const kr = id => { const k = document.querySelector('[data-key="kr:' + id + '"]'); return k.querySelector(".kr-figure").textContent + " " + k.querySelector(".chip-state").textContent; };
			return [...document.querySelectorAll(".o-block .o-items")].map(n => n.textContent).concat(kr("kr-1-1"), kr("kr-2-3"), kr("kr-3-1")).join("|");
		})()`); got != want {
			t.Errorf("%s state words = %q, want %q", lang, got, want)
		}
	}
	if got := browser.EvalString(t, `(() => {
		const keys = sel => [...document.querySelectorAll(sel)].map(n => n.dataset.key || n.dataset.target).join();
		return [keys(".work-rail .rail-entry"), keys(".work-tree .o-block"), document.querySelectorAll("[data-scope], .o-head .planning").length].join(" ");
	})()`); got != "o:o1,o:o2,o:o3 o:o1,o:o2,o:o3 0" {
		t.Errorf("rail, list and extras = %q, want the three Objectives in L0's order twice, no switch and no planning line", got)
	}
	for _, theme := range []string{"light", "dark"} {
		browser.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
		if got := browser.EvalString(t, `(() => {
			const look = (root, sel) => { const n = document.querySelector(root + " " + sel), s = getComputedStyle(n); let op = 1;
				for (let p = n; p; p = p.parentElement) op *= parseFloat(getComputedStyle(p).opacity);
				return [s.color, s.backgroundColor, s.borderLeftColor, op].join("/"); };
			const parts = [".o-pill", ".o-title", ".o-items", ".kr-band", ".kr-title", ".kr-handle", ".blk-rail", ".chip-state", ".kr-bar-fill", '.w-row[data-landed="true"] .w-title', '.w-row[data-landed="true"] .glyph'];
			const rail = id => getComputedStyle(document.querySelector('[data-target="o:' + id + '"] .rail-glyph')).backgroundColor;
			const bad = [];
			for (const [block, kr] of [["o1", "kr-1-1"], ["o3", "kr-3-1"], ["o2", "kr-2-3"]]) for (const sel of parts) {
				const scope = sel.startsWith(".o-") ? '[data-key="o:' + block + '"]' : '[data-key="kr:' + kr + '"]';
				const base = sel.startsWith(".o-") ? '[data-key="o:o2"]' : '[data-key="kr:kr-2-1"]';
				if (look(scope, sel) !== look(base, sel)) bad.push(block + " " + sel + " " + look(scope, sel) + " != " + look(base, sel));
			}
			if (rail("o1") !== rail("o3")) bad.push("rail glyph " + rail("o1") + " != " + rail("o3"));
			return bad.join("; ");
		})()`); got != "" {
			t.Errorf("%s: finished work looks different: %s", theme, got)
		}
	}
	browser.AssertClean(t)
}

// TestItemPanelClosedPlanningNeverPrintsTrue: a closed Objective and closed Key Result never print
// their boolean closed flag ("true") in any planning line of the pending or full item panel, while
// the Key Result row in Work still shows its closed summary text.
func TestItemPanelClosedPlanningNeverPrintsTrue(t *testing.T) {
	t.Parallel()
	view := closeObjective(workBoard([]wObj{
		{title: "Closed objective", krs: []wKR{{title: "Closed KR", items: landed(2), closed: true}}},
	}), 0)
	view.Lanes[0].KeyResults[0].Progress.ConfirmedCount = 2
	view.Lanes[0].KeyResults[0].Progress.Checks = domain.ClosedChecks{Right: 2}
	hold := make(chan struct{})
	var released atomic.Bool
	release := func() {
		if released.CompareAndSwap(false, true) {
			close(hold)
		}
	}
	defer release()
	h := newWorkShellWith(t, view, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/lib/item-detail.js" {
				<-hold
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".w-row a.w-title")

	// The Key Result row in Work still shows its closed summary text and no bare "true".
	krPlan := page.EvalString(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-band .planning')?.textContent || ""`)
	if !strings.Contains(krPlan, "Closed 2") || strings.Contains(krPlan, "true") {
		t.Fatalf("Work KR planning line = %q, want Closed 2 summary without true", krPlan)
	}

	page.Eval(t, `document.querySelector(".w-row a.w-title").click()`)
	page.WaitSelector(t, `[data-item-panel][data-pending-panel] .ip-ctx-o`)

	checkPanelPlanning := func(phase string) {
		t.Helper()
		lines := page.EvalString(t, `[...document.querySelectorAll("[data-item-panel] .planning")].map(n => n.textContent.trim()).join("|")`)
		for _, line := range strings.Split(lines, "|") {
			for _, part := range strings.Split(line, "·") {
				if strings.TrimSpace(part) == "true" {
					t.Errorf("%s panel planning line printed %q (all lines: %q)", phase, "true", lines)
				}
			}
		}
	}
	checkPanelPlanning("pending")

	release()
	page.Wait(t, `Boolean(document.querySelector("[data-item-panel]:not([data-pending-panel]) .ip-goal-text"))`)
	checkPanelPlanning("full")
	page.AssertClean(t)
}
