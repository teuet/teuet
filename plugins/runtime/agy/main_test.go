package main

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

const fakeConversationID = "2ea6424d-1dcc-4c03-b4cf-65de909869c0"

func fakeCLI(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(path, readFile(t, "testdata/fake-agy.sh"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func TestAgyStartAndResume(t *testing.T) {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: fakeCLI(t)}}
	dir := t.TempDir()
	worktree := filepath.Join(dir, "linked worktree")
	if err := os.Mkdir(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(dir, "repo", ".git")
	argvPath, envPath := filepath.Join(dir, "argv"), filepath.Join(dir, "env")
	req := plugin.StartRequest{
		Model: "agy-model", Prompt: "keep 'quotes', $vars, and `backticks`\nsecond line",
		Sandbox: plugin.Sandbox{Worktree: worktree, ExtraWritable: []string{gitDir, " "}},
		Env:     map[string]string{"TMPDIR": dir, "FAKE_AGY_ARGV": argvPath, "FAKE_AGY_ENV": envPath, "GIT_TERMINAL_PROMPT": "1"},
	}

	for _, resume := range []bool{false, true} {
		op := adapter.Start
		wantArgv := []string{"--output-format", "stream-json", "--model", "agy-model",
			"--mode", "auto", "--dangerously-skip-permissions", "--add-dir", worktree, "--add-dir", gitDir}
		if resume {
			req.SessionID = " 7a4d2903-d1ba-428d-b1c8-7cc9742e74fc "
			op = adapter.Resume
			wantArgv = append(wantArgv, "--conversation", strings.TrimSpace(req.SessionID))
		}
		var events []plugin.Event
		if err := op(context.Background(), req, func(event plugin.Event) error {
			if event.Progress == "init" {
				files, err := filepath.Glob(filepath.Join(dir, "teuet-agy-prompt-*.txt"))
				if err != nil || len(files) != 1 {
					t.Fatalf("prompt files = %v, %v", files, err)
				}
				prompt := "Your shell may start outside your working directory: run `cd '" + worktree + "'` before any command.\n\n" +
					"Read and follow the full prompt in " + strconv.Quote(filepath.ToSlash(files[0])) + ". Read it in sections if needed."
				wantArgv = append(wantArgv, "-p", prompt)
			}
			events = append(events, event)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		wantID := runtimecli.FirstText(req.SessionID, fakeConversationID)
		// events[0] is the init row's own progress line, emitted before the
		// session ID it shares the line with (SPEC §5.1, §8.3 run_silent).
		if len(events) != 5 || events[0].Progress != "init" || events[1].SessionID != wantID ||
			events[3].Output != "The rate limit docs are updated." || events[4].Exit == nil || events[4].Exit.Code != 0 {
			t.Fatalf("expected init progress, session %s, usage, and successful exit, got %+v", wantID, events)
		}
		usage := events[2].Usage
		if usage == nil || usage.Tokens == nil || *usage.Tokens != 20 ||
			usage.Cost == nil || *usage.Cost != 0.002 || usage.Basis == nil || *usage.Basis != domain.BasisMeasured {
			t.Fatalf("unexpected usage: %+v", usage)
		}
		gotArgv := strings.Split(strings.TrimSuffix(string(readFile(t, argvPath)), "\x00"), "\x00")
		if !slices.Equal(gotArgv, wantArgv) {
			t.Fatalf("argv = %q, want %q", gotArgv, wantArgv)
		}
		wantDir, err := os.Stat(worktree)
		if err != nil {
			t.Fatal(err)
		}
		got := string(readFile(t, envPath))
		cwd, prompt, _ := strings.Cut(got, "\n")
		if gotDir, err := os.Stat(cwd); err != nil || !os.SameFile(gotDir, wantDir) || prompt != "0\n" {
			t.Fatalf("unexpected CWD and GIT_TERMINAL_PROMPT: %q", got)
		}
	}

	req.SessionID = " "
	req.Env["FAKE_AGY_ARGV"] = filepath.Join(dir, "missing-session-argv")
	if err := adapter.Resume(context.Background(), req, func(plugin.Event) error { return nil }); !errors.Is(err, plugin.ErrMissingSessionID) {
		t.Fatalf("Resume error = %v, want ErrMissingSessionID", err)
	}
	if _, err := os.Stat(req.Env["FAKE_AGY_ARGV"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume without session started the CLI, stat error = %v", err)
	}
}

// TestAgyProbeReportsUsage pins dossier id-23EOEEXZ43R4372C6G3IG6HVAZ requirement 1: a
// healthy agy probe reads agy's own read-only "usage" command, selects the rows for the
// model's family, and reports the governing (lowest-remaining) window's reading, scaled to
// RemainingUnits/CapacityUnits so existing unit-based routing already uses it.
// TestAgyIsolatesUserConfig starts and resumes a session with a stand-in agy that reports what
// it finds in its user directory, with isolate_user_config off and on.
func TestAgyIsolatesUserConfig(t *testing.T) {
	personal := []string{"GEMINI.md", "config/AGENTS.md", "config/mcp_config.json", "config/skills/own/SKILL.md",
		"config/plugins/own/plugin.json", "antigravity-cli/skills/own/SKILL.md"}
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
dir="$HOME/.gemini"
if [ "$1" = --gemini_dir ]; then dir="$2"; echo "$dir" > "$SEEN.dir"; fi
grep -rl personal "$dir/" | sed "s|^$dir/*||" | sort > "$SEEN"
cat AGENTS.md >> "$SEEN"
cat "$dir/antigravity-cli/antigravity-oauth-token" "$dir/antigravity-cli/settings.json" >> "$SEEN"
session="$dir/antigravity-cli/conversations/`+fakeConversationID+`.db"
case "$*" in
*"--conversation `+fakeConversationID+`"*) cat "$session" >> "$SEEN" ;;
*) echo saved > "$session" ;;
esac
echo refreshed > "$dir/antigravity-cli/antigravity-oauth-token"
echo '{"event":"result","result":{"conversation_id":"`+fakeConversationID+`","status":"SUCCESS","response":"ok"}}'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, isolate := range []string{"", "1"} {
		t.Run("isolate="+isolate, func(t *testing.T) {
			home, cwd, runTemp := t.TempDir(), t.TempDir(), t.TempDir()
			write := func(path, text string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			owner := filepath.Join(home, ".gemini")
			token := filepath.Join(owner, "antigravity-cli/antigravity-oauth-token")
			for _, name := range personal {
				write(filepath.Join(owner, name), "personal")
			}
			write(filepath.Join(owner, "antigravity-cli/settings.json"), "provider")
			write(filepath.Join(owner, "antigravity-cli/conversations/old.db"), "old")
			write(filepath.Join(cwd, "AGENTS.md"), "project")

			seen := filepath.Join(t.TempDir(), "seen")
			adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: bin}}
			req := plugin.StartRequest{CWD: cwd, Env: map[string]string{"HOME": home, "TMPDIR": runTemp, "SEEN": seen,
				runtimecli.IsolateUserConfigEnv: isolate}}
			found := slices.Sorted(slices.Values(personal))
			wantToken := "refreshed\n"
			if isolate == "1" {
				found, wantToken = nil, "token\n"
			}
			want := strings.Join(append(found, "project", "token", "provider"), "\n") + "\n"
			for _, call := range []struct {
				run  func(context.Context, plugin.StartRequest, func(plugin.Event) error) error
				want string
			}{{adapter.Start, want}, {adapter.Resume, want + "saved\n"}} {
				write(token, "token")
				if err := call.run(context.Background(), req, func(ev plugin.Event) error {
					req.SessionID = cmp.Or(ev.SessionID, req.SessionID)
					if ev.Error != nil {
						t.Errorf("error event: %+v", ev.Error)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if got := string(readFile(t, seen)); got != call.want {
					t.Errorf("agy found:\n%s\nwant:\n%s", got, call.want)
				}
				if got := string(readFile(t, token)); got != wantToken {
					t.Errorf("owner's token = %q, want %q", got, wantToken)
				}
			}

			for _, name := range append(personal, "antigravity-cli/conversations/old.db") {
				readFile(t, filepath.Join(owner, name)) // still there after the private directory is gone
			}
			if isolate == "1" {
				if dir := string(readFile(t, seen+".dir")); !strings.HasPrefix(dir, runTemp) {
					t.Errorf("private directory %q is not in %q", dir, runTemp)
				}
			}
			if left, err := os.ReadDir(runTemp); err != nil || len(left) > 0 {
				t.Errorf("left in the run's temporary directory: %v, %v", left, err)
			}
		})
	}
}

func TestAgyProbeReportsUsage(t *testing.T) {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: fakeCLI(t)}}
	resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{Model: "claude-sonnet"})
	if err != nil {
		t.Fatalf("Probe error: %v", err)
	}
	if !resp.OK || resp.QuotaUnavailable != "" {
		t.Fatalf("Probe() = %+v, want OK with no QuotaUnavailable", resp)
	}
	// Claude and GPT models: weekly 92%% remaining, five hour 84%% remaining; five hour governs.
	if resp.RemainingPercent == nil || *resp.RemainingPercent != 84 {
		t.Fatalf("RemainingPercent = %v, want 84", resp.RemainingPercent)
	}
	if resp.Window != "5h" {
		t.Fatalf("Window = %q, want %q", resp.Window, "5h")
	}
	wantResetsAt := time.Date(2026, 12, 18, 11, 43, 24, 0, time.UTC)
	if resp.ResetsAt == nil || !resp.ResetsAt.Equal(wantResetsAt) {
		t.Fatalf("ResetsAt = %v, want %v", resp.ResetsAt, wantResetsAt)
	}
	if resp.RemainingUnits == nil || *resp.RemainingUnits != 8400 || resp.CapacityUnits == nil || *resp.CapacityUnits != 10000 {
		t.Fatalf("RemainingUnits/CapacityUnits = %v/%v, want 8400/10000", resp.RemainingUnits, resp.CapacityUnits)
	}
}

// capturedAgyUsageText is the verbatim stdout of `agy usage` on real agy-cli, which is
// tab-separated text, not JSON: one row per model family and window (dossier
// id-23EOEEXZ43R4372C6G3IG6HVAZ, captured 2026-12-18).
//
//go:embed testdata/usage.txt
var capturedAgyUsageText string

// TestAgyUsageTextParsedPerModelFamily pins dossier id-23EOEEXZ43R4372C6G3IG6HVAZ
// requirement 1: a pool's reading comes from the model family it routes to — Gemini
// models read the "Gemini Models" rows, claude-*/gpt-* models read the "Claude and GPT
// models" rows — and the governing reading is the lowest-remaining of that family's
// windows; a window reporting "disabled" carries no limit and is skipped, not treated as
// 0%% remaining.
func TestAgyUsageTextParsedPerModelFamily(t *testing.T) {
	for _, tc := range []struct {
		name          string
		family        agyUsageFamily
		wantRemaining float64
		wantWindow    string
		wantResetsAt  time.Time
	}{
		{
			// Five hour is disabled, so weekly (0%% remaining) governs even though it is
			// the only usable window, not "no reading at all".
			name:   "gemini family skips its disabled window and uses the one usable window",
			family: agyUsageFamilyGemini, wantRemaining: 0, wantWindow: "weekly",
			wantResetsAt: time.Date(2026, 12, 20, 0, 30, 20, 0, time.UTC),
		},
		{
			name:   "claude and gpt family picks the lower-remaining of its two usable windows",
			family: agyUsageFamilyClaudeOrGPT, wantRemaining: 84, wantWindow: "5h",
			wantResetsAt: time.Date(2026, 12, 18, 11, 43, 24, 0, time.UTC),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reading, ok := parseAgyUsageText(capturedAgyUsageText, tc.family)
			if !ok {
				t.Fatalf("parseAgyUsageText(%q) = not found, want a reading", tc.family)
			}
			if reading.remaining != tc.wantRemaining {
				t.Fatalf("remaining = %v, want %v", reading.remaining, tc.wantRemaining)
			}
			if reading.window != tc.wantWindow {
				t.Fatalf("window = %q, want %q", reading.window, tc.wantWindow)
			}
			if reading.resetsAt == nil || !reading.resetsAt.Equal(tc.wantResetsAt) {
				t.Fatalf("resetsAt = %v, want %v", reading.resetsAt, tc.wantResetsAt)
			}
		})
	}

	for _, model := range []string{"gemini-3-pro", "gemini-3-pro-high", "GEMINI-3-PRO"} {
		if got := agyUsageFamilyForModel(model); got != agyUsageFamilyGemini {
			t.Fatalf("agyUsageFamilyForModel(%q) = %q, want %q", model, got, agyUsageFamilyGemini)
		}
	}
	for _, model := range []string{"claude-sonnet", "gpt-5-mid", "claude-sonnet-high"} {
		if got := agyUsageFamilyForModel(model); got != agyUsageFamilyClaudeOrGPT {
			t.Fatalf("agyUsageFamilyForModel(%q) = %q, want %q", model, got, agyUsageFamilyClaudeOrGPT)
		}
	}
	if got := agyUsageFamilyForModel("grok-4"); got != "" {
		t.Fatalf("agyUsageFamilyForModel(unrecognized) = %q, want empty", got)
	}
}

func TestAgyErrorsAndMissingUsage(t *testing.T) {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: fakeCLI(t)}}
	worktree := t.TempDir()
	for _, diagnostic := range []string{"capacity", "rate limit", "invalid token"} {
		t.Run("completed with "+diagnostic+" on stderr", func(t *testing.T) {
			var exit *plugin.ExitEvent
			err := adapter.Start(context.Background(), plugin.StartRequest{
				CWD: worktree, Env: map[string]string{"FAKE_RUNTIME_STDERR": diagnostic},
			}, func(event plugin.Event) error {
				if event.Error != nil {
					t.Errorf("unexpected error: %+v", event.Error)
				}
				if event.Exit != nil {
					exit = event.Exit
				}
				return nil
			})
			if err != nil || exit == nil || exit.Code != 0 {
				t.Fatalf("Start returned %v, exit %+v", err, exit)
			}
		})
	}

	for _, tc := range []struct {
		scenario string
		class    plugin.ErrorClass
		exit     int
	}{
		{"quota", plugin.ErrorQuota, 0},
		{"quota_stderr", plugin.ErrorQuota, 1},
		{"auth", plugin.ErrorAuth, 0},
		{"failure", plugin.ErrorFailure, 0},
		{"no_result", plugin.ErrorFailure, 0},
		{"no_usage", "", 0},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			var failure *plugin.RuntimeError
			var exit *plugin.ExitEvent
			err := adapter.Start(context.Background(), plugin.StartRequest{
				CWD: worktree, Env: map[string]string{"FAKE_AGY_SCENARIO": tc.scenario},
			}, func(event plugin.Event) error {
				if event.Usage != nil {
					t.Errorf("unexpected usage: %+v", event.Usage)
				}
				if event.Error != nil {
					failure = event.Error
				}
				if event.Exit != nil {
					exit = event.Exit
				}
				return nil
			})
			if err != nil || exit == nil || exit.Code != tc.exit {
				t.Fatalf("Start returned %v and exit %+v, want exit %d", err, exit, tc.exit)
			}
			if tc.class == "" {
				if failure != nil {
					t.Fatalf("unexpected failure: %+v", failure)
				}
			} else if failure == nil || failure.Class != tc.class {
				t.Fatalf("error = %+v, want %s", failure, tc.class)
			}
			if tc.scenario == "quota" {
				want := time.Date(2026, 12, 10, 14, 30, 0, 0, time.UTC)
				if failure.RetryAt == nil || !failure.RetryAt.Equal(want) {
					t.Fatalf("retry_at = %v, want %v", failure.RetryAt, want)
				}
			}
		})
	}
}

