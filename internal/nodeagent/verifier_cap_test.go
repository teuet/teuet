package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// verifierRunPull builds a canned lease for a bare verifier run (no worktree, no
// repo) with one trivial required probe: enough to drive executeVerifierRun without
// any Git fixture, since the fake plugin.Verifier never looks at the worktree.
func verifierRunPull(t *testing.T, id domain.ID) kernel.PullLeaseResult {
	t.Helper()
	brief, err := json.Marshal(map[string]any{
		"checks": []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: id, Role: domain.RunVerifier, DossierID: ptr(domain.ID("d-" + string(id))), IntentRev: 1, LeaseEpoch: 1}
	return kernel.PullLeaseResult{Leased: true, Run: &run, Brief: string(brief)}
}

// brokenBaseVerifier reports the same skipped packages on every check, out of order.
type brokenBaseVerifier struct{ packages []string }

func (v brokenBaseVerifier) Verify(context.Context, plugin.VerifyRequest) (plugin.VerifyResult, error) {
	return plugin.VerifyResult{Result: domain.VerificationPass, BrokenOnBase: v.packages}, nil
}

func TestReceiptCarriesPackagesBrokenOnBase(t *testing.T) {
	var many []string
	for i := 29; i >= 0; i-- {
		many = append(many, fmt.Sprintf("example.invalid/alice/p%02d", i))
	}
	for name, tc := range map[string]struct{ reported, want []string }{
		"none":       {nil, nil},
		"sorted":     {[]string{"example.invalid/bob", "example.invalid/alice", "example.invalid/bob"}, []string{"example.invalid/alice", "example.invalid/bob"}},
		"at most 20": {many, slices.Sorted(slices.Values(many))[:domain.MaxPackagesBrokenOnBase]},
	} {
		t.Run(name, func(t *testing.T) {
			pull := verifierRunPull(t, "v-alice")
			ag := New(Config{NodeID: "node-1"}, &fakeKernelClient{}, nil, nil, nil, nil, brokenBaseVerifier{tc.reported}, fixedClock{baseTime}).(*agent)
			receipt := ag.executeVerifierRun(t.Context(), *pull.Run, pull.Brief, nil)
			if receipt.Outcome != domain.RunSucceeded || !slices.Equal(receipt.PackagesBrokenOnBase, tc.want) {
				t.Fatalf("outcome %v packages %v, want %v", receipt.Outcome, receipt.PackagesBrokenOnBase, tc.want)
			}
		})
	}
}
