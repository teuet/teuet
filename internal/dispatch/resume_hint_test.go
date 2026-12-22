package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// The session of the predecessor survives the lease only when the leased runtime is the one
// that made it; the node, predecessor run and delta stay either way (SPEC §8.7).
func TestResumeHintDropsForeignSession(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                 string
		predecessor          string // runtime of the predecessor run
		queuedPool, queuedRT string // arm chosen when the run was queued
		wantSession          string
	}{
		{"another runtime", "agy", "pool-a", "codex", ""},
		{"same runtime", "codex", "pool-a", "codex", "sess-1"},
		{"runtime changed after queueing, now foreign", "agy", "pool-agy", "agy", ""},
		{"runtime changed after queueing, now same", "codex", "pool-agy", "agy", "sess-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, node, pool := seedBasicFixture(now)
			failed := domain.RunFailed
			prior := domain.Run{ID: "w1", DossierID: &d.ID, NodeID: node.ID, Role: domain.RunWorker, Runtime: tc.predecessor,
				IntentRev: d.Intent.Rev, EndedAt: &now, Outcome: &failed, SessionID: "sess-1"}
			next := domain.Run{ID: "w2", DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev,
				PoolID: domain.ID(tc.queuedPool), Runtime: tc.queuedRT, StartedAt: now.Add(-time.Minute),
				RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
				SessionID: "sess-1", ResumeNodeID: node.ID, ResumeRunID: prior.ID, ResumeBriefDelta: "Intent rev 2\nbob found a gap"}
			tx.runs[prior.ID], tx.runs[next.ID] = prior, next

			res, err := New(&seqIDs{prefix: "rh"}).Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil || !res.Leased || res.Run.ID != next.ID || res.Run.Runtime != "codex" {
				t.Fatalf("Pull = %+v, %v; want w2 leased on codex", res, err)
			}
			got := res.Run
			if got.SessionID != tc.wantSession || got.ResumeNodeID != node.ID || got.ResumeRunID != prior.ID || got.ResumeBriefDelta != next.ResumeBriefDelta {
				t.Fatalf("leased run = %+v, want session %q with node, predecessor and delta kept", got, tc.wantSession)
			}
			if res.Brief == "" {
				t.Fatal("lease carries no full brief")
			}
		})
	}
}