// TestAgyProbeFlagCheck pins dossier id-23EOEEXZ43R4372C6G3IG6HVAZ requirement 1 & the
// owner's note: agy has no confirmed read-only status command, so its probe is the --help
// flag check plus the "usage" read (TestAgyProbeReportsUsage below) and nothing else; it
// never starts a model turn, so a scenario that only the removed turn could have reached
// (e.g. an unauthenticated stream row) is no longer a probe failure mode at all.
func TestAgyProbeFlagCheck(t *testing.T) {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: fakeCLI(t)}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		env   map[string]string
		class plugin.ErrorClass
	}{
		{},
		{map[string]string{"FAKE_AGY_HELP_DROP": "--conversation"}, plugin.ErrorEnvironment},
	} {
		resp, err := adapter.Probe(ctx, plugin.ProbeRequest{Env: tc.env})
		if err != nil || resp.OK != (tc.class == "") ||
			(tc.class != "" && (resp.Error == nil || resp.Error.Class != tc.class)) {
			t.Fatalf("Probe(%v) = %+v, %v, want class %q", tc.env, resp, err, tc.class)
		}
	}
}

func TestAgyStartCancelKillsHangingChild(t *testing.T) {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: fakeCLI(t)}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	started := time.Now()
	err := adapter.Start(runCtx, plugin.StartRequest{
		CWD: t.TempDir(), Env: map[string]string{"FAKE_AGY_SCENARIO": "hang"},
	}, func(event plugin.Event) error {
		if event.SessionID == fakeConversationID {
			stop()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || time.Since(started) > 5*time.Second {
		t.Fatalf("Start after %v = %v, want prompt cancellation of the CLI and its descendant", time.Since(started), err)
	}
}

// capturedAgyStream is the verbatim stdout of
// `agy --output-format stream-json ... -p "reply with the word ok"` on
// agy-cli 1.5.32, which nests status/response/usage under "result" and
// streams assistant text as step_update.text_delta.
//
//go:embed testdata/final.jsonl
var capturedAgyStream string

func TestAgyParsesNestedResultSuccess(t *testing.T) {
	var result runtimecli.Line
	for line := range strings.Lines(capturedAgyStream) {
		result = parseAgyLine([]byte(line))
	}
	if !result.Terminal {
		t.Fatalf("expected the nested result row to be terminal, got %+v", result)
	}
	if result.Failure != "" {
		t.Fatalf("unexpected failure: %q", result.Failure)
	}
	if result.Output != "ok\n" {
		t.Fatalf("Output = %q, want %q", result.Output, "ok\n")
	}
	if result.SessionID != "987287aa-73ef-4c37-ac17-629fa072ae9c" {
		t.Fatalf("SessionID = %q, want captured conversation id", result.SessionID)
	}
}

// TestAgyReviewCapture feeds the parser what agy 1.6.3 answers with --json-schema and without.
func TestAgyReviewCapture(t *testing.T) {
	const text = `{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"Finding: ordinary | fails | 3 | example.go:1 | alice saves an empty note\nReview-Disposition: request_changes\n"}}` + "\n"
	for name, stream := range map[string]string{"structured": string(readFile(t, "testdata/structured_review.jsonl")), "text": text} {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "agy")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat <<'EOF'\n"+stream+"EOF\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			var got plugin.Event
			err := (&agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: bin}}).Start(t.Context(), plugin.StartRequest{CWD: t.TempDir(), OutputSchema: json.RawMessage(`{"type":"object"}`)}, func(ev plugin.Event) error {
				if ev.Output != "" {
					got = ev
				}
				return nil
			})
			if err != nil || (len(got.StructuredOutput) > 0) != (name == "structured") {
				t.Fatalf("event = %+v, %v", got, err)
			}
			review := nodeagent.ParseReview(got.Output, got.StructuredOutput)
			if review == nil || review.Decision != domain.DecisionReject || len(review.Findings) == 0 ||
				review.Findings[0].Effect != domain.EffectFails || *review.Findings[0].FixLines != 3 {
				t.Fatalf("review = %+v", review)
			}
		})
	}
}

