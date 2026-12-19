package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/plugins/runtime/internal"
)

// TestClaudeAdapterExtractsApproachSection covers the claude-runtime-adapter half of the
// approach-reporting fix (dossier id-MO45L7P5UABACWUV4ACVYRRDRT): the receipt's approach field
// must carry the text after the worker's last "Approach:" heading, trimmed and capped at 2000
// characters, not whatever happened to follow the first occurrence or the raw untrimmed text.
func TestClaudeAdapterExtractsApproachSection(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("x", 2100)
	final := "Discussing Approach: as a word here.\nApproach: " + long + "\n"
	row := map[string]any{
		"type":           "result",
		"subtype":        "success",
		"is_error":       false,
		"total_cost_usd": 0.01,
		"result":         final,
	}
	bin := writeScript(t, dir, "mock-claude-approach", approachMockScript(t, row))

	adapter := &claudeAdapter{binary: bin, newID: func() string { return "approach-session" }}
	var gotApproach string
	var sawOutput bool
	err := adapter.Start(context.Background(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Output != "" {
			sawOutput = true
			gotApproach = ev.Approach
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if !sawOutput {
		t.Fatalf("expected an output event carrying the final message")
	}
	wantPrefix := strings.Repeat("x", 2000)
	if gotApproach != wantPrefix {
		t.Fatalf("Approach = %q (len %d), want %d-char run of 'x' (last heading only, capped at 2000)", truncateForError(gotApproach), len(gotApproach), len(wantPrefix))
	}
}

// TestClaudeAdapterFallsBackToSummaryForApproach covers the fallback half of the same fix: a
// final message with no "Approach:" heading at all still populates the receipt's approach field,
// from the message's own first 600 characters, so a worker that forgot the heading never reads
// as "not reported" purely for want of extraction.
func TestClaudeAdapterFallsBackToSummaryForApproach(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("y", 700)
	row := map[string]any{
		"type":           "result",
		"subtype":        "success",
		"is_error":       false,
		"total_cost_usd": 0.01,
		"result":         long,
	}
	bin := writeScript(t, dir, "mock-claude-approach-fallback", approachMockScript(t, row))

	adapter := &claudeAdapter{binary: bin, newID: func() string { return "approach-fallback-session" }}
	var gotApproach string
	var sawOutput bool
	err := adapter.Start(context.Background(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Output != "" {
			sawOutput = true
			gotApproach = ev.Approach
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if !sawOutput {
		t.Fatalf("expected an output event carrying the final message")
	}
	wantPrefix := strings.Repeat("y", 600)
	if gotApproach != wantPrefix {
		t.Fatalf("Approach = %q (len %d), want the message's own first 600 chars", truncateForError(gotApproach), len(gotApproach))
	}

	// Extraction is empty only when there is no final message at all.
	if got := runtimecli.OutputEvent("").Approach; got != "" {
		t.Fatalf("OutputEvent(\"\").Approach = %q, want empty", got)
	}
}

func approachMockScript(t *testing.T, resultRow map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(resultRow)
	if err != nil {
		t.Fatalf("marshal result row: %v", err)
	}
	return fmt.Sprintf("#!/bin/sh\ncat >/dev/null\nprintf '%%s\\n' %s\n", domain.ShellQuote(string(raw)))
}

func truncateForError(s string) string {
	const max = 80
	if len(s) <= max {
		return s
	}
	return s[:max] + "...(truncated)"
}
