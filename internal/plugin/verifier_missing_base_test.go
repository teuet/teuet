package plugin

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestFailOnBaseMissingBaseIsInconclusive(t *testing.T) {
	repo, _, _ := setupFailOnBaseRepo(t, false)
	casRoot := t.TempDir()

	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `test -f fixed.txt`, FailOnBase: true},
		Worktree: repo, // BaseOID intentionally empty
	})
	if err != nil || result.Result != domain.VerificationInconclusive {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailOnBase == nil || receipt.FailOnBase.Reason == "" ||
		receipt.FailOnBase.Base != nil || receipt.FailOnBase.Delivery != nil {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
}
