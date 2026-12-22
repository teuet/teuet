package webui_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestWorkKeyResultIsAContainerDistinctFromItemRows pins SPEC §2.1's containment rule: a Key Result is a band
// inside the Objective block (a band with its own background, a 3px state rail spanning the band's full height,
// a gap from its siblings), and a work item is a plain row with none of the three.
func TestWorkKeyResultIsAContainerDistinctFromItemRows(t *testing.T) {
	t.Parallel()
	view := portalFixture()
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	check := func(label string) {
		t.Helper()
		if got := js(`const bad = [];
			for (const blk of document.querySelectorAll(".kr")) {
				const band = blk.querySelector(".kr-band");
				const row = blk.querySelector(".w-row");
				const obj = blk.closest(".o-block");
				if (getComputedStyle(band).backgroundColor === getComputedStyle(row).backgroundColor) bad.push("band bg == row bg");
				if (getComputedStyle(band).backgroundColor === getComputedStyle(obj).backgroundColor) bad.push("band bg == block bg");
				const landed = blk.querySelector('.w-row[data-landed="true"]');
				if (landed && band.getBoundingClientRect().height - landed.getBoundingClientRect().height < 12) bad.push("band not >=12px taller than a landed row");
				const objLeft = obj.getBoundingClientRect().left;
				if (blk.getBoundingClientRect().left - objLeft < 12) bad.push("KR band left edge < 12px inside the block");
				const rail = blk.querySelector(".blk-rail");
				const [railRect, blkRect] = [rail.getBoundingClientRect(), blk.getBoundingClientRect()];
				if (Math.abs(railRect.height - blkRect.height) > 3) bad.push("rail does not span the band's full height");
				if (railRect.width < 2 || railRect.width > 4) bad.push("rail is not ~3px wide");
			}
			const krs = [...document.querySelectorAll(".kr")];
			for (let i = 1; i < krs.length; i++) {
				if (krs[i].closest(".o-block") !== krs[i - 1].closest(".o-block")) continue;
				if (krs[i].getBoundingClientRect().top - krs[i - 1].getBoundingClientRect().bottom < 12) bad.push("consecutive KR blocks < 12px apart");
			}
			for (const r of document.querySelectorAll(".w-row")) if (!r.closest(".kr")) bad.push("a .w-row is not inside a .kr");
			return bad.join("; ")`); got != "" {
			t.Errorf("%s: %s", label, got)
		}
	}
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-view="work"] .w-row`)
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.AssertClean(t)
	check("1280px")

	setViewport(t, browser, 390, 900, true)
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	check("390px")
}

// idleObjective builds a BoardView with one Objective: 1 of 3 Key Results achieved, every item of every KR
// landed (24/24), nothing in flight, so L0's ObjectiveStatus is "idle" (SPEC §2.6).
func idleObjective() domain.BoardView {
	return workBoard([]wObj{
		{title: "Idle objective with everything landed but one outcome open", krs: []wKR{
			{title: "KR1", items: landed(10), closed: true},
			{title: "KR2", items: landed(8)},
			{title: "KR3", items: landed(6)},
		}},
	})
}

// TestWorkObjectiveShowsKRsAchievedNotItemPercent pins SPEC §2.3, §2.6's rule that the Objective header prints
// L0's own KRs-achieved figure and meter, never a client-computed item percent (the hole W2 found: a fully
// landed Objective that has achieved none of its outcomes must never read as "100% done").
func TestWorkObjectiveShowsKRsAchievedNotItemPercent(t *testing.T) {
	t.Parallel()
	view := idleObjective()
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 24`)
	browser.AssertClean(t)

	if got := js(`return document.querySelector('[data-key="o:o1"] .o-num').textContent`); got != "1/3" {
		t.Errorf("primary figure = %q, want 1/3", got)
	}
	if got := js(`return document.querySelector('.work-tree [data-key="o:o1"]').textContent.includes("100%")`); got != "false" {
		t.Error("the block prints 100% somewhere")
	}
	if got := js(`return document.querySelector('[data-key="o:o1"] .o-status').textContent`); got != "○ Idle · 2 KRs open" {
		t.Errorf("status chip = %q, want Idle · 2 KRs open", got)
	}
	if got := js(`const segs = [...document.querySelectorAll('[data-key="o:o1"] .o-meter-row .meter-seg')];
		const achieved = segs.filter((s) => s.dataset.state === "achieved");
		const open = segs.filter((s) => s.dataset.state === "landed_open");
		const colour = (s) => getComputedStyle(s.querySelector(".meter-fill")).backgroundColor;
		return [segs.length, achieved.length, open.length, open.length === 2 && colour(open[0]) !== colour(achieved[0])].join()`); got != "3,1,2,true" {
		t.Errorf("meter = %s, want 3,1,2,true", got)
	}
	if got := js(`return document.querySelector('[data-key="o:o1"] .o-items').textContent`); !strings.Contains(got, "24/24") || !strings.Contains(got, "items") {
		t.Errorf("items figure = %q, want 24/24 and the word items", got)
	}
	for _, name := range []string{"lib/tree.js"} {
		src := staticSource(t, name)
		if strings.Contains(src, "krShare") {
			t.Errorf("%s still defines krShare", name)
		}
		for _, line := range strings.Split(src, "\n") {
			if strings.Contains(line, ".filter(") && strings.Contains(line, "key_results") {
				t.Errorf("%s computes a count with .filter( over key_results: %s", name, strings.TrimSpace(line))
			}
		}
	}
}

