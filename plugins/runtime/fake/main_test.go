package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.IsolateGitConfig()
	os.Exit(m.Run())
}

func TestWindowsTrialAgentStreamsBeforeExit(t *testing.T) {
	script, err := os.ReadFile("../../../scripts/windows-trial-agent.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.sh")
	if err := os.WriteFile(path, bytes.ReplaceAll(script, []byte("\r\n"), []byte("\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	req := plugin.StartRequest{
		Prompt: "WINDOWS_TRIAL_INTERRUPT",
		Env:    map[string]string{"TEUET_RUN_ROLE": "worker", "TEUET_TRIAL_SLEEP": "600.000123"},
	}
	adapter := fakeAdapter{}
	err = adapter.runScript(ctx, path, dir, req, func(ev plugin.Event) error {
		if ev.Output == "Trial worker waiting for cancellation" {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected to cancel on the startup line, got %v", err)
	}
}

func TestFakeAdapterBinaryEndToEnd(t *testing.T) {
	t.Setenv("TEUET_RUN_ROLE", "")
	bin, err := testcmd.Build(t.TempDir(), "fake-adapter", ".")
	if err != nil {
		t.Fatal(err)
	}

	h := plugin.NewHost()
	ctx, cancel := context.WithTimeout(context.Background(), testcmd.WaitTimeout)
	defer cancel()

	rt, err := h.StartRuntime(ctx, bin)
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	defer rt.Close()

	// 1. Qualification probe suite passes offline.
	qualRes, err := h.QualifyRuntime(ctx, rt, plugin.ProbeRequest{})
	if err != nil {
		t.Fatalf("QualifyRuntime failed: %v (res=%+v)", err, qualRes)
	}
	if !qualRes.Passed {
		t.Fatalf("expected Passed=true, got %+v", qualRes)
	}

	// 2. Probe returns units and respects failure toggle.
	probeOK, err := rt.Probe(ctx, plugin.ProbeRequest{
		Env: map[string]string{
			"TEUET_FAKE_REMAINING_UNITS": "3",
			"TEUET_FAKE_CAPACITY_UNITS":  "10",
		},
	})
	if err != nil || !probeOK.OK || probeOK.RemainingUnits == nil || *probeOK.RemainingUnits != 3 || probeOK.CapacityUnits == nil || *probeOK.CapacityUnits != 10 {
		t.Fatalf("unexpected Probe ok result: (%+v, %v)", probeOK, err)
	}

	// 3. Normal delivery writes file, commits, emits session_id + usage + exit 0.
	repoDir := initTempGitRepo(t)
	var sessionID string
	var usage *plugin.Usage
	var exitCode = -1
	err = rt.Start(ctx, plugin.StartRequest{
		RunID:      "run-delivery-1",
		LeaseEpoch: 1,
		CWD:        repoDir,
		Prompt:     "deliver file",
		Tier:       domain.TierMid,
		Sandbox:    plugin.Sandbox{Worktree: repoDir},
	}, func(ev plugin.Event) error {
		if ev.SessionID != "" {
			sessionID = ev.SessionID
		}
		if ev.Usage != nil {
			u := *ev.Usage
			usage = &u
		}
		if ev.Exit != nil {
			exitCode = ev.Exit.Code
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start delivery error: %v", err)
	}
	if sessionID == "" || usage == nil || usage.Tokens == nil || *usage.Tokens != 100 || exitCode != 0 {
		t.Fatalf("unexpected delivery events: session=%q usage=%+v exit=%d", sessionID, usage, exitCode)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "delivery.txt")); err != nil {
		t.Fatalf("expected delivery.txt to be written: %v", err)
	}
	logOut, err := exec.Command("git", "-C", repoDir, "log", "-1", "--pretty=%s").CombinedOutput()
	if err != nil || !strings.Contains(string(logOut), "run-delivery-1") {
		t.Fatalf("expected git commit for delivery, got (%q, %v)", string(logOut), err)
	}

	// 4. Resume fails closed without session_id and succeeds with captured session_id.
	if err := rt.Resume(ctx, plugin.StartRequest{RunID: "run-delivery-1", CWD: repoDir}, nil); !errors.Is(err, plugin.ErrMissingSessionID) {
		t.Fatalf("Resume without session_id = %v, want ErrMissingSessionID", err)
	}
	var resumedSession string
	var noUsageSeen bool
	err = rt.Resume(ctx, plugin.StartRequest{
		RunID:      "run-delivery-1",
		LeaseEpoch: 1,
		SessionID:  sessionID,
		CWD:        repoDir,
		Env:        map[string]string{"TEUET_FAKE_NO_USAGE": "1"},
	}, func(ev plugin.Event) error {
		if ev.SessionID != "" {
			resumedSession = ev.SessionID
		}
		if ev.Usage != nil {
			noUsageSeen = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Resume error: %v", err)
	}
	if resumedSession != sessionID {
		t.Fatalf("resumedSession = %q, want %q", resumedSession, sessionID)
	}
	if noUsageSeen {
		t.Fatalf("expected no usage event when TEUET_FAKE_NO_USAGE=1")
	}

	// 5. Quota mode emits quota error with parsed retry_at and exit code 4.
	var quotaErr *plugin.RuntimeError
	var quotaExit int
	err = rt.Start(ctx, plugin.StartRequest{
		RunID: "run-quota",
		CWD:   repoDir,
		Env: map[string]string{
			"TEUET_FAKE_MODE":      "quota",
			"TEUET_FAKE_ERROR_MSG": "usage limit reached, try again at 2026-12-10T18:00:00Z",
		},
	}, func(ev plugin.Event) error {
		if ev.Error != nil {
			quotaErr = ev.Error
		}
		if ev.Exit != nil {
			quotaExit = ev.Exit.Code
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start quota error: %v", err)
	}
	wantRetry := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	if quotaErr == nil || quotaErr.Class != plugin.ErrorQuota || quotaErr.RetryAt == nil || !quotaErr.RetryAt.Equal(wantRetry) || quotaExit != 4 {
		t.Fatalf("unexpected quota result: err=%+v exit=%d", quotaErr, quotaExit)
	}
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		out, err := merge.RunGitCombined(t.Context(), func() *exec.Cmd {
			cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
			cmd.Env = plugin.MergeEnv(nil, map[string]string{
				"GIT_AUTHOR_NAME":     "alice",
				"GIT_AUTHOR_EMAIL":    "test@example.invalid",
				"GIT_COMMITTER_NAME":  "bob",
				"GIT_COMMITTER_EMAIL": "test@example.invalid",
			})
			return cmd
		})
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	return dir
}
