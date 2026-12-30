package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

func TestCostIsEmittedBeforeChildExit(t *testing.T) {
	dir := t.TempDir()
	script := `printf '%s\n' '{"type":"usage","total_cost_usd":0.5}'
while [ ! -f "$USAGE_ACK" ]; do sleep 0.01; done
echo '{"type":"end","stopReason":"end_turn","total_cost_usd":0.6}'
`
	bin := filepath.Join(dir, "grok")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &grokAdapter{cli: runtimecli.CLI{Name: "grok", Binary: bin}, newID: func() string { return fixedSessionID }, promptDir: dir}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ack := filepath.Join(dir, "usage-ack")
	var got []float64
	err := adapter.Start(ctx, plugin.StartRequest{CWD: dir, Env: map[string]string{"USAGE_ACK": ack}}, func(ev plugin.Event) error {
		if ev.Usage != nil && ev.Usage.Cost != nil {
			got = append(got, *ev.Usage.Cost)
			return os.WriteFile(ack, nil, 0o600)
		}
		return nil
	})
	if err != nil || !slices.Equal(got, []float64{0.5, 0.6}) {
		t.Fatalf("cost events = %v, error = %v", got, err)
	}
}

const fixedSessionID = "0f9d3c1e-8a7b-4c2d-9e6f-112233445566"

func TestGrokArgvTemplates(t *testing.T) {
	req := plugin.StartRequest{
		RunID:      "run-1",
		LeaseEpoch: 1,
		CWD:        "/work/wt",
		Model:      "grok-model",
		Tier:       domain.TierHigh,
		Prompt:     "do not put me in argv",
		Sandbox: plugin.Sandbox{
			Worktree:      "/work/wt",
			ExtraWritable: []string{"/work/repo/.git", "  "},
		},
	}

	gotStart := buildGrokArgs(req, "/tmp/prompt.txt", "--session-id", fixedSessionID)
	wantStart := []string{
		"--prompt-file", "/tmp/prompt.txt",
		"--output-format", "streaming-json",
		"--session-id", fixedSessionID,
		"--model", "grok-model",
		"--effort", "high",
		"--always-approve",
		"--cwd", "/work/wt",
	}
	if !slices.Equal(gotStart, wantStart) {
		t.Fatalf("start argv = %q, want %q", gotStart, wantStart)
	}
	if slices.Contains(gotStart, "--add-dir") {
		t.Fatalf("grok argv must never include --add-dir: %q", gotStart)
	}
	if slices.Contains(gotStart, req.Prompt) {
		t.Fatalf("prompt must travel in the prompt file, never in argv")
	}

	gotResume := buildGrokArgs(req, "/tmp/prompt.txt", "-r", fixedSessionID)
	wantResume := slices.Clone(wantStart)
	wantResume[4] = "-r"
	if !slices.Equal(gotResume, wantResume) {
		t.Fatalf("resume argv = %q, want %q", gotResume, wantResume)
	}
	if slices.Contains(gotResume, "--session-id") {
		t.Fatalf("resume must not pass --session-id (grok requires --fork-session for that)")
	}

	for tier, want := range map[domain.ModelTier]string{
		domain.TierLow: "low", domain.TierMid: "medium", domain.TierHigh: "high", domain.TierStrong: "xhigh", "": "medium",
	} {
		if got := grokEffort("", tier); got != want {
			t.Fatalf("grokEffort(\"\", %q) = %q, want %q", tier, got, want)
		}
	}
	if got := grokEffort("high", domain.TierMid); got != "high" {
		t.Fatalf("grokEffort(\"high\", mid) = %q, want high", got)
	}

	noModel := buildGrokArgs(plugin.StartRequest{Tier: domain.TierLow}, "/p", "--session-id", fixedSessionID)
	if slices.Contains(noModel, "--model") || slices.Contains(noModel, "--cwd") {
		t.Fatalf("empty model/cwd must omit their flags, got %q", noModel)
	}
}

type runResult struct {
	sessions []string
	usage    *plugin.Usage
	rtErr    *plugin.RuntimeError
	exit     *plugin.ExitEvent
	order    []string
}

func collect(res *runResult) func(plugin.Event) error {
	return func(ev plugin.Event) error {
		switch {
		case ev.SessionID != "":
			res.sessions = append(res.sessions, ev.SessionID)
			res.order = append(res.order, "session")
		case ev.Usage != nil:
			res.usage = ev.Usage
			res.order = append(res.order, "usage")
		case ev.Error != nil:
			res.rtErr = ev.Error
			res.order = append(res.order, "error")
		case ev.Exit != nil:
			res.exit = ev.Exit
			res.order = append(res.order, "exit")
		}
		return nil
	}
}

