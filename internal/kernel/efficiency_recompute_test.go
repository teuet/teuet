package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestEfficiencyRecomputesAtMostOncePerMinute pins live-budget requirement 5: on a busy ledger
// that mutates far more often than once a minute, EfficiencyView must still recompute the window
// at most once per effRecomputeInterval. The 0bd208a cache keyed only on the outbox cursor never
// hit on a busy ledger, because the cursor moved on every event; this drives many mutations
// between reads and pins that the recompute count stays bounded by elapsed kernel-clock time, not
// by how many mutations landed.
func TestEfficiencyRecomputesAtMostOncePerMinute(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	window := domain.TimeRange{From: f.clock.at.Add(-time.Hour), To: f.clock.at.Add(2 * time.Hour)}

	computations := 0
	lastCalls := f.db.tx.allVerdictsCalls
	readAndMutate := func() domain.EfficiencyView {
		view := unwrap(f.svc.EfficiencyView(ctx, window))(t)
		if f.db.tx.allVerdictsCalls != lastCalls {
			computations++
			lastCalls = f.db.tx.allVerdictsCalls
		}
		unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
		return view
	}

	// 30 reads, each followed by a ledger mutation (a busy ledger), all within one minute of
	// kernel-clock time: only the very first read may recompute.
	var last domain.EfficiencyView
	for i := 0; i < 30; i++ {
		last = readAndMutate()
		f.clock.at = f.clock.at.Add(time.Second)
	}
	if computations != 1 {
		t.Fatalf("recomputed %d times inside one minute of busy-ledger reads, want exactly 1", computations)
	}
	if !last.Stale {
		t.Fatalf("a view served after the ledger moved past the cached cursor did not report Stale")
	}

	// Once a full interval has elapsed, the next read recomputes again.
	f.clock.at = f.clock.at.Add(effRecomputeInterval)
	fresh := unwrap(f.svc.EfficiencyView(ctx, window))(t)
	if f.db.tx.allVerdictsCalls == lastCalls {
		t.Fatalf("did not recompute once effRecomputeInterval elapsed")
	}
	if fresh.Stale {
		t.Fatalf("freshly recomputed view reported Stale")
	}
}
