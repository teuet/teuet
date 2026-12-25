package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/plugins/runtime/internal"
)

// TestSessionSizeIsTheLastStep: the size is what the last step of the run itself read and wrote, not
// the sum of the steps and not that of a subagent.
func TestSessionSizeIsTheLastStep(t *testing.T) {
	step := func(parent string, cached int) string {
		return fmt.Sprintf(`{"type":"assistant","parent_tool_use_id":%s,"message":{"content":[],"usage":{"input_tokens":2,"cache_creation_input_tokens":30,"cache_read_input_tokens":%d,"output_tokens":5}}}`, parent, cached)
	}
	stream := strings.Join([]string{step("null", 1000), step("null", 2000), step(`"toolu_1"`, 70000),
		`{"type":"result","subtype":"success","result":"ok","usage":{"input_tokens":73111,"output_tokens":15}}`}, "\n")
	bin := writeScript(t, t.TempDir(), "claude", "#!/bin/sh\ncat <<'EOF'\n"+stream+"\nEOF\n")
	var last *plugin.Usage
	if err := (&claudeAdapter{binary: bin}).Start(t.Context(), plugin.StartRequest{CWD: t.TempDir()}, func(ev plugin.Event) error {
		if ev.Usage != nil {
			last = ev.Usage
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if last == nil || last.Context == nil || *last.Context != 2037 {
		t.Fatalf("last usage = %+v, want a session of 2037 tokens", last)
	}
}

func TestCostIsEmittedBeforeChildExit(t *testing.T) {
	dir := t.TempDir()
	script := `printf '%s\n' '{"type":"result","subtype":"success","total_cost_usd":0.5}'
while [ ! -f "$USAGE_ACK" ]; do sleep 0.01; done
`
	bin := writeScript(t, dir, "claude", "#!/bin/sh\n"+script)
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "test-session" }}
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
	if err != nil || !slices.Equal(got, []float64{0.5}) {
		t.Fatalf("cost events = %v, error = %v", got, err)
	}
}

func TestClaudeArgvTemplates(t *testing.T) {
	req := plugin.StartRequest{
		RunID:      "run-1",
		LeaseEpoch: 1,
		CWD:        "/work/wt",
		Model:      "claude-sonnet",
		Tier:       domain.TierStrong,
		Prompt:     "prompt stays on stdin",
		Sandbox: plugin.Sandbox{
			Worktree:      "/work/wt",
			ExtraWritable: []string{"/work/repo/.git"},
		},
	}

	gotStart := buildClaudeStartArgs(req, "11111111-2222-4333-8444-555555555555")
	wantStart := []string{
		"-p",
		"--session-id", "11111111-2222-4333-8444-555555555555",
		"--model", "claude-sonnet",
		"--effort", "max",
		"--permission-mode", "bypassPermissions",
		"--add-dir", "/work/repo/.git",
		"--output-format", "stream-json",
		"--verbose",
	}
	if !slices.Equal(gotStart, wantStart) {
		t.Fatalf("buildClaudeStartArgs() = %q, want %q", gotStart, wantStart)
	}

	if _, err := buildClaudeResumeArgs(req); !errors.Is(err, plugin.ErrMissingSessionID) {
		t.Fatalf("buildClaudeResumeArgs(empty) = %v, want ErrMissingSessionID", err)
	}

	req.SessionID = "11111111-2222-4333-8444-555555555555"
	gotResume, err := buildClaudeResumeArgs(req)
	if err != nil {
		t.Fatalf("buildClaudeResumeArgs() error: %v", err)
	}
	wantResume := []string{
		"-p",
		"--resume", "11111111-2222-4333-8444-555555555555",
		"--effort", "max",
		"--permission-mode", "bypassPermissions",
		"--add-dir", "/work/repo/.git",
		"--output-format", "stream-json",
		"--verbose",
	}
	if !slices.Equal(gotResume, wantResume) {
		t.Fatalf("buildClaudeResumeArgs() = %q, want %q", gotResume, wantResume)
	}
	if slices.Contains(gotResume, "--model") {
		t.Fatalf("resume argv must not repeat --model")
	}
}

// TestIsolateUserConfigPassesProjectOnlyArgs verifies that with node run
// isolate_user_config (carried as a Start request env entry), the claude adapter's argv
// includes the restricted setting source that excludes the node owner's global
// CLAUDE.md, memory, skills, hooks, and MCP servers from the run (SPEC §9.3, §12.2;
// dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). Without the flag, argv is unchanged.
func TestIsolateUserConfigPassesProjectOnlyArgs(t *testing.T) {
	base := plugin.StartRequest{CWD: "/work/wt", Model: "claude-sonnet"}

	plain := buildClaudeStartArgs(base, "11111111-2222-4333-8444-555555555555")
	if slices.Contains(plain, "--setting-sources") {
		t.Fatalf("argv without isolate_user_config should not restrict settings: %q", plain)
	}

	isolated := base
	isolated.Env = map[string]string{runtimecli.IsolateUserConfigEnv: "1"}
	gotArgs := buildClaudeStartArgs(isolated, "11111111-2222-4333-8444-555555555555")
	idx := slices.Index(gotArgs, "--setting-sources")
	if idx < 0 || idx+1 >= len(gotArgs) || gotArgs[idx+1] != "project" {
		t.Fatalf("buildClaudeStartArgs() with isolate_user_config = %q, want --setting-sources project", gotArgs)
	}
}

// The connectors of the owner's account come from no setting source, so an environment switch keeps
// them out of an isolated run, and only out of that.
func TestIsolateUserConfigLeavesOutAccountConnectors(t *testing.T) {
	t.Setenv("ENABLE_CLAUDEAI_MCP_SERVERS", "")
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	bin := writeScript(t, dir, "claude", "#!/bin/sh\ncat >/dev/null\nprintf '%s' \"$ENABLE_CLAUDEAI_MCP_SERVERS\" > \""+seen+"\"\n")
	for isolate, want := range map[string]string{"1": "false", "": ""} {
		req := plugin.StartRequest{CWD: dir, Env: map[string]string{runtimecli.IsolateUserConfigEnv: isolate}}
		if err := (&claudeAdapter{binary: bin}).Start(t.Context(), req, func(plugin.Event) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(seen); err != nil || string(got) != want {
			t.Errorf("isolate %q: connectors switch = %q, %v; want %q", isolate, got, err, want)
		}
	}
}

func TestClaudeProbeAndExecution(t *testing.T) {
	dir := t.TempDir()
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	argsFile := filepath.Join(dir, "argv.txt")
	stdinFile := filepath.Join(dir, "stdin.txt")

	mockClaude := writeScript(t, dir, "mock-claude", fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ]; then
  if [ "$MOCK_MISSING_PERM" = "1" ]; then
    echo "Usage: claude -p --session-id ID --resume ID --model M --effort E --output-format F --verbose"
    exit 0
  fi
  echo "Usage: claude -p --session-id ID --resume ID --model M --effort E --permission-mode MODE --add-dir DIR --output-format F --verbose"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  if [ "$MOCK_AUTH_STATUS" = "loggedout" ]; then
    echo '{"loggedIn":false}'
    exit 1
  fi
  echo '{"loggedIn":true}'
  exit 0
fi
printf '%%s\n' "$@" > %q
cat > %q

case "$MOCK_BEHAVIOR" in
  quota)
    echo '{"type":"result","subtype":"error","is_error":true,"result":"usage limit reached, try again at 2026-12-10T16:00:00Z"}'
    exit 1
    ;;
  assistant_only)
    echo '{"type":"assistant","message":{"usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":200,"output_tokens":25}}}'
    echo '{"type":"assistant","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":20,"output_tokens":5}}}'
    exit 0
    ;;
  hang)
    sleep 30
    exit 0
    ;;
  *)
    echo '{"type":"assistant","message":{"usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":200,"output_tokens":25}}}'
    echo '{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.042,"usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":200,"output_tokens":25}}'
    exit 0
    ;;
