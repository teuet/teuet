package webui_test

import (
	"testing"
)

// TestWorkHeadersOmitCancelledCounts covers requirement 3 (SPEC §2.6): cancelled dossiers are
// history, not progress, so the Objective header never advertises a cancelled count, and each
// cancelled item stays reachable inside its own Key Result under one collapsed "Cancelled (n)"
// fold rather than among the KR's own rows.
func TestWorkHeadersOmitCancelledCounts(t *testing.T) {
	t.Parallel()
	t.Run("with_cancelled", func(t *testing.T) {
		view := workBoard([]wObj{
			{title: "Objective", krs: []wKR{{title: "KR", items: landed(2), cancelled: 3}}},
		})
		h := newWorkShell(t, view)
		browser, cancel := workBrowser(t)
		defer cancel()
		js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
		setViewport(t, browser, 1280, 900, false)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
		browser.AssertClean(t)

		// The Objective header carries no cancelled count, even though its one KR holds 3 cancelled
		// dossiers: o-suffix used to print "3 cancelled" here and must now stay empty.
		if got := js(`return document.querySelector('[data-key="o:o1"] .o-suffix').textContent`); got != "" {
			t.Errorf("o-suffix = %q, want empty", got)
		}

		// The Cancelled fold is collapsed by default, labelled with the count, and sits apart from
		// the KR's own (non-cancelled) rows, which stay unaffected.
		if got := js(`const b = document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-toggle');
			return [b.hidden, b.textContent, document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-rows').hidden].join()`); got != "false,3 cancelled,true" {
			t.Errorf("cancelled fold default state = %s", got)
		}

		// Clicking the fold reveals exactly the 3 cancelled rows, reachable on request, without
		// changing the KR's own row count.
		browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-toggle').click()`)
		browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-rows').hidden === false`)
		if got := js(`return document.querySelectorAll('[data-key="kr:kr-1-1"] .kr-cancel-rows .w-row').length`); got != "3" {
			t.Errorf("cancelled rows = %s, want 3", got)
		}
		if got := js(`return document.querySelectorAll(".w-row").length - document.querySelectorAll('.kr-cancel-rows .w-row').length`); got != "2" {
			t.Errorf("non-cancelled w-row count changed = %s, want 2", got)
		}
	})

	// A KR with no cancelled dossiers never shows the fold at all.
	t.Run("without_cancelled", func(t *testing.T) {
		view2 := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: landed(1)}}}})
		h2 := newWorkShell(t, view2)
		browser2, cancel2 := workBrowser(t)
		defer cancel2()
		setViewport(t, browser2, 1280, 900, false)
		browser2.Navigate(t, h2.srv.URL+"/#/work")
		browser2.Wait(t, `document.querySelectorAll(".w-row").length === 1`)
		if got := browser2.EvalString(t, `String(document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-toggle').hidden)`); got != "true" {
			t.Errorf("cancel toggle hidden = %s, want true when there is nothing cancelled", got)
		}
	})
}
