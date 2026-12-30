package dispatch

import (
	"context"
	"fmt"
	"slices"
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
// docs/DESIGN.md for the sections it needs and pipe long output through tail; other roles never see it.
func TestWorkerBriefCarriesLeanReadingNote(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const want = "docs/SPEC.md"
	tx, d, _, _ := seedBasicFixture(now)

	workerBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: domain.RunWorker}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	for _, want := range []string{"docs/SPEC.md", "docs/DESIGN.md", "grep", "tail"} {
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
	const finalLine = "nd with exactly one standalone final line:"

	tx, d, _, _ := seedBasicFixture(now)

	reviewRuns := []struct {
		name string
		run  domain.Run
	}{
		{"reviewer", domain.Run{Role: domain.RunReviewer}},
		{"sample_reviewer", domain.Run{Role: domain.RunReviewer, TriggerKind: string(domain.TriggerRandomSample)}.Classified()},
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

func TestLaterWordsStandOverReopenedFinding(t *testing.T) {
	now := time.Date(2026, 12, 30, 5, 0, 0, 0, time.UTC)
	tx, d, _, _ := seedBasicFixture(now)
	d.Intent.Rev, d.Intent.Goal = 2, "Read input"
	tx.audit = []domain.AuditRow{
		{Kind: domain.EventDossierCreated, DossierID: &d.ID, At: now.Add(-time.Hour),
			Detail: domain.EventDetail{Changes: []domain.FieldChange{
				{Field: "intent", After: []byte(`{"rev":1,"goal":"Read input"}`)},
			}}},
		{Kind: domain.EventDossierReopened, DossierID: &d.ID, At: now,
			Detail: domain.EventDetail{Changes: []domain.FieldChange{
				{Field: "intent", Before: []byte(`{"rev":1,"goal":"Read input"}`), After: []byte(`{"rev":2,"goal":"Read input"}`)},
				{Field: "reason", After: []byte(`"Handle empty and long inputs"`)},
			}}},
	}
	const exception = "Where the owner's or their supervisor's words after reopening differ from the finding, those words stand."
	const original = "This finding stands until the item is closed again, also when the goal was changed since."
	note := "Empty input may be refused."
	for _, tc := range []struct {
		name   string
		author domain.Principal
		at     time.Time
		want   bool
	}{
		{"supervisor", domain.Principal{ID: d.Owner, Kind: domain.PrincipalL3}, now.Add(time.Minute), true},
		{"owner", domain.Principal{ID: d.Owner, Kind: domain.PrincipalHuman}, now.Add(time.Minute), true},
		{"before reopening", domain.Principal{ID: d.Owner, Kind: domain.PrincipalL3}, now.Add(-time.Minute), false},
		{"at reopening", domain.Principal{ID: d.Owner, Kind: domain.PrincipalL3}, now, false},
		{"another member", domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, now.Add(time.Minute), false},
		{"another supervisor", domain.Principal{ID: "bob", Kind: domain.PrincipalL3}, now.Add(time.Minute), false},
		{"agent", domain.Principal{ID: "run", Kind: domain.PrincipalRun}, now.Add(time.Minute), false},
		{"none", domain.Principal{}, time.Time{}, false},
	} {
		tx.steers = nil
		if !tc.at.IsZero() {
			tx.steers = []domain.Steer{{DossierID: d.ID, Author: tc.author, CreatedAt: tc.at,
				Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: &note}}}
		}
		for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
			brief, err := (&scheduler{}).renderLeaseBrief(t.Context(), tx, &d, domain.Run{Role: role, IntentRev: 2}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			finding, _, _ := strings.Cut(brief, "Goal: ")
			if strings.Contains(finding, original) == tc.want || strings.Contains(finding, exception) != tc.want ||
				strings.Count(brief, exception) > 1 {
				t.Errorf("%s, %s: want exception %v in finding, got %q", tc.name, role, tc.want, finding)
			}
			if got := strings.Contains(ExtractLaterWords(brief), note); got != (tc.author.ID == d.Owner) {
				t.Errorf("%s, %s: note among the owner's later words: %v", tc.name, role, got)
			}
			if tc.want && !strings.Contains(finding, "The rest of the finding stands") {
				t.Errorf("%s, %s: missing remaining obligation", tc.name, role)
			}
			if tc.want && role == domain.RunWorker && !strings.Contains(ExtractWorkerHistory(brief), exception) {
				t.Errorf("%s: resumed worker lost the exception", tc.name)
			}
			if tc.want && role == domain.RunReviewer && !strings.Contains(finding, "settles the parts of the reopened finding that still stand") {
				t.Errorf("%s: reviewer must judge only the parts that still stand", tc.name)
			}
		}
	}
}

// TestReopenFindingOutlivesLaterRevisions gives a reopened item a new, very long goal: the finding
// still stands before it, until the item closes, whatever has landed.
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
		{"after the round landed", domain.DossierDelivered, landed(3), true},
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
		{domain.Run{Role: domain.RunReviewer, TriggerKind: string(domain.TriggerRandomSample)}.Classified(), 0, 0},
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

// TestLaterWordsStandOverTheGoal gives the author and the reviewer what a person said after the goal,
// and tells both that it stands; a blind recheck and an earlier goal get none of it.
func TestLaterWordsStandOverTheGoal(t *testing.T) {
	now := time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)
	tx, d, _, _ := seedBasicFixture(now)
	brief := func(run domain.Run) string {
		t.Helper()
		run.IntentRev = d.Intent.Rev
		text, err := (&scheduler{}).renderLeaseBrief(t.Context(), tx, &d, run, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	goal := func(kind domain.EventKind, minute int, rev int, before, after string) domain.AuditRow {
		return domain.AuditRow{
			EventID: domain.ID(fmt.Sprint("ev-", rev)), Kind: kind, EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID,
			At: now.Add(time.Duration(minute) * time.Minute), Actor: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
			Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "intent",
				Before: fmt.Appendf(nil, `{"rev":%d,"goal":%q}`, rev-1, before), After: fmt.Appendf(nil, `{"rev":%d,"goal":%q}`, rev, after)}}},
		}
	}
	minute := 0
	say := func(id domain.ID, text string) domain.Steer {
		minute++
		return domain.Steer{ID: id, CreatedAt: now.Add(time.Duration(minute) * time.Minute), DossierID: d.ID, Author: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: &text}}
	}
	remark := say("remark", "print to 9")
	remark.Payload.Remark = true
	l2 := say("l2", "print to 11")
	l2.Author = domain.Principal{ID: "l2-run", Kind: domain.PrincipalRun}
	l3 := say("l3", "print in one column")
	l3.Author.Kind = domain.PrincipalL3
	old, words := say("old", "print to 3"), say("new", "print to 7")
	old.CreatedAt, words.CreatedAt = now.Add(-time.Minute), now.Add(time.Minute)
	tx.steers = []domain.Steer{old, words, l3, remark, l2}
	tx.audit = []domain.AuditRow{
		goal(domain.EventIntentRevised, 0, 2, "print", "print to 5"),
		goal(domain.EventIntentRevised, 30, 3, "print to 5", "print to 5"), // only the checks changed
	}
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
		text := brief(domain.Run{Role: role})
		if !strings.Contains(text, laterWordsHead+"- print in one column\n- print to 7\n") || strings.Contains(text, "print to 9") {
			t.Errorf("%s brief: want only the words of the owner and the supervisor after the goal:\n%s", role, text)
		}
		if got := strings.Contains(text, "Info notes (newest first):\n- print to 11\n- print to 3\n"); got != (role == domain.RunWorker) {
			t.Errorf("%s brief has the words of the coordinator and those before the goal: %v", role, got)
		}
	}
	at := func(minute int) time.Time { return now.Add(time.Duration(minute) * time.Minute) }
	reject := func(by domain.ID, kind domain.VerdictProvenance, minute int, reason string) domain.Verdict {
		return domain.Verdict{ID: domain.ID(reason), DossierID: d.ID, IntentRev: d.Intent.Rev, Decision: domain.DecisionReject,
			Provenance: kind, Principal: domain.Principal{ID: by}, Reason: reason, CreatedAt: at(minute)}
	}
	answer := func(by domain.ID, minute int, reason string) domain.AuditRow {
		return domain.AuditRow{Kind: domain.EventAskAnswered, DossierID: &d.ID, At: at(minute), Actor: domain.Principal{ID: by},
			Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: ContinueReasonField, After: fmt.Appendf(nil, "%q", reason)}}}}
	}
	denied := reject(d.Owner, domain.VerdictHumanRelayed, 6, "denied words")
	denied.DeniedAt = &now
	relayed := reject("supervisor", domain.VerdictL3Delegated, 3, "print a total")
	relayed.OnBehalfOf = &d.Owner
	tx.verdicts = []domain.Verdict{relayed, denied, reject(d.Owner, domain.VerdictHuman, -1, "before the goal"),
		reject("somebody", domain.VerdictHuman, 6, "of another member"), reject("reviewer", domain.VerdictAgent, 6, "of the reviewer")}
	goals := tx.audit
	tx.audit = append(slices.Clone(goals), answer(d.Owner, 2, "print a header"), answer("somebody", 6, "of another answer"))
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
		text := brief(domain.Run{Role: role})
		want := laterWordsHead + "- print a total\n- print in one column\n- print a header\n- print to 7\n" + laterWordsTail
		if got := ExtractLaterWords(text); got != want {
			t.Errorf("%s brief: words after the goal = %q, want %q", role, got, want)
		}
	}
	history := ExtractWorkerHistory(brief(domain.Run{Role: domain.RunWorker}))
	if !strings.Contains(history, "- print a total\n") {
		t.Error("a resumed session does not get the words said after the goal")
	}
	if !strings.Contains(history, infoNotesHead+"- print to 11\n- print to 3\n"+infoNotesTail) {
		t.Error("a resumed session does not get the earlier info notes")
	}
	tx.audit = append(slices.Clone(tx.audit), goal(domain.EventIntentRevised, 40, 4, "print to 5", "print to 8"))
	if got := ExtractLaterWords(brief(domain.Run{Role: domain.RunReviewer})); got != "" {
		t.Errorf("a newer goal leaves %q", got)
	}
	tx.verdicts, tx.audit = nil, goals
	for i := range 2 * infoNotesCap {
		tx.steers = append(tx.steers, say(domain.ID(fmt.Sprint("detail-", i)), fmt.Sprint("detail ", i)))
	}
	if text := brief(domain.Run{Role: domain.RunReviewer}); !strings.Contains(text, "- print to 7\n") {
		t.Errorf("later details push the correction out of the brief:\n%s", text)
	}
	tx.steers = append(tx.steers, say("to-reviewer", "For the reviewer: count the lines"))
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
		if got := strings.Contains(brief(domain.Run{Role: role}), "count the lines"); got != (role == domain.RunReviewer) {
			t.Errorf("%s brief has the words to the reviewer: %v", role, got)
		}
	}
	const right = "Where the two differ, the finding is right."
	for actor, want := range map[domain.PrincipalKind]bool{domain.PrincipalHuman: true, domain.PrincipalL3: true, domain.PrincipalKernel: false} {
		reopened := goal(domain.EventDossierReopened, 0, 2, "Deliver", "Deliver")
		reopened.Actor.Kind = actor
		reopened.Detail.Changes = append(reopened.Detail.Changes, domain.FieldChange{Field: "reason", After: []byte(`"round once"`)})
		checks := goal(domain.EventIntentRevised, 1, 3, "Deliver", "Deliver")
		for _, rows := range [][]domain.AuditRow{{reopened}, {reopened, checks}} {
			tx.audit = rows
			for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
				if got := strings.Contains(brief(domain.Run{Role: role}), right); got != want {
					t.Errorf("%s brief, reopened by %s, %d revisions: finding stands over the goal: %v, want %v", role, actor, len(rows), got, want)
				}
			}
		}
		tx.audit = []domain.AuditRow{reopened, goal(domain.EventIntentRevised, 1, 3, "Deliver", "Deliver rounded once")}
		if strings.Contains(brief(domain.Run{Role: domain.RunReviewer}), right) {
			t.Errorf("reopened by %s: the finding stands over a goal written after it", actor)
		}
	}
}

func TestReviewerBriefAsksForChangedFile(t *testing.T) {
	tx, d, _, _ := seedBasicFixture(time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name string
		run  domain.Run
	}{
		{"delivery review", domain.Run{Role: domain.RunReviewer}},
		{"sample review", domain.Run{Role: domain.RunReviewer, TriggerKind: string(domain.TriggerRandomSample)}.Classified()},
	} {
		text, err := (&scheduler{}).renderLeaseBrief(context.Background(), tx, &d, tc.run, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(text, "Name at least one changed file you read in your conclusion.") {
			t.Errorf("%s brief lacks changed-file sentence:\n%s", tc.name, text)
		}
	}
}
