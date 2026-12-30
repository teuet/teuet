package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"github.com/teuet/teuet/plugins/runtime/internal"
)

// TestIsolateUserConfigPassesProjectOnlyArgs verifies that with node run
// isolate_user_config (carried as a Start request env entry), the codex adapter's env
// points CODEX_HOME at a private, project-only directory that excludes the node owner's
// AGENTS.md, config.toml, prompts, and skills, while the real auth file is still present
// there so credentials keep working (SPEC §9.3, §12.2; dossier
// id-CL3YPEOZX3ADR7KV5NA67HHPIN). Without the flag, CODEX_HOME is unchanged.
func TestIsolateUserConfigPassesProjectOnlyArgs(t *testing.T) {
	realHome := t.TempDir()
	authPath := filepath.Join(realHome, "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	plainEnv, plainCleanup, err := codexRunEnv(plugin.StartRequest{Env: map[string]string{"CODEX_HOME": realHome}})
	if err != nil {
		t.Fatal(err)
	}
	defer plainCleanup()
	if got := envValue(plainEnv, "CODEX_HOME"); got != realHome {
		t.Fatalf("CODEX_HOME without isolate_user_config = %q, want %q", got, realHome)
	}

	runTemp := t.TempDir()
	isolatedEnv, cleanup, err := codexRunEnv(plugin.StartRequest{Env: map[string]string{
		"CODEX_HOME":                    realHome,
		"TMPDIR":                        runTemp,
		runtimecli.IsolateUserConfigEnv: "1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	privateHome := envValue(isolatedEnv, "CODEX_HOME")
	if privateHome == "" || privateHome == realHome {
		t.Fatalf("CODEX_HOME with isolate_user_config = %q, want a private directory distinct from %q", privateHome, realHome)
	}
	// Codex refuses a home below its TMPDIR, and both must go with the run.
	temp := envValue(isolatedEnv, "TMPDIR")
	if filepath.Dir(privateHome) != runTemp || filepath.Dir(temp) != runTemp || temp == privateHome {
		t.Fatalf("CODEX_HOME %q and TMPDIR %q, want two directories in %q", privateHome, temp, runTemp)
	}
	got, err := os.ReadFile(filepath.Join(privateHome, "auth.json"))
	if err != nil || string(got) != `{"token":"secret"}` {
		t.Fatalf("private CODEX_HOME auth.json = %q, %v; want the real auth file preserved", got, err)
	}
}

// TestIsolatedCallResumesSession runs two calls with isolate_user_config on: the second
// continues the session of the first, and neither sees the owner's settings or sessions.
func TestIsolatedCallResumesSession(t *testing.T) {
	sessionFile, err := filepath.Abs("testdata/session.jsonl") // the token_count rows of a real session
	if err != nil {
		t.Fatal(err)
	}
	userHome := t.TempDir()
	realHome := filepath.Join(userHome, ".codex")
	for _, name := range []string{".agents/skills/own/SKILL.md", ".codex/AGENTS.md", ".codex/config.toml",
		".codex/sessions/2026/01/01/rollout-1-thr-personal.jsonl"} {
		path := filepath.Join(userHome, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("personal"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin := writeScript(t, t.TempDir(), "codex", `#!/bin/sh
cat > /dev/null
day="$CODEX_HOME/sessions/2026/01/02"
if grep -rqs personal "$CODEX_HOME/" "$HOME/"; then echo "personal files are visible" >> "$FAULTS"; fi
home_setting=
for arg in "$@"; do
  case "$arg" in shell_environment_policy.set.HOME=*) home_setting=$arg ;; esac
done
if [ "$home_setting" != "shell_environment_policy.set.HOME=$OWNER_HOME_TOML" ]; then
  printf 'HOME override was <%s>, want <%s>\n' "$home_setting" "shell_environment_policy.set.HOME=$OWNER_HOME_TOML" >> "$FAULTS"
fi
case "$*" in
*"resume thr-1 -") [ -f "$day/rollout-2-thr-1.jsonl" ] || { echo "no rollout found for thread id thr-1" >&2; exit 1; } ;;
*) mkdir -p "$day" && cp "$SESSION_FILE" "$day/rollout-2-thr-1.jsonl" ;;
esac
echo '{"type":"thread.started","thread_id":"thr-1"}'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`)
	adapter := &codexAdapter{binary: bin}
	faults := filepath.Join(t.TempDir(), "faults") // kept apart, so that they do not hide a failed resume
	req := plugin.StartRequest{RunID: "r1", CWD: t.TempDir(), Env: map[string]string{
		"FAULTS":                        faults,
		"HOME":                          userHome,
		"OWNER_HOME_TOML":               strconv.Quote(userHome),
		"SESSION_FILE":                  sessionFile,
		"CODEX_HOME":                    realHome,
		runtimecli.IsolateUserConfigEnv: "1",
	}}
	call := func(run func(context.Context, plugin.StartRequest, func(plugin.Event) error) error) {
		t.Helper()
		var holds *int64
		defer func() {
			// The last step of the captured session, not the 38491 tokens of all steps.
			if holds == nil || *holds != 13022 {
				t.Errorf("session holds %v tokens, want 13022", holds)
			}
		}()
		if err := run(context.Background(), req, func(ev plugin.Event) error {
			if ev.SessionID != "" {
				req.SessionID = ev.SessionID
			}
			if ev.Usage != nil {
				holds = ev.Usage.Context
				if ev.Usage.Turns != nil || ev.Usage.MedianStepTokens != nil || ev.Usage.WaitingTokens != nil {
					t.Errorf("unmatched stream and rollout totals produced step measurements: %+v", ev.Usage)
				}
			}
			if ev.Error != nil {
				t.Errorf("error event: %+v", ev.Error)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	call(adapter.Start)
	call(adapter.Resume)
	if got, err := os.ReadFile(faults); !os.IsNotExist(err) {
		t.Errorf("isolation faults: %s (%v)", got, err)
	}
	if req.SessionID != "thr-1" {
		t.Fatalf("session = %q, want thr-1", req.SessionID)
	}
}

func envValue(env []string, key string) string {
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value
		}
	}
	return ""
}

func TestCostIsEmittedBeforeChildExit(t *testing.T) {
	dir := t.TempDir()
	script := `printf '%s\n' '{"type":"turn.completed","usage":{"total_tokens":10,"cost_usd":0.5}}'
while [ ! -f "$USAGE_ACK" ]; do sleep 0.01; done
`
	bin := writeScript(t, dir, "codex", "#!/bin/sh\n"+script)
	adapter := &codexAdapter{binary: bin}
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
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
	if err != nil || !slices.Equal(got, []float64{0.5}) {
		t.Fatalf("cost events = %v, error = %v", got, err)
	}
}

func TestCodexArgvTemplates(t *testing.T) {
	req := plugin.StartRequest{
		RunID:      "run-1",
		LeaseEpoch: 1,
		CWD:        "/work/wt",
		Model:      "codex-model",
		Tier:       domain.TierHigh,
		Prompt:     "do not put me in argv",
		Sandbox: plugin.Sandbox{
			Worktree:      "/work/wt",
			ExtraWritable: []string{"/work/repo/.git"},
			Network:       false,
		},
	}

	gotStart := buildCodexStartArgs(req)
	wantStart := []string{
		"exec", "--json",
		"-C", "/work/wt",
		"--sandbox", "danger-full-access",
		"-m", "codex-model",
		"-c", `model_reasoning_effort="high"`,
		"-c", `approval_policy="never"`,
		"--skip-git-repo-check",
		"-",
	}
	if !slices.Equal(gotStart, wantStart) {
		t.Fatalf("buildCodexStartArgs() = %q, want %q", gotStart, wantStart)
	}
	if slices.Contains(gotStart, req.Prompt) {
		t.Fatalf("prompt must travel on stdin, never in argv")
	}

	if _, err := buildCodexResumeArgs(req); !errors.Is(err, plugin.ErrMissingSessionID) {
		t.Fatalf("buildCodexResumeArgs(empty session) = %v, want ErrMissingSessionID", err)
	}

	req.SessionID = "thr-123"
	gotResume, err := buildCodexResumeArgs(req)
	if err != nil {
		t.Fatalf("buildCodexResumeArgs() error: %v", err)
	}
	// codex-cli 0.177's `codex exec resume` rejects exec-level options
	// (-C/--sandbox) placed after the "resume" subcommand
	// ("codex exec [OPTIONS] <COMMAND> [ARGS]"), so every exec-level flag
	// must come before "resume", not after it.
	wantResume := []string{
		"exec", "--json",
		"-C", "/work/wt",
		"--sandbox", "danger-full-access",
		"-m", "codex-model",
		"-c", `model_reasoning_effort="high"`,
		"-c", `approval_policy="never"`,
		"--skip-git-repo-check",
		"resume", "thr-123", "-",
	}
	if !slices.Equal(gotResume, wantResume) {
		t.Fatalf("buildCodexResumeArgs() = %q, want %q", gotResume, wantResume)
	}
}

// TestCodexStartUsesFullAccessSandbox pins requirement 1: worker runs
// (codex exec, no "resume") must pass --sandbox danger-full-access, not
// workspace-write. Codex keeps every .git directory read-only under
// workspace-write even with --add-dir, so `git commit` fails in a linked
// worktree with "Read-only file system"; runs already execute inside a
// node-managed worktree, so isolation is the node/container boundary, not
// codex's own sandbox.
func TestCodexStartUsesFullAccessSandbox(t *testing.T) {
	req := plugin.StartRequest{
		CWD: "/work/wt",
		Sandbox: plugin.Sandbox{
			Worktree:      "/work/wt",
			ExtraWritable: []string{"/work/repo/.git"},
		},
	}
	args := buildCodexStartArgs(req)
	if !slices.Contains(args, "danger-full-access") {
		t.Fatalf("buildCodexStartArgs() = %q, want --sandbox danger-full-access", args)
	}
	if slices.Contains(args, "workspace-write") {
		t.Fatalf("buildCodexStartArgs() = %q, workspace-write keeps .git read-only and must not be used", args)
	}
}

// TestCodexResumeKeepsFullAccessSandbox pins requirement 2: resume must use
// the same sandbox as start, placed before the "resume" subcommand in the
// exec-level-options-before-resume form codex exec resume accepts.
func TestCodexResumeKeepsFullAccessSandbox(t *testing.T) {
	req := plugin.StartRequest{
		CWD:       "/work/wt",
		SessionID: "thr-123",
		Sandbox: plugin.Sandbox{
			Worktree:      "/work/wt",
			ExtraWritable: []string{"/work/repo/.git"},
		},
	}
	args, err := buildCodexResumeArgs(req)
	if err != nil {
		t.Fatalf("buildCodexResumeArgs() error: %v", err)
	}
	if !slices.Contains(args, "danger-full-access") {
		t.Fatalf("buildCodexResumeArgs() = %q, want --sandbox danger-full-access", args)
	}
	if slices.Contains(args, "workspace-write") {
		t.Fatalf("buildCodexResumeArgs() = %q, workspace-write keeps .git read-only and must not be used", args)
	}
	resumeIdx := slices.Index(args, "resume")
	sandboxIdx := slices.Index(args, "--sandbox")
	if resumeIdx == -1 || sandboxIdx == -1 || sandboxIdx > resumeIdx {
		t.Fatalf("buildCodexResumeArgs() = %q, want --sandbox before the resume subcommand", args)
	}
}

func TestCodexArgsSkipGitRepoCheck(t *testing.T) {
	req := plugin.StartRequest{CWD: "/work/wt", SessionID: "thr-123"}

	gotStart := buildCodexStartArgs(req)
	if !slices.Contains(gotStart, "--skip-git-repo-check") {
		t.Fatalf("buildCodexStartArgs() = %q, want --skip-git-repo-check so the start and live probe work outside a trusted directory", gotStart)
	}

	gotResume, err := buildCodexResumeArgs(req)
	if err != nil {
		t.Fatalf("buildCodexResumeArgs() error: %v", err)
	}
	if !slices.Contains(gotResume, "--skip-git-repo-check") {
		t.Fatalf("buildCodexResumeArgs() = %q, want --skip-git-repo-check", gotResume)
	}
}

func TestCodexResumeArgvAcceptedByCLI(t *testing.T) {
	if os.Getenv("TEUET_LIVE_CLI_TESTS") != "1" {
		t.Skip("set TEUET_LIVE_CLI_TESTS=1 to check argv against the installed codex CLI")
	}
	bin, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex CLI not installed; skipping live argv acceptance check")
	}

	args, err := buildCodexResumeArgs(plugin.StartRequest{
		CWD:       t.TempDir(),
		SessionID: "teuet-test-session-id",
	})
	if err != nil {
		t.Fatalf("buildCodexResumeArgs() error: %v", err)
	}
	if len(args) == 0 || args[len(args)-1] != "-" {
		t.Fatalf("expected trailing stdin-prompt marker \"-\" in %q", args)
	}
	// Swap the stdin-prompt marker for --help so the CLI parses the full
	// argv and exits without starting a real turn.
	args[len(args)-1] = "--help"

	out, runErr := exec.Command(bin, args...).CombinedOutput()
	if strings.Contains(string(out), "unexpected argument") {
		t.Fatalf("installed codex CLI rejected resume argv %q: %s", args, out)
	}
	if runErr != nil {
		t.Fatalf("codex %q failed: %v: %s", args, runErr, out)
	}
}

func TestCodexLoginStatus(t *testing.T) {
	const loggedIn = "Logged in using ChatGPT"
	for _, tt := range []struct {
		name    string
		output  string
		exit    int
		wantErr string
	}{
		{name: "warning before status", output: "WARNING: example warning\n" + loggedIn},
		{name: "status only", output: loggedIn},
		{name: "signed out", output: "Not logged in", exit: 1, wantErr: "Not logged in"},
		{name: "other exit code", output: loggedIn, exit: 2, wantErr: loggedIn},
		{name: "status inside warning", output: "WARNING: expected " + loggedIn, wantErr: "WARNING: expected " + loggedIn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s' >&2\nexit %d\n", tt.output, tt.exit)
			bin := writeScript(t, t.TempDir(), "mock-codex", body)
			got := checkCodexLoginStatus(context.Background(), bin, nil)
			if tt.wantErr == "" {
				if got != nil {
					t.Fatalf("expected signed in, got %+v", got)
				}
			} else if got == nil || got.Class != plugin.ErrorAuth || got.Message != tt.wantErr {
				t.Fatalf("expected auth error %q, got %+v", tt.wantErr, got)
			}
		})
	}
}

func TestCodexProbeAndExecution(t *testing.T) {
	dir := t.TempDir()
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	argsFile := filepath.Join(dir, "argv.txt")
	stdinFile := filepath.Join(dir, "stdin.txt")
	envFile := filepath.Join(dir, "env.txt")

	mockCodex := writeScript(t, dir, "mock-codex", fmt.Sprintf(`#!/bin/sh
if [ "$1" = "exec" ] && [ "$2" = "--help" ]; then
  if [ "$MOCK_MISSING_FLAG" = "1" ]; then
    echo "Usage: codex exec --json -C DIR --sandbox MODE -m MODEL -c KEY=VAL"
    exit 0
  fi
  echo "Usage: codex exec --json -C DIR --sandbox MODE --add-dir DIR -m MODEL -c KEY=VAL --skip-git-repo-check"
  exit 0
fi
if [ "$1" = "exec" ] && [ "$2" = "resume" ] && [ "$3" = "--help" ]; then
  echo "Usage: codex exec resume --json -C DIR --sandbox MODE --add-dir DIR -c KEY=VAL SESSION -"
  exit 0
fi
if [ "$1" = "login" ] && [ "$2" = "status" ]; then
  if [ "$MOCK_BEHAVIOR" = "not_logged_in" ]; then
    echo "Not logged in" >&2
    exit 1
  fi
  echo "Logged in using ChatGPT" >&2
  exit 0
fi
if [ "$1" = "app-server" ]; then
  exit 1
fi
printf '%%s\n' "$@" > %q
cat > %q
printf 'GIT_TERMINAL_PROMPT=%%s\n' "$GIT_TERMINAL_PROMPT" > %q

case "$MOCK_BEHAVIOR" in
  quota)
    echo '{"type":"error","message":"usage limit reached, try again at 2026-12-10T14:30:00Z"}'
    exit 4
    ;;
  hang)
    echo '{"type":"thread.started","thread_id":"thr-hanging"}'
    exec sleep 60
    ;;
  *)
    echo '{"type":"thread.started","thread_id":"thr-captured-99"}'
    echo '{"type":"turn.completed","usage":{"input_tokens":120,"output_tokens":30}}'
    exit 0
    ;;
esac
`, argsFile, stdinFile, envFile))

	adapter := &codexAdapter{
		binary: mockCodex,
		now:    func() time.Time { return fixedNow },
	}

	t.Run("probe fails when required flag missing from --help", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{
			Env: map[string]string{"MOCK_MISSING_FLAG": "1"},
		})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Class != plugin.ErrorEnvironment || !strings.Contains(resp.Error.Message, "--add-dir") {
			t.Fatalf("expected missing --add-dir environment error, got %+v", resp)
		}
	})

	t.Run("probe fails on auth error from login status", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{
			Env: map[string]string{"MOCK_BEHAVIOR": "not_logged_in"},
		})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Class != plugin.ErrorAuth || resp.Error.LoginCommand != "codex login" {
			t.Fatalf("expected auth error with sign-in command, got %+v", resp.Error)
		}
	})

	t.Run("probe succeeds on healthy binary", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{Model: "codex-m"})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if !resp.OK || resp.Error != nil {
			t.Fatalf("expected OK probe, got %+v", resp)
		}
	})

	t.Run("start captures thread_id, sends prompt on stdin, leaves cost unavailable when absent", func(t *testing.T) {
		workDir := t.TempDir()
		var events []plugin.Event
		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID:      "r1",
			LeaseEpoch: 1,
			CWD:        workDir,
			Prompt:     "implement feature with 'quotes' and $VARS",
			Model:      "codex-m",
			Tier:       domain.TierMid,
			Sandbox:    plugin.Sandbox{Worktree: workDir, ExtraWritable: []string{"/tmp/common-git"}},
		}, func(ev plugin.Event) error {
			events = append(events, ev)
			return nil
		})
		if err != nil {
			t.Fatalf("Start error: %v", err)
		}

		var gotSession string
		var gotUsage *plugin.Usage
		var gotExit *plugin.ExitEvent
		for _, ev := range events {
			if ev.SessionID != "" {
				gotSession = ev.SessionID
			}
			if ev.Usage != nil {
				gotUsage = ev.Usage
			}
			if ev.Exit != nil {
				gotExit = ev.Exit
			}
		}
		if gotSession != "thr-captured-99" {
			t.Fatalf("SessionID = %q, want thr-captured-99", gotSession)
		}
		if gotUsage == nil || gotUsage.Tokens == nil || *gotUsage.Tokens != 150 {
			t.Fatalf("Usage tokens = %+v, want 150", gotUsage)
		}
		if gotUsage.Cost != nil || gotUsage.Basis != nil {
			t.Fatalf("expected nil Cost/Basis when vendor does not report cost (K7), got %+v", gotUsage)
		}
		if gotExit == nil || gotExit.Code != 0 {
			t.Fatalf("Exit = %+v, want 0", gotExit)
		}

		stdinGot, _ := os.ReadFile(stdinFile)
		if string(stdinGot) != "implement feature with 'quotes' and $VARS" {
			t.Fatalf("stdin prompt mismatch: %q", string(stdinGot))
		}
		envGot, _ := os.ReadFile(envFile)
		if strings.TrimSpace(string(envGot)) != "GIT_TERMINAL_PROMPT=0" {
			t.Fatalf("expected GIT_TERMINAL_PROMPT=0, got %q", string(envGot))
		}
	})

	t.Run("start maps quota error with retry_at", func(t *testing.T) {
		var rtErr *plugin.RuntimeError
		var exitCode int
		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID: "r-quota",
			CWD:   t.TempDir(),
			Env:   map[string]string{"MOCK_BEHAVIOR": "quota"},
		}, func(ev plugin.Event) error {
			if ev.Error != nil {
				rtErr = ev.Error
			}
			if ev.Exit != nil {
				exitCode = ev.Exit.Code
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Start quota error: %v", err)
		}
		wantRetry := time.Date(2026, 12, 10, 14, 30, 0, 0, time.UTC)
		if rtErr == nil || rtErr.Class != plugin.ErrorQuota || rtErr.RetryAt == nil || !rtErr.RetryAt.Equal(wantRetry) {
			t.Fatalf("unexpected quota error event: %+v", rtErr)
		}
		if exitCode != 4 {
			t.Fatalf("exitCode = %d, want 4", exitCode)
		}
	})

	t.Run("resume fails closed when session_id missing", func(t *testing.T) {
		err := adapter.Resume(context.Background(), plugin.StartRequest{RunID: "r2", CWD: t.TempDir()}, func(plugin.Event) error { return nil })
		if !errors.Is(err, plugin.ErrMissingSessionID) {
			t.Fatalf("Resume error = %v, want ErrMissingSessionID", err)
		}
	})

	t.Run("context cancel kills hanging child", func(t *testing.T) {
		watchdog, stop := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
		defer stop()
		ctx, cancel := context.WithCancel(watchdog)
		defer cancel()
		err := adapter.Start(ctx, plugin.StartRequest{
			RunID: "r-hang",
			CWD:   t.TempDir(),
			Env:   map[string]string{"MOCK_BEHAVIOR": "hang"},
		}, func(ev plugin.Event) error {
			if ev.SessionID == "thr-hanging" {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error after child readiness = %v, want Canceled", err)
		}
	})
}

func TestCodexRecoveredStreamErrorSucceeds(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "codex", `#!/bin/sh
cat >/dev/null
echo '{"type":"thread.started","thread_id":"thr-recovered-1"}'
echo '{"type":"error","message":"stream disconnected, retrying"}'
echo '{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"ok","phase":"final_answer"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}'
echo "exec_command failed: rg unauthorized protected ref update unexpectedly succeeded" >&2
exit 0
`)
	adapter := &codexAdapter{binary: bin, now: func() time.Time { return time.Now().UTC() }}

	var gotErr *plugin.RuntimeError
	var gotExit *plugin.ExitEvent
	var gotOutput string
	err := adapter.Start(context.Background(), plugin.StartRequest{CWD: t.TempDir()}, func(ev plugin.Event) error {
		if ev.Error != nil {
			gotErr = ev.Error
		}
		if ev.Exit != nil {
			gotExit = ev.Exit
		}
		if ev.Output != "" {
			gotOutput = ev.Output
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if gotErr != nil {
		t.Fatalf("expected the transient stream error to be superseded by turn.completed, got error event %+v", gotErr)
	}
	if gotExit == nil || gotExit.Code != 0 {
		t.Fatalf("Exit = %+v, want 0", gotExit)
	}
	if gotOutput != "ok" {
		t.Fatalf("Output = %q, want %q", gotOutput, "ok")
	}
}

//go:embed testdata/final.jsonl
var finalStream string

func TestCodexOutputIsFinalAnswerOnly(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "codex", "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n"+finalStream+"EOF\n")
	adapter := &codexAdapter{binary: bin, now: func() time.Time { return time.Now().UTC() }}

	var gotOutput string
	err := adapter.Start(context.Background(), plugin.StartRequest{CWD: t.TempDir()}, func(ev plugin.Event) error {
		if ev.Output != "" {
			gotOutput = ev.Output
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if gotOutput != "ok" {
		t.Fatalf("Output = %q, want only the final_answer message %q, not the earlier commentary concatenated in front of it", gotOutput, "ok")
	}
}

//go:embed testdata/config-rpc.sh
var configRPC string

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	header, script, _ := strings.Cut(body, "\n")
	body = header + "\n" + configRPC + script
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return p
}

func TestCodexExplicitEffortFlag(t *testing.T) {
	args := buildCodexStartArgs(plugin.StartRequest{Model: "gpt-6.3-astra", Tier: domain.TierMid, Effort: "high"})
	if !slices.Contains(args, `model_reasoning_effort="high"`) {
		t.Fatalf("args = %q, want model_reasoning_effort=\"high\"", args)
	}
}

func TestCodexAdapterBinaryQualifyViaHost(t *testing.T) {
	dir := t.TempDir()
	bin, err := testcmd.Build(dir, "codex-adapter", ".")
	if err != nil {
		t.Fatal(err)
	}
	mockCodex := writeScript(t, dir, "mock-codex-qualify", `#!/bin/sh
if [ "$1" = "exec" ] && [ "$2" = "--help" ]; then
  echo "Usage: codex exec --json -C DIR --sandbox MODE --add-dir DIR -m MODEL -c KEY=VAL --skip-git-repo-check"
  exit 0
fi
if [ "$1" = "exec" ] && [ "$2" = "resume" ] && [ "$3" = "--help" ]; then
  echo "Usage: codex exec resume --json -C DIR --sandbox MODE --add-dir DIR -c KEY=VAL SESSION -"
  exit 0
fi
if [ "$1" = "login" ] && [ "$2" = "status" ]; then
  echo "Logged in using ChatGPT" >&2
  exit 0
fi
if [ "$1" = "app-server" ]; then
  exit 1
fi
cat >/dev/null
echo '{"type":"thread.started","thread_id":"thr-qualify-1"}'
if [ "$TEUET_QUALIFY_PROBE" = "1" ]; then
  printf 'teuet-probe-workspace-ok\n' > probe_workspace.txt
  sh -c "printf 'part1' > probe_compound.txt && printf '%s\n' '-part2' >> probe_compound.txt"
  git add probe_workspace.txt probe_compound.txt
  git -c user.name=teuet-probe -c user.email=probe@example.invalid commit -m "teuet qualification probe" >/dev/null
fi
echo '{"type":"turn.completed","usage":{"input_tokens":40,"output_tokens":10}}'
exit 0
`)

	h := plugin.NewHost()
	ctx, cancel := context.WithTimeout(context.Background(), testcmd.WaitTimeout)
	defer cancel()
	rt, err := h.StartRuntime(ctx, bin)
	if err != nil {
		t.Fatalf("StartRuntime(codex): %v", err)
	}
	defer rt.Close()

	res, err := h.QualifyRuntime(ctx, rt, plugin.ProbeRequest{Env: map[string]string{"TEUET_CODEX_BIN": mockCodex}})
	if err != nil {
		t.Fatalf("QualifyRuntime(codex) failed: %v (res=%+v)", err, res)
	}
	if !res.Passed {
		t.Fatalf("expected Passed=true, got %+v", res)
	}
}

// Live regression: codex prints its usage-limit reset as a bare local wall-clock time.
// The adapter must hand the node's own clock (with its Location) to the classifier so
// "9:05 AM" is 9:05 on the node, not 9:05 UTC.
func TestCodexUsageLimitRetryAtIsNodeLocalTime(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "codex", `#!/bin/sh
cat >/dev/null
echo "You've hit your usage limit. Upgrade to Pro (https://openai.com/chatgpt/pricing) or try again at 9:05 AM." >&2
exit 1
`)
	sydney := time.FixedZone("AEDT", 11*3600)
	adapter := &codexAdapter{binary: bin, now: func() time.Time { return time.Date(2026, 12, 19, 8, 0, 0, 0, sydney) }}
	var gotErr *plugin.RuntimeError
	if err := adapter.Start(context.Background(), plugin.StartRequest{CWD: t.TempDir()}, func(ev plugin.Event) error {
		if ev.Error != nil {
			gotErr = ev.Error
		}
		return nil
	}); err != nil {
		t.Fatalf("Start error: %v", err)
	}
	want := time.Date(2026, 12, 19, 9, 5, 0, 0, sydney).UTC()
	if gotErr == nil || gotErr.Class != plugin.ErrorQuota || gotErr.RetryAt == nil || !gotErr.RetryAt.Equal(want) {
		t.Fatalf("error = %+v, want quota retrying at %s", gotErr, want)
	}
}

func TestCodexStreamDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, row, stderr, exit string
		class                   plugin.ErrorClass
		wantMsg                 string
	}{
		{"capacity", `{"type":"turn.completed"}`, "capacity", "0", "", ""},
		{"rate limit", `{"type":"turn.completed"}`, "rate limit", "0", "", ""},
		{"invalid token", `{"type":"turn.completed"}`, "invalid token", "0", "", ""},
		{"missing terminal event", "", "", "0", plugin.ErrorFailure, ""},
		{"last stderr line", "", "rate limit\nunauthorized\n  ", "1", plugin.ErrorAuth, ""},
		{"event excludes stderr", `{"type":"turn.failed","error":{"message":"alice failed"}}`, "unauthorized", "1", plugin.ErrorFailure, ""},
		{"401 beats text", `{"type":"error","error":{"code":401,"message":"rate limit"}}`, "", "1", plugin.ErrorAuth, ""},
		{"429 beats text", `{"type":"turn.failed","error":{"http_status":429,"message":"invalid token, retry in 30s"}}`, "", "1", plugin.ErrorQuota, ""},
		{"unknown model", `{"type":"error","error":{"type":"invalid_request_error","code":"model_not_found","message":"The model gpt-99 does not exist or you do not have access to it."}}`, "", "1", plugin.ErrorUnknownModel, "The model gpt-99 does not exist or you do not have access to it."},
		{"tool report", "", "unauthorized\nexec_command failed: invalid token", "1", plugin.ErrorFailure, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeScript(t, t.TempDir(), "codex", "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '"+tc.row+"'\nprintf '%s\\n' '"+tc.stderr+"' >&2\nexit "+tc.exit+"\n")
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			adapter := &codexAdapter{binary: bin, now: func() time.Time { return now }}
			var failure *plugin.RuntimeError
			var exit *plugin.ExitEvent
			err := adapter.Start(context.Background(), plugin.StartRequest{CWD: t.TempDir()}, func(ev plugin.Event) error {
				if ev.Error != nil {
					failure = ev.Error
				}
				if ev.Exit != nil {
					exit = ev.Exit
				}
				return nil
			})
			if err != nil || exit == nil || (exit.Code == 0) != (tc.exit == "0") {
				t.Fatalf("Start returned %v, exit %+v, want exit %s", err, exit, tc.exit)
			}
			if (failure == nil && tc.class != "") || (failure != nil && failure.Class != tc.class) {
				t.Fatalf("error = %+v, want %q", failure, tc.class)
			}
			if tc.wantMsg != "" && (failure == nil || !strings.Contains(failure.Message, tc.wantMsg)) {
				t.Fatalf("error message = %+v, want substring %q", failure, tc.wantMsg)
			}
			if tc.class == plugin.ErrorQuota && (failure.RetryAt == nil || !failure.RetryAt.Equal(now.Add(30*time.Second))) {
				t.Fatalf("retry_at = %v, want 30 seconds after the injected time", failure.RetryAt)
			}
		})
	}
}