func TestAgyNestedResultUsageReported(t *testing.T) {
	var result runtimecli.Line
	for line := range strings.Lines(capturedAgyStream) {
		result = parseAgyLine([]byte(line))
	}
	if result.Usage.Tokens == nil || *result.Usage.Tokens != 11891 {
		t.Fatalf("Usage = %+v, want tokens 11891 (input_tokens+output_tokens from result.usage)", result.Usage)
	}
}

func TestAgyNestedResultFailureReported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		line   string
		wantIn string
	}{
		{
			name:   "ERROR status carries response text",
			line:   `{"event":"result","result":{"conversation_id":"987287aa-73ef-4c37-ac17-629fa072ae9c","status":"ERROR","response":"the model refused the request"}}`,
			wantIn: "the model refused the request",
		},
		{
			name:   "FAILED status without response falls back to status label",
			line:   `{"event":"result","result":{"conversation_id":"987287aa-73ef-4c37-ac17-629fa072ae9c","status":"FAILED"}}`,
			wantIn: "FAILED",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := parseAgyLine([]byte(tc.line))
			if !result.Terminal {
				t.Fatalf("expected terminal result row, got %+v", result)
			}
			if result.Output != "" {
				t.Fatalf("unexpected output on failure: %q", result.Output)
			}
			if !strings.Contains(result.Failure, tc.wantIn) {
				t.Fatalf("Failure = %q, want it to contain %q", result.Failure, tc.wantIn)
			}
		})
	}
}

