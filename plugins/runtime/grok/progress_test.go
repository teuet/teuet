package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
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
	bin := filepath.Join(dir, "grok")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat "+data+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &grokAdapter{cli: runtimecli.CLI{Name: "grok", Binary: bin}, newID: func() string { return fixedSessionID }, promptDir: dir}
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
		`{"type":"thought","data":"Starting."}`,
		`{"type":"tool_call","toolCallId":"call_1","toolName":"run_terminal_command","status":"in_progress","rawInput":{"command":"` + long + `"}}`,
		`{"type":"tool_call_update","toolCallId":"call_1","status":"completed","rawOutput":{"stdout":"SECRET"}}`,
		`{"type":"text","data":"ok"}`,
		`{"type":"end","stopReason":"end_turn"}`,
	}
	wantProgress := []string{"thought", "tool_call run_terminal_command: xxx", "tool_call_update", "text"}
	notWork := []string{
		`{"type":"error","message":"Reconnecting... retry 1/3"}`,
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
		`{"type":"tool_call","toolCallId":"call_1","toolName":"run_terminal_command","status":"in_progress","rawInput":{"command":["ls","-la"]},"data":"alice"}`,
		`{"type":"tool_call","toolCallId":"call_2","toolName":"run_terminal_command","status":"in_progress","rawInput":"bob","data":"bob"}`,
		`{"type":"text","data":"alice and bob"}`,
		`{"type":"end","stopReason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`,
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "rows")
	if err := os.WriteFile(data, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "grok")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat "+data+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var progress []string
	var tokens int64
	var output string
	adapter := &grokAdapter{cli: runtimecli.CLI{Name: "grok", Binary: bin}, newID: func() string { return fixedSessionID }, promptDir: dir}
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
	wantProgress := []string{"tool_call run_terminal_command", "tool_call run_terminal_command", "text"}
	if len(progress) != len(wantProgress) || progress[0] != wantProgress[0] || progress[1] != wantProgress[1] || progress[2] != wantProgress[2] {
		t.Fatalf("progress = %q, want %q", progress, wantProgress)
	}
	if tokens != 15 {
		t.Fatalf("tokens = %d, want 15", tokens)
	}
	if output != "alice and bob" {
		t.Fatalf("output = %q, want %q", output, "alice and bob")
	}
	if got := parseGrokLine([]byte(rows[0])).Text; got != "alice" {
		t.Fatalf("parseGrokLine(array command).Text = %q, want %q", got, "alice")
	}
	if got := parseGrokLine([]byte(rows[1])).Text; got != "bob" {
		t.Fatalf("parseGrokLine(string rawInput).Text = %q, want %q", got, "bob")
	}
}
