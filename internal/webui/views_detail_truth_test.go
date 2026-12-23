package webui_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestStageRecordShownOnce(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	review := step("review", "passed", 1)
	review["duration_seconds"] = 9
	audit := step("audit", "skipped", 0)
	audit["skip_reason"] = "landed_before_stage"
	f.boardOverride = f.board()
	kr := f.boardOverride["lanes"].([]any)[0].(map[string]any)["key_results"].([]any)[0].(map[string]any)
	kr["rows"] = []any{cellOf("d-w9", "O4.KR1.W1", "Review without a verdict", "confirmed", "confirm", "passed", false, review, audit)}
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			p := openChangePage(t, f, width, 900, width == 390)
			p.open("O4.KR1.W1", "review")
			p.eq("landed header", `document.querySelector(".ip-intro [data-phrase]").textContent.split(" · ").slice(0, 2).join(" · ")`, "Confirm · landed")
			p.eq("completed review once", `(() => {const s = document.querySelector('[data-stage="review"]'); return [s.querySelector(".ip-meta").textContent, s.querySelector(".ip-dur").textContent, s.querySelector(".ip-stage-body").textContent].join("|")})()`, "passed|9s|")
			p.eq("skipped stage reason", `document.querySelector('[data-stage="audit"] .ip-meta').textContent`, "skipped (landed before this stage)")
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

func TestOneStateVocabularyAcrossViews(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: []wItem{{state: domain.DossierRunning, title: "Failed verification"}}}}}})
	kr := &view.Lanes[0].KeyResults[0]
	cell := &kr.Rows[0]
	cell.Headline.Stage, cell.Headline.Status, cell.Headline.WaitingOn = domain.StageVerify, domain.PipelineFailed, domain.WaitL3
	kr.Tree.Failed = 1
	view.Lanes[0].Progress.Failed = 1
	view.Status = []domain.StatusLine{{Group: domain.StatusStopped, DossierID: cell.DossierID, Handle: cell.Handle, Title: cell.Title, Why: "failed", Stage: domain.StageVerify, Since: view.AsOf}}
	h := newWorkShellWith(t, view, false)
	p, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		setViewport(t, p, width, 900, width == 390)
		p.Navigate(t, h.srv.URL+"/#/now")
		p.WaitSelector(t, ".now-phrase")
		if got := p.EvalString(t, `document.querySelector(".now-phrase").textContent`); got != "Failed · Verify · just now" {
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