esac
`, argsFile, stdinFile))

	adapter := &claudeAdapter{
		binary: mockClaude,
		now:    func() time.Time { return fixedNow },
		newID:  func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" },
	}

	t.Run("probe fails when --permission-mode absent from --help", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{
			Env: map[string]string{"MOCK_MISSING_PERM": "1", "HOME": t.TempDir()},
		})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Class != plugin.ErrorEnvironment || !strings.Contains(resp.Error.Message, "--permission-mode") {
			t.Fatalf("expected missing --permission-mode error, got %+v", resp)
		}
	})

	// probe reports auth error pins dossier id-23EOEEXZ43R4372C6G3IG6HVAZ requirement 2: the
	// probe's only credential signal is the CLI's own read-only "auth status" subcommand, not
	// a model turn; a logged-out response there is reported as an auth-class failure.
	t.Run("probe reports auth error", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{
			Env: map[string]string{"MOCK_AUTH_STATUS": "loggedout", "HOME": t.TempDir()},
		})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Class != plugin.ErrorAuth {
			t.Fatalf("expected auth failure, got %+v", resp)
		}
	})

	t.Run("probe succeeds on healthy binary", func(t *testing.T) {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{Model: "claude-sonnet", Env: map[string]string{"HOME": t.TempDir()}})
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		if !resp.OK || resp.Error != nil {
			t.Fatalf("expected healthy probe, got %+v", resp)
		}
	})

	t.Run("start assigns session id and reports stream-json usage and measured cost", func(t *testing.T) {
		var gotSession string
		var gotUsage *plugin.Usage
		var gotExit *plugin.ExitEvent

		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID:  "r1",
			CWD:    t.TempDir(),
			Prompt: "ship it",
			Model:  "claude-sonnet",
			Tier:   domain.TierMid,
		}, func(ev plugin.Event) error {
			if ev.SessionID != "" {
				gotSession = ev.SessionID
			}
			if ev.Usage != nil {
				gotUsage = ev.Usage
			}
			if ev.Exit != nil {
				gotExit = ev.Exit
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Start error: %v", err)
		}
		if gotSession != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" {
			t.Fatalf("SessionID = %q, want assigned UUID", gotSession)
		}
		if gotUsage == nil || gotUsage.Tokens == nil || *gotUsage.Tokens != 375 {
			t.Fatalf("Usage tokens = %+v, want 375", gotUsage)
		}
		if gotUsage.Cost == nil || *gotUsage.Cost != 0.042 || gotUsage.Basis == nil || *gotUsage.Basis != domain.BasisMeasured {
			t.Fatalf("Usage cost = %+v, want 0.042 measured", gotUsage)
		}
		if gotExit == nil || gotExit.Code != 0 {
			t.Fatalf("Exit = %+v, want 0", gotExit)
		}
		stdinGot, _ := os.ReadFile(stdinFile)
		if string(stdinGot) != "ship it" {
			t.Fatalf("stdin prompt = %q, want 'ship it'", string(stdinGot))
		}
	})

	t.Run("assistant-only stream sums cache token fields and leaves cost unavailable", func(t *testing.T) {
		var gotUsage *plugin.Usage
		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID: "r2",
			CWD:   t.TempDir(),
			Env:   map[string]string{"MOCK_BEHAVIOR": "assistant_only"},
		}, func(ev plugin.Event) error {
			if ev.Usage != nil {
				gotUsage = ev.Usage
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Start error: %v", err)
		}
		// (100+50+200+25) + (10+0+20+5) = 410
		if gotUsage == nil || gotUsage.Tokens == nil || *gotUsage.Tokens != 410 {
			t.Fatalf("Usage = %+v, want 410 tokens", gotUsage)
		}
		if gotUsage.Cost != nil || gotUsage.Basis != nil {
			t.Fatalf("expected nil Cost/Basis when result cost omitted (K7), got %+v", gotUsage)
		}
	})

	t.Run("quota error maps retry_at", func(t *testing.T) {
		var rtErr *plugin.RuntimeError
		err := adapter.Start(context.Background(), plugin.StartRequest{
			RunID: "r-q",
			CWD:   t.TempDir(),
			Env:   map[string]string{"MOCK_BEHAVIOR": "quota"},
		}, func(ev plugin.Event) error {
			if ev.Error != nil {
				rtErr = ev.Error
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Start quota error: %v", err)
		}
		wantRetry := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
		if rtErr == nil || rtErr.Class != plugin.ErrorQuota || rtErr.RetryAt == nil || !rtErr.RetryAt.Equal(wantRetry) {
			t.Fatalf("unexpected quota error: %+v", rtErr)
		}
	})

	t.Run("resume fails closed without session_id and omits --model with session_id", func(t *testing.T) {
		if err := adapter.Resume(context.Background(), plugin.StartRequest{RunID: "r3", CWD: t.TempDir()}, func(plugin.Event) error { return nil }); !errors.Is(err, plugin.ErrMissingSessionID) {
			t.Fatalf("Resume empty session = %v, want ErrMissingSessionID", err)
		}
		err := adapter.Resume(context.Background(), plugin.StartRequest{
			RunID:     "r3",
			SessionID: "sess-existing",
			Model:     "claude-sonnet",
			Tier:      domain.TierHigh,
			CWD:       t.TempDir(),
		}, func(plugin.Event) error { return nil })
		if err != nil {
			t.Fatalf("Resume error: %v", err)
		}
		argvRaw, _ := os.ReadFile(argsFile)
		if strings.Contains(string(argvRaw), "--model") {
			t.Fatalf("resume argv unexpectedly included --model: %q", string(argvRaw))
		}
		if !strings.Contains(string(argvRaw), "--permission-mode\nbypassPermissions") {
			t.Fatalf("resume argv missing --permission-mode bypassPermissions: %q", string(argvRaw))
		}
	})

	t.Run("context cancel kills hanging child", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		err := adapter.Start(ctx, plugin.StartRequest{
			RunID: "r-hang",
			CWD:   t.TempDir(),
			Env:   map[string]string{"MOCK_BEHAVIOR": "hang"},
		}, func(plugin.Event) error { return nil })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Start hang error = %v, want DeadlineExceeded", err)
		}
	})
}

// TestClaudeProbeNeverRunsUsagePrompt: "claude usage" is a prompt, not a read-only
// subcommand, so the probe must never invoke it (each call would be a paid agent turn); the
// quota reading is reported unavailable with a reason instead (SPEC §1.3 K7).
func TestClaudeProbeNeverRunsUsagePrompt(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "usage-called")
	bin := writeScript(t, dir, "mock-claude", `#!/bin/sh
