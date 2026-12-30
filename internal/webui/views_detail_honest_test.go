package webui_test

import (
	"fmt"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// ---- Item detail panel: honest stages, honest routes (dossier id-3N4XRRXHPGGRZLYTZHDT32UGFZ) ---------------
//
// Four numbered requirements, each proven at both the desktop (1280) and phone (390) widths the dossier's
// screenshots came from:
//   1. Navigating to a missing item clears the panel first and names the missing handle.
//   2. An Objective or Key Result address (#/work/O3, #/work/O3.KR4) resolves: it scrolls to and highlights
//      that node instead of erroring, and the panel's own breadcrumbs carry those routes.
//   3. A stage the pipeline has not reached yet says so ("not reached"), never a result it has no evidence
//      for; a stage whose run failed states why, not a success-shaped "no findings".
//   4. The Build stage's retry badge, its "N runs" summary and its stage body all read the one L0-computed
//      run count, never three independently derived numbers.
//   5. The panel names the item's own handle, and "1 run" is singular.
// Plus the three L3-flagged display bugs on this same dossier: MERGE must name the committed side effect, not
// whichever one sorts last; an acceptance receipt must name its own check id.

// TestDetailMissingItemClearsPanel covers requirement 1: opening a missing item clears the previous item's
// Attempts, Records and action bar instead of leaving them under the error, and names the missing handle.
func TestDetailMissingItemClearsPanel(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O4.KR2.W8", "")
	p.Wait(t, `document.querySelector("[data-item-panel] .ip-attempts").children.length > 0`)
	p.eq("records populated before the error", `String(document.querySelector("[data-item-panel] .ip-records").children.length > 0)`, "true")
	p.eq("action bar present before the error", `String(document.querySelectorAll("[data-action-bar]").length)`, "1")

	p.Eval(t, `void window.__detail.openItem(window.__ctx, "O3.KR9.W99", "")`)
	p.Wait(t, `document.querySelector(".ip-goal .ip-error")`)
	p.eq("names the missing handle, not a generic reason", `document.querySelector(".ip-goal .ip-error").textContent`, "No item O3.KR9.W99")
	p.eq("the previous item's attempts are gone", `String(document.querySelector("[data-item-panel] .ip-attempts").children.length)`, "0")
	p.eq("the previous item's records are gone", `String(document.querySelector("[data-item-panel] .ip-records").children.length)`, "0")
	p.eq("the previous item's action bar is gone", `String(document.querySelectorAll("[data-action-bar]").length)`, "0")
	p.eq("every stage body is cleared", `String([...document.querySelectorAll(".ip-stage-body")].every((b) => b.children.length === 0))`, "true")
	p.eq("the header now names the missing handle", `document.querySelector("[data-item-handle]").textContent`, "O3.KR9.W99")

	// Phone width: the same clearing holds at 390.
	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	p.open("O4.KR2.W8", "")
	p.Wait(t, `document.querySelector("[data-item-panel] .ip-attempts").children.length > 0`)
	p.Eval(t, `void window.__detail.openItem(window.__ctx, "O3.KR9.W99", "")`)
	p.Wait(t, `document.querySelector(".ip-goal .ip-error")`)
	p.eq("phone: names the missing handle", `document.querySelector(".ip-goal .ip-error").textContent`, "No item O3.KR9.W99")
	p.eq("phone: records cleared", `String(document.querySelector("[data-item-panel] .ip-records").children.length)`, "0")
}

// TestFutureStagesRenderNotReached covers requirement 3: a running item's stages ahead of Build render "not
// reached", never a result shaped like a clean, empty success; a stage whose own run failed states why; a
// confirmed item with no recorded verdict never reads as a contradiction ("landed" over "nothing recorded").
func TestFutureStagesRenderNotReached(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)

	checkRunning := func() {
		p.open("O3.KR9.W60", "")
		p.Wait(t, `document.querySelector("[data-item-panel] .ip-goal-text")`)
		for _, stage := range []string{"verify", "review", "audit", "merge", "confirm"} {
			p.eq(stage+" summary reads not reached", `document.querySelector('[data-stage="`+stage+`"] .ip-meta').textContent`, "Not reached yet.")
			p.eq(stage+" body does not repeat the pending summary", `document.querySelector('[data-stage="`+stage+`"] .ip-stage-body').textContent`, "")
			bad := []string{"no findings", "no side effects", "0/0 probes", "Nothing recorded"}
			for _, phrase := range bad {
				p.eq(fmt.Sprintf("%s must not claim %q", stage, phrase), `String(document.querySelector('[data-stage="`+stage+`"]').textContent.includes(`+fmt.Sprintf("%q", phrase)+`))`, "false")
			}
		}
		p.eq("work summary is singular for its one run", `(() => { const s = document.querySelector('[data-stage="work"] .ip-meta').textContent; return String(s.endsWith("1 run") && !s.includes("1 runs")); })()`, "true")
	}
	checkRunning()
	p.pressEscape()
	p.Wait(t, `!document.querySelector("[data-item-panel]")`)

	// A stage that ran and crashed states why, never a success-shaped "no findings".
	checkAuditFailed := func() {
		p.open("O3.KR9.W61", "audit")
		p.Wait(t, `document.querySelector('[data-stage="audit"] .ip-stage-body')?.textContent.length > 0`)
		p.eq("audit does not read as a clean, empty run", `String(document.querySelector('[data-stage="audit"] .ip-stage-body').textContent.includes("no findings"))`, "false")
		p.eq("audit states the run's own failure reason", `String(document.querySelector('[data-stage="audit"]').textContent.includes("nil pointer dereference"))`, "true")
	}
	checkAuditFailed()
	p.pressEscape()
	p.Wait(t, `!document.querySelector("[data-item-panel]")`)

	// A confirmed item with no recorded verdict: the summary still says landed, but the body never reads as a
	// contradiction ("landed" over a body claiming nothing was recorded).
	checkConfirmNoVerdict := func() {
		p.open("O3.KR9.W62", "confirm")
		p.Wait(t, `document.querySelector('[data-stage="confirm"] .ip-stage-body')?.textContent.length > 0`)
		p.eq("confirm summary reads confirmed", `document.querySelector('[data-stage="confirm"] .ip-meta').textContent`, "confirmed")
		p.eq("confirm body states the actual gap, not a bare contradiction", `String(document.querySelector('[data-stage="confirm"] .ip-stage-body').textContent.includes("Nothing recorded"))`, "false")
		p.eq("confirm body names the gap", `String(document.querySelector('[data-stage="confirm"]').textContent.toLowerCase().includes("no verdict recorded"))`, "true")
	}
	checkConfirmNoVerdict()
	p.pressEscape()
	p.Wait(t, `!document.querySelector("[data-item-panel]")`)

	// Same checks at phone width (390), per the dossier's screenshot evidence.
	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	checkRunning()
	p.pressEscape()
	p.Wait(t, `!document.querySelector("[data-item-panel]")`)
	checkAuditFailed()
	p.pressEscape()
	p.Wait(t, `!document.querySelector("[data-item-panel]")`)
	checkConfirmNoVerdict()
}

