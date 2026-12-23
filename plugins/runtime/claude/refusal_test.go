package main

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
)

// refusalRow is the row the CLI writes when it gives up after a refusal, recorded from the
// installed CLI against a local stand-in for the API, with invented ids and texts.
//
//go:embed testdata/refusal.jsonl
var refusalRow string

func TestPlatformRefusalIsRecognized(t *testing.T) {
	const (
		answer   = `{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}],"stop_reason":null}}` + "\n"
		success  = `{"type":"result","subtype":"success","is_error":false,"result":"ok"}` + "\n"
		apiError = `{"type":"result","subtype":"success","is_error":true,"stop_reason":"refusal","result":"API Error"}` + "\n"
	)
	subagent := strings.Replace(refusalRow, `"parent_tool_use_id":null`, `"parent_tool_use_id":"toolu_1"`, 1)
	for _, tc := range []struct {
		name, stream, exit string
		class              plugin.ErrorClass
	}{
		{"the run ends on a refusal", answer + refusalRow + apiError, "1", plugin.ErrorRefused},
		{"the run goes on after a refusal", refusalRow + answer + success, "0", ""},
		{"a subagent is refused", answer + subagent + success, "0", ""},
		{"another failure", answer + `{"type":"result","is_error":true,"result":"boom"}` + "\n", "1", plugin.ErrorFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeScript(t, dir, "claude", "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n"+tc.stream+"EOF\nexit "+tc.exit+"\n")
			adapter := &claudeAdapter{binary: bin, newID: func() string { return "test-session" }}
			var class plugin.ErrorClass
			var output string
			err := adapter.Start(t.Context(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
				if ev.Error != nil {
					class = ev.Error.Class
				}
				output += ev.Output
				return nil
			})
			if err != nil || class != tc.class || (output == "ok") != (tc.class == "") {
				t.Fatalf("class = %q, output = %q, err = %v; want class %q", class, output, err, tc.class)
			}
		})
	}
}