if [ "$1" = "usage" ]; then touch "`+marker+`"; exit 0; fi
if [ "$1" = "--help" ]; then
  echo "Usage: claude -p --session-id ID --resume ID --model M --effort E --permission-mode MODE --add-dir DIR --output-format F --verbose"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo '{"loggedIn":true}'
  exit 0
fi
exit 1
`)
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" }}
	// No credentials file under this isolated HOME, so the OAuth usage read has no token
	// to use either; this pins that the CLI itself is still never asked to run "usage".
	resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{Env: map[string]string{"HOME": dir}})
	if err != nil {
		t.Fatalf("Probe error: %v", err)
	}
	if !resp.OK || resp.Error != nil {
		t.Fatalf("Probe() = %+v, want the auth probe itself to succeed", resp)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal(`probe ran "claude usage", which is a paid agent turn, not a read-only source`)
	}
	if resp.QuotaUnavailable != plugin.QuotaSourceUnavailable || resp.RemainingPercent != nil || resp.RemainingUnits != nil {
		t.Fatalf("Probe() = %+v, want quota unavailable (%s) and no guessed reading", resp, plugin.QuotaSourceUnavailable)
	}
}

// TestClaudeUsageFromOAuthEndpoint pins dossier id-23EOEEXZ43R4372C6G3IG6HVAZ requirement 2: a
// healthy probe reads the claude CLI's own OAuth usage endpoint (the one its own /usage view
// reads) with the node's existing OAuth access token from the credentials file, the
// anthropic-beta header, and a claude-cli User-Agent, and reports the governing
// (lower-remaining) window of five_hour/seven_day, scaled to RemainingUnits/CapacityUnits.
func TestClaudeUsageFromOAuthEndpoint(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	creds := `{"claudeAiOauth":{"accessToken":"sk-ant-oat-test-token"}}`
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotAuth, gotBeta, gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotBeta = r.Header.Get("anthropic-beta")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"five_hour": {"utilization": 16, "resets_at": "2026-12-18T20:00:00Z"},
			"seven_day": {"utilization": 92, "resets_at": "2026-12-25T06:43:24Z"}
		}`))
	}))
	defer server.Close()

	bin := writeScript(t, dir, "mock-claude", `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "Usage: claude -p --session-id ID --resume ID --model M --effort E --permission-mode MODE --add-dir DIR --output-format F --verbose"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo '{"loggedIn":true}'
  exit 0
fi
exit 1
`)
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" }}
	resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{
		Env: map[string]string{"HOME": home, "TEUET_CLAUDE_OAUTH_USAGE_URL": server.URL},
	})
	if err != nil {
		t.Fatalf("Probe error: %v", err)
	}
	if !resp.OK || resp.Error != nil || resp.QuotaUnavailable != "" {
		t.Fatalf("Probe() = %+v, want OK with no error and no QuotaUnavailable", resp)
	}
	if gotAuth != "Bearer sk-ant-oat-test-token" {
		t.Fatalf("Authorization header = %q, want Bearer token from the credentials file", gotAuth)
	}
	if gotBeta != "oauth-2025-04-20" {
		t.Fatalf("anthropic-beta header = %q, want oauth-2025-04-20", gotBeta)
	}
	if !strings.Contains(gotUA, "claude-cli") {
		t.Fatalf("User-Agent = %q, want a claude-cli user agent", gotUA)
	}
	// seven_day (92%% used, 8 remaining) governs over five_hour (16%% used, 84 remaining).
	if resp.RemainingPercent == nil || *resp.RemainingPercent != 8 {
		t.Fatalf("RemainingPercent = %v, want 8 (the lower-remaining, governing window)", resp.RemainingPercent)
	}
	if resp.Window != "7d" {
		t.Fatalf("Window = %q, want %q", resp.Window, "7d")
	}
	wantResetsAt := time.Date(2026, 12, 25, 6, 43, 24, 0, time.UTC)
	if resp.ResetsAt == nil || !resp.ResetsAt.Equal(wantResetsAt) {
		t.Fatalf("ResetsAt = %v, want %v", resp.ResetsAt, wantResetsAt)
	}
	if resp.RemainingUnits == nil || *resp.RemainingUnits != 800 || resp.CapacityUnits == nil || *resp.CapacityUnits != 10000 {
		t.Fatalf("RemainingUnits/CapacityUnits = %v/%v, want 800/10000", resp.RemainingUnits, resp.CapacityUnits)
	}
}

