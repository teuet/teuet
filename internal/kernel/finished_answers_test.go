package kernel

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/docs"
	"github.com/teuet/teuet/internal/domain"
)

// answers are the views that say what waits, and the board, as a client gets them.
func (l *pastLedger) answers(svc *service) map[string]func() (any, error) {
	ctx, l3 := l.t.Context(), domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	return map[string]func() (any, error){
		"status":    func() (any, error) { return svc.Now(ctx, "alice") },
		"attention": func() (any, error) { return svc.AttentionView(ctx, alicePerson, "alice") },
		"wait":      func() (any, error) { return svc.WaitInbox(ctx, l3, WaitInboxRequest{Cursor: 60}) },
		"brief": func() (any, error) {
			brief, err := svc.L3Brief(ctx, l3, "alice")
			equal(l.t, "guidance", brief.Guidance, docs.L3Guidance)
			brief.Guidance = "" // a document of its own
			return brief, err
		},
		"board": func() (any, error) { return svc.BoardView(ctx, "alice") },
	}
}

// TestAnswersStayAsRecorded compares whole answers with those that the code gave when it still read
// the history of every item, on a ledger with an item in each stage and many finished ones. A change
// that means to alter an answer deletes the file and runs the test to record it again.
func TestAnswersStayAsRecorded(t *testing.T) {
	t.Parallel()
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	l.finish(2300, 0) // over 2000 of them confirmed
	got := map[string]any{}
	for name, answer := range l.answers(l.service(l.db)) {
		start := time.Now()
		got[name] = unwrap(answer())(t)
		t.Logf("%s took %v", name, time.Since(start))
	}
	delete(got, "board") // lists every finished item
	path := filepath.Join("testdata", "finished_items.json")
	raw := append(unwrap(json.MarshalIndent(got, "", " "))(t), '\n')
	want, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		check(t, os.MkdirAll("testdata", 0o755))
		check(t, os.WriteFile(path, raw, 0o644))
		t.Fatalf("recorded %s", path)
	}
	check(t, err)
	gotLines, wantLines := bytes.Split(raw, []byte("\n")), bytes.Split(want, []byte("\n"))
	for i := range min(len(gotLines), len(wantLines)) {
		if !bytes.Equal(gotLines[i], wantLines[i]) {
			t.Fatalf("%s:%d differs:\n got %s\nwant %s", path, i+1, gotLines[i], wantLines[i])
		}
	}
	if len(gotLines) != len(wantLines) {
		t.Fatalf("%d lines, recorded %d", len(gotLines), len(wantLines))
	}
}