// TestWorkEveryKRExpandedByDefaultAndManualCollapseRemembered pins the owner's 2026-12-16 decision overriding
// SPEC §3.1: nothing folds by default, including an achieved Key Result; a reader's own collapse of a band is
// remembered per browser, toggles with key e, and selecting an item unfolds its KR.
func TestWorkEveryKRExpandedByDefaultAndManualCollapseRemembered(t *testing.T) {
	t.Parallel()
	view := portalFixture() // O1.KR1 is achieved-shaped (25 landed, 0 open outcomes) but not closed; close it to prove achieved KRs still expand.
	view.Lanes[0].KeyResults[0].Progress.KeyResult.Closed = true
	view.Lanes[0].KeyResults[0].State = domain.KRAchieved
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.AssertClean(t)

	// First paint: every KR, achieved included, is expanded with every non-cancelled row visible.
	if got := js(`const bad = [];
		for (const blk of document.querySelectorAll(".kr")) {
			if (blk.getAttribute("aria-expanded") !== "true") bad.push("not expanded: " + blk.dataset.krId);
			if (blk.querySelector(".kr-rows").hidden) bad.push("rows hidden: " + blk.dataset.krId);
		}
		return bad.join("; ")`); got != "" {
		t.Errorf("default expand: %s", got)
	}

	// Clicking the band (not just the chevron) collapses it; a reload keeps it collapsed.
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-band-inner .kr-title').click()`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"]').getAttribute("aria-expanded") === "false"`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-rows').hidden === true`)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	if got := js(`return document.querySelector('[data-key="kr:kr-1-1"]').getAttribute("aria-expanded")`); got != "false" {
		t.Errorf("reload did not keep the collapse, got %s", got)
	}

	// Key e expands every Key Result, including the one just collapsed.
	key(t, browser, "e")
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"]').getAttribute("aria-expanded") === "true"`)

	// Navigating to an item inside a collapsed KR unfolds it and selects the row.
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-band').click()`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"]').getAttribute("aria-expanded") === "false"`)
	browser.Eval(t, `location.hash = "#/work/O1.KR1.W5"`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"]').getAttribute("aria-expanded") === "true"`)
	if got := js(`return document.querySelector('.w-row[aria-current="true"]')?.dataset.key`); got != "w:d-O1.KR1.W5" {
		t.Errorf("selected row = %s, want w:d-O1.KR1.W5", got)
	}
}