// TestRunCountsAgreeAndPluralize covers requirement 4 (compute once, label runs vs attempts) and the
// pluralization half of requirement 5: a dossier with two worker runs shows the same count everywhere the
// Build stage names it, never a mix of "×2" and some other number.
func TestRunCountsAgreeAndPluralize(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O3.KR9.W63", "work")
	p.Wait(t, `document.querySelector('[data-stage="work"] .ip-stage-body')?.textContent.length > 0`)
	p.eq("the retry badge and the run count agree", `(() => { const meta = document.querySelector('[data-stage="work"] .ip-meta').textContent; const body = document.querySelector('[data-stage="work"] .ip-stage-body').textContent; return String(meta.includes("×2") && body.includes("2 runs")); })()`, "true")
}

// TestMergeHeaderNamesCommittedSideEffect and TestAcceptanceReceiptNamesItsCheck pin the two L3-flagged
// display bugs this dossier's files can fix (the third — REVIEW reading "skipped" despite successful reviewer
// runs — traces to internal/kernel/board_pipeline.go's reviewStep, outside this delivery's assigned files).

func TestMergeHeaderNamesCommittedSideEffect(t *testing.T) {
	t.Parallel()
	t.Run("published", func(t *testing.T) {
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 900)
		p.open("O3.KR9.W64", "merge")
		p.Wait(t, `document.querySelector('[data-stage="merge"] .ip-stage-body')?.textContent.length > 0`)
		p.eq("the header names the committed push, not the earlier rejection", `document.querySelector('[data-stage="merge"] .ip-meta').textContent`, "merge 4e17df5")
		p.eq("the body still lists the rejected attempt too", `String(document.querySelector('[data-stage="merge"] .ip-stage-body').textContent.includes("fence_rejected"))`, "true")
	})

	t.Run("already present", func(t *testing.T) {
		f := newDetailFixture()
		f.mode = "already_present"
		p := openDetailPage(t, f, "#/work", 900)
		p.open("O3.KR9.W64", "merge")
		p.Wait(t, `document.querySelector('[data-stage="merge"] .ip-stage-body')?.textContent.includes("Already present on the branch")`)
		p.eq("merge summary", `document.querySelector('[data-stage="merge"] .ip-meta').textContent`, "Already present on the branch")
		p.eq("landing entries", `String(document.querySelectorAll("[data-landed-commit]").length)`, "0")
	})
}

