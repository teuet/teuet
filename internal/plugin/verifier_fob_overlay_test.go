package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// setupFailOnBaseOverlayRepo builds a tiny Go module with a base commit and a delivery commit
// that adds pkg_test.go (always a new test file, the common case this check must handle) plus
// whatever source change the scenario needs.
func setupFailOnBaseOverlayRepo(t *testing.T, baseSource, deliverySource, testFile string) (repo, base, delivery string) {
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
	write("go.mod", "module m\n\ngo 1.21\n")
	write("pkg.go", baseSource)
	base = commit("base")
	write("pkg.go", deliverySource)
	write("pkg_test.go", testFile)
	delivery = commit("delivery")
	return repo, base, delivery
}

// TestFailOnBaseOverlaysDeliveryTests covers a new test file in the delivery whose assertion
// fails on base once overlaid (the code behaves differently, but it still compiles): the base
// leg must run the test, fail on the assertion, and classify as test_fail.
func TestFailOnBaseOverlaysDeliveryTests(t *testing.T) {
	repo, base, delivery := setupFailOnBaseOverlayRepo(t,
		"package m\n\nfunc Answer() int { return 1 }\n",
		"package m\n\nfunc Answer() int { return 42 }\n",
		"package m\n\nimport \"testing\"\n\nfunc TestAnswer(t *testing.T) {\n\tif Answer() != 42 {\n\t\tt.Fatal(\"wrong answer\")\n\t}\n}\n",
	)
	casRoot := t.TempDir()

	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `go test ./... -run '^TestAnswer$' -v`, FailOnBase: true},
		Worktree: repo, BaseOID: base,
	})
	if err != nil || result.Result != domain.VerificationPass || len(result.Evidence) != 1 {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailOnBase == nil || receipt.FailOnBase.Classification != "test_fail" ||
		receipt.FailOnBase.Base == nil || receipt.FailOnBase.Base.ExitCode == 0 ||
		receipt.FailOnBase.Delivery == nil || receipt.FailOnBase.Delivery.ExitCode != 0 {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
	if git := gitHelper(t, repo); git("rev-parse", "HEAD") != delivery {
		t.Fatal("fail_on_base moved the source worktree")
	}
}

// TestFailOnBaseCompileFailureCountsAsBaseFail covers a new test file that references a symbol
// only the delivery adds: overlaid onto base, the test fails to build because the feature is
// absent. That must still count as a base failure, classified compile, not a false "passes on
// base" or an inconclusive "no tests to run".
func TestFailOnBaseCompileFailureCountsAsBaseFail(t *testing.T) {
	repo, base, delivery := setupFailOnBaseOverlayRepo(t,
		"package m\n\nfunc Answer() int { return 1 }\n",
		"package m\n\nfunc Answer() int { return 1 }\n\nfunc NewFeature() int { return 42 }\n",
		"package m\n\nimport \"testing\"\n\nfunc TestNewFeature(t *testing.T) {\n\tif NewFeature() != 42 {\n\t\tt.Fatal(\"wrong\")\n\t}\n}\n",
	)
	casRoot := t.TempDir()

	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `go test ./... -run '^TestNewFeature$' -v`, FailOnBase: true},
		Worktree: repo, BaseOID: base,
	})
	if err != nil || result.Result != domain.VerificationPass || len(result.Evidence) != 1 {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailOnBase == nil || receipt.FailOnBase.Classification != "compile" ||
		receipt.FailOnBase.Base == nil || receipt.FailOnBase.Base.ExitCode == 0 ||
		receipt.FailOnBase.Delivery == nil || receipt.FailOnBase.Delivery.ExitCode != 0 {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
	if git := gitHelper(t, repo); git("rev-parse", "HEAD") != delivery {
		t.Fatal("fail_on_base moved the source worktree")
	}
}

// TestFailOnBaseNoTestsToRunIsInconclusive covers a probe whose own -run selector matches no
// test even after the overlay: that is inconclusive, not a base failure, since no test ran to
// prove or disprove anything.
func TestFailOnBaseNoTestsToRunIsInconclusive(t *testing.T) {
	repo, base, _ := setupFailOnBaseOverlayRepo(t,
		"package m\n\nfunc Answer() int { return 1 }\n",
		"package m\n\nfunc Answer() int { return 1 }\n",
		"package m\n\nimport \"testing\"\n\nfunc TestAnswer(t *testing.T) {\n\tif Answer() != 1 {\n\t\tt.Fatal(\"wrong answer\")\n\t}\n}\n",
	)
	casRoot := t.TempDir()

	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `go test ./... -run '^TestDoesNotExist$' -v`, FailOnBase: true},
		Worktree: repo, BaseOID: base,
	})
	if err != nil || result.Result != domain.VerificationInconclusive {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailOnBase == nil || receipt.FailOnBase.Reason == "" || receipt.FailOnBase.Classification != "" ||
		receipt.FailOnBase.Delivery != nil {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
}