// TestClaudeUsageUnavailableWithoutCredentials pins the K7 fallback: with no credentials file
// to read a token from, the probe reports quota unavailable rather than call the endpoint at
// all, and never guesses a reading.
func TestClaudeUsageUnavailableWithoutCredentials(t *testing.T) {
	dir := t.TempDir()
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	bin := writeScript(t, dir, "mock-claude", `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "Usage: claude -p --session-id ID --resume ID --model M --effort E --permission-mode MODE --add-dir DIR --output-format F --verbose"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo '{"loggedIn":true}'
  exit 0
fi
exit 1
`)
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" }}
	resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{
		Env: map[string]string{"HOME": dir, "TEUET_CLAUDE_OAUTH_USAGE_URL": server.URL},
	})
	if err != nil {
		t.Fatalf("Probe error: %v", err)
	}
	if resp.QuotaUnavailable != plugin.QuotaSourceUnavailable {
		t.Fatalf("QuotaUnavailable = %q, want %q", resp.QuotaUnavailable, plugin.QuotaSourceUnavailable)
	}
	if called {
		t.Fatal("usage endpoint was called without a token to authenticate with")
	}
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return p
}

func TestClaudeExplicitEffortFlag(t *testing.T) {
	args := buildClaudeStartArgs(plugin.StartRequest{Model: "claude-sonnet", Tier: domain.TierMid, Effort: "xhigh"}, "sess-1")
	i := slices.Index(args, "--effort")
	if i < 0 || i+1 >= len(args) || args[i+1] != "max" {
		t.Fatalf("args = %q, want --effort max", args)
	}
}

