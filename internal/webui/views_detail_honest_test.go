package webui_test

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/webui"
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
	p.eq("the retry badge and the run count agree", `(() => { const meta = document.querySelector('[data-stage="work"] .ip-meta').textContent; const body = document.querySelector('[data-stage="work"] .ip-stage-body').textContent; return String(meta.includes("×2") && meta.includes("2 runs") && document.querySelectorAll('[data-stage="work"] .ip-stage-body > [data-rec="run"]').length === 2); })()`, "true")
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
		p.eq("the body still lists the rejected attempt too", `String(document.querySelector('[data-stage="merge"] .ip-stage-body').textContent.includes("fence rejected"))`, "true")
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
	p.eq("the receipt's label names check t1", `document.querySelector('[data-stage="verify"] [data-artifact] .ip-artifact-what').textContent`, "t1 · acceptance receipt")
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
				if (still >= 30) done(top >= -200 && top < innerHeight - 100 ? "in view" : "top " + top);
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
			const railBox = rail.getBoundingClientRect();
			const railBottom = getComputedStyle(rail).position === "sticky" && railBox.right > band.left ? railBox.bottom : 0;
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

// TestPresentRoundMatchesCLI proves the present-round cases end-to-end through the real
// kernel, HTTP API, Work tree, and item detail page at both 1280px and 390px widths:
//  1. A queued writer with no active lease (or offline node) reads Waiting, not "Running · Build" beside "Not reached yet".
//  2. A reopened item opens with "Reopened" and its reason, resets Build/Verify to the present round, and has no empty red Feedback.
//  3. A rejected item opens with "Sent back" and the rejection reason, never leads with an unrelated earlier audit failure, and never shows a verdict beneath "Not reached yet".
//  4. A confirmed item with a command check and a review check counts command checks only ("Command checks: 1/1 passed").
//  5. A reviewer who rejected and delivered a repair in one act owns the current delivery.
func TestPresentRoundMatchesCLI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	db = planningValue(t, db, err)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { check(db.Close()) })

	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t1, t2, t3 := t0.Add(2*time.Minute), t0.Add(4*time.Minute), t0.Add(6*time.Minute)
	clock := coldClock{t3}
	seq := 0
	ids := coldIDs(func() domain.ID {
		seq++
		return domain.ID(fmt.Sprintf("pr-%d", seq))
	})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	svc := kernel.New(db, clock, ids, kernel.Config{}, steer.New(ids), nil)
	backend, err := api.NewServer(api.Config{Service: svc, LocalOwner: &alice, WebUI: webui.Handler()})
	backend = planningValue(t, backend, err)
	srv := httptest.NewServer(backend.Handler(api.TransportUnix))
	t.Cleanup(srv.Close)

	_, err = svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID})
	check(err)
	repo, err := svc.RegisterRepository(ctx, alice, t.TempDir())
	repo = planningValue(t, repo, err)
	obj, err := svc.CreateObjective(ctx, alice, "Present round honesty", 1)
	obj = planningValue(t, obj, err)
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Item page matches CLI")
	kr = planningValue(t, kr, err)

	ok, bad := domain.RunSucceeded, domain.RunFailed
	model := "sonnet"
	sha1 := domain.SHA256Hex([]byte("round-1-delivery"))
	evSha := domain.SHA256Hex([]byte("probe-evidence"))
	cmdAndReview := []domain.Check{
		{ID: "t1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
		{ID: "r1", Kind: domain.CheckReview, Spec: "Independent review", Required: true},
	}

	makeDossier := func(title string, checks ...domain.Check) domain.Dossier {
		if len(checks) == 0 {
			checks = cmdAndReview
		}
		d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID: kr.ID, Owner: alice.ID,
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, Branch: "refs/heads/main"}},
			Intent:      domain.IntentDraft{Title: title, Goal: title, Acceptance: checks},
		})
		return planningValue(t, d, err)
	}
	dQueued := makeDossier("Queued writer without lease")
	dReopened := makeDossier("Reopened after landing")
	dRejected := makeDossier("Rejected after audit crash")
	dConfirmed := makeDossier("Confirmed with probe and review")
	var checks []domain.Check
	for i := 1; i <= 5; i++ {
		checks = append(checks, domain.Check{ID: domain.ID(fmt.Sprintf("check-%d", i)), Kind: domain.CheckProbe, Spec: "go test ./...", Required: true})
	}
	repaired := makeDossier("Repaired by the reviewer", checks...)
	repair := domain.SHA256Hex([]byte("reviewer-delivery"))
	reviewLog := domain.SHA256Hex([]byte("reviewer-log"))

	check(db.Update(ctx, func(tx store.Tx) error {
		ev := func(kind domain.EventKind, ek domain.EntityKind, eid domain.ID, did *domain.ID, at time.Time, detail domain.EventDetail) domain.AuditRow {
			return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: ek, EntityID: eid, DossierID: did, Actor: alice, At: at, Detail: detail}
		}
		dosEv := func(d domain.Dossier, kind domain.EventKind, at time.Time, detail domain.EventDetail) domain.AuditRow {
			rev := d.Rev
			return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID, DossierRev: &rev, Actor: alice, At: at, Detail: detail}
		}
		for _, a := range []domain.Artifact{
			{SHA256: sha1, Type: domain.ArtifactPatch, SchemaVer: 1, CASRef: "cas://sha1", Size: 120, RetentionClass: "standard", SecretScan: domain.ScanClean},
			{SHA256: repair, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas://repair", Size: 90, RetentionClass: "standard", SecretScan: domain.ScanClean},
			{SHA256: reviewLog, Type: domain.ArtifactLog, SchemaVer: 1, CASRef: "cas://review-log", Size: 64, RetentionClass: "standard", SecretScan: domain.ScanClean},
			{SHA256: evSha, Type: domain.ArtifactTestReceipt, SchemaVer: 1, CASRef: "cas://ev", Size: 42, RetentionClass: "standard", SecretScan: domain.ScanClean},
		} {
			if err := tx.InsertArtifact(ctx, a, ev(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256), nil, t0, domain.EventDetail{})); err != nil {
				return err
			}
		}

		// 1. Queued writer: state=running, worker run queued with LeaseEpoch=0 (no active lease).
		prev := dQueued.Rev
		dQueued.State = domain.DossierRunning
		dQueued.Rev++
		if err := tx.UpdateDossier(ctx, prev, dQueued, dosEv(dQueued, domain.EventDossierStateChanged, t1, domain.EventDetail{})); err != nil {
			return err
		}
		if err := tx.InsertRun(ctx, domain.Run{
			ID: "run-q1", DossierID: &dQueued.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model,
			IntentRev: 1, QueuedAt: t1, LeaseEpoch: 0,
		}, ev(domain.EventRunQueued, domain.EntityRun, "run-q1", &dQueued.ID, t1, domain.EventDetail{})); err != nil {
			return err
		}

		// 2. Reopened item: rev 1 had delivery + passed verify; rev 2 reopened with reason and queued worker.
		prev = dReopened.Rev
		dReopened.State = domain.DossierRunning
		dReopened.Intent.Rev = 2
		dReopened.Delivery = &domain.Delivery{ArtifactSHA256: sha1, IntentRev: 1, DeliveredAt: t1}
		dReopened.Rev++
		if err := tx.UpdateDossier(ctx, prev, dReopened, dosEv(dReopened, domain.EventDossierReopened, t2, domain.EventDetail{
			ReasonCode: "reopened",
			Changes:    []domain.FieldChange{{Field: "reason", After: []byte(`"Pagination breaks on empty page"`)}},
		})); err != nil {
			return err
		}
		for _, r := range []domain.Run{
			{ID: "run-r-w1", DossierID: &dReopened.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model, IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &ok},
			{ID: "run-r-v1", DossierID: &dReopened.ID, Role: domain.RunVerifier, Runtime: "fake", IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &ok},
			{ID: "run-r-w2", DossierID: &dReopened.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model, IntentRev: 2, QueuedAt: t3, LeaseEpoch: 0},
		} {
			if err := tx.InsertRun(ctx, r, ev(domain.EventRunQueued, domain.EntityRun, r.ID, &dReopened.ID, r.QueuedAt, domain.EventDetail{})); err != nil {
				return err
			}
		}
		if err := tx.InsertProbeResult(ctx, domain.ProbeResult{
			ID: "probe-r1", DossierID: dReopened.ID, RunID: "run-r-v1", CheckID: "t1", Result: domain.VerificationPass,
			IntentRev: 1, DeliverySHA256: sha1, EvidenceSHA256: evSha, RecordedAt: t1,
		}, ev(domain.EventProbeRecorded, domain.EntityProbe, "probe-r1", &dReopened.ID, t1, domain.EventDetail{})); err != nil {
			return err
		}

		// 3. Rejected item: rev 1 had a crashed audit run + human rejection; now back in running with a leased worker.
		prev = dRejected.Rev
		dRejected.State = domain.DossierRunning
		dRejected.Delivery = &domain.Delivery{ArtifactSHA256: sha1, IntentRev: 1, DeliveredAt: t1}
		dRejected.Rev++
		if err := tx.UpdateDossier(ctx, prev, dRejected, dosEv(dRejected, domain.EventDossierStateChanged, t2, domain.EventDetail{})); err != nil {
			return err
		}
		for _, r := range []domain.Run{
			{ID: "run-j-w1", DossierID: &dRejected.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model, IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &ok},
			{ID: "run-j-a1", DossierID: &dRejected.ID, Role: domain.RunAuditor, Runtime: "fake", Model: &model, IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &bad},
			{ID: "run-j-w2", DossierID: &dRejected.ID, Role: domain.RunWorker, Runtime: "fake", NodeID: "node-1", Model: &model, IntentRev: 1, QueuedAt: t3, LeasedAt: &t3, LeaseEpoch: 1},
		} {
			if err := tx.InsertRun(ctx, r, ev(domain.EventRunQueued, domain.EntityRun, r.ID, &dRejected.ID, r.QueuedAt, domain.EventDetail{})); err != nil {
				return err
			}
		}
		if err := tx.InsertVerdict(ctx, domain.Verdict{
			ID: "ver-j1", DossierID: dRejected.ID, IntentRev: 1, ArtifactSHA256: sha1,
			Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Principal: alice,
			Reason: "Missing nil guard on empty input", IdempotencyKey: "k-j1", CreatedAt: t2,
		}, ev(domain.EventVerdictRecorded, domain.EntityVerdict, "ver-j1", &dRejected.ID, t2, domain.EventDetail{})); err != nil {
			return err
		}

		// 4. Confirmed item with 1 command check (passed) and 1 review check.
		prev = dConfirmed.Rev
		dConfirmed.State = domain.DossierConfirmed
		dConfirmed.Delivery = &domain.Delivery{ArtifactSHA256: sha1, IntentRev: 1, DeliveredAt: t1}
		dConfirmed.ConfirmedAt = &t2
		basis := domain.ConfirmHuman
		dConfirmed.ConfirmBasis = &basis
		dConfirmed.Rev++
		if err := tx.UpdateDossier(ctx, prev, dConfirmed, dosEv(dConfirmed, domain.EventDossierStateChanged, t2, domain.EventDetail{})); err != nil {
			return err
		}
		for _, r := range []domain.Run{
			{ID: "run-c-w1", DossierID: &dConfirmed.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model, IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &ok},
			{ID: "run-c-v1", DossierID: &dConfirmed.ID, Role: domain.RunVerifier, Runtime: "fake", IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &ok},
		} {
			if err := tx.InsertRun(ctx, r, ev(domain.EventRunQueued, domain.EntityRun, r.ID, &dConfirmed.ID, r.QueuedAt, domain.EventDetail{})); err != nil {
				return err
			}
		}
		if err := tx.InsertProbeResult(ctx, domain.ProbeResult{
			ID: "probe-c1", DossierID: dConfirmed.ID, RunID: "run-c-v1", CheckID: "t1", Result: domain.VerificationPass,
			IntentRev: 1, DeliverySHA256: sha1, EvidenceSHA256: evSha, RecordedAt: t1,
		}, ev(domain.EventProbeRecorded, domain.EntityProbe, "probe-c1", &dConfirmed.ID, t1, domain.EventDetail{})); err != nil {
			return err
		}
		if err := tx.InsertVerdict(ctx, domain.Verdict{
			ID: "ver-c1", DossierID: dConfirmed.ID, IntentRev: 1, ArtifactSHA256: sha1,
			Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, Principal: alice,
			Reason: "Looks good", IdempotencyKey: "k-c1", CreatedAt: t2,
		}, ev(domain.EventVerdictRecorded, domain.EntityVerdict, "ver-c1", &dConfirmed.ID, t2, domain.EventDetail{})); err != nil {
			return err
		}

		reviewer := domain.ID("repair-review")
		reviewerModel := "opus"
		for _, r := range []domain.Run{
			{ID: "repair-worker", Role: domain.RunWorker, Model: &model, QueuedAt: t0, EndedAt: &t1},
			{ID: "first-check", Role: domain.RunVerifier, QueuedAt: t1, EndedAt: &t2},
			{ID: reviewer, Role: domain.RunReviewer, Model: &reviewerModel, QueuedAt: t1, EndedAt: &t2},
			{ID: "repair-check", Role: domain.RunVerifier, QueuedAt: t2, EndedAt: &t3},
			{ID: "repair-merge", Role: domain.RunMerge, QueuedAt: t2, EndedAt: &t3},
		} {
			r.DossierID, r.IntentRev, r.Runtime, r.LeaseEpoch, r.Outcome = &repaired.ID, 1, "fake", 1, &ok
			if err := tx.InsertRun(ctx, r, ev(domain.EventRunQueued, domain.EntityRun, r.ID, &repaired.ID, r.QueuedAt, domain.EventDetail{})); err != nil {
				return err
			}
		}
		v := domain.Verdict{ID: "repair-verdict", DossierID: repaired.ID, IntentRev: 1, ArtifactSHA256: sha1,
			Decision: domain.DecisionReject, Provenance: domain.VerdictAgent, Principal: domain.Principal{Kind: domain.PrincipalRun, ID: reviewer},
			CreatedAt: t2, IdempotencyKey: "repair", Reason: "Missing guard",
			Repair: &domain.ReviewerRepair{DeliverySHA256: repair, Model: reviewerModel, Files: []domain.FileStat{{Path: "guard.go", Added: 2}}}}
		if err := tx.InsertVerdict(ctx, v, ev(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &repaired.ID, t2, domain.EventDetail{})); err != nil {
			return err
		}
		for _, link := range []domain.ArtifactLink{
			{ID: "repair-link", ArtifactSHA256: repair, DossierID: repaired.ID, IntentRev: 1, RunID: &reviewer, LinkedAt: t2},
			{ID: "repair-log", ArtifactSHA256: reviewLog, DossierID: repaired.ID, IntentRev: 1, RunID: &reviewer, LinkedAt: t2},
		} {
			if err := tx.InsertArtifactLink(ctx, link, ev(domain.EventArtifactLinked, domain.EntityLink, link.ID, &repaired.ID, t2, domain.EventDetail{})); err != nil {
				return err
			}
		}
		pass := func(run, check domain.ID, sha domain.Hash, at time.Time) error {
			p := domain.ProbeResult{ID: ids.NewID(), DossierID: repaired.ID, IntentRev: 1, RunID: run, CheckID: check,
				Result: domain.VerificationPass, DeliverySHA256: sha, EvidenceSHA256: evSha, RecordedAt: at}
			return tx.InsertProbeResult(ctx, p, ev(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &repaired.ID, at, domain.EventDetail{}))
		}
		if err := pass("first-check", checks[0].ID, sha1, t1); err != nil {
			return err
		}
		for _, c := range checks {
			if err := pass("repair-check", c.ID, repair, t3); err != nil {
				return err
			}
		}
		target := "refs/heads/main"
		op := domain.SideEffectOpID(repaired.ID, 1, domain.ActionMerge, target)
		if err := tx.InsertSideEffect(ctx, domain.SideEffect{OpID: op, DossierID: repaired.ID, RunID: "repair-merge", LeaseEpoch: 1,
			IntentRev: 1, Action: domain.ActionMerge, Target: target, State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
			RequestedAt: t2, UpdatedAt: t3}, ev(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(op), &repaired.ID, t3, domain.EventDetail{})); err != nil {
			return err
		}
		probe := domain.ConfirmProbe
		repaired.State, repaired.ConfirmedAt, repaired.ConfirmBasis = domain.DossierConfirmed, &t3, &probe
		repaired.Delivery = &domain.Delivery{ArtifactSHA256: repair, IntentRev: 1, DeliveredAt: t2}
		repaired.Rev++
		return tx.UpdateDossier(ctx, repaired.Rev-1, repaired, dosEv(repaired, domain.EventDossierStateChanged, t3, domain.EventDetail{}))
	}))

	// Verify CLI DossierStatus agrees with the server model for all three live items.
	qStatus, err := svc.DossierStatus(ctx, alice.ID, dQueued.ID)
	qStatus = planningValue(t, qStatus, err)
	if qStatus == nil || qStatus.Group != domain.StatusWaiting {
		t.Fatalf("CLI DossierStatus(queued) = %+v, want group=waiting", qStatus)
	}
	rStatus, err := svc.DossierStatus(ctx, alice.ID, dReopened.ID)
	rStatus = planningValue(t, rStatus, err)
	if rStatus == nil || rStatus.Group != domain.StatusWaiting || rStatus.Return == nil || rStatus.Return.Kind != "reopened" {
		t.Fatalf("CLI DossierStatus(reopened) = %+v, want waiting + reopened return", rStatus)
	}
	jStatus, err := svc.DossierStatus(ctx, alice.ID, dRejected.ID)
	jStatus = planningValue(t, jStatus, err)
	if jStatus == nil || jStatus.Group != domain.StatusRunning || jStatus.Return == nil || jStatus.Return.Kind != "sent_back" {
		t.Fatalf("CLI DossierStatus(rejected) = %+v, want running + sent_back return", jStatus)
	}

	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	shoot := func(name string) {
		dir := os.Getenv("TEUET_SCREENSHOT_DIR")
		if dir == "" {
			return
		}
		if err := os.WriteFile(filepath.Join(dir, name+".png"), browser.Screenshot(t), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, vp := range []struct {
		name   string
		width  int
		height int
		mobile bool
	}{
		{"1280", 1280, 900, false},
		{"390", 390, 844, true},
	} {
		setViewport(t, browser, vp.width, vp.height, vp.mobile)
		browser.Navigate(t, srv.URL+"/?vp="+vp.name+"#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 5`)
		if got := js(`return document.querySelector(".map-result").getBoundingClientRect().bottom <= innerHeight`); got != "true" {
			t.Errorf("%s: first Work link extends beyond the screen", vp.name)
		}

		// Tree rows: queued and reopened must NOT say Running; rejected says Sent back · Running · Build.
		if got := js(`return document.querySelector('[data-key="w:` + string(dQueued.ID) + `"] .w-phrase').textContent`); strings.Contains(got, "Running") || !strings.Contains(got, "Waiting") {
			t.Errorf("%s: queued tree phrase = %q, want Waiting (never Running)", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-key="w:` + string(dReopened.ID) + `"] .w-phrase').textContent`); !strings.HasPrefix(got, "Reopened") || strings.Contains(got, "Running") {
			t.Errorf("%s: reopened tree phrase = %q, want Reopened · Waiting", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-key="w:` + string(dRejected.ID) + `"] .w-phrase').textContent`); !strings.HasPrefix(got, "Sent back") || strings.Contains(got, "Audit") {
			t.Errorf("%s: rejected tree phrase = %q, want Sent back · Running · Build (never Audit)", vp.name, got)
		}

		openItem := func(handle string) {
			browser.Navigate(t, srv.URL+"/?vp="+vp.name+"#/work/"+handle)
			browser.Wait(t, `document.querySelector('[data-item-panel]')?.dataset.handle === `+fmt.Sprintf("%q", handle)+` && document.querySelector('[data-item-panel] .ip-goal-text') && document.querySelector('[data-item-panel]').getAnimations().length === 0`)
		}

		// Case 1: Queued writer — never "Running · Build" beside "Not reached yet".
		openItem(dQueued.Handle.Handle)
		if got := js(`return document.querySelector('[data-item-panel] [data-phrase]').textContent`); strings.Contains(got, "Running") || !strings.Contains(got, "Waiting") {
			t.Errorf("%s: queued item phrase = %q, want Waiting", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-item-panel] [data-stage="work"] .ip-meta').textContent`); strings.Contains(got, "Not reached yet") {
			t.Errorf("%s: queued Build meta = %q, must not say Not reached yet", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-item-panel] [data-stage="work"] .pill')?.textContent || ""`); got != "queued" {
			t.Errorf("%s: queued Build pill = %q, want queued", vp.name, got)
		}
		shoot("case1-queued-" + vp.name)

		// Case 2: Reopened item — begins with Reopened + reason, Build not succeeded, Verify pending, no Feedback.
		openItem(dReopened.Handle.Handle)
		if got := js(`return document.querySelector('[data-item-panel] [data-item-return]').textContent`); !strings.Contains(got, "Reopened") || !strings.Contains(got, "Pagination breaks on empty page") {
			t.Errorf("%s: reopened banner = %q, want Reopened + reason", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-item-panel] [data-stage="work"] .pill')?.textContent || ""`); got == "succeeded" || got == "running" {
			t.Errorf("%s: reopened Build pill = %q, must not show previous round succeeded or running", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-item-panel] [data-stage="verify"]').dataset.status`); got != "pending" {
			t.Errorf("%s: reopened Verify status = %q, want pending (no tick from round before)", vp.name, got)
		}
		if got := js(`return String(!!document.querySelector('[data-item-panel] [data-stage="feedback"]'))`); got != "false" {
			t.Errorf("%s: reopened item must not render an empty red Feedback stage", vp.name)
		}
		shoot("case2-reopened-" + vp.name)

		// Case 3: Rejected item — begins with Sent back + reason, Audit pending (not failed), Confirm has no verdict beside Not reached yet.
		openItem(dRejected.Handle.Handle)
		if got := js(`return document.querySelector('[data-item-panel] [data-item-return]').textContent`); !strings.Contains(got, "Sent back") || !strings.Contains(got, "Missing nil guard on empty input") {
			t.Errorf("%s: rejected banner = %q, want Sent back + reason", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-item-panel] [data-stage="audit"]').dataset.status`); got != "pending" {
			t.Errorf("%s: rejected Audit status = %q, want pending (old audit failure cleared)", vp.name, got)
		}
		if got := js(`return document.querySelector('[data-item-panel] [data-stage="confirm"] .ip-meta').textContent`); got != "Not reached yet · 1 from earlier attempts" {
			t.Errorf("%s: rejected Confirm meta = %q, want Not reached yet and the earlier verdict counted", vp.name, got)
		}
		// Any earlier-round verdict under Confirm must be folded inside <details>, never visible directly beside Not reached yet.
		if got := js(`return String(document.querySelectorAll('[data-item-panel] [data-stage="confirm"] .ip-stage-body > .ip-verdict').length)`); got != "0" {
			t.Errorf("%s: rejected Confirm has %s unfolded verdict(s) directly under Not reached yet", vp.name, got)
		}
		shoot("case3-rejected-" + vp.name)

		// Case 4: Confirmed item with 1 probe + 1 review check counts command checks only.
		openItem(dConfirmed.Handle.Handle)
		if got := js(`return document.querySelector('[data-item-panel] .ip-goal').textContent`); !strings.Contains(got, "Command checks: 1/1 passed") || strings.Contains(got, "2 checks, 1 passed") {
			t.Errorf("%s: confirmed goal text = %q, want Command checks: 1/1 passed", vp.name, got)
		}
		shoot("case4-confirmed-" + vp.name)

		openItem(repaired.Handle.Handle)
		got := js(`return ["work", "verify", "review", "audit", "merge", "confirm"].map(stage => {
			const sec = document.querySelector('[data-item-panel] [data-stage="' + stage + '"]');
			const body = sec.querySelector(".ip-stage-body");
			const earlier = body.querySelectorAll("details[data-earlier-round] [data-rec]").length;
			const current = body.querySelectorAll("[data-rec]").length - earlier;
			return [sec.querySelector(".ip-meta").textContent, current, earlier].join(" | ");
		}).join("\n")`)
		want := strings.Join([]string{
			"delivery " + string(repair[:7]) + " · rev 1 · 4 artifacts · reviewer · opus · 1 from earlier attempts | 1 | 1",
			"5/5 probes · 1 from earlier attempts | 5 | 1",
			"repaired by the reviewer | 3 | 0",
			"skipped (confirmed before this stage) | 0 | 0",
			"merge aaaaaaa | 1 | 0",
			"confirmed | 0 | 0",
		}, "\n")
		if got != want {
			t.Errorf("%s: repair stage heads and rows\n%s\nwant\n%s", vp.name, got, want)
		}
		if row := js(`return document.querySelector('[data-item-panel] [data-stage="work"] .ip-stage-body > [data-rec="run"]').textContent`); !strings.Contains(row, "Transcript") || strings.Contains(row, "no transcript yet") {
			t.Errorf("%s: reviewer repair row in Build = %q, want Transcript link", vp.name, row)
		}
		shoot("case5-repaired-" + vp.name)
		browser.Eval(t, `localStorage.setItem("teuet.lang", "zh"); localStorage.setItem("teuet.theme", "dark")`)
		browser.Navigate(t, srv.URL+"/?zh="+vp.name+"#/work/"+repaired.Handle.Handle)
		browser.Wait(t, `document.querySelector('[data-stage="work"] .ip-meta')?.textContent.includes("审阅者 · opus") && document.querySelector('[data-item-panel]').getAnimations().length === 0`)
		shoot("case5-zh-" + vp.name)
		browser.Eval(t, `localStorage.setItem("teuet.lang", "en"); localStorage.setItem("teuet.theme", "light")`)
	}
	browser.AssertClean(t)
}

// TestPresentRoundReviewFixes covers the five follow-up review cases end-to-end:
//   - Reopened bundle item with a queued writer counts as waiting (not running) on its KR and hides old bundle files.
//   - Rejected item replaced by a new delivery awaiting approval shows "Waiting for approval" (not "reject") in Confirm's summary.
//   - Confirmation clears the Sent back banner and the failed Audit while keeping the earlier rejection folded.
func TestPresentRoundReviewFixes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	db = planningValue(t, db, err)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { check(db.Close()) })

	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t1, t2, t3, t4 := t0.Add(time.Minute), t0.Add(2*time.Minute), t0.Add(3*time.Minute), t0.Add(4*time.Minute)
	clock := coldClock{t4}
	seq := 0
	ids := coldIDs(func() domain.ID {
		seq++
		return domain.ID(fmt.Sprintf("rf-%d", seq))
	})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	svc := kernel.New(db, clock, ids, kernel.Config{}, steer.New(ids), nil)
	backend, err := api.NewServer(api.Config{Service: svc, LocalOwner: &alice, WebUI: webui.Handler()})
	backend = planningValue(t, backend, err)
	srv := httptest.NewServer(backend.Handler(api.TransportUnix))
	t.Cleanup(srv.Close)

	_, err = svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID})
	check(err)
	repo, err := svc.RegisterRepository(ctx, alice, t.TempDir())
	repo = planningValue(t, repo, err)
	obj, err := svc.CreateObjective(ctx, alice, "Review fixes", 1)
	obj = planningValue(t, obj, err)
	krBundle, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Reopened bundle")
	krBundle = planningValue(t, krBundle, err)
	krRework, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Rework confirmation")
	krRework = planningValue(t, krRework, err)

	ok, bad := domain.RunSucceeded, domain.RunFailed
	model := "sonnet"
	bundleSha := domain.SHA256Hex([]byte("old-bundle"))
	sha1 := domain.SHA256Hex([]byte("delivery-1"))
	sha2 := domain.SHA256Hex([]byte("delivery-2"))

	makeDossier := func(krID domain.ID, title string) domain.Dossier {
		d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID: krID, Owner: alice.ID,
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, Branch: "refs/heads/main"}},
			Intent:      domain.IntentDraft{Title: title, Goal: title},
		})
		return planningValue(t, d, err)
	}
	dBundle := makeDossier(krBundle.ID, "Reopened bundle item")
	dAwait := makeDossier(krRework.ID, "Replacement awaiting approval")
	dConf := makeDossier(krRework.ID, "Confirmed after rejection")

	check(db.Update(ctx, func(tx store.Tx) error {
		ev := func(kind domain.EventKind, ek domain.EntityKind, eid domain.ID, did *domain.ID, at time.Time, detail domain.EventDetail) domain.AuditRow {
			return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: ek, EntityID: eid, DossierID: did, Actor: alice, At: at, Detail: detail}
		}
		dosEv := func(d domain.Dossier, kind domain.EventKind, at time.Time, detail domain.EventDetail) domain.AuditRow {
			rev := d.Rev
			return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID, DossierRev: &rev, Actor: alice, At: at, Detail: detail}
		}
		for _, a := range []domain.Artifact{
			{SHA256: bundleSha, Type: domain.ArtifactBundle, SchemaVer: 1, CASRef: "cas://bundle", Size: 64, RetentionClass: "standard", SecretScan: domain.ScanClean},
			{SHA256: sha1, Type: domain.ArtifactPatch, SchemaVer: 1, CASRef: "cas://sha1", Size: 64, RetentionClass: "standard", SecretScan: domain.ScanClean},
			{SHA256: sha2, Type: domain.ArtifactPatch, SchemaVer: 1, CASRef: "cas://sha2", Size: 64, RetentionClass: "standard", SecretScan: domain.ScanClean},
		} {
			if err := tx.InsertArtifact(ctx, a, ev(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256), nil, t0, domain.EventDetail{})); err != nil {
				return err
			}
		}

		// 1. Reopened bundle item with a queued writer (LeaseEpoch=0).
		prev := dBundle.Rev
		dBundle.State = domain.DossierRunning
		dBundle.Intent.Rev = 2
		dBundle.Delivery = &domain.Delivery{ArtifactSHA256: bundleSha, IntentRev: 1, DeliveredAt: t1}
		dBundle.Rev++
		if err := tx.UpdateDossier(ctx, prev, dBundle, dosEv(dBundle, domain.EventDossierReopened, t2, domain.EventDetail{
			ReasonCode: "reopened", Changes: []domain.FieldChange{{Field: "reason", After: []byte(`"Regenerate bundle"`)}},
		})); err != nil {
			return err
		}
		if err := tx.InsertRun(ctx, domain.Run{
			ID: "rf-b-w2", DossierID: &dBundle.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model,
			IntentRev: 2, QueuedAt: t3, LeaseEpoch: 0,
		}, ev(domain.EventRunQueued, domain.EntityRun, "rf-b-w2", &dBundle.ID, t3, domain.EventDetail{})); err != nil {
			return err
		}

		// 2. Rejected item replaced by delivery sha2 awaiting human approval.
		prev = dAwait.Rev
		dAwait.State = domain.DossierDelivered
		dAwait.WaitingOn = domain.WaitHuman
		dAwait.Delivery = &domain.Delivery{ArtifactSHA256: sha2, IntentRev: 1, DeliveredAt: t3}
		dAwait.Rev++
		if err := tx.UpdateDossier(ctx, prev, dAwait, dosEv(dAwait, domain.EventDossierStateChanged, t3, domain.EventDetail{})); err != nil {
			return err
		}
		if err := tx.InsertVerdict(ctx, domain.Verdict{
			ID: "rf-v-rej1", DossierID: dAwait.ID, IntentRev: 1, ArtifactSHA256: sha1,
			Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Principal: alice,
			Reason: "Fix edge case", IdempotencyKey: "rf-k1", CreatedAt: t2,
		}, ev(domain.EventVerdictRecorded, domain.EntityVerdict, "rf-v-rej1", &dAwait.ID, t2, domain.EventDetail{})); err != nil {
			return err
		}

		// 3. Rejected item (with failed audit in round 1) rewritten and confirmed in round 2.
		prev = dConf.Rev
		dConf.State = domain.DossierConfirmed
		dConf.Delivery = &domain.Delivery{ArtifactSHA256: sha2, IntentRev: 1, DeliveredAt: t3}
		dConf.ConfirmedAt = &t4
		basis := domain.ConfirmHuman
		dConf.ConfirmBasis = &basis
		dConf.Rev++
		if err := tx.UpdateDossier(ctx, prev, dConf, dosEv(dConf, domain.EventDossierStateChanged, t4, domain.EventDetail{})); err != nil {
			return err
		}
		for _, r := range []domain.Run{
			{ID: "rf-c-w1", DossierID: &dConf.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model, IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &ok},
			{ID: "rf-c-a1", DossierID: &dConf.ID, Role: domain.RunAuditor, Runtime: "fake", Model: &model, IntentRev: 1, QueuedAt: t0, LeasedAt: &t0, EndedAt: &t1, LeaseEpoch: 1, Outcome: &bad},
			{ID: "rf-c-w2", DossierID: &dConf.ID, Role: domain.RunWorker, Runtime: "fake", Model: &model, IntentRev: 1, QueuedAt: t2, LeasedAt: &t2, EndedAt: &t3, LeaseEpoch: 1, Outcome: &ok},
		} {
			if err := tx.InsertRun(ctx, r, ev(domain.EventRunQueued, domain.EntityRun, r.ID, &dConf.ID, r.QueuedAt, domain.EventDetail{})); err != nil {
				return err
			}
		}
		for _, v := range []domain.Verdict{
			{ID: "rf-v-c1", DossierID: dConf.ID, IntentRev: 1, ArtifactSHA256: sha1, Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Principal: alice, Reason: "Old rejection", IdempotencyKey: "rf-kc1", CreatedAt: t2},
			{ID: "rf-v-c2", DossierID: dConf.ID, IntentRev: 1, ArtifactSHA256: sha2, Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, Principal: alice, Reason: "Approved round 2", IdempotencyKey: "rf-kc2", CreatedAt: t4},
		} {
			if err := tx.InsertVerdict(ctx, v, ev(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &dConf.ID, v.CreatedAt, domain.EventDetail{})); err != nil {
				return err
			}
		}
		return nil
	}))

	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 3`)

	// Finding 1: KR with only the reopened queued-writer item must never display "1 running".
	if got := js(`return document.querySelector('[data-key="kr:` + string(krBundle.ID) + `"] .kr-band').textContent`); strings.Contains(got, "running") {
		t.Errorf("reopened queued KR band = %q, must not say running", got)
	}

	openItem := func(handle string) {
		browser.Navigate(t, srv.URL+"/#/work/"+handle)
		browser.Wait(t, `document.querySelector('[data-item-panel]')?.dataset.handle === `+fmt.Sprintf("%q", handle)+` && document.querySelector('[data-item-panel] .ip-goal-text') && document.querySelector('[data-item-panel]').getAnimations().length === 0`)
	}

	// Finding 4: Reopened bundle item must not show old bundle files below .ip-intro.
	openItem(dBundle.Handle.Handle)
	if got := js(`return String(!!document.querySelector('[data-item-panel] .ip-files'))`); got != "false" {
		t.Errorf("reopened bundle item rendered stale .ip-files section")
	}

	// Finding 3: Replacement delivery awaiting human approval must not show "reject" in Confirm summary.
	openItem(dAwait.Handle.Handle)
	if got := js(`return document.querySelector('[data-item-panel] [data-stage="confirm"] .ip-meta').textContent`); strings.Contains(strings.ToLower(got), "reject") || !strings.Contains(strings.ToLower(got), "waiting") {
		t.Errorf("awaiting-approval Confirm summary = %q, want waiting for approval (never reject)", got)
	}

	// Finding 2: Confirmation clears the return banner and keeps the old rejection folded.
	openItem(dConf.Handle.Handle)
	if got := js(`return document.querySelector('[data-item-panel] [data-item-return]')?.textContent || ""`); got != "" {
		t.Errorf("confirmed-after-rejection banner = %q, want no open reason", got)
	}
	if got := js(`return document.querySelector('[data-item-panel] [data-stage="audit"]').dataset.status`); got == "failed" {
		t.Errorf("confirmed-after-rejection Audit status = %q, must not resurrect earlier failed audit", got)
	}
	if got := js(`return String(document.querySelectorAll('[data-item-panel] [data-stage="confirm"] .ip-stage-body > .ip-verdict').length)`); got != "1" {
		t.Errorf("confirmed-after-rejection unfolded verdicts = %s, want 1 (only round-2 approval)", got)
	}
	if got := js(`return String(document.querySelectorAll('[data-item-panel] [data-stage="confirm"] details[data-earlier-round] .ip-verdict').length)`); got != "1" {
		t.Errorf("confirmed-after-rejection folded earlier verdicts = %s, want 1 (round-1 rejection)", got)
	}
	browser.AssertClean(t)
}
