package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// fakeGo stands in for the go command: the delivery, which has pkg_test.go, fails with the
// prepared output of its second run, and the base passes.
const fakeGo = `#!/bin/sh
if [ "$1" = list ]; then echo m; exit 0; fi
if [ -f pkg_test.go ]; then cat "$RERUN_OUTPUT"; exit 1; fi
`

func TestScopedFailureNeedsTheSameTestTwice(t *testing.T) {
	const (
		alice   = "--- FAIL: TestAlice (0.00s)\n    pkg_test.go:5: broken\nFAIL\nFAIL\tm\t0.010s\nFAIL\n"
		bob     = "--- FAIL: TestBob (0.00s)\n    pkg_test.go:9: broken\nFAIL\nFAIL\tm\t0.010s\nFAIL\n"
		both    = "--- FAIL: TestBob (0.00s)\n--- FAIL: TestAlice (0.00s)\nFAIL\nFAIL\tm\t0.010s\nFAIL\n"
		build   = "# m\n./pkg.go:3:28: undefined: missing\nFAIL\tm [build failed]\nFAIL\n"
		timeout = "panic: test timed out after 10m0s\n\trunning tests:\n\t\tTestAlice (10m0s)\n\ngoroutine 7 [running]:\nFAIL\tm\t600.010s\nFAIL\n"
	)
	repo, base, _ := setupFailOnBaseOverlayRepo(t, "package m\n", "package m\n\nconst X = 1\n", "package m\n")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fakeGo), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, first, second string
		regression          bool
	}{
		{"same test twice", alice, alice, true},
		{"one shared test", alice, both, true},
		{"two different tests", alice, bob, false},
		{"build failure twice", build, build, true},
		{"timeout without a test name", timeout, timeout, true},
		{"test then timeout without a test name", alice, timeout, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rerun := filepath.Join(t.TempDir(), "rerun")
			if err := os.WriteFile(rerun, []byte(tc.second), 0o600); err != nil {
				t.Fatal(err)
			}
			env := MergeEnv(nil, map[string]string{
				"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "RERUN_OUTPUT": rerun,
			})
			req := VerifyRequest{Worktree: repo, BaseOID: base, Check: domain.Check{Spec: goTestCommand("m")}}
			e, regression := (&commandVerifier{}).judgeScoped(t.Context(), req, env, RunCommandResult{ExitCode: 1, Stdout: tc.first})
			if regression != tc.regression || slices.Contains(e.Regressions, "m") != tc.regression ||
				slices.Contains(e.Unstable, "m") == tc.regression {
				t.Fatalf("regression = %v, want %v; evidence %+v", regression, tc.regression, e)
			}
		})
	}
}
