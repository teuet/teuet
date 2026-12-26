package plugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestScopedGoTimeoutScalesWithinRunDeadline(t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Hour)
	defer cancel()
	deadline, _ := ctx.Deadline()
	now := deadline.Add(-2 * time.Hour)
	full := scopedGoTimeout(ctx, []string{"GOMAXPROCS=8"}, now)
	shared := scopedGoTimeout(ctx, []string{"GOMAXPROCS=2"}, now)
	remaining := scopedGoTimeout(ctx, []string{"GOMAXPROCS=2"}, deadline.Add(-4*time.Minute))
	if full != 10*time.Minute || shared != 40*time.Minute || remaining <= 0 || remaining >= 4*time.Minute {
		t.Fatalf("timeouts at full share, small share, and near the wall: %s, %s, %s", full, shared, remaining)
	}
}

func TestScopedGoTimeoutRequiresOnlyTimeouts(t *testing.T) {
	const (
		timeout = "panic: test timed out after 40m0s\n\trunning tests:\n\t\tTestAlice/part (40m0s)\n\ngoroutine 1 [running]:\n"
		fail    = "FAIL\texample.invalid/a\t2400.01s\n"
	)
	for _, tc := range []struct {
		name, stdout string
		want         bool
	}{
		{"timeout", timeout + fail + "ok\texample.invalid/b\t0.01s\n", true},
		{"timeout without named test", "panic: test timed out after 40m0s\n" + fail, true},
		{"same package failed test", "--- FAIL: TestBob (0.00s)\n" + timeout + fail, false},
		{"other package failed test", timeout + fail + "--- FAIL: TestBob (0.00s)\nFAIL\texample.invalid/b\t0.01s\n", false},
		{"other package failed build", timeout + fail + "FAIL\texample.invalid/b [build failed]\n", false},
		{"other package panicked", timeout + fail + "panic: broken\nFAIL\texample.invalid/b\t0.01s\n", false},
		{"missing package result", timeout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScopedGoTimeout(RunCommandResult{Stdout: tc.stdout, ExitCode: 1})
			if (got != nil) != tc.want {
				t.Fatalf("timeout = %+v, want timeout = %v", got, tc.want)
			}
			if tc.name == "timeout" && (len(got.Tests) != 1 || got.Tests[0] != "example.invalid/a: TestAlice/part") {
				t.Fatalf("timeout tests = %v", got.Tests)
			}
		})
	}
}

func TestScopedMixedTestFailureIsFailure(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' '--- FAIL: TestBob (0.00s)' 'panic: test timed out after 40m0s'
printf '\trunning tests:\n\t\tTestAlice (40m0s)\n\nFAIL\texample.invalid/a\t2400.01s\n'
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := NewCommandVerifier(t.TempDir()).Verify(t.Context(), VerifyRequest{
		Worktree: t.TempDir(),
		Check:    domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: "go test example.invalid/a"},
		Env:      map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH")},
	})
	if err != nil || res.Result != domain.VerificationFail || res.ScopedTimeout != nil {
		t.Fatalf("mixed failure and timeout = %+v, %v; want a failure", res, err)
	}
}