// TestWorkQuietTrackNowStripAndRailAgreeWithTree pins SPEC §2.5, §2.6: a landed row carries no superscript, flag
// or waiting_human glyph and the legend is gone; a live row's headline stage is the one highlighted cell; the Now
// strip mirrors BoardView.InFlight with its empty line; and the rail paints every block up front even while idle
// slicing is still filling in rows (fixes W7 at the new granularity).
func TestWorkQuietTrackNowStripAndRailAgreeWithTree(t *testing.T) {
	t.Parallel()
	view := portalFixture()
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.AssertClean(t)

	if got := js(`const bad = [];
		for (const r of document.querySelectorAll('.w-row[data-landed="true"]')) {
			if (r.querySelector(".rerun")) bad.push("a .rerun exists in a landed row");
			if (getComputedStyle(r.querySelector(".w-flag")).visibility !== "hidden") bad.push("a visible flag in a landed row");
			for (const c of r.querySelectorAll('.cell[data-status="waiting_human"]')) {
				if (getComputedStyle(c.querySelector(".glyph")).borderStyle !== "none") bad.push("waiting_human glyph shape on a landed row");
			}
		}
		if (document.querySelector(".w-legend")) bad.push(".w-legend still exists");
		return bad.join("; ")`); got != "" {
		t.Errorf("quiet landed rows: %s", got)
	}

	// A live row has exactly one cell carrying the headline highlight.
	if got := js(`const r = document.querySelector('.w-row[data-landed="false"]');
		return r.querySelectorAll('.cell[data-headline="true"]').length`); got != "1" {
		t.Errorf("headline cells on a live row = %s, want 1", got)
	}

	// The Now strip lists in_flight handles in L0's order.
	wantHandles := make([]string, 0, len(view.InFlight))
	for _, id := range view.InFlight {
		for _, lane := range view.Lanes {
			for _, kr := range lane.KeyResults {
				for _, c := range kr.Rows {
					if c.DossierID == id {
						wantHandles = append(wantHandles, c.Handle)
					}
				}
			}
		}
	}
	if got := js(`return [...document.querySelectorAll(".now-row .now-handle")].map((n) => n.textContent).join(",")`); got != strings.Join(wantHandles, ",") {
		t.Errorf("Now strip order = %s, want %s", got, strings.Join(wantHandles, ","))
	}

	// The empty line prints when nothing is in flight.
	landedOnly := workBoard([]wObj{{title: "All landed", krs: []wKR{{title: "K", items: landed(2)}}}})
	h2 := newWorkShell(t, landedOnly)
	browser2, cancel2 := workBrowser(t)
	defer cancel2()
	setViewport(t, browser2, 1280, 900, false)
	browser2.Navigate(t, h2.srv.URL+"/#/work")
	browser2.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	if got := browser2.EvalString(t, `document.querySelector(".now-empty").hidden ? "" : document.querySelector(".now-empty").textContent`); got == "" {
		t.Error("empty Now strip prints no line")
	}

	// Rail and blocks paint from the same call: while rows are still idle-slicing in, every block and rail entry exists.
	objs := make([]wObj, 5)
	for i := range objs {
		objs[i] = wObj{title: fmt.Sprintf("Objective %d", i+1), krs: []wKR{{title: "A", items: landed(14)}, {title: "B", items: landed(13)}}}
	}
	h3 := newWorkShell(t, workBoard(objs))
	browser3, cancel3 := workBrowser(t)
	defer cancel3()
	js3 := func(expr string) string { return browser3.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser3, 1280, 900, false)
	browser3.Navigate(t, h3.srv.URL+"/#/work")
	browser3.Wait(t, `document.querySelectorAll(".o-block").length === 5 && document.querySelectorAll(".w-row").length < 135`)
	if got := js3(`return document.querySelectorAll(".o-block").length === document.querySelectorAll(".rail-entry").length`); got != "true" {
		t.Error("block count does not match rail entry count while rows are still slicing in")
	}
	browser3.Wait(t, `document.querySelectorAll(".w-row").length === 135`)
	browser3.AssertClean(t)

	// Layout: the rail stays at 72px and the main column reaches at least 1150px at 1280px wide.
	if got := js(`const rail = document.querySelector(".work-rail").getBoundingClientRect().width;
		const main = document.querySelector(".work-main").getBoundingClientRect().width;
		return [rail <= 80, main >= 1150].join()`); got != "true,true" {
		t.Errorf("layout widths: %s", got)
	}
}

// ---- a full-page review of live main found six more defects in this package's own files ----

