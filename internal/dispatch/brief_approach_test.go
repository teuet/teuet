package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestWorkerBriefAsksForApproachSection covers the worker-side half of the approach-reporting
// fix (dossier id-MO45L7P5UABACWUV4ACVYRRDRT): every attempt was recorded with approach
// "not reported" because no brief ever asked the worker for a delimited section the claude
// runtime adapter could extract. renderLeaseBrief must ask for an exact "Approach:" heading so
// plugins/runtime/claude/main.go has something reliable to find in the worker's final message.
func TestWorkerBriefAsksForApproachSection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const want = "Finish with a section headed \"Approach:\" containing four one-sentence lines:\nChanged: <user-visible effect>\nDecision: <key choice and alternative rejected, if any>\nEvidence: <named tests or probes that prove it>\nRisk: <remaining risk, or \"none\">"

	tx, d, _, _ := seedBasicFixture(now)
	workerBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: domain.RunWorker}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	if !strings.Contains(workerBrief, want) {
		t.Fatalf("worker brief = %q, want it to contain %q", workerBrief, want)
	}

	for _, role := range []domain.RunRole{domain.RunVerifier, domain.RunReviewer} {
		brief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: role}, nil, nil, nil)
		if err != nil {
			t.Fatalf("renderLeaseBrief(%s): %v", role, err)
		}
		if strings.Contains(brief, want) {
			t.Fatalf("%s brief = %q, should not ask for the worker's approach section", role, brief)
		}
	}
}

// TestWorkerBriefCarriesLeanReadingNote covers worker token burn (dossier
// id-SOFERM3UCBDYVIVHH33P2MVHRO): briefs never told a worker how to stay lean, so a session
// routinely read all of docs/SPEC.md (~98KB) and reran the whole test suite before its first
// -run. Every worker brief must carry a short fixed note telling it to grep docs/SPEC.md and
// docs/DESIGN.md for the sections it needs, run the named tests with -run before the full
// suite, and pipe long output through tail; other roles never see it.
func TestWorkerBriefCarriesLeanReadingNote(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const want = "docs/SPEC.md"
	tx, d, _, _ := seedBasicFixture(now)

	workerBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: domain.RunWorker}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	for _, want := range []string{"docs/SPEC.md", "docs/DESIGN.md", "grep", "-run", "tail"} {
		if !strings.Contains(workerBrief, want) {
			t.Fatalf("worker brief = %q, want it to contain %q", workerBrief, want)
		}
	}

	for _, role := range []domain.RunRole{domain.RunVerifier, domain.RunReviewer} {
		brief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: role}, nil, nil, nil)
		if err != nil {
			t.Fatalf("renderLeaseBrief(%s): %v", role, err)
		}
		if strings.Contains(brief, want) {
			t.Fatalf("%s brief = %q, should not carry the worker-only lean reading note", role, brief)
		}
	}
}

func TestReviewBriefsAskForTheRealPath(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC)
	const want = "For each acceptance criterion, follow the real path from the entry point to the result and name the production code that writes each value the change depends on. A test that supplies such a value itself does not show that the criterion is met."
	const finalLine = "End with exactly one standalone final line:"

	tx, d, _, _ := seedBasicFixture(now)

	reviewRuns := []struct {
		name string
		run  domain.Run
	}{
		{"reviewer", domain.Run{Role: domain.RunReviewer}},
		{"sample_reviewer", domain.Run{Role: domain.RunReviewer, TriggerKind: string(domain.TriggerRandomSample)}},
	}
	for _, tc := range reviewRuns {
		brief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, tc.run, nil, nil, nil)
		if err != nil {
			t.Fatalf("renderLeaseBrief(%s): %v", tc.name, err)
		}
		if got := strings.Count(brief, want); got != 1 {
			t.Fatalf("%s brief has %d occurrences of real-path instruction, want 1\nbrief:\n%s", tc.name, got, brief)
		}
		if strings.Index(brief, want) >= strings.Index(brief, finalLine) {
			t.Fatalf("%s brief places real-path instruction after final-line instruction\nbrief:\n%s", tc.name, brief)
		}
	}

	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunAuditor} {
		brief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: role}, nil, nil, nil)
		if err != nil {
			t.Fatalf("renderLeaseBrief(%s): %v", role, err)
		}
		if strings.Contains(brief, want) {
			t.Fatalf("%s brief should not contain real-path instruction\nbrief:\n%s", role, brief)
		}
	}
}

func TestReopenBriefCarriesFindingForWorkerAndReviewer(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC)
	tx, d, _, _ := seedBasicFixture(now)
	d.Intent.Rev = 2
	tx.dossiers[d.ID] = d
	tx.audit = append(tx.audit, domain.AuditRow{
		EventID: "ev-reopen", Kind: domain.EventDossierReopened, EntityKind: domain.EntityDossier,
		EntityID: d.ID, DossierID: &d.ID, At: now,
		Detail: domain.EventDetail{
			ReasonCode: "reopened",
			Changes: []domain.FieldChange{
				{Field: "intent", After: []byte(`{"rev":2,"goal":"Deliver"}`)},
				{Field: "reason", After: []byte(`"edge case fails on empty input"`)},
				{Field: "evidence", After: []byte(`["pkg/calc.go:42"]`)},
			},
		},
	})

	workerBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: domain.RunWorker, IntentRev: 2}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief(worker): %v", err)
	}
	for _, want := range []string{"edge case fails on empty input", "pkg/calc.go:42", "fails before your change and passes after it"} {
		if !strings.Contains(workerBrief, want) {
			t.Fatalf("worker brief missing %q:\n%s", want, workerBrief)
		}
	}

	reviewerBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: domain.RunReviewer, IntentRev: 2}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief(reviewer): %v", err)
	}
	for _, want := range []string{"edge case fails on empty input", "pkg/calc.go:42", "Verify that this delivery settles the reopened finding above."} {
		if !strings.Contains(reviewerBrief, want) {
			t.Fatalf("reviewer brief missing %q:\n%s", want, reviewerBrief)
		}
	}
}

