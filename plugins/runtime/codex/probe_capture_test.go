package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

// probeStream is a real `codex exec --json -C <dir> --sandbox danger-full-access -c
// model_reasoning_effort="low" --skip-git-repo-check -` transcript (codex-cli 0.178.0,
// ChatGPT-plan auth), captured on this node with a trivial prompt and replayed verbatim
// except for the invented thread id (dossier id-665DMCQE7XAZLFXPJ5QQRFQPVI requirement 1).
//
// It carries no "token_count" rate-limit event: seven real turns captured on this node
// across five separate `codex exec --json` invocations (fresh and resumed threads) never
// emitted one, even though the installed binary's own strings table still names the
// "token_count"/"rate_limits"/"used_percent"/"window_minutes" fields applyCodexRateLimits
// looks for. That gap is a real, current finding, not a parsing bug introduced here: see
// the worker's final report. This fixture pins what the real CLI actually sends today.
//
//go:embed testdata/probe.jsonl
var probeStream string

// TestCodexStreamParsesRealProbeCapture checks the real capture's thread id, token usage,
// and final-answer text extract the way they did when codex produced them.
func TestCodexStreamParsesRealProbeCapture(t *testing.T) {
	var tid string
	var tokens int64
	var out string
	var final bool
	for line := range strings.SplitSeq(probeStream, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if id := extractCodexThreadID([]byte(line)); id != "" {
			tid = id
		}
		if n, parts := extractCodexUsage([]byte(line)); n != nil {
			if parts.Input == nil || *parts.Input != 3716 || parts.CacheRead == nil || *parts.CacheRead != 9472 || parts.Output == nil || *parts.Output != 5 || parts.Turns == nil || *parts.Turns != 1 {
				t.Fatalf("parts = %+v", parts)
			}
			tokens += *n
		}
		if o, f := extractCodexOutput([]byte(line)); o != "" {
			out, final = o, f
		}
	}
	if tid != "01a2892a-aaaa-7aaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("thread id = %q, want the fixture's invented thread id", tid)
	}
	if tokens != 13193 { // input_tokens 13188 + output_tokens 5, the real captured turn.completed row
		t.Errorf("tokens = %d, want 13193", tokens)
	}
	if out != "4" || !final {
		t.Errorf("output = %q, final = %v, want \"4\", true", out, final)
	}
}

//go:embed testdata/structured_review.jsonl
var structuredReviewStream string

func TestCodexReviewCapture(t *testing.T) {
	const text = `{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"Finding: ordinary | fails | 3 | example.go:1 | alice saves an empty note\nReview-Disposition: request_changes"}}
{"type":"turn.completed","usage":{"input_tokens":320,"output_tokens":28}}` + "\n"
	t.Run("structured", func(t *testing.T) { checkReview(t, structuredReviewStream, true) })
	t.Run("text", func(t *testing.T) { checkReview(t, text, false) })
}

func checkReview(t *testing.T, stream string, structured bool) {
	t.Helper()
	dir := t.TempDir()
	bin := writeScript(t, dir, "codex", "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n"+stream+"EOF\n")
	adapter := &codexAdapter{binary: bin}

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
