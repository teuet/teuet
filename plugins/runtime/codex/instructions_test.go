package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

func TestCodexWaitInstructionsOnStartAndResume(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "codex", `#!/bin/sh
printf '%s\n' "$@" > "$ARGV_FILE"
cat >/dev/null
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`)
	owner := "Keep \"quotes\", C:\\example, and %PATH%.\nSecond line."
	config, err := json.Marshal(owner)
	if err != nil {
		t.Fatal(err)
	}
	argv := filepath.Join(dir, "argv")
	req := plugin.StartRequest{CWD: dir, Env: map[string]string{
		"ARGV_FILE":         argv,
		"MOCK_CODEX_CONFIG": `{"id":2,"result":{"config":{"developer_instructions":` + string(config) + `}}}`,
	}}
	adapter := &codexAdapter{binary: bin}
	for _, call := range []struct {
		name      string
		sessionID string
		run       func(context.Context, plugin.StartRequest, func(plugin.Event) error) error
	}{
		{"start", "", adapter.Start},
		{"resume", "thr-example", adapter.Resume},
	} {
		t.Run(call.name, func(t *testing.T) {
			req := req
			req.SessionID = call.sessionID
			if req.SessionID != "" {
				req.OutputSchema = json.RawMessage(`{}`)
			}
			err := call.run(t.Context(), req, func(ev plugin.Event) error {
				if ev.Error != nil {
					t.Fatalf("runtime error: %+v", ev.Error)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(argv)
			if err != nil {
				t.Fatal(err)
			}
			var got string
			args := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
			for i, arg := range args {
				if arg == "resume" {
					break
				}
				if value, ok := strings.CutPrefix(arg, "developer_instructions="); ok && i > 0 && args[i-1] == "-c" {
					if err := json.Unmarshal([]byte(value), &got); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !strings.HasPrefix(got, owner+"\n\nWaiting for commands.") || !strings.Contains(got, "while (r.session_id)") {
				t.Fatalf("developer instructions did not arrive as one argument with the owner's text and the wait loop: %q", got)
			}
		})
	}
}

func TestCodexWaitFitsNodeSilenceLimit(t *testing.T) {
	src, err := os.ReadFile("../../../internal/nodeagent/agent.go")
	if err != nil {
		t.Fatal(err)
	}
	limit := regexp.MustCompile(`(?m)^var runSilentLimit = ([^\r\n]*)\r?$`).FindSubmatch(src)
	if len(limit) != 2 || string(limit[1]) != fmt.Sprintf("%d * time.Minute", codexRunSilentMinutes) {
		t.Fatalf("node runSilentLimit changed: %q; update the Codex waiting instructions", limit)
	}
	if max(codexStartWait, codexPollWait, codexCommandLimit) >= codexExecWait || codexExecWait >= codexRunSilentMinutes*time.Minute {
		t.Fatal("require nested waits and command limit < exec wait < node silence limit")
	}
}
