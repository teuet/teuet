package webui_test

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// followupBoard: O1 has one achieved KR (3 landed items) and two Key Results with no work yet; O2 has a landed
// item and a live item whose Audit stage is flagged, for the flag glyph's shape.
func followupBoard() domain.BoardView {
	view := workBoard([]wObj{
		{title: "Mostly empty objective", krs: []wKR{{title: "Done", items: landed(3), closed: true}, {title: "Empty A"}, {title: "Empty B"}}},
		{title: "Plain objective", krs: []wKR{{title: "Busy", items: append(landed(1), wItem{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Live item"})}}},
	})
	view.Lanes[1].KeyResults[0].Rows[1].Pipeline[3].Status = domain.PipelineFlagged
	return view
}

func TestWorkFlagGlyphLegendAndKRProgress(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, followupBoard())
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 5`)

	// Flagged is a flag (pole + pennant), not a bare triangle, on the live row that carries it.
	if got := js(`const g = document.querySelector('.w-row[data-landed="false"] .cell[data-status="flagged"] .glyph');
		return [getComputedStyle(g).borderLeftWidth, getComputedStyle(g, "::before").content, getComputedStyle(g, "::after").content].join()`); got != `0px,"",""` {
		t.Errorf("flag glyph = %s, want no border triangle and a pole and pennant", got)
	}

	// The legend is gone (2.5).
	if got := js(`return !!document.querySelector(".w-legend")`); got != "false" {
		t.Error(".w-legend still exists")
	}

	// The Objective with two empty Key Results is not 100%: its own figure counts achieved KRs, and an empty KR says so.
	if got := js(`const o = document.querySelector('.work-tree [data-key="o:o1"]');
		return [o.querySelector(".o-num").textContent + o.querySelector(".o-unit").textContent, o.textContent.includes("100%"),
			document.querySelector('[data-key="kr:kr-1-2"]').textContent.includes("No work yet"),
			document.querySelector('.work-rail [data-target="o:o1"] .rail-num').textContent].join()`); got != "1/3KRs,false,true,1/3" {
		t.Errorf("objective progress = %s", got)
	}
	if got := js(`const o = document.querySelector('.work-tree [data-key="o:o2"]'); return o.querySelector(".o-num").textContent + o.querySelector(".o-unit").textContent`); got != "0/1KRs" {
		t.Errorf("a fully scoped objective still prints KRs achieved, got %s", got)
	}

	// The stage labels travel in the Objective header, as six spaced words (not one run-together string, L3
	// rev2 #1, rev3 #7); the first reads "Build" so it does not repeat the page name.
	if got := js(`return document.querySelector(".o-head .o-stages").textContent`); got != "Build Verify Review Audit Merge Confirm" {
		t.Errorf("header stage labels = %q", got)
	}

	// Phone: the left column becomes a sticky top bar with the closed plan summary above the row of Objective chips.
	setViewport(t, browser, 390, 844, true)
	browser.Wait(t, `getComputedStyle(document.querySelector(".rail-list")).flexDirection === "row"`)
	if got := js(`const r = document.querySelector(".work-rail").getBoundingClientRect();
		const list = document.querySelector(".rail-list").getBoundingClientRect();
		const chips = [...document.querySelectorAll(".work-rail .rail-entry")].map((c) => c.getBoundingClientRect());
		const det = document.querySelector(".plan-box-details");
		const first = document.querySelector(".work-rail .rail-entry");
		const chipText = first.querySelector(".rail-handle").textContent + first.querySelector(".rail-num").textContent;
		return [r.height <= 96, det.open, chips.length, chips.every((c) => c.top >= list.top - 1 && c.bottom <= list.bottom + 1),
			chipText.replace(/\s/g, ""), getComputedStyle(document.querySelector(".work-rail")).position].join()`); got != "true,false,2,true,O11/3,sticky" {
		t.Errorf("phone rail = %s, want a sticky closed plan line above 2 chips", got)
	}
	if got := js(`const band = document.querySelector('[data-key="kr:kr-1-1"] .kr-band'), c = band.querySelector(".chev").getBoundingClientRect(), tt = band.querySelector(".kr-title").getBoundingClientRect();
		return [band.getBoundingClientRect().height <= 70, c.top < tt.bottom, c.left > tt.left].join()`); got != "true,true,true" {
		t.Errorf("phone KR band = %s, want two lines with the chevron on line 1", got)
	}
}
