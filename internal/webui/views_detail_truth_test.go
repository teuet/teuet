package webui_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestTokenCapShowsUnreported(t *testing.T) {
	id := domain.ID("d-w9")
	run := domain.Run{ID: "first", DossierID: &id, Kind: domain.KindItem, Role: domain.RunWorker, LeasedAt: new(time.Time), EndedAt: new(time.Time)}
	paid := run
	paid.ID, paid.Tokens = "paid", new(int64(42))
	run.TokensUnavailable = domain.TokensUnavailableInterrupted
	second, review := run, run
	second.ID = "second"
	review.ID, review.Role = "review", domain.RunReviewer
	tokens := domain.TokensByItem([]domain.Run{paid, run, second, review}, nil)[id]
	const usage = "at least 42, 2 runs reported no usage"
	if !strings.Contains(tokens.String(), usage) {
		t.Fatalf("command line: %s", tokens)
	}
	f := newChangeDetailFixture()
	f.viewOverride = func(v map[string]any) { v["tokens"] = tokens }
	p := openChangePage(t, f, 390, 900, true)
	p.open("O4.KR2.W9", "work")
	p.eq("item usage", `String(document.querySelector(".ip-goal").textContent.includes("at least 42, 2 runs reported no usage"))`, "true")
	p.eq("review usage", `String(document.querySelector(".ip-goal").textContent.includes("at least 0, 1 run reported no usage"))`, "true")
}

func TestStageRecordShownOnce(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	review := step("review", "passed", 1)
	review["working_seconds"] = 9
	audit := step("audit", "skipped", 0)
	audit["skip_reason"] = "landed_before_stage"
	f.boardOverride = f.board()
	kr := f.boardOverride["lanes"].([]any)[0].(map[string]any)["key_results"].([]any)[0].(map[string]any)
	kr["rows"] = []any{cellOf("d-w9", "O4.KR1.W1", "Review without a verdict", "confirmed", "confirm", "passed", false, review, audit)}
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			p := openChangePage(t, f, width, 900, width == 390)
			p.open("O4.KR1.W1", "review")
			p.eq("confirmation header", `document.querySelector(".ip-intro [data-phrase]").textContent.split(" · ").slice(0, 2).join(" · ")`, "Confirm · confirmed")
			p.eq("completed review once", `(() => {const s = document.querySelector('[data-stage="review"]'); return [s.querySelector(".ip-meta").textContent, s.querySelector(".ip-dur").textContent, s.querySelector(".ip-stage-body").textContent].join("|")})()`, "passed|working 9s|")
			p.eq("skipped stage reason", `document.querySelector('[data-stage="audit"] .ip-meta').textContent`, "skipped (confirmed before this stage)")
		})
	}
}

func TestPanelShowsVerifierResultsForLandedSHA(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.checksByID["d-w9"] = []any{map[string]any{"id": "suite", "kind": "probe", "spec": "go test ./..."}}
	pass := map[string]any{"check_id": "suite", "result": "pass", "delivery_sha256": hashA, "intent_rev": 1}
	stale := map[string]any{"check_id": "suite", "result": "fail", "delivery_sha256": changePatchHash, "intent_rev": 1}
	f.probeByID["d-w9"] = []any{pass, stale}
	f.changeByID["d-w9"] = map[string]any{"closeout": map[string]any{"risk": "Sandbox unavailable.", "evidence": "TestExample"}}
	f.viewOverride = func(v map[string]any) {
		v["current_probes"] = []any{pass}
		v["attempts"] = []any{map[string]any{"attempt_no": 1, "approach": "Risk: Sandbox unavailable."}}
	}
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			p := openChangePage(t, f, width, 900, width == 390)
			p.open("O4.KR2.W9", "verify")
			p.eq("verifier result", `document.querySelector(".ip-probe [data-status]").textContent`, "pass")
			p.eq("worker report under attempt", `String((document.querySelector("[data-attempt]").textContent.includes("Worker report") && document.querySelector("[data-attempt]").textContent.includes("Sandbox unavailable.")) && !document.querySelector(".ip-change")?.textContent.includes("Sandbox unavailable."))`, "true")
			p.eq("suite failure cannot label a named test", `String(!document.querySelector('[data-test-chip="TestExample"]'))`, "true")
		})
	}
}

