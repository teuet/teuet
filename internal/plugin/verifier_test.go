package plugin

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func TestMutationVerifier(t *testing.T) {
	t.Setenv("PATH", filepath.Join(runtime.GOROOT(), "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOWORK", "off")

	for _, tc := range []struct {
		name, test, command, reason string
		result                      domain.VerificationResult
		reverted, delivered         int
	}{
		{
			name: "changed test needs the fix", test: `if answer() != 2 { t.Fatal("incorrect answer") }`,
			result: domain.VerificationPass, reason: "failed after reverting",
			reverted: 1, delivered: 0,
		},
		{
			name: "changed test passes without the fix", test: "if answer() < 1 { t.Fatal(\"incorrect answer\") }",
			result: domain.VerificationFail, reason: "still pass",
			reverted: 0, delivered: 0,
		},
		{
			name: "no changed tests", result: domain.VerificationFail, reason: "no test changes",
			reverted: -1, delivered: -1,
		},
		{
			name: "revert breaks the build", test: "if withFix() != 2 { t.Fatal(\"incorrect answer\") }",
			result: domain.VerificationInconclusive, reason: "failed to build",
			reverted: 1, delivered: 0,
		},
		{
			name: "setup fails before the assertion", test: `if _, err := os.ReadFile("setup.txt"); err != nil { t.Log("setup requires a file"); t.FailNow() }; if answer() != 2 { t.Fatal("incorrect answer") }`,
			result: domain.VerificationInconclusive, reason: "could not confirm an assertion failure",
			reverted: 1, delivered: 0,
		},
		{
			name: "unrelated test fails", test: "if answer() < 1 { t.Fatal(\"incorrect answer\") }",
			command: "go test -run '^TestExisting$' ./pkg/...", result: domain.VerificationInconclusive,
			reason: "could not confirm an assertion failure confined to changed Go tests", reverted: 1, delivered: 0,
		},
		{
			name: "delivered test fails too", test: "if answer() != 3 { t.Fatal(\"incorrect answer\") }",
			result: domain.VerificationInconclusive, reason: "flaky tests", reverted: 1, delivered: 1,
		},
		{
			name: "delivered test is skipped", test: "if answer() == 2 { t.Skip(\"skip\") }; t.Fatal(\"incorrect answer\")",
			result: domain.VerificationInconclusive, reason: "skipped tests", reverted: 1, delivered: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, casRoot := t.TempDir(), t.TempDir()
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
			if err := os.Mkdir(filepath.Join(repo, "pkg"), 0o700); err != nil {
				t.Fatal(err)
			}
			write("go.mod", "module example.invalid/mutation\n\ngo 1.24\n")
			write("pkg/answer.go", "package fixture\nfunc answer() int { return 1 }\n")
			write("pkg/existing_test.go", `package fixture
import "testing"
func TestExisting(t *testing.T) {
	if answer() != 2 { t.Fatal("existing assertion") }
}
`)
			write("obsolete.txt", "original content")
			base := commit("base")
			git("checkout", "-b", "fleet/mutation/fixture")
			write("pkg/answer.go", "package fixture\nfunc answer() int { return 2 }\n")
			write("pkg/new.go", "package fixture\nfunc withFix() int { return 2 }\n")
			imports := `"testing"`
			if strings.Contains(tc.test, "os.ReadFile") {
				write("pkg/setup.txt", "setup file")
				imports = "(\n\t\"os\"\n\t\"testing\"\n)"
			}
			git("rm", "--", "obsolete.txt")
			delivery := commit("fix")
			if tc.test != "" {
				write("pkg/answer_test.go", "package fixture\nimport "+imports+"\nfunc TestAnswer(t *testing.T) { "+tc.test+" }\n")
				delivery = commit("regression test")
			}
			artifact, err := PutCommit(casRoot, delivery)
			if err != nil {
				t.Fatal(err)
			}
			command := tc.command
			if command == "" {
				command = "go test -run '^TestAnswer$' ./pkg/..."
			}
			result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
				Check:          domain.Check{Kind: domain.CheckMutation, Spec: `{"command":"` + command + `","assertion":"incorrect answer"}`},
				DeliverySHA256: artifact.SHA256, Worktree: repo, BaseOID: base,
			})
			if err != nil || len(result.Evidence) != 1 {
				t.Fatalf("verify result %+v, error %v", result, err)
			}
			raw := readVerifierBody(t, casRoot, result.Evidence[0].SHA256)
			var receipt verifyEvidenceEnvelope
			if err := json.Unmarshal(raw, &receipt); err != nil {
				t.Fatal(err)
			}
			e := receipt.Mutation
			if result.Result != tc.result || receipt.Result != tc.result || e == nil ||
				!strings.Contains(e.Reason, tc.reason) || e.Base != base || e.Delivery != delivery {
				t.Fatalf("unexpected mutation receipt %s", raw)
			}
			if tc.result == domain.VerificationInconclusive && e.FailureClass != domain.FailureEnvironment {
				t.Fatalf("unexpected failure class %q", e.FailureClass)
			}
			if tc.reverted == -1 {
				if e.Reverted != nil || e.Delivered != nil {
					t.Fatalf("test commands ran without a mutation candidate: %s", raw)
				}
			} else if e.Reverted == nil || e.Reverted.ExitCode != tc.reverted || e.Delivered == nil ||
				e.Delivered.ExitCode != tc.delivered || !strings.Contains(e.RevertDiff, "pkg/answer.go") ||
				!strings.Contains(e.RevertDiff, "pkg/new.go") || !strings.Contains(e.RevertDiff, "obsolete.txt") ||
				strings.Contains(e.RevertDiff, "pkg/answer_test.go") {
				t.Fatalf("unexpected command or diff evidence %s", raw)
			}
			if git("rev-parse", "HEAD") != delivery || git("status", "--porcelain") != "" ||
				strings.Count(git("worktree", "list", "--porcelain"), "worktree ") != 1 || git("rev-parse", "main") != base {
				t.Fatal("mutation touched the source worktree or its refs, or left a scratch checkout")
			}
		})
	}
}

