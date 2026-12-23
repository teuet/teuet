package dispatch

import (
	"context"
	"encoding/json"
	"testing"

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
}

// TestSmallDeliveryCountsRepeatedEntries: a manifest that repeats an entry is as large as the
// deliveries its entries come from.
func TestSmallDeliveryCountsRepeatedEntries(t *testing.T) {
	tier := domain.ComplexityS
	d := domain.Dossier{ID: "item", ComplexityTier: &tier, RepoTargets: []domain.RepoTarget{{RepoID: "a"}, {RepoID: "b"}}, Delivery: &domain.Delivery{ArtifactSHA256: "second"}}
	d.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Required: true, Spec: "true"}}
	delivery := func(artifact, a, b domain.Hash, lines int) []domain.AuditRow {
		repos, _ := json.Marshal([]domain.RepositoryDelivery{{RepoID: "a", CommitSHA256: a}, {RepoID: "b", CommitSHA256: b}})
		stats, _ := json.Marshal([]domain.FileStat{{Path: "x", Added: lines}})
		return []domain.AuditRow{
			{Kind: domain.EventRunCompleted, Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{artifact}, Changes: []domain.FieldChange{
				{Field: RepoDeliveriesField, After: repos}, {Field: FileStatsField, After: stats}}}},
			{Kind: domain.EventDossierStateChanged, Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{artifact}}},
		}
	}
	for _, tc := range []struct {
		name  string
		first domain.Hash // the entry of a in the first delivery
		want  bool
	}{{"repeated", "a1", false}, {"both new", "a0", true}} {
		history := append(delivery("first", tc.first, "b1", SmallDeliveryMaxChangedLines), delivery("second", "a1", "b2", 1)...)
		if got, err := smallDeliverySkipsReviewer(d, history); err != nil || got != tc.want {
			t.Errorf("%s: small = %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
