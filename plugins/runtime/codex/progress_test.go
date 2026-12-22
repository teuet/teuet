package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
)

// streamEvents runs the adapter against a fake CLI that prints rows and returns
// the Progress lines and the Output it emitted.
func streamEvents(t *testing.T, rows []string) (progress []string, output string) {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, "rows")
	if err := os.WriteFile(data, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat "+data+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &codexAdapter{binary: bin}
	err := adapter.Start(t.Context(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Progress != "" {
			progress = append(progress, ev.Progress)
		}
		if ev.Output != "" {
			output = ev.Output
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return progress, output
}

func TestStreamRowsReportProgress(t *testing.T) {
	long := strings.Repeat("x", 300)
	work := []string{
		`{"type":"thread.started","thread_id":"thr-1"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.started","item":{"id":"item_0","type":"command_execution","command":"` + long + `","status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"item_0","type":"command_execution","command":"ls","aggregated_output":"SECRET","exit_code":0,"status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"ok","phase":"final_answer"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`,
	}
	wantProgress := []string{"turn.started", "item.started command_execution: xxx", "item.completed command_execution: ls", "item.completed agent_message", "turn.completed"}
	notWork := []string{
		`{"type":"error","message":"Reconnecting... 1/5"}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"error","message":"stream retry"}}`,
		`{"type":"turn.failed","error":{"message":"boom"}}`,
		`not json`,
	}
	progress, output := streamEvents(t, work)
	if len(progress) != len(wantProgress) {
		t.Fatalf("progress = %q, want %d lines", progress, len(wantProgress))
	}
	for i, want := range wantProgress {
		if !strings.HasPrefix(progress[i], want) || len(progress[i]) > 200 || strings.Contains(progress[i], "SECRET") {
			t.Fatalf("progress[%d] = %q, want prefix %q, at most 200 bytes, no command output", i, progress[i], want)
		}
	}
	if output != "ok" {
		t.Fatalf("output = %q, want ok", output)
	}
	if progress, _ := streamEvents(t, notWork); len(progress) != 0 {
		t.Fatalf("error rows reported progress: %q", progress)
	}
}
