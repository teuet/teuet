package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

type saySpy struct {
	dossier domain.ID
	text    string
}

// TestNodeAttachInputGoesThroughSay covers the attach revision (dossier
// id-SIDWNWIYLIMY7PIE2QH4MKX4NZ): every typed line, including one prefixed '?',
// reaches the dossier through say — attributed, audited, delivered via the
// live-message path — and never through some other direct write.
func TestNodeAttachInputGoesThroughSay(t *testing.T) {
	var calls []saySpy
	say := func(_ context.Context, dossierID domain.ID, text string) error {
		calls = append(calls, saySpy{dossierID, text})
		return nil
	}

	in := strings.NewReader("hello there\n?how's it going\n\n")
	var out bytes.Buffer
	if err := attachInputLoop(t.Context(), in, &out, "d-1", say); err != nil {
		t.Fatalf("attachInputLoop: %v", err)
	}

	want := []saySpy{{"d-1", "hello there"}, {"d-1", "?how's it going"}}
	if len(calls) != len(want) {
		t.Fatalf("say calls = %+v, want %+v", calls, want)
	}
	for i, w := range want {
		if calls[i] != w {
			t.Fatalf("say call[%d] = %+v, want %+v", i, calls[i], w)
		}
	}
}

// TestNodeAttachSayErrorIsReportedNotFatal: a failed say for one line is surfaced to
// the attach output and attachInputLoop keeps reading the rest of the input.
func TestNodeAttachSayErrorIsReportedNotFatal(t *testing.T) {
	calls := 0
	say := func(context.Context, domain.ID, string) error {
		calls++
		if calls == 1 {
			return errAttachSayTest
		}
		return nil
	}
	in := strings.NewReader("first\nsecond\n")
	var out bytes.Buffer
	if err := attachInputLoop(t.Context(), in, &out, "d-1", say); err != nil {
		t.Fatalf("attachInputLoop: %v", err)
	}
	if calls != 2 {
		t.Fatalf("say calls = %d, want 2 (one failure must not stop the loop)", calls)
	}
	if !strings.Contains(out.String(), "say") {
		t.Fatalf("attach output = %q, want the say failure reported", out.String())
	}
}

var errAttachSayTest = errAttachSayTestError{}

type errAttachSayTestError struct{}

func (errAttachSayTestError) Error() string { return "say failed" }

func TestNodeAttachTmuxUsesListedRunIDAndSelectedHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux is unavailable on Windows")
	}
	home := filepath.Join(t.TempDir(), "alice's node")
	state := filepath.Join(home, stateName)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	const runID = "id-example-ABCDEFGH"
	runsFile := filepath.Join(state, "active-runs.json")
	if err := os.WriteFile(runsFile, []byte(`[{"run_id":"`+runID+`","dossier_id":"dossier-1"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	capture := filepath.Join(bin, "pane")
	t.Setenv("PATH", bin)
	t.Setenv("TEUET_HOME", t.TempDir())
	t.Setenv("TEUET_L3_SESSION", "")
	t.Setenv("ATTACH_PANE", capture)
	tmux := `#!/bin/sh
case "$1" in
  has-session) exit 0 ;;
  new-window)
    for arg do last="$arg"; done
    printf '%s\n' "$last" > "$ATTACH_PANE"
    ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmux), 0o700); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"--home", home, "--text", "node", "runs"}, nil, &out, &stderr); code != 0 {
		t.Fatalf("node runs exit=%d: %s", code, &stderr)
	}
	printed, _, _ := strings.Cut(out.String(), " ")
	if printed == "" || printed == runID {
		t.Fatalf("node runs did not print a short ID: %q", &out)
	}
	for _, id := range []string{runID, printed, "--all"} {
		t.Run(id, func(t *testing.T) {
			stderr.Reset()
			args := []string{"--home", home, "node", "attach", id, "--tmux"}
			if code := Run(t.Context(), args, nil, io.Discard, &stderr); code != 0 {
				t.Fatalf("node attach exit=%d: %s", code, &stderr)
			}
			pane, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			want := " --home " + domain.ShellQuote(home) + " node attach " + domain.ShellQuote(runID) + "\n"
			if !strings.HasSuffix(string(pane), want) {
				t.Fatalf("pane command = %q, want suffix %q", pane, want)
			}
		})
	}

	if err := os.WriteFile(runsFile, []byte(`[{"run_id":"`+runID+`"},{"run_id":"id-other-ABCDEFGH"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := Run(t.Context(), []string{"--home", home, "node", "attach", printed, "--tmux"}, nil, io.Discard, &stderr); code == 0 ||
		!strings.Contains(stderr.String(), "ambiguous run ID") {
		t.Fatalf("ambiguous attach exit=%d: %s", code, &stderr)
	}
}
