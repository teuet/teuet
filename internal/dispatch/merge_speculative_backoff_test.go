package dispatch

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// speculativeMergeRejectionRows builds n synthetic consecutive merge-run fence-rejection
// audit rows for dossier d's merge runs r[0..n), one every 2 minutes starting at base, as
// the kernel would have recorded them through RecordSideEffect (internal/kernel/side_effects.go).
func speculativeMergeRejectionRows(d domain.Dossier, runs []domain.Run, base time.Time, n int) []domain.AuditRow {
	rows := make([]domain.AuditRow, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, domain.AuditRow{
			EventID: domain.ID(fmt.Sprintf("ev-%d", i)), Kind: domain.EventSideEffectFenceRejected,
			EntityKind: domain.EntitySideEffect, EntityID: domain.ID(fmt.Sprintf("op-%d", i)),
			DossierID: &d.ID, Actor: domain.Principal{ID: "l0", Kind: domain.PrincipalKernel},
			At: base.Add(time.Duration(i) * 2 * time.Minute),
			Detail: domain.EventDetail{
				RelatedIDs: []domain.ID{runs[i].ID}, ReasonCode: merge.ReasonSpeculativeRejected,
			},
		})
	}
	return rows
}

func speculativeMergeRuns(d domain.Dossier, n int) []domain.Run {
	runs := make([]domain.Run, n)
	for i := range runs {
		runs[i] = domain.Run{
			ID: domain.ID(fmt.Sprintf("merge-%d", i)), DossierID: &d.ID, Role: domain.RunMerge, IntentRev: d.Intent.Rev,
		}.Classified()
	}
	return runs
}

// A requeue after speculative_merge_rejected must wait out an exponential backoff -- 30s
// doubling, capped at 15m -- before the kernel tries again, using the kernel clock
// deterministically rather than a wall-clock timer (dossier goal, requirement 1).
func TestSpeculativeRejectRequeueBacksOff(t *testing.T) {
	t.Run("SpeculativeMergeBackoff doubles each round, capped at 15m", func(t *testing.T) {
		cases := []struct {
			n    int
			want time.Duration
		}{
			{0, 0},
			{1, 30 * time.Second},
			{2, 60 * time.Second},
			{3, 120 * time.Second},
			{4, 240 * time.Second},
			{5, 480 * time.Second},
			{6, 15 * time.Minute},
			{7, 15 * time.Minute},
			{50, 15 * time.Minute},
		}
		for _, tc := range cases {
			if got := SpeculativeMergeBackoff(tc.n); got != tc.want {
				t.Fatalf("SpeculativeMergeBackoff(%d) = %s, want %s", tc.n, got, tc.want)
			}
		}
	})

	t.Run("a requeue holds until its round's backoff elapses, then is free to retry", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 5, 6, 0, 0, time.UTC)
		tx, d, _, _ := seedBasicFixture(now)
		runs := speculativeMergeRuns(d, 1)
		for _, r := range runs {
			tx.runs[r.ID] = r
		}
		tx.audit = speculativeMergeRejectionRows(d, runs, now, 1)

		tooSoon, conflict, err := SpeculativeMergeRequeueBackoff(ctx, tx, d, runs, now.Add(5*time.Second))
		if err != nil {
			t.Fatalf("SpeculativeMergeRequeueBackoff error: %v", err)
		}
		if conflict {
			t.Fatalf("a single rejection must never be treated as a proven conflict")
		}
		if !tooSoon {
			t.Fatalf("want held 5s after the rejection, well inside its 30s backoff")
		}

		ready, conflict, err := SpeculativeMergeRequeueBackoff(ctx, tx, d, runs, now.Add(30*time.Second))
		if err != nil {
			t.Fatalf("SpeculativeMergeRequeueBackoff error: %v", err)
		}
		if conflict {
			t.Fatalf("a single rejection must never be treated as a proven conflict")
		}
		if ready {
			t.Fatalf("want free to retry once the 30s backoff has fully elapsed")
		}
	})
}

// consecutive speculative_merge_rejected rejections on one intent rev cannot produce more
// than dispatch.SpeculativeMergeRunsPerHourLimit merge runs: once the streak reaches that
// bound the kernel stops requeuing for good, however much later it is asked, rather than
// resuming once an hour has nominally passed (dossier goal, requirement 3).
func TestSpeculativeRejectsBoundedPerHour(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 5, 6, 0, 0, time.UTC)
	tx, d, _, _ := seedBasicFixture(now)

	runs := speculativeMergeRuns(d, SpeculativeMergeRunsPerHourLimit+2)
	for _, r := range runs {
		tx.runs[r.ID] = r
	}

	// One below the limit: still just a backoff hold, never a conflict.
	tx.audit = speculativeMergeRejectionRows(d, runs, now, SpeculativeMergeRunsPerHourLimit-1)
	streak, _, err := SpeculativeMergeRejectionStreak(ctx, tx, d, runs)
	if err != nil {
		t.Fatalf("SpeculativeMergeRejectionStreak error: %v", err)
	}
	if streak != SpeculativeMergeRunsPerHourLimit-1 {
		t.Fatalf("streak = %d, want %d", streak, SpeculativeMergeRunsPerHourLimit-1)
	}
	if _, conflict, err := SpeculativeMergeRequeueBackoff(ctx, tx, d, runs, now.Add(time.Hour)); err != nil || conflict {
		t.Fatalf("conflict = %v, err = %v; want no conflict below the limit", conflict, err)
	}

	// At the limit: a merge-run guard trips, independent of the clock.
	tx.audit = speculativeMergeRejectionRows(d, runs, now, SpeculativeMergeRunsPerHourLimit)
	for _, probe := range []time.Time{now, now.Add(time.Minute), now.Add(24 * time.Hour)} {
		hold, conflict, err := SpeculativeMergeRequeueBackoff(ctx, tx, d, runs, probe)
		if err != nil {
			t.Fatalf("SpeculativeMergeRequeueBackoff error: %v", err)
		}
		if !conflict {
			t.Fatalf("want the per-hour guard tripped at the limit (asked at %s)", probe)
		}
		if hold {
			t.Fatalf("a proven guard trip must never also report a backoff hold")
		}
	}

	// One past the limit: the guard stays tripped, it does not need to be re-armed.
	tx.audit = speculativeMergeRejectionRows(d, runs, now, SpeculativeMergeRunsPerHourLimit+2)
	if _, conflict, err := SpeculativeMergeRequeueBackoff(ctx, tx, d, runs, now.Add(24*time.Hour)); err != nil || !conflict {
		t.Fatalf("conflict = %v, err = %v; want the guard to stay tripped past the limit", conflict, err)
	}
}
