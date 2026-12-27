package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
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

	repo, casRoot := t.TempDir(), t.TempDir()
	git := func(t *testing.T, args ...string) string {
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
		git(t, "add", "-A")
		git(t, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", message)
		return git(t, "rev-parse", "HEAD")
	}
	git(t, "init", "-b", "main")
	write("go.mod", "module example.invalid/mutation\n\ngo 1.24\n")
	write("answer.go", "package fixture\nfunc answer() int { return 1 }\n")
	write("existing_test.go", `package fixture
import "testing"
func TestExisting(t *testing.T) {
	if answer() != 2 { t.Fatal("incorrect answer") }
}
`)
	write("obsolete.txt", "original content")
	base := commit("base")

	git(t, "checkout", "-b", "fleet/mutation/fixture")
	write("answer.go", "package fixture\nfunc answer() int { return 2 }\n")
	write("new.go", "package fixture\nfunc withFix() int { return 2 }\n")
	git(t, "rm", "--", "obsolete.txt")
	fix := commit("fix")

	write("answer_test.go", `package fixture
import "testing"
func TestAnswer(t *testing.T) {
	if answer() != 2 { t.Fatal("incorrect answer") }
}
`)
	withTests := commit("regression tests")

	write("build_test.go", `package fixture
import "testing"
func TestBuild(t *testing.T) {
	if withFix() != 2 { t.Fatal("incorrect answer") }
}
`)
	withBuildTest := commit("test depends on new function")

	// Keep real go test for the two cases that prove Go toolchain integration
	// (end-to-end pass with -fullpath/-json and compile failure on revert); emit
	// go test -json directly for the remaining verdict cases so the suite does not
	// compile and link a test binary for every verdict branch.
	const pkg = "example.invalid/mutation"
	jsonEvent := func(action, test, output string) string {
		if output != "" {
			return `{"Action":"` + action + `","Package":"` + pkg + `","Test":"` + test + `","Output":"` + output + `\n"}`
		}
		if test != "" {
			return `{"Action":"` + action + `","Package":"` + pkg + `","Test":"` + test + `"}`
		}
		return `{"Action":"` + action + `","Package":"` + pkg + `"}`
	}
	fakeGoTest := func(revertedLines, deliveredLines []string, revertedExit, deliveredExit int) string {
		emit := func(lines []string, code int) string {
			var b strings.Builder
			b.WriteString("printf '%s\\n'")
			for _, line := range lines {
				escaped := strings.ReplaceAll(line, `\`, `\\`)
				escaped = strings.ReplaceAll(escaped, `"`, `\"`)
				b.WriteString(` "` + escaped + `"`)
			}
			fmt.Fprintf(&b, "; exit %d", code)
			return b.String()
		}
		return `dir=$(pwd -W 2>/dev/null || pwd -P); if [ -f new.go ]; then ` +
			emit(deliveredLines, deliveredExit) + `; else ` + emit(revertedLines, revertedExit) + `; fi`
	}

	for _, tc := range []struct {
		name, command, delivery, reason string
		result                          domain.VerificationResult
		reverted, delivered             int
	}{
		{
			name: "changed test needs the fix", command: "go test -vet=off -run '^TestAnswer$' .", delivery: withTests,
			result: domain.VerificationPass, reason: "failed after reverting",
			reverted: 1, delivered: 0,
		},
		{
			name: "changed test passes without the fix", delivery: withTests,
			command: fakeGoTest(
				[]string{jsonEvent("pass", "TestAlwaysPasses", ""), jsonEvent("pass", "", "")},
				[]string{jsonEvent("pass", "TestAlwaysPasses", ""), jsonEvent("pass", "", "")},
				0, 0,
			),
			result: domain.VerificationFail, reason: "still pass",
			reverted: 0, delivered: 0,
		},
		{
			name: "no changed tests", command: "go test -vet=off -run '^TestExisting$' .", delivery: fix,
			result: domain.VerificationFail, reason: "no test changes",
			reverted: -1, delivered: -1,
		},
		{
			name: "revert breaks the build", command: "go test -vet=off -run '^TestBuild$' .", delivery: withBuildTest,
			result: domain.VerificationInconclusive, reason: "failed to build",
			reverted: 1, delivered: 0,
		},
		{
			name: "setup fails before the assertion", delivery: withTests,
			command: fakeGoTest(
				[]string{
					jsonEvent("output", "TestSetup", "    $dir/answer_test.go:1: setup is incomplete"),
					jsonEvent("fail", "TestSetup", ""),
					jsonEvent("fail", "", ""),
				},
				[]string{jsonEvent("pass", "TestSetup", ""), jsonEvent("pass", "", "")},
				1, 0,
			),
			result: domain.VerificationInconclusive, reason: "could not confirm an assertion failure",
			reverted: 1, delivered: 0,
		},
		{
			name: "unrelated test fails", delivery: withTests,
			command: fakeGoTest(
				[]string{
					jsonEvent("output", "TestExisting", "    $dir/existing_test.go:1: incorrect answer"),
					jsonEvent("fail", "TestExisting", ""),
					jsonEvent("fail", "", ""),
				},
				[]string{jsonEvent("pass", "TestExisting", ""), jsonEvent("pass", "", "")},
				1, 0,
			),
			result: domain.VerificationInconclusive,
			reason: "could not confirm an assertion failure confined to changed Go tests", reverted: 1, delivered: 0,
		},
		{
			name: "delivered test fails too", delivery: withTests,
			command: fakeGoTest(
				[]string{
					jsonEvent("output", "TestAlwaysFails", "    $dir/answer_test.go:1: incorrect answer"),
					jsonEvent("fail", "TestAlwaysFails", ""),
					jsonEvent("fail", "", ""),
				},
				[]string{
					jsonEvent("output", "TestAlwaysFails", "    $dir/answer_test.go:1: incorrect answer"),
					jsonEvent("fail", "TestAlwaysFails", ""),
					jsonEvent("fail", "", ""),
				},
				1, 1,
			),
			result: domain.VerificationInconclusive, reason: "flaky tests",
			reverted: 1, delivered: 1,
		},
		{
			name: "delivered test is skipped", delivery: withTests,
			command: fakeGoTest(
				[]string{
					jsonEvent("output", "TestSkippedOnDelivery", "    $dir/answer_test.go:1: incorrect answer"),
					jsonEvent("fail", "TestSkippedOnDelivery", ""),
					jsonEvent("fail", "", ""),
				},
				[]string{jsonEvent("skip", "TestSkippedOnDelivery", ""), jsonEvent("pass", "", "")},
				1, 0,
			),
			result: domain.VerificationInconclusive, reason: "skipped tests",
			reverted: 1, delivered: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delivery := tc.delivery
			git(t, "reset", "--hard", delivery)
			artifact, err := PutCommit(casRoot, delivery)
			if err != nil {
				t.Fatal(err)
			}
			spec, err := json.Marshal(MutationSpec{Command: tc.command, Assertion: "incorrect answer"})
			if err != nil {
				t.Fatal(err)
			}

			result, err := NewCommandVerifier(casRoot).Verify(t.Context(), VerifyRequest{
				Check:          domain.Check{Kind: domain.CheckMutation, Spec: string(spec)},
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
				e.Delivered.ExitCode != tc.delivered || !strings.Contains(e.RevertDiff, "answer.go") ||
				!strings.Contains(e.RevertDiff, "new.go") || !strings.Contains(e.RevertDiff, "obsolete.txt") ||
				strings.Contains(e.RevertDiff, "_test.go") {
				t.Fatalf("unexpected command or diff evidence %s", raw)
			}
			if git(t, "rev-parse", "HEAD") != delivery || git(t, "status", "--porcelain") != "" ||
				strings.Count(git(t, "worktree", "list", "--porcelain"), "worktree ") != 1 || git(t, "rev-parse", "main") != base {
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