func installFake(t *testing.T, dir string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", "fake-grok.sh"))
	if err != nil {
		t.Fatalf("read fake script: %v", err)
	}
	p := filepath.Join(dir, "fake-grok")
	if err := os.WriteFile(p, body, 0o700); err != nil {
		t.Fatalf("install fake script: %v", err)
	}
	return p
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestGrokAdapterWithFakeCLI(t *testing.T) {
	dir := t.TempDir()
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fake := installFake(t, dir)
	promptDir := filepath.Join(dir, "prompts")
	if err := os.MkdirAll(promptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &grokAdapter{
		cli:       runtimecli.CLI{Name: "grok", Binary: fake, Now: func() time.Time { return fixedNow }},
		newID:     func() string { return fixedSessionID },
		promptDir: promptDir,
	}

	// grok has no confirmed read-only status command (unlike claude's "auth status" or
	// codex's "login status"), so its probe is only the --help flag check below; it never
	// starts a model turn, and a healthy probe here does not itself prove the stored
	// credential is valid, only that the binary is installed and up to date (SPEC §8.1,
	// §12.2). The "auth_exit0"/"quota_plain" fake scenarios below (the "error mapping"
	// subtest) are exercised through Start, not Probe.
	t.Run("probe fails when a required flag is missing from --help", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{
			Env: map[string]string{"FAKE_GROK_HELP_DROP": "--always-approve"},
		})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Class != plugin.ErrorEnvironment || !strings.Contains(resp.Error.Message, "--always-approve") {
			t.Fatalf("expected missing --always-approve environment error, got %+v", resp)
		}
	})

	t.Run("probe succeeds on healthy binary", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{Model: "grok-m"})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if !resp.OK || resp.Error != nil || len(resp.Windows) != 0 || resp.RemainingPercent != nil {
			t.Fatalf("expected OK probe without quota figures, got %+v", resp)
		}
	})

	t.Run("start assigns session, uses prompt file, reports usage and cost", func(t *testing.T) {
		workDir := t.TempDir()
		argvFile := filepath.Join(dir, "start-argv.txt")
		promptCopy := filepath.Join(dir, "start-prompt-copy.txt")
		promptPath := filepath.Join(dir, "start-prompt-path.txt")
		envFile := filepath.Join(dir, "start-env.txt")
		prompt := "implement feature with 'quotes', $VARS and `ticks`\nsecond line"

		var res runResult
		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID:      "r1",
			LeaseEpoch: 1,
			CWD:        workDir,
			Prompt:     prompt,
			Model:      "grok-m",
			Tier:       domain.TierStrong,
			Sandbox:    plugin.Sandbox{Worktree: workDir, ExtraWritable: []string{"/tmp/common-git"}},
			Env: map[string]string{
				"FAKE_GROK_ARGV":        argvFile,
				"FAKE_GROK_PROMPT_COPY": promptCopy,
				"FAKE_GROK_PROMPT_PATH": promptPath,
				"FAKE_GROK_ENV":         envFile,
			},
		}, collect(&res))
		if err != nil {
			t.Fatalf("Start error: %v", err)
		}
		if !slices.Equal(res.sessions, []string{fixedSessionID}) || res.order[0] != "session" {
			t.Fatalf("expected assigned session id first, got sessions=%q order=%q", res.sessions, res.order)
		}
		if res.rtErr != nil {
			t.Fatalf("unexpected error event: %+v", res.rtErr)
		}
		if res.exit == nil || res.exit.Code != 0 {
			t.Fatalf("Exit = %+v, want 0", res.exit)
		}
		// end.total_tokens is authoritative; per-response usage lines must not be added on top.
		if res.usage == nil || res.usage.Tokens == nil || *res.usage.Tokens != 4857 {
			t.Fatalf("Usage tokens = %+v, want 4857", res.usage)
		}
		if res.usage.Cost == nil || *res.usage.Cost != 0.0127 || res.usage.Basis == nil || *res.usage.Basis != domain.BasisMeasured {
			t.Fatalf("Usage cost = %+v, want measured 0.0127", res.usage)
		}

		argv := strings.Split(strings.TrimSpace(readFile(t, argvFile)), "\n")
		usedPrompt := readFile(t, promptPath)
		want := []string{
			"--prompt-file", usedPrompt,
			"--output-format", "streaming-json",
			"--session-id", fixedSessionID,
			"--model", "grok-m",
			"--effort", "xhigh",
			"--always-approve",
			"--cwd", workDir,
		}
		if !slices.Equal(argv, want) {
			t.Fatalf("argv = %q, want %q", argv, want)
		}
		if got := readFile(t, promptCopy); got != prompt {
			t.Fatalf("prompt file content = %q, want %q", got, prompt)
		}
		if strings.HasPrefix(usedPrompt, workDir) {
			t.Fatalf("prompt file %q must live outside the worktree", usedPrompt)
		}
		if _, err := os.Stat(usedPrompt); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prompt file %q should be removed after the run, stat err=%v", usedPrompt, err)
		}
		envGot := readFile(t, envFile)
		if !strings.Contains(envGot, "GIT_TERMINAL_PROMPT=0\n") {
			t.Fatalf("expected GIT_TERMINAL_PROMPT=0, got %q", envGot)
		}
		_, cwd, _ := strings.Cut(envGot, "PWD=")
		wantDir, err := os.Stat(workDir)
		if err != nil {
			t.Fatal(err)
		}
		if gotDir, err := os.Stat(strings.TrimSuffix(cwd, "\n")); err != nil || !os.SameFile(gotDir, wantDir) {
			t.Fatalf("expected child working directory %q, got %q", workDir, envGot)
		}
	})

	t.Run("start reuses a host-provided session id", func(t *testing.T) {
		var res runResult
		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID: "r1b", CWD: t.TempDir(), SessionID: "11111111-2222-4333-8444-555555555555",
		}, collect(&res))
		if err != nil {
			t.Fatalf("Start error: %v", err)
		}
		if !slices.Equal(res.sessions, []string{"11111111-2222-4333-8444-555555555555"}) {
			t.Fatalf("sessions = %q", res.sessions)
		}
	})

	t.Run("usage variants", func(t *testing.T) {
		cases := []struct {
			scenario   string
			wantTokens *int64
			wantCost   *float64
		}{
			{scenario: "no_cost", wantTokens: ptr(int64(175))},
			{scenario: "incomplete"},
			{scenario: "result_shape", wantTokens: ptr(int64(10)), wantCost: ptr(0.5)},
			{scenario: "bare_result", wantTokens: ptr(int64(0)), wantCost: ptr(0.0)},
		}
		for _, tc := range cases {
			t.Run(tc.scenario, func(t *testing.T) {
				var res runResult
				err := adapter.Start(context.Background(), plugin.StartRequest{
					RunID: "r-usage", CWD: t.TempDir(),
					Env: map[string]string{"FAKE_GROK_SCENARIO": tc.scenario},
				}, collect(&res))
				if err != nil {
					t.Fatalf("Start error: %v", err)
				}
				if res.rtErr != nil || res.exit == nil || res.exit.Code != 0 {
					t.Fatalf("expected clean success, got err=%+v exit=%+v", res.rtErr, res.exit)
				}
				if tc.wantTokens == nil && tc.wantCost == nil {
					if res.usage != nil {
						t.Fatalf("expected no usage event (K7 unavailable), got %+v", res.usage)
					}
					return
				}
				if res.usage == nil {
					t.Fatalf("expected usage event")
				}
				if tc.wantTokens != nil && (res.usage.Tokens == nil || *res.usage.Tokens != *tc.wantTokens) {
					t.Fatalf("tokens = %v, want %d", res.usage.Tokens, *tc.wantTokens)
				}
				if tc.scenario == "no_cost" {
					u := res.usage
					if u.Input == nil || *u.Input != 100 || u.CacheRead == nil || *u.CacheRead != 50 || u.Output == nil || *u.Output != 25 || u.Turns == nil || *u.Turns != 1 {
						t.Fatalf("parts = %+v", u)
					}
				}
				if tc.wantCost == nil && (res.usage.Cost != nil || res.usage.Basis != nil) {
					t.Fatalf("expected nil Cost/Basis when not reported, got %+v", res.usage)
				}
				if tc.wantCost != nil && (res.usage.Cost == nil || *res.usage.Cost != *tc.wantCost) {
					t.Fatalf("cost = %v, want %v", res.usage.Cost, *tc.wantCost)
				}
			})
		}
	})

	t.Run("resume passes -r with the session id", func(t *testing.T) {
		argvFile := filepath.Join(dir, "resume-argv.txt")
		var res runResult
		err := adapter.Resume(context.Background(), plugin.StartRequest{
			RunID: "r2", CWD: t.TempDir(), SessionID: fixedSessionID, Prompt: "continue",
			Env: map[string]string{"FAKE_GROK_ARGV": argvFile},
		}, collect(&res))
		if err != nil {
			t.Fatalf("Resume error: %v", err)
		}
		argv := readFile(t, argvFile)
		if !strings.Contains(argv, "-r\n"+fixedSessionID+"\n") || strings.Contains(argv, "--session-id") {
			t.Fatalf("resume argv = %q", argv)
		}
		if !slices.Equal(res.sessions, []string{fixedSessionID}) || res.rtErr != nil || res.exit == nil || res.exit.Code != 0 {
			t.Fatalf("unexpected resume events: %+v", res)
		}
	})

	t.Run("resume fails closed without session id and spawns nothing", func(t *testing.T) {
		argvFile := filepath.Join(dir, "resume-missing-argv.txt")
		err := adapter.Resume(context.Background(), plugin.StartRequest{
			RunID: "r3", CWD: t.TempDir(), Env: map[string]string{"FAKE_GROK_ARGV": argvFile},
		}, func(plugin.Event) error { return nil })
		if !errors.Is(err, plugin.ErrMissingSessionID) {
			t.Fatalf("Resume error = %v, want ErrMissingSessionID", err)
		}
		if _, statErr := os.Stat(argvFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("fake CLI must not run when session id is missing")
		}
	})

	for _, diagnostic := range []string{"capacity", "rate limit", "invalid token"} {
		t.Run("completed with "+diagnostic+" on stderr", func(t *testing.T) {
			var res runResult
			err := adapter.Start(context.Background(), plugin.StartRequest{
				CWD: t.TempDir(), Env: map[string]string{"FAKE_RUNTIME_STDERR": diagnostic},
			}, collect(&res))
			if err != nil || res.rtErr != nil || res.exit == nil || res.exit.Code != 0 {
				t.Fatalf("Start returned %v, error %+v, exit %+v", err, res.rtErr, res.exit)
			}
		})
	}

	t.Run("error mapping", func(t *testing.T) {
		retry := time.Date(2026, 12, 10, 14, 30, 0, 0, time.UTC)
		cases := []struct {
			scenario  string
			wantClass plugin.ErrorClass
			wantExit  int
			wantRetry *time.Time
		}{
			{"quota_event", plugin.ErrorQuota, 1, &retry},
			{"quota_plain", plugin.ErrorQuota, 1, nil},
			{"rate_429", plugin.ErrorQuota, 1, nil},
			{"auth", plugin.ErrorAuth, 1, nil},
			{"auth_exit0", plugin.ErrorAuth, 0, nil},
			{"refusal", plugin.ErrorFailure, 0, nil},
			{"no_end", plugin.ErrorFailure, 0, nil},
			{"crash", plugin.ErrorFailure, 2, nil},
		}
		for _, tc := range cases {
			t.Run(tc.scenario, func(t *testing.T) {
				var res runResult
				err := adapter.Start(context.Background(), plugin.StartRequest{
					RunID: "r-err", CWD: t.TempDir(),
					Env: map[string]string{"FAKE_GROK_SCENARIO": tc.scenario},
				}, collect(&res))
				if err != nil {
					t.Fatalf("Start error: %v", err)
				}
				if res.rtErr == nil || res.rtErr.Class != tc.wantClass {
					t.Fatalf("error = %+v, want class %s", res.rtErr, tc.wantClass)
				}
				if tc.wantClass == plugin.ErrorAuth && res.rtErr.LoginCommand != "grok login" {
					t.Fatalf("sign-in command = %q", res.rtErr.LoginCommand)
				}
				if tc.wantRetry != nil && (res.rtErr.RetryAt == nil || !res.rtErr.RetryAt.Equal(*tc.wantRetry)) {
					t.Fatalf("retry_at = %v, want %v", res.rtErr.RetryAt, *tc.wantRetry)
				}
				if res.exit == nil || res.exit.Code != tc.wantExit {
					t.Fatalf("exit = %+v, want %d", res.exit, tc.wantExit)
				}
				if res.order[len(res.order)-1] != "exit" {
					t.Fatalf("exit must be the last event, order=%q", res.order)
				}
			})
		}
	})

	t.Run("missing binary maps to environment", func(t *testing.T) {
		var res runResult
		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID: "r-missing", CWD: t.TempDir(),
			Env: map[string]string{"TEUET_GROK_BIN": filepath.Join(dir, "does-not-exist")},
		}, collect(&res))
		if err != nil {
			t.Fatalf("Start error: %v", err)
		}
		if res.rtErr == nil || res.rtErr.Class != plugin.ErrorEnvironment || res.exit == nil || res.exit.Code != 127 {
			t.Fatalf("expected environment error and exit 127, got %+v", res)
		}
	})

	t.Run("timeout kills the whole process group", func(t *testing.T) {
		pidFile := filepath.Join(dir, "hang-child.pid")
		// Give the fake child a generous startup budget; only start the timeout once its
		// PID file is complete so slow runners never time out before the child exists.
		parentCtx, cancelParent := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelParent()
		ctx, expire := newDeadlineContext(parentCtx)

		startDone := make(chan error, 1)
		go func() {
			startDone <- adapter.Start(ctx, plugin.StartRequest{
				RunID: "r-hang", CWD: t.TempDir(),
				Env: map[string]string{"FAKE_GROK_SCENARIO": "hang", "FAKE_GROK_CHILD_PID": pidFile},
			}, func(plugin.Event) error { return nil })
		}()

		pid := waitForPIDFile(t, parentCtx, pidFile, startDone)
		ended := time.Now()
		expire()

		err := <-startDone
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Start hang error = %v, want DeadlineExceeded", err)
		}
		if time.Since(ended) > 10*time.Second {
			t.Fatalf("Start did not return promptly after timeout")
		}
		assertProcessGone(t, pid)
	})
}

