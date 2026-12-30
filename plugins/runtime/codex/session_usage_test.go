package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
)

func TestCodexRecordedStepsAcrossResume(t *testing.T) {
	data, err := os.ReadFile("testdata/run-steps.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	first, second, found := bytes.Cut(data, []byte("\n\n"))
	if !found {
		t.Fatal("missing resume boundary")
	}
	dir := t.TempDir()
	initial, continued := filepath.Join(dir, "initial"), filepath.Join(dir, "continued")
	for path, content := range map[string][]byte{initial: append(bytes.Clone(first), '\n'), continued: second} {
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	bin := writeScript(t, dir, "codex", `#!/bin/sh
cat >/dev/null
day="$CODEX_HOME/sessions/2026/01/02"
mkdir -p "$day"
rollout="$day/rollout-example-thread-1.jsonl"
case "$*" in
*"resume thread-1 -") cat "$CONTINUED" >> "$rollout"; input=2730; cache=2450; output=70 ;;
*) cp "$INITIAL" "$rollout"; input=960; cache=800; output=40 ;;
esac
echo '{"type":"thread.started","thread_id":"thread-1"}'
echo '{"type":"turn.started"}'
printf '{"type":"turn.completed","usage":{"input_tokens":%s,"cached_input_tokens":%s,"output_tokens":%s}}\n' "$input" "$cache" "$output"
`)
	a := &codexAdapter{binary: bin}
	req := plugin.StartRequest{CWD: dir, Env: map[string]string{
		"CODEX_HOME": dir, "INITIAL": initial, "CONTINUED": continued,
	}}
	for _, tc := range []struct {
		name                                         string
		run                                          func(context.Context, plugin.StartRequest, func(plugin.Event) error) error
		tokens, turns, before, median, peak, waiting int64
	}{
		{"start", a.Start, 1000, 4, 600, 250, 400, 200},
		{"resume", a.Resume, 2800, 3, 500, 600, 700, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got *plugin.Usage
			if err := tc.run(t.Context(), req, func(ev plugin.Event) error {
				if ev.SessionID != "" {
					req.SessionID = ev.SessionID
				}
				if ev.Usage != nil {
					got = ev.Usage
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got == nil {
				t.Fatal("no usage")
			}
			want := func(name string, value *int64, expected int64) {
				t.Helper()
				if value == nil {
					t.Errorf("%s missing, want %d", name, expected)
				} else if *value != expected {
					t.Errorf("%s = %d, want %d", name, *value, expected)
				}
			}
			want("tokens", got.Tokens, tc.tokens)
			want("steps", got.Turns, tc.turns)
			want("before first write", got.BeforeFirstWrite, tc.before)
			want("median step", got.MedianStepTokens, tc.median)
			want("peak step", got.PeakStepTokens, tc.peak)
			want("waiting tokens", got.WaitingTokens, tc.waiting)
		})
	}
}

func TestCodexRealRolloutCallUsage(t *testing.T) {
	const fixture = "testdata/session.jsonl"
	check := func(t *testing.T, path string) {
		t.Helper()
		got := codexRunUsage(path, 0)
		if got.Tokens == nil || *got.Tokens != 38491 || got.Turns == nil || *got.Turns != 3 ||
			got.MedianStepTokens == nil || *got.MedianStepTokens != 12859 ||
			got.PeakStepTokens == nil || *got.PeakStepTokens != 13022 {
			t.Fatalf("usage = %+v, want 38491 tokens across three calls, median 12859, peak 13022", got)
		}
	}
	t.Run("recorded", func(t *testing.T) {
		check(t, fixture)
	})
	t.Run("CRLF with blank line", func(t *testing.T) {
		data, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n"))
		data = bytes.Replace(data, []byte("\r\n"), []byte("\r\n\r\n"), 1)
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		check(t, path)
	})
}

func TestCodexUnknownCellWait(t *testing.T) {
	data, err := os.ReadFile("testdata/run-steps.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := bytes.Cut(data, []byte("\n\n"))
	first = bytes.Replace(first, []byte("text(await tools.exec_command("), []byte("text(await tools.other_tool("), 1)
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, first, 0600); err != nil {
		t.Fatal(err)
	}
	got := codexRunUsage(path, 0)
	if got.Turns == nil || *got.Turns != 4 || got.WaitingTokens != nil {
		t.Fatalf("wanted four calls with unknown waiting, got %+v", got)
	}
}

func TestCodexPollInsideCell(t *testing.T) {
	const poll = `text(await tools.write_stdin({session_id:42,chars:"",yield_time_ms:1000}))`
	const running = `{"session_id":42,"output":""}`
	for _, tc := range []struct {
		name, script, result string
		waiting              *int64
	}{
		{"running", poll, running, new(int64(100))},
		{"exited", poll, `{"exit_code":0,"output":"done"}`, new(int64(100))},
		{"no command", poll, `unknown session`, nil},
		{"sends input", `text(await tools.write_stdin({session_id:42,chars:"y"}))`, running, nil},
		{"other script", `for (const id of [42]) ` + poll, running, nil},
		{"no poll", `text(await tools.exec_command({cmd:"true"}))`, `{"exit_code":0,"output":""}`, new(int64(0))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rollout bytes.Buffer
			encoder := json.NewEncoder(&rollout)
			for _, row := range []map[string]any{
				{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "name": "exec", "call_id": "call-1", "input": tc.script}},
				{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call_output", "call_id": "call-1", "output": []map[string]string{
					{"type": "input_text", "text": "Script completed\nWall time 1.0 seconds\nOutput:\n"}, {"type": "input_text", "text": tc.result}}}},
				{"type": "event_msg", "payload": map[string]any{"type": "token_count", "info": map[string]any{
					"total_token_usage": map[string]int{"total_tokens": 100}, "last_token_usage": map[string]int{"total_tokens": 100}}}},
			} {
				if err := encoder.Encode(row); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			if err := os.WriteFile(path, rollout.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			got := codexRunUsage(path, 0).WaitingTokens
			switch {
			case tc.waiting == nil && got != nil:
				t.Fatalf("waiting tokens = %d, want unavailable", *got)
			case tc.waiting != nil && got == nil:
				t.Fatalf("waiting tokens unavailable, want %d", *tc.waiting)
			case got != nil && *got != *tc.waiting:
				t.Fatalf("waiting tokens = %d, want %d", *got, *tc.waiting)
			}
		})
	}
}

func TestCodexCacheWrites(t *testing.T) {
	for _, tc := range []struct {
		name, usage  string
		input, write *int64
	}{
		{"real capture", strings.Split(probeStream, "\n")[3], new(int64(3716)), new(int64(0))},
		{"writes inside the input", `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":60,"cache_write_input_tokens":30,"output_tokens":5}}`, new(int64(10)), new(int64(30))},
		{"writes not reported", `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":60,"output_tokens":5}}`, new(int64(40)), nil},
	} {
		tokens, parts := extractCodexUsage([]byte(tc.usage))
		if !reflect.DeepEqual(parts.Input, tc.input) || !reflect.DeepEqual(parts.CacheWrite, tc.write) {
			t.Errorf("%s: parts = %+v", tc.name, parts)
		}
		if tc.name != "real capture" && *tokens != 105 {
			t.Errorf("%s: tokens = %d, want 105", tc.name, *tokens)
		}
	}
}