// capturedAgySteps is a recorded agy --output-format stream-json turn (dossier
// id-B5AUAJYCLRXWESVS4UB2575NOC, captured 2026-12-18) with an init row and
// step_update rows for one tool call and one assistant message, before the
// final nested result row.
//
//go:embed testdata/steps.jsonl
var capturedAgySteps string

func TestAgyStepUpdatesEmitProgressEvents(t *testing.T) {
	script := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/sh\ncat <<'TEUET_AGY_STEPS_EOF'\n" + capturedAgySteps + "TEUET_AGY_STEPS_EOF\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: script}}

	var events []plugin.Event
	if err := adapter.Start(context.Background(), plugin.StartRequest{CWD: t.TempDir()}, func(event plugin.Event) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Progress events carry init and step_update lines without polluting the
	// run's single final Output event.
	var progress, outputs []string
	sessionIdx := -1
	for i, ev := range events {
		if ev.SessionID != "" {
			sessionIdx = i
		}
		if ev.Progress != "" {
			progress = append(progress, ev.Progress)
		}
		if ev.Output != "" {
			outputs = append(outputs, ev.Output)
		}
	}
	want := []string{"init agy-model", "tool run_command", "tool run_command", "The rate limit docs are updated."}
	if !slices.Equal(progress, want) {
		t.Fatalf("progress events = %v, want %v (from %+v)", progress, want, events)
	}
	if !slices.Equal(outputs, []string{"The rate limit docs are updated."}) {
		t.Fatalf("output events = %v, want single final output", outputs)
	}
	if sessionIdx < 1 {
		t.Fatalf("expected the init row's progress event to precede its session id, got %+v", events)
	}
	last := events[len(events)-1]
	if last.Exit == nil || last.Exit.Code != 0 {
		t.Fatalf("expected a successful exit, got %+v", events)
	}
}