type deadlineContext struct {
	context.Context
	mu   sync.Mutex
	done chan struct{}
	err  error
}

// newDeadlineContext returns a context that expires with DeadlineExceeded when the
// returned trigger is called, or when parent finishes first.
func newDeadlineContext(parent context.Context) (*deadlineContext, func()) {
	c := &deadlineContext{Context: parent, done: make(chan struct{})}
	stop := context.AfterFunc(parent, func() { c.finish(parent.Err()) })
	return c, func() {
		stop()
		c.finish(context.DeadlineExceeded)
	}
}

func (c *deadlineContext) finish(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	close(c.done)
}

func (c *deadlineContext) Done() <-chan struct{} { return c.done }

func (c *deadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func waitForPIDFile(t *testing.T, ctx context.Context, pidFile string, startDone <-chan error) int {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return pid
			}
		}
		select {
		case err := <-startDone:
			t.Fatalf("Start returned %v before writing child pid", err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for child pid file %s: %v", pidFile, ctx.Err())
		case <-ticker.C:
		}
	}
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if testutil.ProcessGone(pid) {
			return
		}
		// A killed child that is not yet reaped by its new parent is a zombie.
		if stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")); err == nil {
			fields := strings.Fields(string(stat))
			if len(fields) > 2 && fields[2] == "Z" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("descendant process %d survived cancellation", pid)
}

