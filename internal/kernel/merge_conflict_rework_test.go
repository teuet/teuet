package kernel

import (
	"context"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// A delivery whose merge is rejected as a content conflict goes back to a worker with the
// new base and its paths; the third conflict on one intent revision holds on a human.
func TestMergeConflictSchedulesRebaseRework(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var briefs []string
	plain := *ff.dispatch
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		briefs = append(briefs, req.BriefOverride)
		return plain.Enqueue(ctx, tx, req)
	}
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/kernel/board.go"}}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	base := strings.Repeat("c", 40)

	// conflict records a rebase conflict for a fresh merge run of the delivered dossier.
	conflict := func(round int) {
		t.Helper()
		d = ff.dossier(d.ID)
		d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
		put(&ff.db.tx.dossiers, d.ID, d)
		nonce := string(ff.ids.NewID())
		run := domain.Run{
			ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
			LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
			PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
		}
		put(&ff.db.tx.runs, run.ID, run)
		opID := domain.Hash(strings.Repeat(string(rune('a'+round)), 64))
		put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: opID, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
			State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonRebaseConflict,
		}))(t)
		d = ff.dossier(d.ID)
	}
	reworkRuns := func() (n int) {
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
				n++
			}
		}
		return n
	}
	for round := range 2 {
		conflict(round)
		equal(t, "conflict reworks scheduled", reworkRuns(), round+1)
		equal(t, "dossier back with a worker", d.State, domain.DossierRunning)
		equal(t, "worker not waiting", d.WaitingOn, domain.WaitNone)
		brief := briefs[len(briefs)-1]
		for _, want := range []string{"cherry-pick", "onto " + base, "internal/kernel/board.go", "keeping both sides' intent"} {
			if !strings.Contains(brief, want) {
				t.Fatalf("round %d brief %q lacks %q", round, brief, want)
			}
		}
	}

	conflict(2)
	equal(t, "no third rework", reworkRuns(), 2)
	equal(t, "third conflict holds the dossier", d.State, domain.DossierDelivered)
	equal(t, "held on a human", d.WaitingOn, domain.WaitHuman)
	rows := unwrap(ff.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierWaitingChanged}}))(t)
	equal(t, "hold reason recorded", rows[len(rows)-1].Detail.ReasonCode, "merge_conflict_rework_limit")
}
