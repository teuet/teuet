package dispatch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestRequiredProbeGatesMerge(t *testing.T) {
	hash := hashHex("delivery")
	d := domain.Dossier{
		ID:          "d1",
		RepoTargets: []domain.RepoTarget{{RepoID: "r1"}},
		Delivery:    &domain.Delivery{IntentRev: 1, ArtifactSHA256: hash},
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{
			Acceptance: []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true}},
		}},
	}
	if !VerifierBeforeMerge(d) {
		t.Fatal("a required probe must dispatch the verifier")
	}
	d2 := d
	d2.RepoTargets = append(append([]domain.RepoTarget{}, d.RepoTargets...), domain.RepoTarget{RepoID: "r2"})
	if !VerifierBeforeMerge(d2) {
		t.Fatal("multi-repo dossiers must dispatch the verifier too")
	}
	if ok, err := MutationAllowsMerge(context.Background(), newFakeTx(), d2); err != nil || ok {
		t.Fatalf("multi-repo merge without probe evidence: allows=%v err=%v", ok, err)
	}
	d.Intent.Acceptance = []domain.Check{{ID: "owner", Kind: domain.CheckHuman, Required: true}}
	d2.Intent.Acceptance = d.Intent.Acceptance
	if VerifierBeforeMerge(d) || !VerifierBeforeMerge(d2) {
		t.Fatal("without a command check only several repositories need the verifier")
	}
	if ok, err := MutationAllowsMerge(context.Background(), newFakeTx(), d2); err != nil || ok {
		t.Fatalf("several repositories without a verifier run: allows=%v err=%v", ok, err)
	}
	d.Intent.Acceptance = []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true}}

	ctx := context.Background()
	record := func(result domain.VerificationResult) *fakeTx {
		tx := newFakeTx()
		tx.probes = []domain.ProbeResult{{ID: "p1", IntentRev: 1, DeliverySHA256: hash, CheckID: "c1", Result: result}}
		tx.audit = []domain.AuditRow{{EntityID: "p1"}}
		return tx
	}
	for _, tc := range []struct {
		name string
		r    *fakeTx
		want bool
	}{
		{"no result", newFakeTx(), false},
		{"fail", record(domain.VerificationFail), false},
		{"pass", record(domain.VerificationPass), true},
	} {
		got, err := MutationAllowsMerge(ctx, tc.r, d)
		if err != nil || got != tc.want {
			t.Fatalf("%s: allows=%v err=%v, want %v", tc.name, got, err, tc.want)
		}
	}
	d.Intent.Acceptance = append(d.Intent.Acceptance, domain.Check{ID: "mutation", Kind: domain.CheckMutation})
	if ok, err := MutationAllowsMerge(ctx, record(domain.VerificationPass), d); err != nil || ok {
		t.Fatalf("optional mutation without a result: allows=%v err=%v", ok, err)
	}
}

