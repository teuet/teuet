package main

import (
	"testing"

	"github.com/teuet/teuet/internal/plugin"
)

func TestPlatformRefusalIsRecognized(t *testing.T) {
	const (
		sentence = "This content was flagged for possible cybersecurity risk."
		message  = `{"type":"item.completed","item":{"type":"agent_message","text":"` + sentence + `","phase":"final_answer"}}` + "\n"
		done     = `{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}` + "\n"
	)
	failed := func(text string) string {
		return `{"type":"turn.failed","error":{"message":"` + text + `"}}` + "\n"
	}
	for _, tc := range []struct {
		name, stream, exit string
		class              plugin.ErrorClass
	}{
		{"the sentence in the error", failed(sentence + " Try rephrasing."), "1", plugin.ErrorRefused},
		{"the sentence in the output", message + done, "0", ""},
		{"the sentence in the output of a failed run", message + failed("boom"), "1", plugin.ErrorFailure},
		{"the sentence on stderr", "", "1", plugin.ErrorFailure},
		{"a looser wording", failed("flagged for possible cybersecurity risk"), "1", plugin.ErrorFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeScript(t, dir, "codex", "#!/bin/sh\ncat >/dev/null\necho 'tool output: "+sentence+"' >&2\ncat <<'EOF'\n"+tc.stream+"EOF\nexit "+tc.exit+"\n")
			var class plugin.ErrorClass
			err := (&codexAdapter{binary: bin}).Start(t.Context(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
				if ev.Error != nil {
					class = ev.Error.Class
				}
				return nil
			})
			if err != nil || class != tc.class {
				t.Fatalf("class = %q, err = %v; want %q", class, err, tc.class)
			}
		})
	}
}
