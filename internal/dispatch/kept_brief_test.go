package dispatch

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// The queued event of a self-contained run names its brief by hash, and the run that replaces it
// after a failure is leased with the same brief. A brief on the event itself is still read.
func TestSelfContainedBriefIsTheSameAfterFailover(t *testing.T) {
	const brief = `{"goal":"Check the error paths of the parser"}`
	for _, kept := range []bool{true, false} {
		db, ids, now, dos, _, poolA, poolB := sqliteFleet(t)
		ctx, s, pools := t.Context(), New(ids), []domain.PoolSnapshot{poolA, poolB}
		var objects cas.Store
		if kept {
			var err error
			if objects, err = cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}); err != nil {
				t.Fatal(err)
			}
		}
		pull := func(tx store.Tx, objects cas.Store) PullResult {
			t.Helper()
			for _, node := range []domain.ID{poolA.NodeID, poolB.NodeID} {
				got, err := s.Pull(ctx, tx, PullRequest{NodeID: node, Pools: pools, Now: now, CAS: objects})
				if err != nil {
					t.Fatal(err)
				}
				if got.Leased {
					return got
				}
			}
			return PullResult{}
		}
		if err := db.Update(ctx, func(tx store.Tx) error {
			enq, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: dos.ID, Role: domain.RunAuditor, Pools: pools, Now: now, BriefOverride: brief, CAS: objects})
			if err != nil || !enq.Queued {
				t.Fatalf("enqueue = %+v, %v", enq, err)
			}
			if kept && pull(tx, nil).Leased {
				t.Fatal("a run was leased without its brief")
			}
			now = now.Add(24 * time.Hour) // past any wait for another vendor
			first := pull(tx, objects)
			if !first.Leased || first.Brief != brief {
				t.Fatalf("first lease = %+v", first)
			}
			ended, outcome := now, domain.RunFailed
			lost := *first.Run
			lost.EndedAt, lost.Outcome = &ended, &outcome
			if err := tx.UpdateRun(ctx, lost.LeaseEpoch, lost, domain.AuditRow{EventID: ids.NewID(), Kind: domain.EventRunCompleted,
				EntityKind: domain.EntityRun, EntityID: lost.ID, DossierID: lost.DossierID, Actor: kernelPrincipal, At: now}); err != nil {
				return err
			}
			res, err := s.ClassifyKernelFailure(ctx, tx, KernelFailureRequest{Run: lost, Dossier: dos, ErrorClass: "environment", Pools: pools, Now: now})
			if err != nil || res.RequeuedRun == nil {
				t.Fatalf("failover = %+v, %v", res, err)
			}
			now = now.Add(24 * time.Hour)
			second := pull(tx, objects)
			if !second.Leased || second.Run.ID != res.RequeuedRun.ID || second.Brief != first.Brief {
				t.Fatalf("lease after the failover = %+v, want the brief %q", second, first.Brief)
			}
			rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &dos.ID, Kinds: []domain.EventKind{domain.EventRunQueued, domain.EventRunFailover}})
			if err != nil {
				return err
			}
			for _, row := range rows {
				onEvent := slices.ContainsFunc(row.Detail.Changes, func(ch domain.FieldChange) bool { return ch.Field == "brief" })
				if row.EntityID != "phase0-run" && (onEvent == kept || len(row.Detail.ArtifactHashes) == 1 != kept) {
					t.Fatalf("kept = %v, but the event of %s holds %+v", kept, row.EntityID, row.Detail)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
