package dispatch

import (
	"context"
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