// TestSmallDeliveryReview covers the complexity-S reviewer skip conditions in SPEC §4.4:
// review is skipped only for a single-repository <=200-line delivery with a passing required
// fail_on_base check; pending waits for the verifier; missing/failed/inconclusive requires review.
func TestSmallDeliveryReview(t *testing.T) {
	ctx := context.Background()
	tier := domain.ComplexityS
	art := hashHex("delivery")
	makeDossier := func(checks []domain.Check) domain.Dossier {
		return domain.Dossier{
			ID:             "item",
			ComplexityTier: &tier,
			RepoTargets:    []domain.RepoTarget{{RepoID: "repo-1"}},
			Delivery:       &domain.Delivery{IntentRev: 1, ArtifactSHA256: art},
			Intent:         domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Acceptance: checks}},
		}
	}
	statsHistory := func(lines int) []domain.AuditRow {
		stats, _ := json.Marshal([]domain.FileStat{{Path: "login.go", Added: lines}})
		return []domain.AuditRow{
			{Kind: domain.EventRunCompleted, Detail: domain.EventDetail{
				ArtifactHashes: []domain.Hash{art},
				Changes:        []domain.FieldChange{{Field: FileStatsField, After: stats}},
			}},
		}
	}
	itemID := domain.ID("item")
	withProbes := func(results map[domain.ID]domain.VerificationResult) *fakeTx {
		tx := newFakeTx()
		for id, res := range results {
			pid := domain.ID("probe-" + string(id))
			tx.probes = append(tx.probes, domain.ProbeResult{
				ID: pid, DossierID: itemID, IntentRev: 1, DeliverySHA256: art,
				CheckID: id, RunID: "v1", Result: res,
			})
			tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventProbeRecorded, EntityID: pid, DossierID: &itemID})
		}
		return tx
	}
	ended := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	endedVerifier := []domain.Run{{ID: "v1", Role: domain.RunVerifier, IntentRev: 1, EndedAt: &ended}}
	matched := map[domain.ID]bool{"v1": true}

	for _, tc := range []struct {
		name        string
		checks      []domain.Check
		lines       int
		probes      map[domain.ID]domain.VerificationResult
		runs        []domain.Run
		wantSmall   bool
		wantPending bool
		wantReason  string
	}{
		{
			name:       "check true without fail_on_base",
			checks:     []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true}},
			lines:      10,
			probes:     map[domain.ID]domain.VerificationResult{"c1": domain.VerificationPass},
			wantReason: ReasonSmallDeliveryNoFailOnBase,
		},
		{
			name:        "fail_on_base pending before verifier runs",
			checks:      []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}},
			lines:       10,
			wantPending: true,
		},
		{
			name:       "fail_on_base passes",
			checks:     []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}},
			lines:      10,
			probes:     map[domain.ID]domain.VerificationResult{"c1": domain.VerificationPass},
			runs:       endedVerifier,
			wantSmall:  true,
			wantReason: ReasonSmallDeliverySkipsReviewer,
		},
		{
			name:       "fail_on_base fails (passed on base)",
			checks:     []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true, FailOnBase: true}},
			lines:      10,
			probes:     map[domain.ID]domain.VerificationResult{"c1": domain.VerificationFail},
			runs:       endedVerifier,
			wantReason: ReasonSmallDeliveryFailOnBaseUnproven,
		},
		{
			name:       "fail_on_base inconclusive",
			checks:     []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}},
			lines:      10,
			probes:     map[domain.ID]domain.VerificationResult{"c1": domain.VerificationInconclusive},
			runs:       endedVerifier,
			wantReason: ReasonSmallDeliveryFailOnBaseUnproven,
		},
		{
			name:       "fail_on_base missing after verifier ended",
			checks:     []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}},
			lines:      10,
			runs:       endedVerifier,
			wantReason: ReasonSmallDeliveryFailOnBaseUnproven,
		},
		{
			name: "two checks of which one proves it",
			checks: []domain.Check{
				{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true},
				{ID: "c2", Kind: domain.CheckProbe, Spec: "go test -run TestFix", Required: true, FailOnBase: true},
			},
			lines:      10,
			probes:     map[domain.ID]domain.VerificationResult{"c1": domain.VerificationPass, "c2": domain.VerificationPass},
			runs:       endedVerifier,
			wantSmall:  true,
			wantReason: ReasonSmallDeliverySkipsReviewer,
		},
		{
			name:       "more than 200 lines",
			checks:     []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}},
			lines:      SmallDeliveryMaxChangedLines + 1,
			probes:     map[domain.ID]domain.VerificationResult{"c1": domain.VerificationPass},
			runs:       endedVerifier,
			wantReason: ReasonSmallDeliveryOverLineLimit,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			small, pending, reason, err := smallDeliveryReview(ctx, withProbes(tc.probes), makeDossier(tc.checks), statsHistory(tc.lines), tc.runs, matched)
			if err != nil {
				t.Fatalf("smallDeliveryReview: %v", err)
			}
			if small != tc.wantSmall || pending != tc.wantPending || reason != tc.wantReason {
				t.Fatalf("got (small=%v, pending=%v, reason=%q), want (%v, %v, %q)",
					small, pending, reason, tc.wantSmall, tc.wantPending, tc.wantReason)
			}
		})
	}

	t.Run("passing retry after inconclusive does not clear fallback review", func(t *testing.T) {
		checks := []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}}
		tx := newFakeTx()
		tx.probes = []domain.ProbeResult{
			{ID: "p1", DossierID: itemID, IntentRev: 1, DeliverySHA256: art, CheckID: "c1", RunID: "v1", Result: domain.VerificationInconclusive},
			{ID: "p2", DossierID: itemID, IntentRev: 1, DeliverySHA256: art, CheckID: "c1", RunID: "v2", Result: domain.VerificationPass},
		}
		runs := []domain.Run{
			{ID: "v1", Role: domain.RunVerifier, IntentRev: 1, EndedAt: &ended},
			{ID: "v2", Role: domain.RunVerifier, IntentRev: 1, EndedAt: &ended},
		}
		small, pending, reason, err := smallDeliveryReview(ctx, tx, makeDossier(checks), statsHistory(10), runs, map[domain.ID]bool{"v1": true, "v2": true})
		if err != nil {
			t.Fatalf("smallDeliveryReview: %v", err)
		}
		if small || pending || reason != ReasonSmallDeliveryFailOnBaseUnproven {
			t.Fatalf("got (small=%v, pending=%v, reason=%q), want (false, false, %q)", small, pending, reason, ReasonSmallDeliveryFailOnBaseUnproven)
		}
	})

	t.Run("passing retry after empty verifier run does not clear fallback review", func(t *testing.T) {
		checks := []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}}
		tx := newFakeTx()
		tx.probes = []domain.ProbeResult{
			{ID: "p2", DossierID: itemID, IntentRev: 1, DeliverySHA256: art, CheckID: "c1", RunID: "v2", Result: domain.VerificationPass},
		}
		runs := []domain.Run{
			{ID: "v1", Role: domain.RunVerifier, IntentRev: 1, EndedAt: &ended},
			{ID: "v2", Role: domain.RunVerifier, IntentRev: 1, EndedAt: &ended},
		}
		small, pending, reason, err := smallDeliveryReview(ctx, tx, makeDossier(checks), statsHistory(10), runs, map[domain.ID]bool{"v1": true, "v2": true})
		if err != nil {
			t.Fatalf("smallDeliveryReview: %v", err)
		}
		if small || pending || reason != ReasonSmallDeliveryFailOnBaseUnproven {
			t.Fatalf("got (small=%v, pending=%v, reason=%q), want (false, false, %q)", small, pending, reason, ReasonSmallDeliveryFailOnBaseUnproven)
		}
	})
}
