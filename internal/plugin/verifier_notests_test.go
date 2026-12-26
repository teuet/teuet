package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// flatCommandReceipt reads the default branch's commandEvidence, which the envelope embeds
// anonymously: encoding/json cannot unmarshal into an embedded unexported struct pointer, but
// its fields are flattened to the envelope's top level on the wire, so a plain struct reads them.
type flatCommandReceipt struct {
	Result       domain.VerificationResult `json:"result"`
	ExitCode     int                       `json:"exit_code"`
	FailureClass domain.FailureClass       `json:"failure_class,omitempty"`
}

func readFlatCommandReceipt(t *testing.T, casRoot string, hash domain.Hash) flatCommandReceipt {
	t.Helper()
	raw := readVerifierBody(t, casRoot, hash)
	var receipt flatCommandReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

// setupNoTestsModule builds a tiny Go module with two packages, each holding a single
// passing test, so a probe's own -run filter can be checked against a multi-package run.
func setupNoTestsModule(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module notests\n\ngo 1.21\n")
	write("a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")
	write("b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n")
	return repo
}

// TestCommandVerifierProbeSelectingNoTestsIsNotPass covers a plain command probe (the
// Verify default branch) whose "go test" run exits 0 but every package reports "[no tests
// to run]": a -run filter that matches nothing proves nothing and must not count as Pass.
func TestCommandVerifierProbeSelectingNoTestsIsNotPass(t *testing.T) {
	repo := setupNoTestsModule(t)
	casRoot := t.TempDir()

	t.Run("text", func(t *testing.T) { checkNoTestsProbe(t, repo, casRoot, "") })
	t.Run("json", func(t *testing.T) { checkNoTestsProbe(t, repo, casRoot, "-json ") })
}

func checkNoTestsProbe(t *testing.T, repo, casRoot, flags string) {
	t.Helper()
	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `go test ` + flags + `./... -run '^TestDoesNotExist$'`},
		Worktree: repo,
	})
	if err != nil || result.Result != domain.VerificationInconclusive || len(result.Evidence) != 1 {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFlatCommandReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailureClass != domain.FailureVerificationDefect {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
}

// TestCommandVerifierRunFilterAcrossPackagesStillPasses covers the same default branch when
// a -run filter matches a real test in one package and nothing in another: at least one
// package actually ran a test, so the probe still passes.
func TestCommandVerifierRunFilterAcrossPackagesStillPasses(t *testing.T) {
	repo := setupNoTestsModule(t)
	casRoot := t.TempDir()

	t.Run("text", func(t *testing.T) { checkMixedTestsProbe(t, repo, casRoot, "") })
	t.Run("json", func(t *testing.T) { checkMixedTestsProbe(t, repo, casRoot, "-json ") })
}

func checkMixedTestsProbe(t *testing.T, repo, casRoot, flags string) {
	t.Helper()
	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `go test ` + flags + `./... -run '^TestA$'`},
		Worktree: repo,
	})
	if err != nil || result.Result != domain.VerificationPass || len(result.Evidence) != 1 {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFlatCommandReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailureClass != "" {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
}

// TestVerifyFailOnBaseDeliveryNoTestsToRunIsNotPass covers the fail_on_base delivery leg: the
// overlaid test fails to build on base (classified compile), but the probe's own -run filter
// is stale and matches nothing on the delivery checkout either, so delivery exits 0 having
// selected no tests. That must not count as a passing delivery leg.
func TestVerifyFailOnBaseDeliveryNoTestsToRunIsNotPass(t *testing.T) {
	repo, base, _ := setupFailOnBaseOverlayRepo(t,
		"package m\n\nfunc Answer() int { return 1 }\n",
		"package m\n\nfunc Answer42() int { return 42 }\n",
		"package m\n\nimport \"testing\"\n\nfunc TestAnswer(t *testing.T) {\n\tif Answer42() != 42 {\n\t\tt.Fatal(\"wrong answer\")\n\t}\n}\n",
	)
	casRoot := t.TempDir()

	result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `go test -json ./... -run '^TestWrongName$'`, FailOnBase: true},
		Worktree: repo, BaseOID: base,
	})
	if err != nil || result.Result != domain.VerificationInconclusive || len(result.Evidence) != 1 {
		t.Fatalf("verify result %+v, error %v", result, err)
	}
	receipt := readFailOnBaseReceipt(t, casRoot, result.Evidence[0].SHA256)
	if receipt.FailOnBase == nil || receipt.FailOnBase.Classification != "compile" ||
		receipt.FailOnBase.Base == nil || receipt.FailOnBase.Base.ExitCode == 0 ||
		receipt.FailOnBase.Delivery == nil || receipt.FailOnBase.Delivery.ExitCode != 0 ||
		receipt.FailOnBase.Delivery.FailureClass != domain.FailureVerificationDefect {
		t.Fatalf("unexpected receipt %+v", receipt)
	}
}