func TestAgyQualifiesViaHost(t *testing.T) {
	binary, err := testcmd.Build(t.TempDir(), "agy-adapter", ".")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	host := plugin.NewHost()
	runtime, err := host.StartRuntime(ctx, binary)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	caps := runtime.Handshake().Capabilities
	if !slices.Contains(caps, "agy") || !slices.Contains(caps, "session_capture") {
		t.Fatalf("unexpected handshake capabilities: %v", caps)
	}
	if result, err := host.QualifyRuntime(ctx, runtime, plugin.ProbeRequest{Env: map[string]string{"TEUET_AGY_BIN": fakeCLI(t)}}); err != nil || !result.Passed {
		t.Fatalf("qualification = %+v, %v", result, err)
	}
}

func TestAgyEffortSelectsModelVariant(t *testing.T) {
	for _, tc := range []struct {
		model, effort, want string
	}{
		{"gemini-3-pro", "high", "gemini-3-pro-high"},
		{"gemini-3-pro-low", "high", "gemini-3-pro-high"},
		{"gemini-3-pro-high", "high", "gemini-3-pro-high"},
		{"agy-model", "", "agy-model"},
	} {
		args := buildAgyArgs(plugin.StartRequest{Model: tc.model, Effort: tc.effort}, "")
		i := slices.Index(args, "--model")
		if i < 0 || i+1 >= len(args) || args[i+1] != tc.want {
			t.Fatalf("buildAgyArgs(%q, %q) model = %v, want %q", tc.model, tc.effort, args, tc.want)
		}
	}
}