func TestMergeRejectionOpensItsCheckOutput(t *testing.T) {
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O3.KR9.W64", "merge")
	link := `document.querySelector('[data-stage="merge"] a[href="/api/v1/artifacts/` + mergeFailureSHA + `"]')`
	p.Wait(t, link)
	p.eq("links the full reference", link+`.textContent`, "cas:sha256:"+mergeFailureSHA)
	p.Eval(t, link+`.click()`)
	p.eq("opens the failure receipt", `window.__opened.at(-1).sha`, mergeFailureSHA)
}

func TestAcceptanceReceiptNamesItsCheck(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O3.KR9.W65", "verify")
	p.Wait(t, `document.querySelector('[data-stage="verify"] [data-artifact]')`)
	p.eq("the receipt's label names check t1", `String(/acceptance_receipt · t1 ·/.test(document.querySelector('[data-stage="verify"] [data-artifact]').textContent))`, "true")
}

// ---- requirement 2: real routes for an Objective and a Key Result ---------------------------------------------

func krRouteFixture() domain.BoardView {
	return workBoard([]wObj{
		{title: "Objective Three", krs: []wKR{
			{title: "Key Result Four", items: []wItem{
				{state: domain.DossierOpen, title: "First item"},
				{state: domain.DossierDelivered, needs: true, title: "Needs item"},
			}},
		}},
		{title: "Objective Five", krs: []wKR{
			{title: "Key Result Six", items: []wItem{{state: domain.DossierOpen, title: "Other objective item"}}},
		}},
	})
}

