package kernel

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// goalsPayloadBudgetGzipBytes is the Goals view's first-screen gzip budget (owner target, item 2):
// every view answers within this payload size regardless of how much history the ledger holds.
const goalsPayloadBudgetGzipBytes = 150 * 1024

// gzipSize reports how many bytes v's JSON encoding takes once gzip-compressed, the same
// transform a CDN or reverse proxy applies before the payload reaches a browser.
func gzipSize(t *testing.T, v any) int {
	t.Helper()
	data, err := json.Marshal(v)
	check(t, err)
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	check(t, w.Close())
	return buf.Len()
}

// TestGoalsViewPayloadBudget seeds a live-size ledger (far more confirmed/cancelled dossiers than
// any bound should admit in full) and asserts GoalsView's gzip payload still fits the owner's
// 150 KB budget: trimGoalsView must bound DAG and each Key Result's DossierIDs list regardless of
// how much terminal history the ledger carries, naming the true count instead of hiding it (K7).
func TestGoalsViewPayloadBudget(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	const terminalCount = 3000
	base := f.clock.at.Add(-365 * 24 * time.Hour)
	for i := range terminalCount {
		id := domain.ID(fmt.Sprintf("term-%05d", i))
		confirmedAt := base.Add(time.Duration(i) * time.Minute)
		d := domain.Dossier{
			ID: id, KRID: f.kr.ID, Owner: owner.ID, Rev: 1,
			Intent: domain.Intent{IntentDraft: domain.IntentDraft{
				Goal:  fmt.Sprintf("Historical work item %05d: a reasonably long goal description so the payload adds up realistically across thousands of rows", i),
				Title: fmt.Sprintf("Historical item %05d", i),
			}},
			State: domain.DossierConfirmed, ConfirmedAt: &confirmedAt,
			CreatedAt: confirmedAt, LastEventAt: confirmedAt,
			Handle: domain.Handle{Ordinal: i + 1, Handle: fmt.Sprintf("%s.W%d", f.kr.Handle.Handle, i+1)},
		}
		put(&f.db.tx.dossiers, id, d)
	}
	// A handful of still-open dossiers must never be dropped, however much terminal history exists.
	open := unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)

	view := unwrap(f.svc.GoalsView(ctx))(t)

	if view.DAGTotal.Total != terminalCount+1 {
		t.Fatalf("dag_total.total = %d, want %d", view.DAGTotal.Total, terminalCount+1)
	}
	if !view.DAGTotal.HasMore {
		t.Fatal("dag_total.has_more = false, want true: the terminal cap must have dropped rows")
	}
	if len(view.DAG) >= terminalCount+1 {
		t.Fatalf("dag length = %d, want fewer than the %d dossiers seeded: the cap did not apply", len(view.DAG), terminalCount+1)
	}
	foundOpen := false
	for _, n := range view.DAG {
		if n.DossierID == open.ID {
			foundOpen = true
		}
	}
	if !foundOpen {
		t.Fatal("the still-open dossier was dropped from DAG; only terminal history should ever be capped")
	}

	if size := gzipSize(t, view); size > goalsPayloadBudgetGzipBytes {
		t.Fatalf("goals view gzip payload = %d bytes, want <= %d (%d dag rows of %d total)", size, goalsPayloadBudgetGzipBytes, len(view.DAG), view.DAGTotal.Total)
	}
}