func ptr[T any](v T) *T { return &v }

func TestGrokClassifyHelpers(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		exit int
		text string
		want plugin.ErrorClass
	}{
		{1, "rate limit exceeded", plugin.ErrorQuota},
		{1, "RESOURCE_EXHAUSTED: quota", plugin.ErrorQuota},
		{1, "upstream returned 429", plugin.ErrorQuota},
		{1, "Your credits balance is too low to continue.", plugin.ErrorQuota},
		{1, "you are not signed in", plugin.ErrorAuth},
		{2, "panic at main.go:429", plugin.ErrorFailure},
		{2, "read-only file system: .git/index.lock", plugin.ErrorEnvironment},
	}
	for _, tc := range cases {
		got := runtimecli.Classify(tc.exit, tc.text, now)
		if got == nil || got.Class != tc.want {
			t.Fatalf("classify(%d, %q) = %+v, want %s", tc.exit, tc.text, got, tc.want)
		}
	}
	if got := runtimecli.Classify(0, "", now); got != nil {
		t.Fatalf("classify(0, empty) = %+v, want nil", got)
	}
}

func TestGrokAdapterBinaryQualifyViaHost(t *testing.T) {
	dir := t.TempDir()
	bin, err := testcmd.Build(dir, "grok-adapter", ".")
	if err != nil {
		t.Fatal(err)
	}
	fake := installFake(t, dir)

	h := plugin.NewHost()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt, err := h.StartRuntime(ctx, bin)
	if err != nil {
		t.Fatalf("StartRuntime(grok): %v", err)
	}
	defer rt.Close()
	hs := rt.Handshake()
	if !slices.Contains(hs.Capabilities, "grok") || !slices.Contains(hs.Capabilities, "session_assign") {
		t.Fatalf("unexpected handshake capabilities: %+v", hs)
	}

	res, err := h.QualifyRuntime(ctx, rt, plugin.ProbeRequest{Env: map[string]string{"TEUET_GROK_BIN": fake}})
	if err != nil {
		t.Fatalf("QualifyRuntime(grok) failed: %v (res=%+v)", err, res)
	}
	if !res.Passed {
		t.Fatalf("expected Passed=true, got %+v", res)
	}
}
