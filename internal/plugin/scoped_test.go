package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestMissingGoTestPackage(t *testing.T) {
	const pkg = "example.invalid/batch/newpkg"
	const diagnostic = "no required module provides package " + pkg + "; to add it:"
	for _, output := range []string{
		"# " + pkg + "\n" + diagnostic,
		`{"Action":"build-output","ImportPath":"` + pkg + `","Output":"` + diagnostic + `"}`,
	} {
		if !missingGoTestPackage(pkg, output) {
			t.Errorf("missing package not recognized in %s", output)
		}
	}
	if missingGoTestPackage(pkg, "test.go:3:8: "+diagnostic) {
		t.Error("unresolved import mistaken for an absent test target")
	}
}

// fakeGo gives the delivery its prepared retry result and lets the base pass.
const fakeGo = `#!/bin/sh
if [ "$1" = list ]; then echo m; exit 0; fi
if [ -f pkg_test.go ]; then
    printf '%s\n' "$@" > "$RERUN_ARGS"
    cat "$RERUN_OUTPUT"
    exit "$RERUN_CODE"
fi
printf 'ok  \tm\t0.010s\n'
`

func TestScopedFailureNeedsTheSameTestTwice(t *testing.T) {
	const (
		alice   = "--- FAIL: TestAlice (0.00s)\n    pkg_test.go:5: broken\nFAIL\nFAIL\tm\t0.010s\nFAIL\n"
		bob     = "--- FAIL: TestBob (0.00s)\n    pkg_test.go:9: broken\nFAIL\nFAIL\tm\t0.010s\nFAIL\n"
		both    = "--- FAIL: TestBob (0.00s)\n--- FAIL: TestAlice (0.00s)\nFAIL\nFAIL\tm\t0.010s\nFAIL\n"
		build   = "# m\n./pkg.go:3:28: undefined: missing\nFAIL\tm [build failed]\nFAIL\n"
		timeout = "panic: test timed out after 10m0s\n\trunning tests:\n\t\tTestAlice (10m0s)\n\ngoroutine 7 [running]:\nFAIL\tm\t600.010s\nFAIL\n"
		pass    = "ok  \tm\t0.010s\n"
	)
	repo, base, _ := setupFailOnBaseOverlayRepo(t, "package m\n", "package m\n\nconst X = 1\n", "package m\n")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fakeGo), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, first, second string
		code                string
		result              domain.VerificationResult
		regression          bool
	}{
		{"failure then pass", alice, pass, "0", domain.VerificationPass, false},
		{"build failure then pass", build, pass, "0", domain.VerificationPass, false},
		{"same test twice", alice, alice, "1", domain.VerificationFail, true},
		{"one shared test", alice, both, "1", domain.VerificationFail, true},
		{"two different tests", alice, bob, "1", domain.VerificationPass, false},
		{"build failure twice", build, build, "1", domain.VerificationFail, true},
		{"timeout without a test name", timeout, timeout, "1", domain.VerificationFail, true},
		{"test then timeout without a test name", alice, timeout, "1", domain.VerificationFail, true},
		{"retry could not complete", alice, bob, "127", domain.VerificationInconclusive, false},
		{"retry exited cleanly without a package result", alice, "", "0", domain.VerificationInconclusive, false},
		{"retry did not report a package result", alice, "--- FAIL: TestBob (0.00s)\n", "1", domain.VerificationInconclusive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rerun := filepath.Join(t.TempDir(), "rerun")
			if err := os.WriteFile(rerun, []byte(tc.second), 0o600); err != nil {
				t.Fatal(err)
			}
			argsFile := filepath.Join(filepath.Dir(rerun), "args")
			env := MergeEnv(nil, map[string]string{
				"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "RERUN_OUTPUT": rerun, "RERUN_CODE": tc.code,
				"RERUN_ARGS": argsFile,
			})
			req := VerifyRequest{Worktree: repo, BaseOID: base, Check: domain.Check{Spec: "go test m"}}
			e, result := (&commandVerifier{}).judgeScoped(t.Context(), req, env, RunCommandResult{ExitCode: 1, Stdout: tc.first})
			args, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(args), "-run=") != (tc.first == alice) {
				t.Fatalf("retry used unexpected arguments %q", args)
			}
			if result != tc.result || (len(e.Regressions) > 0) != tc.regression ||
				slices.Contains(e.Unstable, "m") != (tc.result == domain.VerificationPass) {
				t.Fatalf("result = %v, want %v; evidence %+v", result, tc.result, e)
			}
		})
	}
}
