package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// withClaudeProjectsDir points claudeProjectsDir at a temp directory for the duration of the
// test, so it never touches a real $HOME (SPEC §8.3, requirement 4).
func withClaudeProjectsDir(t *testing.T, dir string) {
	t.Helper()
	prior := claudeProjectsDir
	claudeProjectsDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { claudeProjectsDir = prior })
}

func writeClaudeTranscript(t *testing.T, root, cwd, name string, usages ...claudeUsage) {
	t.Helper()
	dir := filepath.Join(root, claudeEncodedCwd(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var data []byte
	for _, u := range usages {
		entry := claudeTranscriptEntry{Message: &struct {
			Usage *claudeUsage `json:"usage"`
		}{Usage: &u}}
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, line...)
		data = append(data, '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestHostedL3ReportsContextLeftOrUnavailable covers SPEC §8.3's requirement 4: the hosted
// Claude adapter reports context-left derived from the runtime's own session transcript usage
// when a transcript exists, and reports it as unavailable with a reason — never a guess — when
// none can be found (K7).
func TestHostedL3ReportsContextLeftOrUnavailable(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("available", func(t *testing.T) {
		root := t.TempDir()
		withClaudeProjectsDir(t, root)
		writeClaudeTranscript(t, root, cwd, "session.jsonl",
			claudeUsage{InputTokens: 1000, OutputTokens: 500},
			claudeUsage{InputTokens: 2000, CacheReadInputTokens: 1000, OutputTokens: 1000})
		probe := claudeContextProbe("claude", domain.ID("alice"), cwd)
		pct, _, reason := probe(context.Background())
		if reason != "" {
			t.Fatalf("reason = %q, want none when a transcript exists", reason)
		}
		if pct == nil {
			t.Fatal("pct = nil, want a reading from the transcript's own usage")
		}
		used := 2000 + 1000 + 1000
		want := 100 * (1 - float64(used)/float64(claudeContextWindowTokens))
		if *pct != want {
			t.Fatalf("pct = %v, want %v (from the transcript's last reported usage)", *pct, want)
		}
	})

	t.Run("unavailable_no_transcript", func(t *testing.T) {
		withClaudeProjectsDir(t, t.TempDir())
		probe := claudeContextProbe("claude", domain.ID("alice"), t.TempDir())
		pct, _, reason := probe(context.Background())
		if pct != nil {
			t.Fatalf("pct = %v, want nil when no transcript exists", *pct)
		}
		if reason == "" {
			t.Fatal("reason = \"\", want a reason when no transcript exists (K7)")
		}
	})

	t.Run("unavailable_other_runtime", func(t *testing.T) {
		if probe := claudeContextProbe("hapi", domain.ID("alice"), cwd); probe != nil {
			t.Fatal("claudeContextProbe for a non-claude runtime must be nil: no transcript to read")
		}
	})
}

// TestContextLeftFromRealSessionTranscript covers SPEC §8.3's requirement 4 against a real,
// sanitized Claude CLI transcript fixture (testdata/claude_transcript_sanitized.jsonl, captured
// from a real hosted session with every message content field removed and only the
// `message.usage` records kept), read through the real session-directory scoping code
// (claudeEncodedCwd + latestClaudeTranscript), not an injected double for either.
func TestContextLeftFromRealSessionTranscript(t *testing.T) {
	root := t.TempDir()
	withClaudeProjectsDir(t, root)
	cwd := "/work/hosted-l3-session"
	dir := filepath.Join(root, claudeEncodedCwd(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/claude_transcript_sanitized.jsonl")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}

	pct, reason := claudeContextLeftPct(cwd)
	if reason != "" {
		t.Fatalf("reason = %q, want none for a real transcript with usage records", reason)
	}
	if pct == nil {
		t.Fatal("pct = nil, want a reading from the fixture's last recorded usage")
	}
	// The fixture's last usage line (input+cache_creation+cache_read+output =
	// 2+2952+29638+105 = 32697 tokens) is the one lastClaudeUsage must pick: the trailing
	// user-turn line with no usage field must be skipped rather than overriding it.
	const used = 2 + 2952 + 29638 + 105
	want := 100 * (1 - float64(used)/float64(claudeContextWindowTokens))
	if *pct != want {
		t.Fatalf("pct = %v, want %v (from the fixture's last recorded usage, %d tokens)", *pct, want, used)
	}
}
