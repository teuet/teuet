package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

func TestAgyLongPrompt(t *testing.T) {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: fakeCLI(t)}}
	req := plugin.StartRequest{
		CWD: t.TempDir(), Env: map[string]string{"TMPDIR": t.TempDir()},
		Prompt: strings.Repeat("quoted \"text\" and 日本語\n", 11000) + "end of brief",
	}
	for _, resume := range []bool{false, true} {
		op := adapter.Start
		if resume {
			req.SessionID = fakeConversationID
			op = adapter.Resume
		}
		var output, failure string
		var path string
		err := op(t.Context(), req, func(event plugin.Event) error {
			if event.Progress == "init" {
				files, err := filepath.Glob(filepath.Join(req.Env["TMPDIR"], "teuet-agy-prompt-*.txt"))
				if err != nil || len(files) != 1 {
					t.Fatalf("prompt files during the turn = %v, %v", files, err)
				}
				path = files[0]
				if got := string(readFile(t, path)); got != req.Prompt {
					t.Fatalf("prompt file has %d bytes, expected %d exact bytes", len(got), len(req.Prompt))
				}
			}
			if event.Error != nil {
				failure = event.Error.Message
			}
			output += event.Output
			return nil
		})
		if err != nil || output != "The rate limit docs are updated." || failure != "" || path == "" {
			t.Fatalf("resume=%v output=%q failure=%q path=%q err=%v", resume, output, failure, path, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("prompt file after turn: %v", err)
		}
	}
}
