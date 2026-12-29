package nodeagent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCodexHostedUsageFromRollout(t *testing.T) {
	// The sanitized capture has the actual CLI's cumulative token-count events.
	capture := filepath.Join("..", "..", "plugins", "runtime", "codex", "testdata", "session.jsonl")
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rollout-example.jsonl")
	header := `{"type":"session_meta","payload":{"id":"example-session"}}
{"type":"turn_context","payload":{"model":"example-first"}}
`
	tail := `
{"type":"turn_context","payload":{"model":"example-second"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":38215,"cached_input_tokens":36765,"output_tokens":276,"total_tokens":38491}}}}
`
	if err := os.WriteFile(path, []byte(header+string(data)+tail), 0o600); err != nil {
		t.Fatal(err)
	}
	got := readCodexRollout(path)
	if got.Session != "example-session" || got.Model != "example-first" || got.Unavailable != "" ||
		got.Tokens == nil || *got.Tokens != 38491 || *got.Input != 1450 || *got.CacheRead != 36765 || *got.Output != 276 {
		t.Fatalf("reading after duplicate snapshot = %+v", got)
	}

	tail = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":38225,"cached_input_tokens":36770,"output_tokens":277,"total_tokens":38502}}}}
`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" {
		if got := codexRolloutPath([]int{os.Getpid()}); got != path {
			t.Errorf("rollout held open by the session process = %q, want %q", got, path)
		}
	}
	_, err = f.WriteString(tail)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("append rollout: %v, close: %v", err, closeErr)
	}
	got = readCodexRollout(path)
	if got.Model != "example-second" || got.Tokens == nil || *got.Tokens != 38502 {
		t.Fatalf("reading after model change = %+v", got)
	}
}