func TestAgyNamedModelUnchangedOnStartAndResume(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort, sessionID string
	}{
		{"start plain model ignores effort", "gemini-2.5-pro", "high", ""},
		{"resume plain model ignores effort", "gemini-2.5-pro", "high", "11111111-2222-4333-8444-555555555555"},
		{"start suffixed model stays verbatim", "gemini-2.5-pro-high", "low", ""},
		{"resume suffixed model stays verbatim", "gemini-2.5-pro-high", "low", "11111111-2222-4333-8444-555555555555"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := buildAgyArgs(plugin.StartRequest{Model: tc.model, NamedModel: true, Effort: tc.effort}, tc.sessionID)
			i := slices.Index(args, "--model")
			if i < 0 || i+1 >= len(args) || args[i+1] != tc.model {
				t.Fatalf("buildAgyArgs(%q, effort=%q, session=%q) args = %v, want --model %q", tc.model, tc.effort, tc.sessionID, args, tc.model)
			}
			if tc.sessionID != "" {
				j := slices.Index(args, "--conversation")
				if j < 0 || j+1 >= len(args) || args[j+1] != tc.sessionID {
					t.Fatalf("resume args = %v, want --conversation %q", args, tc.sessionID)
				}
			}
		})
	}
}

// TestAgyQuotaFamilyFollowsDeclaredModels: a pool's probe reads the family of the declared model
// it routes to. A claude-opus-5-5 pool reads the "Claude and GPT models" rows (84%, five hour),
// never the Gemini family's 0% row; a gemini pool reads the Gemini row.
func TestAgyQuotaFamilyFollowsDeclaredModels(t *testing.T) {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: fakeCLI(t)}}
	for _, tc := range []struct {
		model      string
		want       float64
		wantFamily string
	}{
		{"claude-opus-5-5", 84, "claude/gpt"},
		{"gemini-3-pro", 0, "gemini"},
	} {
		resp, err := adapter.Probe(context.Background(), plugin.ProbeRequest{Model: tc.model})
		if err != nil {
			t.Fatalf("Probe(%q) error: %v", tc.model, err)
		}
		if resp.RemainingPercent == nil || *resp.RemainingPercent != tc.want {
			t.Fatalf("Probe(%q) RemainingPercent = %v, want %v", tc.model, resp.RemainingPercent, tc.want)
		}
		if resp.QuotaFamily != tc.wantFamily {
			t.Fatalf("Probe(%q) QuotaFamily = %q, want %q", tc.model, resp.QuotaFamily, tc.wantFamily)
		}
	}
}

func runAgyTranscript(t *testing.T, transcript string) []plugin.Event {
	t.Helper()
	script := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/sh\ncat <<'TEUET_AGY_TRANSCRIPT_EOF'\n" + transcript + "TEUET_AGY_TRANSCRIPT_EOF\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: script}}
	var events []plugin.Event
	if err := adapter.Start(context.Background(), plugin.StartRequest{CWD: t.TempDir()}, func(event plugin.Event) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return events
}

