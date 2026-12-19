package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// setupFailOnBaseRepo creates a two-commit repo: base lacks fixed.txt, delivery adds it.
// When baseAlreadyFixed is true, the base commit also carries fixed.txt, so the probe
// would pass on base too (the audit scenario this check exists to catch).
func setupFailOnBaseRepo(t *testing.T, baseAlreadyFixed bool) (repo, base, delivery string) {
	t.Helper()
	repo = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := merge.RunGit(t.Context(), repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(message string) string {
		git("add", "-A")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", message)
		return git("rev-parse", "HEAD")
	}
	git("init", "-b", "main")
	write("README.md", "base\n")
	if baseAlreadyFixed {
		write("fixed.txt", "fixed\n")
	}
	base = commit("base")
	write("README.md", "delivery\n")
	write("fixed.txt", "fixed\n")
	delivery = commit("delivery")
	return repo, base, delivery
}

func TestFailOnBaseVerifier(t *testing.T) {
	const probe = `test -f fixed.txt`

	t.Run("base red delivery green passes", func(t *testing.T) {
		repo, base, delivery := setupFailOnBaseRepo(t, false)
		casRoot := t.TempDir()

		result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
			Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: probe, FailOnBase: true},
			Worktree: repo, BaseOID: base,
		})
		if err != nil || result.Result != domain.VerificationPass || len(result.Evidence) != 1 {
			t.Fatalf("verify result %+v, error %v", result, err)
		}
		receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
		if receipt.Result != domain.VerificationPass || receipt.FailOnBase == nil ||
			receipt.FailOnBase.Base == nil || receipt.FailOnBase.Base.ExitCode == 0 ||
			receipt.FailOnBase.Delivery == nil || receipt.FailOnBase.Delivery.ExitCode != 0 {
			t.Fatalf("unexpected receipt %+v", receipt)
		}
		if git := gitHelper(t, repo); git("rev-parse", "HEAD") != delivery || git("status", "--porcelain") != "" ||
			strings.Count(git("worktree", "list", "--porcelain"), "worktree ") != 1 {
			t.Fatal("fail_on_base touched the source worktree or left a scratch checkout")
		}
	})

	t.Run("base already green fails with reason", func(t *testing.T) {
		repo, base, _ := setupFailOnBaseRepo(t, true)
		casRoot := t.TempDir()

		result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
			Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: probe, FailOnBase: true},
			Worktree: repo, BaseOID: base,
		})
		if err != nil || result.Result != domain.VerificationFail {
			t.Fatalf("verify result %+v, error %v", result, err)
		}
		receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
		if receipt.FailOnBase == nil || !strings.Contains(receipt.FailOnBase.Reason, "passes on base") ||
			receipt.FailOnBase.Base == nil || receipt.FailOnBase.Base.ExitCode != 0 {
			t.Fatalf("unexpected receipt %+v", receipt)
		}
	})

	t.Run("base unavailable runs only the delivery leg", func(t *testing.T) {
		// Post-merge, with no recorded base: the base leg already ran before the merge that
		// published this artifact, so only the delivery leg runs here and its result alone
		// decides the check (SPEC §3.4, K7).
		repo, _, delivery := setupFailOnBaseRepo(t, false)
		casRoot := t.TempDir()

		result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
			Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: probe, FailOnBase: true},
			Worktree: repo, // BaseOID intentionally empty: no recorded merge base
		})
		if err != nil || result.Result != domain.VerificationPass {
			t.Fatalf("verify result %+v, error %v", result, err)
		}
		receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
		if receipt.FailOnBase == nil || receipt.FailOnBase.Reason == "" ||
			receipt.FailOnBase.Base != nil || receipt.FailOnBase.Delivery == nil || receipt.FailOnBase.Delivery.ExitCode != 0 {
			t.Fatalf("unexpected receipt %+v", receipt)
		}
		if git := gitHelper(t, repo); git("rev-parse", "HEAD") != delivery {
			t.Fatal("fail_on_base moved the source worktree")
		}
	})

	t.Run("base unavailable and delivery fails is a plain fail", func(t *testing.T) {
		repo, base, _ := setupFailOnBaseRepo(t, false)
		casRoot := t.TempDir()
		// Reset to the base commit: fixed.txt is absent, so the delivery leg itself fails.
		gitHelper(t, repo)("reset", "--hard", base)

		result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
			Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: probe, FailOnBase: true},
			Worktree: repo, // BaseOID intentionally empty: no recorded merge base
		})
		if err != nil || result.Result != domain.VerificationFail {
			t.Fatalf("verify result %+v, error %v", result, err)
		}
		receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
		if receipt.FailOnBase == nil || receipt.FailOnBase.Reason == "" ||
			receipt.FailOnBase.Base != nil || receipt.FailOnBase.Delivery == nil || receipt.FailOnBase.Delivery.ExitCode == 0 {
			t.Fatalf("unexpected receipt %+v", receipt)
		}
	})

	t.Run("field rejected on non-probe kind", func(t *testing.T) {
		repo, base, _ := setupFailOnBaseRepo(t, false)
		casRoot := t.TempDir()

		_, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
			Check:    domain.Check{Kind: domain.CheckMutation, Required: true, Spec: `{"command":"true","assertion":"x"}`, FailOnBase: true},
			Worktree: repo, BaseOID: base,
		})
		if err == nil {
			t.Fatal("expected fail_on_base on a mutation check to be rejected")
		}
	})
}

func gitHelper(t *testing.T, dir string) func(args ...string) string {
	t.Helper()
	return func(args ...string) string {
		t.Helper()
		out, err := merge.RunGit(t.Context(), dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
}

func readFailOnBaseReceipt(t *testing.T, casRoot string, hash domain.Hash) verifyEvidenceEnvelope {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(casRoot, string(hash)))
	if err != nil {
		t.Fatal(err)
	}
	var receipt verifyEvidenceEnvelope
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}