func TestReviewStageShowsWhatBlocked(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	finding := func(reach, scenario string, blocks bool) any {
		return map[string]any{"location": "note.go:3", "reach": reach, "effect": "fails", "fix_lines": 2, "scenario": scenario, "blocks": blocks}
	}
	f.viewOverride = func(v map[string]any) {
		v["verdicts"] = []any{
			map[string]any{"id": "v1", "decision": "reject", "provenance": "agent", "severity": "P1", "reason": "P1 bob's note is lost"},
			map[string]any{"id": "v2", "decision": "reject", "provenance": "agent", "reason": "repeats the finding", "findings": []any{
				finding("ordinary", "alice gets an error", true), finding("unusual", "bob restarts", false)},
				"repair": map[string]any{"model": "bob-model", "unseen": true, "files": []any{map[string]any{"path": "note.go", "added": 2, "deleted": 1}}}},
		}
	}
	p := openChangePage(t, f, 390, 900, true)
	p.open("O4.KR2.W9", "review")
	p.eq("a review with a grade stays readable, facts show what blocked",
		`[...document.querySelectorAll('[data-stage="review"] .ip-row')].map((r) => [...r.children].map((c) => c.textContent).join("|")).join("\n")`,
		"reject|P1 bob's note is lost\nreject|\nordinary · fails — alice gets an error (note.go:3)|blocked\nunusual · fails — bob restarts (note.go:3)|noted\n"+
			"bob-model wrote note.go +2 −1. No second vendor has seen these lines.|repaired by the reviewer")
}

func TestOneStateVocabularyAcrossViews(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: []wItem{{state: domain.DossierRunning, title: "Failed verification"}}}}}})
	kr := &view.Lanes[0].KeyResults[0]
	cell := &kr.Rows[0]
	cell.Headline.Stage, cell.Headline.Status, cell.Headline.Kind, cell.Headline.WaitingOn = domain.StageVerify, domain.PipelineFailed, "failed", domain.WaitL3
	kr.Tree.Failed = 1
	view.Lanes[0].Progress.Failed = 1
	view.Status = []domain.StatusLine{{Group: domain.StatusSupervisor, DossierID: cell.DossierID, Handle: cell.Handle, Title: cell.Title, Why: "failed", Stage: domain.StageVerify, Since: view.AsOf}}
	h := newWorkShellWith(t, view, false)
	p, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		setViewport(t, p, width, 900, width == 390)
		p.Navigate(t, h.srv.URL+"/#/now")
		p.WaitSelector(t, ".w-row[data-group=supervisor]")
		if got := p.EvalString(t, `document.querySelector(".w-row[data-group=supervisor]").title`); got != "Failed · Verify · just now" {
			t.Errorf("%d Now state = %q", width, got)
		}
		p.Navigate(t, h.srv.URL+"/#/work")
		p.WaitSelector(t, ".kr-state .chip-stuck")
		if got := p.EvalString(t, `document.querySelector(".kr-state .chip-stuck").textContent`); got != "1 failed" {
			t.Errorf("%d Work count = %q", width, got)
		}
		p.Navigate(t, h.srv.URL+"/#/work/"+cell.Handle)
		p.WaitSelector(t, ".ip-goal-text")
		if got := p.EvalString(t, `document.querySelector(".ip-intro [data-phrase]").textContent`); !strings.HasPrefix(got, "Failed · Verify") {
			t.Errorf("%d panel state = %q", width, got)
		}
	}
}

