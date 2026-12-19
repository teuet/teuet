package cli

import (
	"bytes"
	"context"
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