func TestAgyFinalOutputHasNoFragments(t *testing.T) {
	const wantAnswer = "Reviewed alice.go:12 for bob's change.\nReview-Disposition: approve"
	const withFinal = `{"event":"init","conversation_id":"11111111-2222-4333-8444-555555555555","init":{"model":"agy-model"}}
{"event":"step_update","step_update":{"conversation_id":"11111111-2222-4333-8444-555555555555","step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"read_file"}}
{"event":"step_update","step_update":{"conversation_id":"11111111-2222-4333-8444-555555555555","step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"Reviewed alice.go:12 for bob's change.\n"}}
{"event":"step_update","step_update":{"conversation_id":"11111111-2222-4333-8444-555555555555","step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"Review-Dis"}}
{"event":"step_update","step_update":{"conversation_id":"11111111-2222-4333-8444-555555555555","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"position: approve\n"}}
{"event":"result","result":{"conversation_id":"11111111-2222-4333-8444-555555555555","status":"SUCCESS","response":"Reviewed alice.go:12 for bob's change.\nReview-Disposition: approve\n","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}
`
	t.Run("final result emits once without fragments", func(t *testing.T) {
		events := runAgyTranscript(t, withFinal)
		var outputs, progress []string
		for _, ev := range events {
			if ev.Output != "" {
				outputs = append(outputs, ev.Output)
			}
			if ev.Progress != "" {
				progress = append(progress, ev.Progress)
			}
		}
		if !slices.Equal(outputs, []string{wantAnswer}) {
			t.Fatalf("Output events = %q, want single final answer %q", outputs, wantAnswer)
		}
		wantProgress := []string{
			"init agy-model",
			"tool read_file",
			"Reviewed alice.go:12 for bob's change.",
			"Review-Dis",
			"position: approve",
		}
		if !slices.Equal(progress, wantProgress) {
			t.Fatalf("Progress events = %q, want %q", progress, wantProgress)
		}
	})

	const withoutFinal = `{"event":"init","conversation_id":"11111111-2222-4333-8444-555555555555","init":{"model":"agy-model"}}
{"event":"step_update","step_update":{"conversation_id":"11111111-2222-4333-8444-555555555555","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Reviewed alice.go:12 for bob's change.\n"}}
{"event":"step_update","step_update":{"conversation_id":"11111111-2222-4333-8444-555555555555","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Review-Dis"}}
{"event":"step_update","step_update":{"conversation_id":"11111111-2222-4333-8444-555555555555","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"position: approve\n"}}
{"event":"result","result":{"conversation_id":"11111111-2222-4333-8444-555555555555","status":"SUCCESS","response":"","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}
`
	t.Run("missing final response falls back to fragments joined without line breaks", func(t *testing.T) {
		events := runAgyTranscript(t, withoutFinal)
		var outputs []string
		for _, ev := range events {
			if ev.Output != "" {
				outputs = append(outputs, ev.Output)
			}
		}
		if !slices.Equal(outputs, []string{wantAnswer}) {
			t.Fatalf("fallback Output events = %q, want %q", outputs, wantAnswer)
		}
	})
}

// TestAgyUsageCoversAllTurns pins the token counting rule supported by current evidence:
// captured agy fixtures and CLI docs do not establish that result.usage omits earlier turns,
// so the adapter reports the terminal result row's usage without double-counting step_update rows.
func TestAgyUsageCoversAllTurns(t *testing.T) {
	const transcript = `{"event":"init","conversation_id":"22222222-3333-4444-8555-666666666666","init":{"model":"agy-model"}}
{"event":"step_update","step_update":{"conversation_id":"22222222-3333-4444-8555-666666666666","step_index":1,"state":"DONE","step_type":"tool","tool_name":"run_command","usage":{"input_tokens":400,"output_tokens":50,"total_tokens":450}}}
{"event":"step_update","step_update":{"conversation_id":"22222222-3333-4444-8555-666666666666","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"done for alice\n","usage":{"input_tokens":700,"output_tokens":80,"total_tokens":780}}}
{"event":"result","result":{"conversation_id":"22222222-3333-4444-8555-666666666666","status":"SUCCESS","response":"done for alice\n","num_turns":2,"usage":{"input_tokens":1100,"output_tokens":130,"total_tokens":1230}}}
`
	events := runAgyTranscript(t, transcript)
	var usages []int64
	for _, ev := range events {
		if ev.Usage != nil && ev.Usage.Tokens != nil {
			usages = append(usages, *ev.Usage.Tokens)
		}
	}
	if !slices.Equal(usages, []int64{1230}) {
		t.Fatalf("usage events = %v, want [1230] from terminal result row only", usages)
	}
}

//go:embed testdata/cached_turns.jsonl
var capturedAgyCachedTurns string

func TestAgyUsageIncludesCacheReadTokens(t *testing.T) {
	events := runAgyTranscript(t, capturedAgyCachedTurns)
	var usages []int64
	for _, ev := range events {
		if ev.Usage != nil && ev.Usage.Tokens != nil {
			usages = append(usages, *ev.Usage.Tokens)
			u := ev.Usage
			if u.Input == nil || *u.Input != 19208 || u.CacheRead == nil || *u.CacheRead != 14682 || u.Output == nil || *u.Output != 94 || u.Turns == nil || *u.Turns != 1 {
				t.Fatalf("parts = %+v", u)
			}
		}
	}
	// result.usage reports input_tokens=19208, output_tokens=94, cache_read_tokens=14682,
	// total_tokens=19302 (which omits cache_read_tokens). Total must include cached input.
	if !slices.Equal(usages, []int64{33984}) {
		t.Fatalf("usage events = %v, want [33984] (input + output + cache_read_tokens)", usages)
	}
}

