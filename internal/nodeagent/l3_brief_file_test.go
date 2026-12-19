package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestHostedL3BriefFileHasJournal covers SPEC §8.3's requirements 1 and 3: the brief file a
// hosted L3 starts from is the node's `teuet l3 brief --json` output, within 10 KB and carrying
// the journal, and the rotated session's first prompt tells it to read that journal section
// first. A stand-in `teuet` on PATH answers the two renderings the node can ask for: JSON for
// `--json`, text otherwise.
func TestHostedL3BriefFileHasJournal(t *testing.T) {
	bin := t.TempDir()
	const jsonBrief = `{"contract_version":1,"owner":"alice","journal":{"version":2,"ready":true,"author":"alice","at":"2030-01-15T12:00:00Z","body":"status, todos, decisions"}}`
	script := "#!/bin/sh\nif [ \"$*\" = \"l3 brief --json\" ]; then printf '%s' '" + jsonBrief + "'; else printf 'L3 brief for alice\\nJournal v2 (ready=true)\\n'; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "teuet"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	stateDir := t.TempDir()
	spec := HostL3Spec{Member: domain.ID("alice"), Runtime: "claude"}
	sup := newHostL3Supervisor(Config{NodeID: domain.ID("node-a"), StateDir: stateDir}, spec, &fakeKernelClient{},
		fixedClock{at: baseTime}, renderL3Brief, func(context.Context) (bool, error) { return true, nil }, nil)
	var cmdline string
	sup.launchOverride = func(_ context.Context, c string) error { cmdline = c; return nil }

	if err := sup.start(t.Context(), true); err != nil {
		t.Fatalf("start: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "l3-brief-alice.json"))
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Journal *struct {
			Body string `json:"body"`
		} `json:"journal"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("brief file is not the JSON brief: %v\n%s", err, data)
	}
	if wire.Journal == nil || wire.Journal.Body == "" {
		t.Fatalf("brief file has no journal section: %s", data)
	}
	if len(data) > 10*1024 {
		t.Fatalf("brief file = %d bytes, want at most 10 KB", len(data))
	}
	if !strings.Contains(cmdline, "Read the journal section of your brief first") {
		t.Fatalf("rotated first prompt = %q, want it to tell the session to read the journal section first", cmdline)
	}
}