func TestCardCountsAccountForNumberGaps(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: landed(1), cancelled: 1}}}})
	kr := &view.Lanes[0].KeyResults[0]
	kr.Rows[1].Handle = "O1.KR1.W4"
	if err := json.Unmarshal([]byte(`{"folded_handles":["W2"],"missing_numbers":1}`), kr); err != nil {
		t.Fatal(err)
	}
	h := newWorkShell(t, view)
	p, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		setViewport(t, p, width, 900, width == 390)
		p.Navigate(t, h.srv.URL+"/#/work")
		p.WaitSelector(t, ".kr-cancel-toggle")
		got := p.EvalString(t, `document.querySelector(".kr-rows-wrap").textContent`)
		for _, want := range []string{"1 cancelled", "Folded: W2", "1 number without an item in this KR"} {
			if !strings.Contains(got, want) {
				t.Errorf("%d Work row lacks %q in %q", width, want, got)
			}
		}
	}
}

func TestReviewSkipReasonAndHistoryReasonCode(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	revProven := step("review", "skipped", 0)
	revProven["skip_reason"] = "small_delivery_skips_reviewer"
	revLanded := step("review", "skipped", 0)
	revLanded["skip_reason"] = "landed_before_stage"
	revRequired := step("review", "pending", 1)
	revRequired["review_reason"] = "small_delivery_no_fail_on_base"
	f.boardOverride = f.board()
	kr := f.boardOverride["lanes"].([]any)[0].(map[string]any)["key_results"].([]any)[0].(map[string]any)
	kr["rows"] = []any{
		cellOf("d-w9", "O4.KR1.W1", "Small item proven by check", "confirmed", "confirm", "passed", false, revProven),
		cellOf("d-w10", "O4.KR1.W2", "Item confirmed before review", "confirmed", "confirm", "passed", false, revLanded),
		cellOf("d-w11", "O4.KR1.W3", "Small item without a proof", "delivered", "review", "pending", false, revRequired),
	}
	f.auditOverride = []map[string]any{
		{
			"event_id": "ev-skip", "kind": "dossier_touched", "entity_kind": "dossier",
			"entity_id": "d-w9", "dossier_id": "d-w9", "actor": map[string]any{"id": "l0", "kind": "system"},
			"at":     "2026-12-01T08:00:00Z",
			"detail": map[string]any{"reason_code": "small_delivery_skips_reviewer", "artifact_hashes": []string{hashA}},
		},
		{
			"event_id": "ev-unproven", "kind": "dossier_touched", "entity_kind": "dossier",
			"entity_id": "d-w9", "dossier_id": "d-w9", "actor": map[string]any{"id": "l0", "kind": "system"},
			"at":     "2026-12-01T07:00:00Z",
			"detail": map[string]any{"reason_code": "small_delivery_fail_on_base_unproven", "artifact_hashes": []string{changePatchHash}},
		},
	}

	p := openChangePage(t, f, 1280, 900, false)
	p.open("O4.KR1.W1", "review")
	p.eq("check-proven skip text", `document.querySelector('[data-stage="review"] .ip-meta').textContent`, "skipped (proven by fail_on_base check)")

	p.Click(t, `[data-history] summary`)
	p.Wait(t, `document.querySelectorAll("[data-history] [data-event]").length === 2`)
	p.eq("skip reason in History", `String(/small delivery skips reviewer/.test(document.querySelector("[data-history]").textContent))`, "true")
	p.eq("unproven reason in History", `String(/small delivery fail on base unproven/.test(document.querySelector("[data-history]").textContent))`, "true")

	p.open("O4.KR1.W2", "review")
	p.eq("skipped review text", `document.querySelector('[data-stage="review"] .ip-meta').textContent`, "skipped (confirmed before this stage)")

	p.open("O4.KR1.W3", "review")
	p.Wait(t, `document.querySelector('[data-stage="review"] .ip-meta').textContent`)
	p.eq("reason of a required review", `document.querySelector('[data-stage="review"] .ip-meta').textContent`, "Not reached yet. · review required: no fail_on_base check")
}