// TestWorkStageHeaderLabelsAlignOverColumns: the Objective header's six stage labels sit over
// their own stage's dot column below, as six separate words, never one run-together string.
func TestWorkStageHeaderLabelsAlignOverColumns(t *testing.T) {
	t.Parallel()
	view := portalFixture()
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.AssertClean(t)

	if got := js(`return document.querySelector(".o-head .o-stages").textContent.includes("BuildVerify")`); got != "false" {
		t.Error("the stage legend still prints as one run-together word")
	}
	if got := js(`const row = document.querySelector('.w-row[data-landed="false"]');
		const obj = row.closest(".o-block");
		const labels = [...obj.querySelectorAll(".o-stages .w-head")].map((n) => n.getBoundingClientRect().left + n.getBoundingClientRect().width / 2);
		const cells = [...row.querySelector(".w-track").children].map((n) => n.getBoundingClientRect().left + n.getBoundingClientRect().width / 2);
		if (labels.length !== 6 || cells.length !== 6) return "count " + labels.length + "/" + cells.length;
		const bad = labels.map((l, i) => Math.abs(l - cells[i])).filter((d) => d > 4);
		return bad.length === 0 ? "ok" : "offsets " + bad.join(",")`); got != "ok" {
		t.Errorf("label/column alignment = %s", got)
	}
}

// TestWorkStageHeaderLabelsNeverWrap: every stage header label ("Build" .. "Confirm") stays on
// one line at 1280px and at 641px, the narrowest width the desktop tree supports before it switches to the
// phone layout, and the columns stay aligned with the stage glyphs below even though "Confirm" is wider than
// its 44px column.
func TestWorkStageHeaderLabelsNeverWrap(t *testing.T) {
	t.Parallel()
	view := portalFixture()
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	for _, w := range []int{1280, 641} {
		setViewport(t, browser, w, 900, false)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
		if got := js(`const heads = [...document.querySelectorAll(".o-stages .w-head")];
			const lineHeight = parseFloat(getComputedStyle(heads[0]).lineHeight);
			const wrapped = heads.filter((n) => n.getBoundingClientRect().height > lineHeight + 1);
			return wrapped.length === 0 ? "ok" : "wrapped " + wrapped.map((n) => n.textContent).join(",")`); got != "ok" {
			t.Errorf("width=%d: %s", w, got)
		}
		if got := js(`const row = document.querySelector('.w-row[data-landed="false"]');
			const obj = row.closest(".o-block");
			const labels = [...obj.querySelectorAll(".o-stages .w-head")].map((n) => n.getBoundingClientRect().left + n.getBoundingClientRect().width / 2);
			const cells = [...row.querySelector(".w-track").children].map((n) => n.getBoundingClientRect().left + n.getBoundingClientRect().width / 2);
			if (labels.length !== 6 || cells.length !== 6) return "count " + labels.length + "/" + cells.length;
			const bad = labels.map((l, i) => Math.abs(l - cells[i])).filter((d) => d > 4);
			return bad.length === 0 ? "ok" : "offsets " + bad.join(",")`); got != "ok" {
			t.Errorf("width=%d column alignment = %s", w, got)
		}
	}
}

// TestWorkObjectiveMetaHasNoRunTogetherStageLegend: the rendered textContent of the Objective
// meta line never concatenates the stage names into one word.
func TestWorkObjectiveMetaHasNoRunTogetherStageLegend(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	if got := js(`return document.querySelector('[data-key="o:o1"] .o-meta').textContent.includes("BuildVerify")`); got != "false" {
		t.Error(".o-meta textContent still contains the run-together stage legend")
	}
}