//go:embed testdata/continued_session.jsonl
var capturedAgyContinuedSession string

func TestAgyContinuedSessionAndBeforeFirstWrite(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(capturedAgyContinuedSession), "\n")
	if len(lines) != 4 {
		t.Fatalf("continued_session.jsonl lines = %d, want 4", len(lines))
	}
	turn1 := runAgyTranscript(t, strings.Join(lines[:2], "\n")+"\n")
	turn2 := runAgyTranscript(t, strings.Join(lines[2:], "\n")+"\n")
	var u1, u2 *plugin.Usage
	for _, ev := range turn1 {
		if ev.Usage != nil {
			u1 = ev.Usage
		}
	}
	for _, ev := range turn2 {
		if ev.Usage != nil {
			u2 = ev.Usage
		}
	}
	if u1 == nil || u2 == nil {
		t.Fatalf("missing usage: turn1=%+v turn2=%+v", u1, u2)
	}
	// Real agy result.usage on turn 2 is cumulative across both turns:
	// input: 16887 + 2431 = 19318, output: 25 + 24 = 49, cache_read: 0 + 14691 = 14691, turns: 1 -> 2.
	if *u1.Input != 16887 || *u1.Output != 25 || *u1.Turns != 1 {
		t.Fatalf("turn1 usage = %+v", u1)
	}
	if *u2.Input != 19318 || *u2.Output != 49 || *u2.CacheRead != 14691 || *u2.Turns != 2 {
		t.Fatalf("turn2 cumulative usage = %+v", u2)
	}
	// What the session holds is the last step alone, with its cached input.
	if u1.Context == nil || *u1.Context != 16912 || u2.Context == nil || *u2.Context != 2431+24+14691 {
		t.Fatalf("context = %v, %v", u1.Context, u2.Context)
	}

	// Verify BeforeFirstWrite is captured when a file-writing tool follows step_update usage.
	withWrite := `{"event":"step_update","step_update":{"conversation_id":"00000000-0000-4000-8000-000000000002","step_index":1,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":500,"output_tokens":50,"cache_read_tokens":0,"total_tokens":550}}}
{"event":"step_update","step_update":{"conversation_id":"00000000-0000-4000-8000-000000000002","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"write_file"}}
{"event":"step_update","step_update":{"conversation_id":"00000000-0000-4000-8000-000000000002","step_index":3,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":300,"output_tokens":50,"cache_read_tokens":0,"total_tokens":350}}}
{"event":"result","result":{"conversation_id":"00000000-0000-4000-8000-000000000002","status":"SUCCESS","response":"done","num_turns":1,"usage":{"input_tokens":800,"output_tokens":100,"cache_read_tokens":0,"total_tokens":900}}}
`
	var uWrite *plugin.Usage
	for _, ev := range runAgyTranscript(t, withWrite) {
		if ev.Usage != nil {
			uWrite = ev.Usage
		}
	}
	if uWrite == nil || uWrite.BeforeFirstWrite == nil || *uWrite.BeforeFirstWrite != 550 {
		t.Fatalf("BeforeFirstWrite = %+v, want 550", uWrite)
	}
}

func TestAgyUnknownModelStreamDiagnostic(t *testing.T) {
	const vendorMsg = "models/gemini-99 is not found for API version v1beta, or is not supported for generateContent."
	script := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/sh\nprintf '%s\\n' '{\"event\":\"error\",\"error\":{\"code\":\"NOT_FOUND\",\"message\":\"" + vendorMsg + "\"}}'\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: script}}
	var got *plugin.RuntimeError
	if err := adapter.Start(context.Background(), plugin.StartRequest{CWD: t.TempDir()}, func(ev plugin.Event) error {
		if ev.Error != nil {
			got = ev.Error
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Class != plugin.ErrorUnknownModel || !strings.Contains(got.Message, vendorMsg) {
		t.Fatalf("error = %+v, want unknown_model containing %q", got, vendorMsg)
	}
}

func TestAgyHandshakeDeclaresEffortInModel(t *testing.T) {
	if !slices.Contains(agyHandshake().Capabilities, plugin.CapabilityEffortInModel) {
		t.Fatalf("agy handshake capabilities = %v, want %q", agyHandshake().Capabilities, plugin.CapabilityEffortInModel)
	}
}
