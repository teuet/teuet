package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

func TestAgyWindowsLongPrompt(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
case " $* " in
  *" -p "*) exit 1 ;;
  *" --input-format stream-json "*) ;;
  *) exit 2 ;;
esac
cat > prompt.jsonl
printf '%s\r\n' '{"event":"result","result":{"status":"SUCCESS","response":"accepted"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	prompt := strings.Repeat("quoted \"text\" and 日本語\n", 4000)
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy", Binary: bin}}
	var output string
	if err := adapter.Start(t.Context(), plugin.StartRequest{CWD: dir, Prompt: prompt}, func(ev plugin.Event) error {
		output += ev.Output
		return nil
	}); err != nil || output != "accepted" {
		t.Fatalf("output %q: %v", output, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "prompt.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Event   string
		Message struct{ Content string }
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.Event != "user" || !strings.HasSuffix(got.Message.Content, "\n\n"+prompt) {
		t.Fatalf("invalid stream input with %d prompt bytes: %v", len(got.Message.Content), err)
	}
}