// inconclusiveBoard builds four live items in one KR: a Verify failure that is really a retry in progress, a
// Merge failure held on a node, a genuine terminal Review failure, and a Verify failure held under L2/L3 triage
// (which must still read red "Failed", not "Re-verifying", since it will not resolve on its own).
func inconclusiveBoard() domain.BoardView {
	view := workBoard([]wObj{{title: "Post-merge waits", krs: []wKR{{title: "K", items: []wItem{
		{state: domain.DossierOpen, title: "Re-verifying item"},
		{state: domain.DossierOpen, title: "Node-held item"},
		{state: domain.DossierOpen, title: "Truly failed item"},
		{state: domain.DossierOpen, title: "L2-held verify failure"},
	}}}}})
	rows := view.Lanes[0].KeyResults[0].Rows

	rows[0].Pipeline[0] = domain.PipelineStep{Stage: domain.StageWork, Status: domain.PipelinePassed, Attempts: 1}
	rows[0].Pipeline[1] = domain.PipelineStep{Stage: domain.StageVerify, Status: domain.PipelineFailed, Attempts: 2}
	rows[0].Headline = headlineOf(rows[0].Pipeline, domain.WaitNone)
	rows[0].Headline.FailureDisposition = "reverifying"

	for i := 0; i < 4; i++ {
		rows[1].Pipeline[i] = domain.PipelineStep{Stage: rows[1].Pipeline[i].Stage, Status: domain.PipelinePassed, Attempts: 1}
	}
	rows[1].Pipeline[4] = domain.PipelineStep{Stage: domain.StageMerge, Status: domain.PipelineFailed, Attempts: 1}
	rows[1].WaitingOn = domain.WaitNode
	rows[1].Headline = headlineOf(rows[1].Pipeline, domain.WaitNode)
	rows[1].Headline.FailureDisposition = "waitingNode"

	rows[2].Pipeline[2] = domain.PipelineStep{Stage: domain.StageReview, Status: domain.PipelineFailed, Attempts: 1}
	rows[2].Headline = headlineOf(rows[2].Pipeline, domain.WaitNone)

	rows[3].Pipeline[0] = domain.PipelineStep{Stage: domain.StageWork, Status: domain.PipelinePassed, Attempts: 1}
	rows[3].Pipeline[1] = domain.PipelineStep{Stage: domain.StageVerify, Status: domain.PipelineFailed, Attempts: 1}
	rows[3].WaitingOn = domain.WaitL2
	rows[3].Headline = headlineOf(rows[3].Pipeline, domain.WaitL2)

	view.InFlight = inFlightOf(view.Lanes)
	return view
}

