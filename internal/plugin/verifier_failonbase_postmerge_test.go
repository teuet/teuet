package plugin

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// Post-merge runs carry no recorded base ref unless renderLeaseBrief found the merge's
// pre-publish target tip. Guessing the delivery's first parent is wrong for a multi-commit
// delivery replayed onto the target: HEAD^1 can still be one of the delivery's own commits,
// which would make the probe falsely pass "on base". So a missing base runs only the delivery
// leg instead of guessing a parent: the base leg already ran, on this same artifact, before the
// merge that published it (SPEC §3.4, K7).
func TestFailOnBasePostMergeMissingBaseIsInconclusive(t *testing.T) {
	repo, _, _ := setupFailOnBaseRepo(t, false)
	casRoot := t.TempDir()

	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `test -f fixed.txt`, FailOnBase: true},
		Worktree: repo, // BaseOID intentionally empty: no recorded merge base
	})
	if err != nil || result.Result != domain.VerificationPass {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailOnBase == nil || receipt.FailOnBase.Reason == "" ||
		receipt.FailOnBase.Base != nil || receipt.FailOnBase.Delivery == nil {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
}
