package plugin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

const (
	earlyFailure  = "--- FAIL: TestEarly (0.00s)\n    x_test.go:11: first message\n"
	middleFailure = "--- FAIL: TestMiddle (0.00s)\n    --- FAIL: TestMiddle/sub (0.00s)\n        x_test.go:22: second message\n"
	failedPackage = "FAIL\tm\t0.010s\n"
)

func datedOutput() string {
	return strings.Repeat("2026-01-01T00:00:00Z "+strings.Repeat("log data ", 50)+"\n", 5600)
}

func writeCheckLog(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "check.log")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return domain.ShellQuote(filepath.ToSlash(path))
}

func TestScopedRerunsMiddleGoFailure(t *testing.T) {
	repo, base, _ := setupFailOnBaseOverlayRepo(t, "package m\n", "package m\n\nconst X = 1\n", "package m\n")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fakeGo), 0o700); err != nil {
		t.Fatal(err)
	}
	log := datedOutput()
	var overflow strings.Builder
	for i := range 1600 {
		fmt.Fprintf(&overflow, "--- FAIL: TestMany%04d (0.00s)\n", i)
	}
	for _, tc := range []struct{ name, middle, selector string }{
		{"named", middleFailure, "-run=^(TestEarly|TestMiddle)$"},
		{"omitted", middleFailure + overflow.String(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCheckLog(t, earlyFailure+log+tc.middle+failedPackage+log)
			first, err := runShellCommand(t.Context(), repo, MergeEnv(nil, nil), verifierOutputLimit, nil, "cat "+path+"; exit 1")
			if first.ExitCode != 1 {
				t.Fatalf("initial check exit = %d, error = %v", first.ExitCode, err)
			}
			if omitted := incompleteGoOutput(first.Stdout, first.Stderr); omitted != (tc.name == "omitted") {
				t.Fatalf("omission marker present = %t", omitted)
			}
			env := MergeEnv(nil, map[string]string{
				"PATH":         bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"RERUN_OUTPUT": middleFailure + failedPackage, "RERUN_CODE": "1", "RERUN_SELECTOR": tc.selector,
			})
			req := VerifyRequest{Worktree: repo, BaseOID: base, Check: domain.Check{Spec: "go test m"}}
			e, result := (&commandVerifier{}).judgeScoped(t.Context(), req, env, first)
			if strings.Contains(e.Rerun.Stderr, "unexpected retry selector:") {
				t.Fatal(e.Rerun.Stderr)
			}
			if result != domain.VerificationFail || !strings.Contains(e.Reason, "regressions: m.TestMiddle") {
				t.Fatalf("result = %s, reason = %q", result, e.Reason)
			}
		})
	}
}

func TestGoOutputAtCutBoundaries(t *testing.T) {
	const limit = 8192
	const headMessage = "    x_test.go:11: across the head\n"
	const tailPackage = "FAIL\tm\t0.010s\n"
	const panicLine = "panic: test timed out after 10m0s\n"
	head := earlyFailure + strings.Repeat("    detail\n", 178)
	middle := strings.Repeat("dated log\n", 900)
	tail := strings.Repeat("dated log\n", (limit/2-14)/10) + "end!!\n"
	if len(head) >= limit/4 || len(head+headMessage) <= limit/4 ||
		len(tail) >= limit/2 || len(tailPackage+tail) <= limit/2 {
		t.Fatal("fixture does not cross both cuts")
	}
	input := head + headMessage + middle + middleFailure + panicLine + tailPackage + tail
	for _, size := range []int{1, 37, len(input)} {
		b := boundedBuffer{limit: limit, goOutput: &goOutput{}}
		for at := 0; at < len(input); at += size {
			_, _ = b.Write([]byte(input[at:min(at+size, len(input))]))
		}
		out := b.String()
		if len(out) > limit {
			t.Errorf("write size %d produced %d bytes", size, len(out))
		}
		for _, want := range []string{headMessage, middleFailure, panicLine, tailPackage} {
			if count := strings.Count(out, want); count != 1 {
				t.Errorf("write size %d kept %q %d times", size, want, count)
			}
		}
	}
}

func TestGoOutputPreservesExistingOutput(t *testing.T) {
	for _, input := range []string{earlyFailure + middleFailure + failedPackage, strings.Repeat("plain log\n", 1000)} {
		plain, capture := boundedBuffer{limit: 1024}, boundedBuffer{limit: 1024, goOutput: &goOutput{}}
		for at := 0; at < len(input); at += 7 {
			part := []byte(input[at:min(at+7, len(input))])
			_, _ = plain.Write(part)
			_, _ = capture.Write(part)
		}
		if got, want := capture.String(), plain.String(); got != want {
			t.Fatalf("capture changed output of %d bytes", len(input))
		}
	}
}

func TestGoOutputPrioritizesNames(t *testing.T) {
	const limit = 8192
	padding := strings.Repeat("dated log\n", limit/10)
	input := padding + earlyFailure + strings.Repeat("    long message\n", 1000) + middleFailure + failedPackage + padding
	b := boundedBuffer{limit: limit, goOutput: &goOutput{}}
	_, _ = b.Write([]byte(input))
	out := b.String()
	if len(out) > limit || incompleteGoOutput(out, "") ||
		!strings.Contains(out, "--- FAIL: TestEarly (0.00s)\n--- FAIL: TestMiddle (0.00s)\n    --- FAIL: TestMiddle/sub (0.00s)\n"+failedPackage) {
		t.Fatalf("messages displaced Go test names or results in %d bytes of output", len(out))
	}
}