// TestWorkNowStripDistinguishesInconclusiveFromFailed: the Now strip names what L0 is actually
// waiting on (a retry, a held node) instead of flattening every failed headline to red "Failed"; red "Failed"
// stays for the one item whose failure will not resolve itself.
func TestWorkNowStripDistinguishesInconclusiveFromFailed(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, inconclusiveBoard())
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".now-row").length === 4`)
	browser.AssertClean(t)

	if got := js(`return [...document.querySelectorAll(".now-row")].map((r) => r.querySelector(".now-phrase").textContent).join("|")`); got != "Re-verifying|Waiting for node|Failed · Review|Failed · Verify" {
		t.Errorf("Now strip phrases = %q", got)
	}
	if got := js(`const colour = (sel) => getComputedStyle(document.querySelector(sel + " .now-phrase")).color;
		const failedColour = colour('.now-row[data-hl="failed"]');
		const other = [...document.querySelectorAll('.now-row:not([data-hl="failed"]) .now-phrase')].every((n) => getComputedStyle(n).color !== failedColour);
		return [document.querySelectorAll('.now-row[data-hl="failed"]').length, other].join()`); got != "2,true" {
		t.Errorf("red Failed colour leaked onto a non-failed row: %s", got)
	}
}

// TestWorkPhoneKRBandChevronTopRight: on the phone the chevron stays on the band's first line,
// beside the title, at the band's right edge, never alone on a line between the title and the figures.
func TestWorkPhoneKRBandChevronTopRight(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.AssertClean(t)

	if got := js(`const band = document.querySelector('[data-key="kr:kr-1-1"] .kr-band');
		const t = band.querySelector(".kr-title").getBoundingClientRect(), c = band.querySelector(".chev").getBoundingClientRect(), f = band.querySelector(".kr-stats").getBoundingClientRect();
		const sameLine = Math.abs(c.top - t.top) < 6;
		const topRight = c.right > t.left && c.top < f.top;
		return [sameLine, topRight].join()`); got != "true,true" {
		t.Errorf("phone chevron position = %s, want on the title's line, at the top right", got)
	}
}

// TestWorkPhoneStripChipsAndFiltersNeverIntersect: with six Objectives and both Open and
// Archived present, the chip strip and the scope switch never paint on top of one another; the chip strip alone
// scrolls horizontally in the space left over.
func TestWorkPhoneStripChipsAndFiltersNeverIntersect(t *testing.T) {
	t.Parallel()
	objs := make([]wObj, 6)
	for i := range objs {
		objs[i] = wObj{title: fmt.Sprintf("Objective %d", i+1), krs: []wKR{{title: "A", items: landed(2)}}}
	}
	view := workBoard(objs)
	view.Archived = workBoard([]wObj{{title: "Archived one", krs: []wKR{{title: "A", items: landed(1)}}}}).Lanes
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 12`)
	browser.AssertClean(t)

	got := js(`const rail = document.querySelector(".work-rail");
		const list = document.querySelector(".rail-list");
		const nodes = [...document.querySelectorAll(".work-rail .rail-entry, .work-rail .scope-btn")];
		// Clip each node's rect only by ancestors (up to and including .work-rail) that actually clip
		// (overflow-x !== "visible"); an ancestor with overflow-x: visible never hides anything of it.
		const clipped = (n) => {
			let r = n.getBoundingClientRect();
			let box = { left: r.left, right: r.right, top: r.top, bottom: r.bottom };
			let a = n.parentElement;
			while (a) {
				if (getComputedStyle(a).overflowX !== "visible") {
					const ar = a.getBoundingClientRect();
					box = {
						left: Math.max(box.left, ar.left), right: Math.min(box.right, ar.right),
						top: Math.max(box.top, ar.top), bottom: Math.min(box.bottom, ar.bottom),
					};
				}
				if (a === rail) break;
				a = a.parentElement;
			}
			return box;
		};
		const kept = nodes.map(clipped).filter((r) => r.right - r.left > 1 && r.bottom - r.top > 1);
		let bad = 0;
		for (let i = 0; i < kept.length; i++) for (let j = i + 1; j < kept.length; j++) {
			const a = kept[i], b = kept[j];
			if (a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom) bad++;
		}
		const hitOk = kept.every((r) => {
			const cx = (r.left + r.right) / 2, cy = (r.top + r.bottom) / 2;
			const hit = document.elementFromPoint(cx, cy);
			return hit && nodes.some((n) => n === hit || n.contains(hit));
		});
		const style = getComputedStyle(list);
		const scrolls = (style.overflowX === "auto" || style.overflowX === "scroll") && list.scrollWidth > list.clientWidth;
		return [bad, kept.length, hitOk, scrolls].join()`)
	parts := strings.Split(got, ",")
	if len(parts) != 4 || parts[0] != "0" || parts[2] != "true" || parts[3] != "true" {
		t.Errorf("phone strip overlap/hit/scroll = %s, want 0,<n>,true,true", got)
	}
}

// TestWorkStageGlyphColumnsAlignWithAttemptCount: a row whose rerun figure shows (×2, ×7) keeps
// its six stage glyphs at the same x as a row with no rerun figure, within one Key Result.
func TestWorkStageGlyphColumnsAlignWithAttemptCount(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "O", krs: []wKR{{title: "K", items: []wItem{
		{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "No rerun yet"},
		{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Reran twice"},
	}}}}})
	view.Lanes[0].KeyResults[0].Rows[1].Pipeline[0].Attempts = 2
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.AssertClean(t)

	if got := js(`const rows = [...document.querySelectorAll(".w-row")];
		return [rows[0].querySelector(".w-reruns").hidden, rows[1].querySelector(".w-reruns").hidden, rows[1].querySelector(".w-reruns").textContent].join()`); got != "true,false,×2" {
		t.Errorf("rerun figure setup = %s, want true,false,×2", got)
	}
	if got := js(`const centers = (row) => [...row.querySelectorAll(".w-track .cell")].map((n) => Math.round(n.getBoundingClientRect().left + n.getBoundingClientRect().width / 2));
		const [a, b] = [...document.querySelectorAll(".w-row")].map(centers);
		const bad = a.map((x, i) => Math.abs(x - b[i])).filter((d) => d > 1);
		return bad.length === 0 ? "ok" : "offsets " + bad.join(",")`); got != "ok" {
		t.Errorf("stage glyph columns shift with the rerun figure: %s", got)
	}
}