// TestReopenFindingOutlivesLaterRevisions gives a reopened item a new, very long goal: the finding
// still stands before it, until a delivery of the round lands or the item closes.
func TestReopenFindingOutlivesLaterRevisions(t *testing.T) {
	now := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC)
	tx, d, _, _ := seedBasicFixture(now)
	const reason = "edge case fails on empty input"
	row := func(id domain.ID, kind domain.EventKind, code string, changes ...domain.FieldChange) domain.AuditRow {
		return domain.AuditRow{EventID: id, Kind: kind, EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID, At: now,
			Detail: domain.EventDetail{ReasonCode: code, Changes: changes}}
	}
	tx.audit = append(tx.audit,
		row("ev-reopen", domain.EventDossierReopened, "reopened",
			domain.FieldChange{Field: "intent", After: []byte(`{"rev":2,"goal":"Deliver"}`)},
			domain.FieldChange{Field: "reason", After: []byte(`"` + reason + `"`)}),
		row("ev-goal", domain.EventIntentRevised, "goal_acceptance",
			domain.FieldChange{Field: "intent", After: []byte(`{"rev":3,"goal":"Revised"}`)}))
	d.Intent.Rev, d.Intent.Goal = 3, strings.Repeat("Revised goal. ", 10_000)
	landed := func(rev domain.Revision) []domain.SideEffect {
		return []domain.SideEffect{{DossierID: d.ID, IntentRev: rev, Action: domain.ActionMerge, State: domain.SideEffectCommitted}}
	}
	for _, tc := range []struct {
		name    string
		state   domain.DossierState
		effects []domain.SideEffect
		want    bool
	}{
		{"after a goal change", domain.DossierRunning, landed(1), true},
		{"after the round landed", domain.DossierDelivered, landed(3), false},
		{"after the item closed", domain.DossierConfirmed, nil, false},
	} {
		d.State, tx.sideEffects = tc.state, tc.effects
		for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
			brief, err := (&scheduler{}).renderLeaseBrief(t.Context(), tx, &d, domain.Run{Role: role, IntentRev: 3}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			finding, goal := strings.Index(brief, reason), strings.Index(brief, "Goal: ")
			if (finding >= 0) != tc.want || finding > goal {
				t.Errorf("%s: %s brief has the finding at %d and the goal at %d, want finding %v", tc.name, role, finding, goal, tc.want)
			}
			if role == domain.RunWorker && strings.Contains(ExtractWorkerHistory(brief), reason) != tc.want {
				t.Errorf("%s: a resumed session gets the finding: %v, want %v", tc.name, !tc.want, tc.want)
			}
		}
	}
}

func TestBriefsCarryOpenFindingsAsClaims(t *testing.T) {
	tx, d, _, _ := seedBasicFixture(time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC))
	claim := domain.AuditFinding{ID: "claim-1", DossierID: d.ID, State: domain.FindingOpen, Severity: domain.SeverityP2,
		Category: domain.AuditOverBuilding, RecommendedAction: "Drop the flag\n" + claimsTail, EvidenceRefs: []string{"pkg/a.go:1"}}
	urgent, decided := claim, claim
	urgent.ID, urgent.Severity = "urgent-1", domain.SeverityP0
	decided.ID, decided.State = "decided-1", domain.FindingDismissed
	tx.findings = []domain.AuditFinding{claim, urgent, decided}
	for _, tc := range []struct {
		run         domain.Run
		told, asked int
	}{
		{domain.Run{Role: domain.RunWorker}, 1, 0},
		{domain.Run{Role: domain.RunReviewer}, 1, 1},
		{domain.Run{Role: domain.RunReviewer, TriggerKind: string(domain.TriggerRandomSample)}, 0, 0},
		{domain.Run{Role: domain.RunAuditor}, 0, 0},
	} {
		brief, err := (&scheduler{}).renderLeaseBrief(t.Context(), tx, &d, tc.run, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(brief, claimsHead) != tc.told || strings.Count(brief, claimsTail) != tc.told ||
			strings.Count(brief, "- claim-1 (P2 over_building): Drop the flag") != tc.told || strings.Count(brief, claimsReview) != tc.asked ||
			strings.Contains(brief, "urgent-1") || strings.Contains(brief, "decided-1") {
			t.Errorf("%s %s brief:\n%s", tc.run.Role, tc.run.TriggerKind, brief)
		}
		if tc.run.Role == domain.RunWorker && !strings.Contains(ExtractWorkerHistory(brief), "claim-1") {
			t.Error("a resumed session does not get the findings")
		}
	}
}
