package nodeagent

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestHostedAgyPaneAttention(t *testing.T) {
	for _, tc := range []struct {
		file string
		want domain.L3AttentionKind
	}{
		{"testdata/agy-idle.txt", ""},
		{"testdata/agy-trust.txt", domain.L3AttentionAwaitingInput},
		{"testdata/agy-permission.txt", domain.L3AttentionAwaitingApproval},
	} {
		pane, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		got := ClassifyPaneTailAttention(strings.Split(string(pane), "\n"))
		if hostedStartupPrompt(string(pane)) {
			got = domain.L3AttentionAwaitingInput
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.file, got, tc.want)
		}
	}
}

// Agy 1.6.7, embedded server. The capture spans a wake, /compact, another
// turn and --continue. Only the fields used for accounting are retained.
func TestHostedAgySession(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("pane file descriptors require Linux /proc or macOS lsof")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".gemini", "antigravity-cli")
	const id = "00000000-0000-4000-8000-000000000001"
	logs := filepath.Join(root, "brain", id, ".system_generated", "logs")
	for _, dir := range []string{logs, filepath.Join(root, "presence")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.Create(filepath.Join(root, "presence", id+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT, status TEXT, not_fully_idle INTEGER, has_waiting_steps INTEGER, step_count INTEGER);
		INSERT INTO conversation_summaries VALUES (?, 'CASCADE_RUN_STATUS_RUNNING', 1, 0, 5)`, id); err != nil {
		t.Fatal(err)
	}
	capture, err := os.ReadFile("testdata/agy.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(capture), "\n")
	path := filepath.Join(logs, "transcript_full.jsonl")
	read := func(n int) sessionReading {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Join(lines[:n], "")), 0600); err != nil {
			t.Fatal(err)
		}
		return readHostedSession(inspectPIDs(t.Context(), []int{os.Getpid()}))
	}
	r := read(7)
	if r.status != sessionBusy || r.idle || r.usage.Session != id || r.tokens != 12976 || r.boundary != "" {
		t.Fatalf("during turn: %+v", r)
	}
	if r.payback.rewritten != 12602 || r.payback.excessRead != 0 || r.payback.calls != 3 {
		t.Fatalf("before checkpoint: %+v", r.payback)
	}
	if _, err := db.Exec("UPDATE conversation_summaries SET status='CASCADE_RUN_STATUS_IDLE', not_fully_idle=0, step_count=7"); err != nil {
		t.Fatal(err)
	}
	r = read(8)
	if r.boundary != "" || r.idle {
		t.Fatal("the command alone is not a checkpoint or evidence of idle")
	}
	if _, err := db.Exec("UPDATE conversation_summaries SET step_count=9"); err != nil {
		t.Fatal(err)
	}
	r = read(9)
	if !r.idle || r.boundary == "" || r.reason != "compacted_usage_unavailable" || r.payback.known || r.usage.Model != "gemini-4-neon-high" {
		t.Fatalf("after checkpoint: %+v", r)
	}
	if _, err := db.Exec("UPDATE conversation_summaries SET step_count=16"); err != nil {
		t.Fatal(err)
	}
	r = read(16)
	if final, steps := scanAgyTranscript(r.file.path); steps != 16 || final.usage.Tokens == nil || *final.usage.Tokens != 93479 {
		t.Fatalf("final reading: %+v", final)
	}
	if r.tokens != 13658 || r.payback.base != 13247 || r.payback.rewritten != 13220 || r.payback.calls != 6 {
		t.Fatalf("after resume: %+v", r)
	}
	if r.usage.Tokens == nil || *r.usage.Tokens != 93479 || r.usage.Model != "gemini-4-neon-high" || r.file.vendor != "agy" {
		t.Fatalf("usage: %+v", r.usage)
	}
	if pct, reason := r.contextLeft(0); pct != nil || reason != "context_window_undeclared" {
		t.Fatalf("without a configured window: %v %s", pct, reason)
	}
	if _, err := db.Exec("UPDATE conversation_summaries SET has_waiting_steps=1"); err != nil {
		t.Fatal(err)
	}
	lines[15] = strings.Replace(lines[15], `"cache_read_tokens":11412,`, "", 1)
	r = read(16)
	if r.idle || r.attention != domain.L3AttentionAwaitingInput || r.usage.Tokens != nil || r.usage.Unavailable == "" || r.reason == "" || r.payback.known {
		t.Fatalf("waiting with incomplete counts: %+v", r)
	}
}

func TestAgyHostedDefaultLaunchResumeAndFreshRetry(t *testing.T) {
	stateDir := t.TempDir()
	h := &hostL3Supervisor{
		cfg:  Config{StateDir: stateDir},
		spec: HostL3Spec{Member: "alice", Runtime: "agy"},
	}
	assertPrefix := func(rotating, wantResumed bool, args ...string) {
		t.Helper()
		want := "exec " + shellQuoteAll(append([]string{h.spec.Runtime}, args...)) + " "
		got, resumed := h.commandLine(h.briefPath(), rotating)
		if resumed != wantResumed || !strings.Contains(got, want) {
			t.Fatalf("commandLine(rotating=%t) = (%q, %t), want (%q, %t)", rotating, got, resumed, want, wantResumed)
		}
	}
	// First launch uses agy's default flags.
	assertPrefix(false, false, "--no-server", "--add-dir", stateDir, "--prompt-interactive")

	// Restart resumes with --continue when a prior launch record exists.
	if err := os.WriteFile(h.launchRecord(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	assertPrefix(false, true, "--continue", "--no-server", "--add-dir", stateDir, "--prompt-interactive")

	// If that first resume exits before becoming stable and registering a session, retry fresh once.
	h.startedAt = h.now()
	h.resumedFirst = true
	if !h.retryFresh() {
		t.Fatal("expected retryFresh() after failed default agy resume")
	}
	assertPrefix(false, false, "--no-server", "--add-dir", stateDir, "--prompt-interactive")

	// Rotation starts fresh.
	h.startedAt = h.now()
	h.stable = true
	assertPrefix(true, false, "--no-server", "--add-dir", stateDir, "--prompt-interactive")
}
