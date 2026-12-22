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
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat "+data+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" }}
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
		`{"type":"system","subtype":"init","session_id":"s"}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"` + long + `"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"SECRET"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"result","subtype":"success","result":"ok","usage":{"input_tokens":1,"output_tokens":1}}`,
	}
	wantProgress := []string{"tool_use: Bash xxx", "tool_result", "assistant"}
	notWork := []string{
		`{"type":"system","subtype":"api_retry","attempt":1}`,
		`{"type":"error","error":{"message":"overloaded, retrying"}}`,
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

func TestToolArgumentsNeverAffectTheRow(t *testing.T) {
	rows := []string{
		`{"type":"assistant","message":{"usage":{"input_tokens":10,"output_tokens":5},"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":["ls","-la"]}},{"type":"text","text":"alice"}]}}`,
		`{"type":"assistant","message":{"usage":{"input_tokens":20,"output_tokens":3},"content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":"bob"},{"type":"text","text":"bob"}]}}`,
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "rows")
	if err := os.WriteFile(data, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat "+data+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var progress []string
	var tokens int64
	var output string
	adapter := &claudeAdapter{binary: bin, newID: func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" }}
	err := adapter.Start(t.Context(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Progress != "" {
			progress = append(progress, ev.Progress)
		}
		if ev.Usage != nil && ev.Usage.Tokens != nil {
			tokens = *ev.Usage.Tokens
		}
		if ev.Output != "" {
			output = ev.Output
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantProgress := []string{"tool_use: Bash", "tool_use: Bash"}
	if len(progress) != len(wantProgress) || progress[0] != wantProgress[0] || progress[1] != wantProgress[1] {
		t.Fatalf("progress = %q, want %q", progress, wantProgress)
	}
	if tokens != 38 {
		t.Fatalf("tokens = %d, want 38", tokens)
	}
	if output != "alice\nbob" {
		t.Fatalf("output = %q, want %q", output, "alice\nbob")
	}
}