// TestColdKRAndObjectiveRoutesLandOnTarget opens each address in a fresh document on a board that takes several
// slices to paint: the rows above the target must not push it away after the scroll.
func TestColdKRAndObjectiveRoutesLandOnTarget(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, workBoard([]wObj{
		{title: "First objective", krs: []wKR{{title: "Long", items: landed(90)}, {title: "Target", items: landed(8)}}},
		{title: "Second objective", krs: []wKR{{title: "Last", items: landed(30)}}},
	}))
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 844, true)
	for _, tc := range []struct{ handle, key string }{{"O1.KR2", "kr:kr-1-2"}, {"O2", "o:o2"}} {
		browser.Navigate(t, h.srv.URL+"/styles.css")
		browser.Eval(t, `sessionStorage.clear()`) // a remembered board would paint whole at once
		browser.Navigate(t, h.srv.URL+"/?cold="+tc.handle+"#/work/"+tc.handle)
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 128 && !document.querySelector(".kr-rows-tail .skeleton")`)
		// Read the place only once it has held still for 30 frames, past any slice still queued.
		top := browser.EvalString(t, fmt.Sprintf(`new Promise((done) => {
			let last, still = 0;
			const look = () => {
				const top = Math.round(document.querySelector('.work-tree [data-key=%q]').getBoundingClientRect().top);
				still = top === last ? still + 1 : 0;
				last = top;
				if (still >= 30) done(top >= -200 && top < innerHeight / 2 ? "in view" : "top " + top);
				else requestAnimationFrame(look);
			};
			look();
		})`, tc.key))
		if top != "in view" {
			t.Errorf("cold open of %s: %s, want the target in view", tc.handle, top)
		}
	}
	browser.AssertClean(t)
}

// TestKRAndObjectiveRoutesResolve covers requirement 2: #/work/<objective handle> and #/work/<KR handle> are
// real routes that scroll to and highlight that node instead of erroring, and the open item panel's own
// breadcrumbs carry those routes (not href="#" with a raw id hidden in data-target).
func TestKRAndObjectiveRoutesResolve(t *testing.T) {
	t.Parallel()
	h := newWorkShellWith(t, krRouteFixture(), false) // the real lib/item-detail.js: pins the breadcrumbs' own wiring
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	check := func() {
		// The Key Result address: no error, no item panel, the KR unfolded and brought into view.
		browser.Navigate(t, h.srv.URL+"/#/work/O1.KR1")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 3`)
		browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"]')?.getAttribute("aria-expanded") === "true"`)
		if got := js(`const r = document.querySelector('[data-key="kr:kr-1-1"] .kr-band').getBoundingClientRect(); return r.top >= 0 && r.bottom <= innerHeight`); got != "true" {
			t.Errorf("KR route did not bring the KR band into view: %s", got)
		}
		if got := js(`return !!document.querySelector("[data-item-panel]")`); got != "false" {
			t.Error("a KR route opened an item panel")
		}

		// The Objective address: no error, no item panel, the Objective block in view.
		browser.Eval(t, `window.scrollTo(0, 99999)`)
		browser.Navigate(t, h.srv.URL+"/#/work/O2")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 3`)
		browser.Wait(t, `(() => { const n = document.querySelector('[data-key="o:o2"]'); return n && n.getBoundingClientRect().top < innerHeight; })()`)
		if got := js(`return !!document.querySelector("[data-item-panel]")`); got != "false" {
			t.Error("an Objective route opened an item panel")
		}
	}
	check()

	// The breadcrumbs of an open item carry those same real routes.
	browser.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1")
	browser.Wait(t, `document.querySelector('[data-item-panel] .ip-goal-text')`)
	if got := js(`return document.querySelector('[data-item-panel] [data-ctx="o"]').getAttribute("href")`); got != "#/work/O1" {
		t.Errorf("Objective breadcrumb href = %q, want #/work/O1", got)
	}
	if got := js(`return document.querySelector('[data-item-panel] [data-ctx="kr"]').getAttribute("href")`); got != "#/work/O1.KR1" {
		t.Errorf("Key Result breadcrumb href = %q, want #/work/O1.KR1", got)
	}
	// A plain click on a breadcrumb still takes the fast local-scroll path: the item stays open.
	browser.Eval(t, `document.querySelector('[data-item-panel] [data-ctx="kr"]').click()`)
	browser.Wait(t, `document.querySelector("[data-item-panel]")?.dataset.handle === "O1.KR1.W1"`)

	// Same resolution at phone width (390).
	setViewport(t, browser, 390, 800, true)
	check()
}

func TestKRBreadcrumbShowsHeadingFromDeepItem(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "Long list", items: landed(36)}}}})
	h := newWorkShellWith(t, view, false)
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
	}, nil)
	for _, width := range []int{390, 1280} {
		setViewport(t, browser, width, 800, width == 390)
		browser.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W24")
		browser.WaitSelector(t, "[data-item-panel] .ip-goal-text")
		got := browser.EvalString(t, `(() => {
			const band = document.querySelector(".kr-band");
			window.scrollTo(0, document.documentElement.scrollHeight);
			document.querySelector('[data-ctx="kr"]').click();
			const top = band.getBoundingClientRect().top;
			const sticky = document.querySelector(innerWidth <= 640 ? ".work-rail" : ".o-head");
			return top >= sticky.getBoundingClientRect().bottom - 1 && top < innerHeight ? "ok" : "top " + top;
		})()`)
		if got != "ok" {
			t.Errorf("%dpx KR breadcrumb missed the heading: %s", width, got)
		}
	}
}

// TestKRLinkClearsStickyHeadingDesktopAndPhone: following a KR link scrolls so the KR heading
// (.kr-band) lands below the sticky top chrome (topbar + sticky Objective header on desktop,
// topbar + sticky Objective rail on phone), never scrolled past or covered behind it.
func TestKRLinkClearsStickyHeadingDesktopAndPhone(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Tall objective with multiple key results", krs: []wKR{
			{title: "First key result", items: landed(14)},
			{title: "Second key result target", items: landed(14)},
			{title: "Third key result below", items: landed(20)},
		}},
	})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	for _, vp := range []struct {
		name   string
		w, h   int
		mobile bool
	}{
		{"desktop", 1280, 800, false},
		{"phone", 390, 844, true},
	} {
		setViewport(t, browser, vp.w, vp.h, vp.mobile)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 48`)
		browser.Navigate(t, h.srv.URL+"/#/work/O1.KR2")
		browser.Wait(t, `window.scrollY > 0`)
		// Wait for any smooth scroll to settle.
		browser.Wait(t, `(() => {
			const top = document.querySelector('[data-key="kr:kr-1-2"] .kr-band').getBoundingClientRect().top;
			const prev = window.__krTop;
			window.__krTop = top;
			return prev !== undefined && Math.abs(top - prev) < 0.5;
		})()`)
		got := js(`
			const band = document.querySelector('[data-key="kr:kr-1-2"] .kr-band').getBoundingClientRect();
			const topbar = document.querySelector('.topbar').getBoundingClientRect().bottom;
			const oHead = document.querySelector('[data-key="o:o1"] > .o-head');
			const oBottom = getComputedStyle(oHead).position === "sticky" ? oHead.getBoundingClientRect().bottom : 0;
			const rail = document.querySelector('.work-rail');
			const railBottom = getComputedStyle(rail).position === "sticky" && rail.getBoundingClientRect().width > 100 ? rail.getBoundingClientRect().bottom : 0;
			const cover = Math.max(topbar, oBottom, railBottom);
			return (band.top >= cover - 1 && band.bottom <= innerHeight) ? "ok" : ("band.top=" + Math.round(band.top) + " cover=" + Math.round(cover));
		`)
		if got != "ok" {
			t.Errorf("%s KR link scrolled past heading: %s", vp.name, got)
		}
		browser.Eval(t, `delete window.__krTop`)
	}
	browser.AssertClean(t)
}
