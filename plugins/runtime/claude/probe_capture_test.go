package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

// probeStream is a real `claude -p ... --output-format stream-json --verbose` transcript
// (claude-cli 2.1.348), captured on this node with a trivial prompt and replayed verbatim
// except for invented session/message ids, paths, and the unrelated tool/mcp/plugin lists
// on the "system" init row (dossier id-665DMCQE7XAZLFXPJ5QQRFQPVI requirement 1). It is the
// only real capture available: applyClaudeUsage never calls a CLI (see its own comment,
// and the AGENTS.md line this change does not touch), so there is no separate quota
// command to capture for claude.
//
//go:embed testdata/probe.jsonl
var probeStream string

// TestClaudeStreamParsesRealCapture replays the real transcript above through the adapter's
// stream-line parser (claudeStreamRow and the usage projection) and checks it reaches
// the same token count, cost, and output the real claude CLI reported.
func TestClaudeStreamParsesRealCapture(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "claude", "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n"+probeStream+"EOF\n")
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "test-session" }}

	var gotOutput string
	var gotTokens *int64
	var peakTokens int64
	var measured *plugin.Usage
	var gotCost *float64
	err := adapter.Start(context.Background(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Output != "" {
			gotOutput = ev.Output
		}
		if ev.Usage != nil {
			if ev.Usage.Tokens != nil {
				gotTokens = ev.Usage.Tokens
				peakTokens = max(peakTokens, *gotTokens)
				measured = ev.Usage
			}
			if ev.Usage.Cost != nil {
				gotCost = ev.Usage.Cost
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if gotOutput != "OK" {
		t.Errorf("Output = %q, want %q", gotOutput, "OK")
	}
	// The real result row's usage (input+cache_creation+cache_read+output) is
	// 2+27247+11843+18 = 39110; the result row wins over the summed assistant usage.
	if gotTokens == nil || *gotTokens != 39110 {
		t.Errorf("Tokens = %v, want 39110", gotTokens)
	}
	if peakTokens != 39110 {
		t.Errorf("peak tokens = %d, want 39110", peakTokens)
	}
	if measured == nil || measured.Input == nil || *measured.Input != 2 || measured.CacheWrite == nil || *measured.CacheWrite != 27247 || measured.CacheRead == nil || *measured.CacheRead != 11843 || measured.Output == nil || *measured.Output != 18 {
		t.Fatalf("token parts = %+v", measured)
	}
	if gotCost == nil || *gotCost != 0.2208414 {
		t.Errorf("Cost = %v, want 0.2208414", gotCost)
	}
}

func TestClaudeRevisedMessageUsageBeforeFirstWrite(t *testing.T) {
	const stream = `{"type":"assistant","message":{"id":"one","usage":{"input_tokens":10,"output_tokens":2},"content":[{"type":"thinking"}]}}
{"type":"assistant","message":{"usage":{"input_tokens":3,"output_tokens":1}}}
{"type":"assistant","message":{"id":"one","usage":{"input_tokens":10,"output_tokens":4},"content":[{"type":"tool_use","name":"Write"}]}}
`
	dir := t.TempDir()
	bin := writeScript(t, dir, "claude", "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n"+stream+"EOF\n")
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "test-session" }}

	var got *plugin.Usage
	if err := adapter.Start(t.Context(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Usage != nil {
			got = ev.Usage
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Tokens == nil || *got.Tokens != 18 ||
		got.Input == nil || *got.Input != 13 || got.Output == nil || *got.Output != 5 ||
		got.BeforeFirstWrite == nil || *got.BeforeFirstWrite != 18 {
		t.Fatalf("usage = %+v, want 18 tokens (13 input, 5 output) before first write", got)
	}
	if got.MedianStepTokens == nil || *got.MedianStepTokens != 9 ||
		got.PeakStepTokens == nil || *got.PeakStepTokens != 14 || got.WaitingTokens != nil ||
		got.Turns == nil || *got.Turns != 2 {
		t.Fatalf("usage = %+v, want 2 steps, median 9, peak 14 and waiting unknown", got)
	}
}

//go:embed testdata/oauth_usage.json
var oauthUsageCapture []byte

func TestClaudeOAuthUsageRealCapture(t *testing.T) {
	var usage claudeOAuthUsageResponse
	if err := json.Unmarshal(oauthUsageCapture, &usage); err != nil {
		t.Fatalf("real capture no longer parses: %v", err)
	}
	var resp plugin.ProbeResponse
	applyClaudeOAuthUsage(&resp, usage, nil)
	if resp.QuotaUnavailable != "" || len(resp.Windows) != 1 {
		t.Fatalf("Probe = %+v, want one measured window", resp)
	}
	w := resp.Windows[0]
	if w.Name != "7d" || w.RemainingPercent == nil || *w.RemainingPercent != 27 ||
		w.ResetsAt == nil || !w.ResetsAt.Equal(time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)) {
		t.Fatalf("window = %+v, want 27%% remaining from seven_day, with its reset", w)
	}
}

//go:embed testdata/structured_review.jsonl
var structuredReviewStream string

func TestClaudeReviewCapture(t *testing.T) {
	const text = `{"type":"result","subtype":"success","is_error":false,"result":"Finding: ordinary | fails | 3 | example.go:1 | alice saves an empty note\nReview-Disposition: request_changes"}` + "\n"
	t.Run("structured", func(t *testing.T) { checkReview(t, structuredReviewStream, true) })
	t.Run("text", func(t *testing.T) { checkReview(t, text, false) })
}

func checkReview(t *testing.T, stream string, structured bool) {
	t.Helper()
	dir := t.TempDir()
	bin := writeScript(t, dir, "claude", "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n"+stream+"EOF\n")
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "test-session" }}

	var gotOutput string
	var gotStructured json.RawMessage
	err := adapter.Start(context.Background(), plugin.StartRequest{
		CWD:          dir,
		OutputSchema: json.RawMessage(`{"type":"object"}`),
	}, func(ev plugin.Event) error {
		if ev.Output != "" {
			gotOutput = ev.Output
		}
		if len(ev.StructuredOutput) > 0 {
			gotStructured = ev.StructuredOutput
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	review := nodeagent.ParseReview(gotOutput, gotStructured)
	if (len(gotStructured) > 0) != structured || review == nil || review.Decision != domain.DecisionReject || len(review.Findings) == 0 ||
		review.Findings[0].Effect != domain.EffectFails || *review.Findings[0].FixLines != 3 {
		t.Fatalf("ParseReview = %+v", review)
	}
}

func TestClaudeRunCountsCacheWritesOfBothLifetimes(t *testing.T) {
	stream, err := os.ReadFile("../../../internal/nodeagent/testdata/claude_cache_lifetimes.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := writeScript(t, dir, "claude", "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n"+string(stream)+"EOF\n")
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "test-session" }}
	var last *plugin.Usage
	if err := adapter.Start(t.Context(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Usage != nil && ev.Usage.Tokens != nil {
			last = ev.Usage
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if last == nil || *last.Tokens != 46648 || *last.Input != 4 || last.CacheWrite == nil || *last.CacheWrite != 30719 {
		t.Fatalf("usage = %+v", last)
	}
}
