package main

import (
	"context"
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

// probeStream is a real `grok --prompt-file ... --output-format streaming-json
// --session-id ... --effort low --always-approve --cwd ...` transcript (grok-cli 1.0.112),
// captured on this node with a trivial prompt and replayed verbatim except for the
// invented cwd and a trimmed tool/command list on the "available_commands" rows (dossier
// id-665DMCQE7XAZLFXPJ5QQRFQPVI requirement 1). The account signed in here had no Grok
// Build usage balance left, so the CLI's own real reply is an error row rather than a
// successful turn; that is still real output, not invented.
//
//go:embed testdata/probe.jsonl
var probeStream string

func TestGrokParsesRealCapture(t *testing.T) {
	var lastFailure string
	var lastTerminal bool
	for line := range strings.SplitSeq(probeStream, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		got := parseGrokLine([]byte(line))
		if got.Usage.Input != nil || got.Usage.CacheRead != nil || got.Usage.Output != nil {
			t.Fatalf("balance error carried token parts: %+v", got.Usage)
		}
		if got.Failure != "" {
			lastFailure = got.Failure
		}
		lastTerminal = lastTerminal || got.Terminal
	}
	if !strings.Contains(lastFailure, "usage balance exhausted") {
		t.Errorf("Failure = %q, want it to name the real capture's balance-exhausted error", lastFailure)
	}
	if lastTerminal {
		t.Errorf("Terminal = true, want false: a bare \"error\" row is not type \"end\" or \"result\"")
	}
}

// TestGrokRunSurfacesRealCaptureFailure replays the real transcript through the adapter's
// Start path and checks the real CLI's own failure message reaches the caller.
func TestGrokRunSurfacesRealCaptureFailure(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "grok")
	script := "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n" + probeStream + "EOF\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &grokAdapter{cli: runtimecli.CLI{Name: "grok", Binary: bin}, newID: func() string { return fixedSessionID }, promptDir: dir}
	var gotErr *plugin.RuntimeError
	err := adapter.Start(context.Background(), plugin.StartRequest{CWD: dir}, func(ev plugin.Event) error {
		if ev.Error != nil {
			gotErr = ev.Error
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if gotErr == nil || !strings.Contains(gotErr.Message, "usage balance exhausted") {
		t.Errorf("Error = %+v, want a failure naming the real capture's balance-exhausted message", gotErr)
	}
}
