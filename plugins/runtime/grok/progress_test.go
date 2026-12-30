package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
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
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat rows\n"), 0o700); err != nil {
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
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat rows\n"), 0o700); err != nil {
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
	wantProgress := []string{"tool_call run_terminal_command", "tool_call run_terminal_command", "text: alice and bob"}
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

func textRows(pieces ...string) []string {
	rows := make([]string, 0, len(pieces))
	for _, piece := range pieces {
		raw, err := json.Marshal(struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}{Type: "text", Data: piece})
		if err != nil {
			panic(err)
		}
		rows = append(rows, string(raw))
	}
	return rows
}

func TestStreamedTextPreservesWhitespace(t *testing.T) {
	const end = `{"type":"end","stopReason":"end_turn"}`
	for _, tc := range []struct {
		name string
		rows []string
		want string
	}{
		{"indented text and trailing blank line", textRows("    ", "item", "\n", "\n"), "    item\n\n"},
		{"whitespace only", textRows(" ", "\n", "\t"), " \n\t"},
		{
			"existing newline at event boundary",
			append(append(textRows("first", " \n"), `{"type":"thought"}`), textRows("  ", "second")...),
			"first \n  second",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := streamEvents(t, append(tc.rows, end))
			if got != tc.want {
				t.Fatalf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStreamedTextProgressChunkBoundaries(t *testing.T) {
	exact := strings.Repeat("a", 160)
	beforeRune := strings.Repeat("b", 159)
	rows := append(textRows(exact, beforeRune+"é"), `{"type":"end","stopReason":"end_turn"}`)
	progress, output := streamEvents(t, rows)
	if want := []string{"text: " + exact, "text: " + beforeRune, "text: é"}; !slices.Equal(progress, want) {
		t.Fatalf("progress = %q, want %q", progress, want)
	}
	if want := exact + beforeRune + "é"; output != want {
		t.Fatalf("output = %q, want %q", output, want)
	}
}

func TestStreamedWordByWordReviewAndAudit(t *testing.T) {
	t.Run("approval review preserves file:line, disposition, and readable progress", func(t *testing.T) {
		rows := append([]string{
			`{"type":"thought","data":"Checking the change."}`,
			`{"type":"tool_call","toolCallId":"call_1","toolName":"read_file","status":"in_progress","rawInput":{"path":"internal/example.go"}}`,
			`{"type":"tool_call_update","toolCallId":"call_1","status":"completed"}`,
		}, textRows(
			"Reviewed", " ", "internal/example.go", ":747", " ", "and", " ", "found", " ", "no", " ", "defects.", "\n",
			"Review-Disposition:", " ", "approve",
		)...)
		rows = append(rows, `{"type":"end","stopReason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)

		progress, output := streamEvents(t, rows)
		wantOutput := "Reviewed internal/example.go:747 and found no defects.\nReview-Disposition: approve"
		if output != wantOutput {
			t.Fatalf("output = %q, want %q", output, wantOutput)
		}
		if !strings.Contains(output, "internal/example.go:747") {
			t.Fatalf("output lost file:line citation: %q", output)
		}
		got := nodeagent.ParseReview(output, nil)
		if got == nil || got.Decision != domain.DecisionApprove {
			t.Fatalf("ParseReview(%q) = %+v, want approve", output, got)
		}
		wantProgress := []string{
			"thought",
			"tool_call read_file",
			"tool_call_update",
			"text: Reviewed internal/example.go:747 and found no defects.",
			"text: Review-Disposition: approve",
		}
		if !slices.Equal(progress, wantProgress) {
			t.Fatalf("progress = %q, want %q", progress, wantProgress)
		}
	})

	t.Run("tool call separates text spans without breaking either span", func(t *testing.T) {
		var rows []string
		rows = append(rows, textRows("Let", " me", " check", ".")...)
		rows = append(rows,
			`{"type":"tool_call","toolCallId":"call_2","toolName":"read_file","status":"in_progress"}`,
			`{"type":"tool_call_update","toolCallId":"call_2","status":"completed"}`,
		)
		rows = append(rows, textRows(
			"Finding: ", "ordinary | ", "fails | ", "2 | ", "internal/example.go", ":747", " | ", "split", " text", "\n",
			"Review-Disposition:", " request_changes",
		)...)
		rows = append(rows, `{"type":"end","stopReason":"end_turn"}`)

		_, output := streamEvents(t, rows)
		got := nodeagent.ParseReview(output, nil)
		if got == nil || got.Decision != domain.DecisionReject {
			t.Fatalf("ParseReview(%q) = %+v, want request_changes", output, got)
		}
		if len(got.Findings) != 1 || got.Findings[0].Location != "internal/example.go:747" {
			t.Fatalf("Findings = %+v, want location internal/example.go:747", got.Findings)
		}
	})

	t.Run("audit JSON streamed word by word parses cleanly", func(t *testing.T) {
		rows := textRows(
			"{", `"findings"`, ":[",
			"{", `"dossier_id"`, ":", `"d-1"`, ",",
			`"category"`, ":", `"intent_deviation"`, ",",
			`"severity"`, ":", `"P1"`, ",",
			`"evidence_refs"`, ":[", `"internal/example.go`, `:747"`, "],",
			`"recommended_action"`, ":", `"keep`, " text", ` joined"`, ",",
			`"scope"`, ":", `"plugins/runtime/grok"`,
			"}", "]}",
		)
		rows = append(rows, `{"type":"end","stopReason":"end_turn"}`)

		_, output := streamEvents(t, rows)
		var payload struct {
			Findings []audit.FindingDraft `json:"findings"`
		}
		if err := json.Unmarshal([]byte(output), &payload); err != nil {
			t.Fatalf("Unmarshal(%q): %v", output, err)
		}
		if len(payload.Findings) != 1 {
			t.Fatalf("findings = %+v, want 1", payload.Findings)
		}
		f := payload.Findings[0]
		if f.DossierID != "d-1" || f.Category != domain.AuditIntentDeviation || f.Severity != domain.SeverityP1 ||
			!slices.Equal(f.EvidenceRefs, []string{"internal/example.go:747"}) || f.RecommendedAction != "keep text joined" || f.Scope != "plugins/runtime/grok" {
			t.Fatalf("parsed finding = %+v", f)
		}
	})
}

func TestTextHeldAtErrorOrCutoffIsNotLost(t *testing.T) {
	cases := []struct {
		name      string
		rows      []string
		exitCode  int
		wantClass plugin.ErrorClass
	}{
		{
			name:      "cut-off stream without end row",
			rows:      textRows("Partial ", "review ", "for ", "file.go", ":747"),
			exitCode:  0,
			wantClass: plugin.ErrorFailure,
		},
		{
			name: "error event after held text",
			rows: append(
				textRows("Partial ", "review ", "for ", "file.go", ":747"),
				`{"type":"error","message":"upstream returned 429"}`,
			),
			exitCode:  1,
			wantClass: plugin.ErrorQuota,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data := filepath.Join(dir, "rows")
			if err := os.WriteFile(data, []byte(strings.Join(tc.rows, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(dir, "grok")
			script := "#!/bin/sh\ncat " + domain.ShellQuote(filepath.ToSlash(data)) + "\nexit " + string(rune('0'+tc.exitCode)) + "\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			adapter := &grokAdapter{cli: runtimecli.CLI{Name: "grok", Binary: bin}, newID: func() string { return fixedSessionID }, promptDir: dir}
			var progress []string
			var output string
			var rtErr *plugin.RuntimeError
			var exit *plugin.ExitEvent
			var order []string
			err := adapter.Start(t.Context(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
				if ev.Progress != "" {
					progress = append(progress, ev.Progress)
					order = append(order, "progress")
				}
				if ev.Output != "" {
					output = ev.Output
					order = append(order, "output")
				}
				if ev.Error != nil {
					rtErr = ev.Error
					order = append(order, "error")
				}
				if ev.Exit != nil {
					exit = ev.Exit
					order = append(order, "exit")
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if output != "Partial review for file.go:747" {
				t.Fatalf("output = %q, want %q", output, "Partial review for file.go:747")
			}
			if !slices.Equal(progress, []string{"text: Partial review for file.go:747"}) {
				t.Fatalf("progress = %q", progress)
			}
			if rtErr == nil || rtErr.Class != tc.wantClass {
				t.Fatalf("error = %+v, want class %s", rtErr, tc.wantClass)
			}
			if exit == nil || exit.Code != tc.exitCode || order[len(order)-1] != "exit" {
				t.Fatalf("exit = %+v, order = %q", exit, order)
			}
		})
	}
}

func TestLongAnswerReportsProgressWhileRunning(t *testing.T) {
	dir := t.TempDir()
	ack := filepath.Join(dir, "progress-ack")
	var firstHalf []string
	for range 30 {
		firstHalf = append(firstHalf, "verifying ")
	}
	firstRows := filepath.Join(dir, "first")
	if err := os.WriteFile(firstRows, []byte(strings.Join(textRows(firstHalf...), "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncat " + domain.ShellQuote(filepath.ToSlash(firstRows)) + `
while [ ! -f "$PROGRESS_ACK" ]; do sleep 0.01; done
printf '%s\n' '{"type":"text","data":"done."}' '{"type":"end","stopReason":"end_turn"}'
`
	bin := filepath.Join(dir, "grok")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &grokAdapter{cli: runtimecli.CLI{Name: "grok", Binary: bin}, newID: func() string { return fixedSessionID }, promptDir: dir}
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()

	var progress []string
	var output string
	acked := false
	err := adapter.Start(ctx, plugin.StartRequest{
		CWD: dir,
		Env: map[string]string{"PROGRESS_ACK": ack},
	}, func(ev plugin.Event) error {
		if ev.Progress != "" {
			progress = append(progress, ev.Progress)
			if !acked {
				acked = true
				return os.WriteFile(ack, nil, 0o600)
			}
		}
		if ev.Output != "" {
			output = ev.Output
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !acked || len(progress) < 2 {
		t.Fatalf("expected live progress during long answer, got acked=%v progress=%q", acked, progress)
	}
	for i, line := range progress {
		if !strings.HasPrefix(line, "text: ") || len(line) > 200 {
			t.Fatalf("progress[%d] = %q, want readable text <= 200 bytes", i, line)
		}
	}
	wantOutput := strings.Repeat("verifying ", 30) + "done."
	if output != wantOutput {
		t.Fatalf("output = %q, want %q", output, wantOutput)
	}
}