func TestClaudeAdapterBinaryQualifyViaHost(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude-adapter")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build claude adapter: %v: %s", err, string(out))
	}
	mockClaude := writeScript(t, dir, "mock-claude-qualify", `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "Usage: claude -p --session-id ID --resume ID --model M --effort E --permission-mode MODE --add-dir DIR --output-format F --verbose"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo '{"loggedIn":true}'
  exit 0
fi
cat >/dev/null
if [ "$TEUET_QUALIFY_PROBE" = "1" ]; then
  printf 'teuet-probe-workspace-ok\n' > probe_workspace.txt
  sh -c "printf 'part1' > probe_compound.txt && printf '%s\n' '-part2' >> probe_compound.txt"
  git add probe_workspace.txt probe_compound.txt
  git -c user.name=teuet-probe -c user.email=probe@example.invalid commit -m "teuet qualification probe" >/dev/null
fi
echo '{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.005,"usage":{"input_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":10,"output_tokens":5}}'
exit 0
`)

	h := plugin.NewHost()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rt, err := h.StartRuntime(ctx, bin)
	if err != nil {
		t.Fatalf("StartRuntime(claude): %v", err)
	}
	defer rt.Close()

	wantDefaults := []struct {
		tier   domain.ModelTier
		model  string
		effort string
		cost   float64
	}{
		{domain.TierLow, "haiku", "low", 2.7},
		{domain.TierMid, "sonnet", "medium", 45.0},
		{domain.TierStrong, "opus", "medium", 90.0},
	}
	hs := rt.Handshake()
	if hs.CacheWriteReadRatio == nil || *hs.CacheWriteReadRatio != 12.5 {
		t.Errorf("CacheWriteReadRatio = %v, want 12.5", hs.CacheWriteReadRatio)
	}
	if hs.CacheWriteReadRatio1h == nil || *hs.CacheWriteReadRatio1h != 20.0 {
		t.Errorf("CacheWriteReadRatio1h = %v, want 20.0", hs.CacheWriteReadRatio1h)
	}
	defaults := hs.DefaultModels
	if len(defaults) != len(wantDefaults) {
		t.Fatalf("DefaultModels = %+v, want %d entries", defaults, len(wantDefaults))
	}
	for _, want := range wantDefaults {
		i := slices.IndexFunc(defaults, func(model plugin.DefaultModel) bool {
			return model.Tier == want.tier
		})
		if i < 0 {
			t.Fatalf("missing %s default in %+v", want.tier, defaults)
		}
		got := defaults[i]
		if got.Model != want.model || got.Effort != want.effort {
			t.Errorf("%s default = (%q, %q), want (%q, %q)", want.tier, got.Model, got.Effort, want.model, want.effort)
		}
		if got.Cost == nil || *got.Cost != want.cost {
			t.Errorf("%s default cost = %v, want %v", want.tier, got.Cost, want.cost)
		}
	}

	res, err := h.QualifyRuntime(ctx, rt, plugin.ProbeRequest{Env: map[string]string{"TEUET_CLAUDE_BIN": mockClaude, "HOME": t.TempDir()}})
	if err != nil {
		t.Fatalf("QualifyRuntime(claude) failed: %v (res=%+v)", err, res)
	}
	if !res.Passed {
		t.Fatalf("expected Passed=true, got %+v", res)
	}
}

func TestClaudeStreamDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, row, stderr, exit string
		class                   plugin.ErrorClass
		wantMsg                 string
	}{
		{"capacity", `{"type":"result","subtype":"success"}`, "capacity", "0", "", ""},
		{"rate limit", `{"type":"result","subtype":"success"}`, "rate limit", "0", "", ""},
		{"invalid token", `{"type":"result","subtype":"success"}`, "invalid token", "0", "", ""},
		{"last stderr line", "", "rate limit\nunauthorized\n  ", "1", plugin.ErrorAuth, ""},
		{"event excludes stderr", `{"type":"error","message":"alice failed"}`, "unauthorized", "1", plugin.ErrorFailure, ""},
		{"401 beats text", `{"type":"error","error":{"code":401,"message":"rate limit"}}`, "", "1", plugin.ErrorAuth, ""},
		{"429 beats text", `{"type":"result","is_error":true,"status":429,"result":"invalid token, retry in 30s"}`, "", "1", plugin.ErrorQuota, ""},
		{"structured unknown model", `{"type":"error","error":{"type":"not_found_error","message":"model: claude-99"}}`, "", "1", plugin.ErrorUnknownModel, "model: claude-99"},
		{"selected model issue", `{"type":"result","is_error":true,"result":"Issue with the selected model (claude-99). It may not exist."}`, "", "1", plugin.ErrorUnknownModel, "Issue with the selected model (claude-99). It may not exist."},
		{"non-model not_found_error stays failure", `{"type":"error","error":{"type":"not_found_error","message":"session: sess-99"}}`, "", "1", plugin.ErrorFailure, "session: sess-99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeScript(t, t.TempDir(), "claude", "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '"+tc.row+"'\nprintf '%s\\n' '"+tc.stderr+"' >&2\nexit "+tc.exit+"\n")
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			adapter := &claudeAdapter{binary: bin, newID: func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" }, now: func() time.Time { return now }}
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
			if tc.wantMsg != "" && (failure == nil || failure.Message != tc.wantMsg) {
				t.Fatalf("error message = %+v, want %q", failure, tc.wantMsg)
			}
			if tc.class == plugin.ErrorQuota && (failure.RetryAt == nil || !failure.RetryAt.Equal(now.Add(30*time.Second))) {
				t.Fatalf("retry_at = %v, want 30 seconds after the injected time", failure.RetryAt)
			}
		})
	}
}