func TestCommandVerifierRedactsJSONCredentialOutput(t *testing.T) {
	root := t.TempDir()
	value := strings.Repeat("sample", 3)
	ordinary := `{"token_report":{"input_tokens":4},"password":"Password"}`
	spec := `printf '%s\n' 'started' '{"password":"` + value + `"}' '` + ordinary + `'`
	result, err := NewCommandVerifier(root).Verify(t.Context(), VerifyRequest{
		Check: domain.Check{ID: "suite", Kind: domain.CheckProbe, Spec: spec, Required: true},
	})
	if err != nil || result.Result != domain.VerificationPass || len(result.Evidence) != 1 {
		t.Fatalf("verify result = %s, evidence count = %d, err = %v", result.Result, len(result.Evidence), err)
	}
	art := result.Evidence[0]
	raw := readVerifierBody(t, root, art.SHA256)
	receipt := verifyEvidenceEnvelope{commandEvidence: &commandEvidence{}}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatalf("stored evidence is invalid JSON: %v", err)
	}
	want := "started\n" + `{"password":"[REDACTED_CREDENTIAL]"}` + "\n" + ordinary + "\n"
	if art.SecretScan != domain.ScanRedacted || strings.Contains(string(raw), value) ||
		receipt.Stdout != want {
		t.Fatalf("stored verifier evidence has scan %s or unexpected output", art.SecretScan)
	}
	store, err := cas.NewLocal(cas.LocalConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(t.Context(), art); err != nil {
		t.Fatal(err)
	}
}

func TestCommandVerifierRedactsPathsInReceipt(t *testing.T) {
	root := t.TempDir()
	store, err := cas.NewLocal(cas.LocalConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/tmp/teuet-check/worktree", "/home/alice/worktree"} {
		t.Run(path, func(t *testing.T) {
			spec := `printf 'checked %s successfully\n' '` + path + `'`
			result, err := NewCommandVerifier(root).Verify(t.Context(), VerifyRequest{
				Check: domain.Check{ID: "suite", Kind: domain.CheckProbe, Spec: spec, Required: true},
			})
			if err != nil || result.Result != domain.VerificationPass || len(result.Evidence) != 1 {
				t.Fatalf("verify result = %s, evidence count = %d, err = %v", result.Result, len(result.Evidence), err)
			}
			art := result.Evidence[0]
			if err := store.Verify(t.Context(), art); err != nil {
				t.Fatal(err)
			}
			receipt := verifyEvidenceEnvelope{commandEvidence: &commandEvidence{}}
			if err := json.Unmarshal(readVerifierBody(t, root, art.SHA256), &receipt); err != nil {
				t.Fatal(err)
			}
			if art.SecretScan != domain.ScanRedacted || receipt.CheckSpec != strings.ReplaceAll(spec, path, "[REDACTED_PATH]") ||
				receipt.Stdout != "checked [REDACTED_PATH] successfully\n" {
				t.Fatal("receipt did not preserve the command and output with paths redacted")
			}
		})
	}
}

func readVerifierBody(t *testing.T, root string, hash domain.Hash) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, string(hash)))
	if err != nil {
		t.Fatal(err)
	}
	prefix, _ := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, nil)
	body, ok := bytes.CutPrefix(raw, prefix)
	if !ok {
		t.Fatal("verifier evidence is missing its CAS envelope")
	}
	return body
}
