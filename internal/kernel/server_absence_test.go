package kernel

import (
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

func TestServerAbsenceKeepsLiveLeases(t *testing.T) {
	for _, first := range []string{"sweep", "receipt", "restart"} {
		t.Run(first, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			ff.create()
			check(t, ff.svc.Sweep(ctx))
			run := *unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Run
			ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
			if first == "restart" {
				ff.svc = New(ff.db, ff.clock, ff.ids, ff.svc.(*service).cfg, nil, nil)
				check(t, ff.svc.StartLeases(ctx))
			}
			if first == "sweep" {
				check(t, ff.svc.Sweep(ctx))
				equal(t, "ended", ff.db.tx.runs[run.ID].EndedAt != nil, false)
			}
			stale := receipt(run, artifact(domain.ArtifactCommit, "replaced"))
			stale.LeaseEpoch++
			_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, stale)
			equal(t, "wrong epoch", errors.Is(err, ErrStaleEpoch), true)
			got := ff.db.tx.runs[run.ID]
			equal(t, "deadline", *got.LeaseExpiresAt, ff.clock.at.Add(dispatch.LeaseTTL))
			equal(t, "epoch", got.LeaseEpoch, run.LeaseEpoch)
			equal(t, "nonce", got.LeaseNonceHash, run.LeaseNonceHash)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, run, "finished")))(t)
		})
	}
	t.Run("atomic retry", func(t *testing.T) {
		f := newFixture(t)
		ctx := t.Context()
		check(t, f.svc.StartLeases(ctx))
		var runs []domain.Run
		for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunVerifier} {
			run := f.start(f.create(), role)
			run.LeaseExpiresAt = ptr(f.clock.at.Add(dispatch.LeaseTTL))
			f.db.tx.runs[run.ID] = run
			runs = append(runs, run)
		}
		f.clock.at = f.clock.at.Add(dispatch.LeaseTTL + time.Second)
		f.db.failOn = leaseExtended
		if err := f.svc.Sweep(ctx); err == nil {
			t.Fatal("expected the failed extension to stop the sweep")
		}
		for _, run := range runs {
			equal(t, "rolled back", *f.db.tx.runs[run.ID].LeaseExpiresAt, *run.LeaseExpiresAt)
		}
		f.db.failOn = ""
		check(t, f.svc.Sweep(ctx))
		for _, run := range runs {
			equal(t, "extended", *f.db.tx.runs[run.ID].LeaseExpiresAt, utc(f.clock.at).Add(dispatch.LeaseTTL))
		}
	})
}

func TestDeadNodeStillExpiresAfterServerReturns(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.create()
	check(t, ff.svc.Sweep(ctx))
	run := *unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t).Run
	ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL/2 + time.Second)
	check(t, ff.svc.Sweep(ctx))
	deadline := ff.clock.at.Add(dispatch.LeaseTTL)
	equal(t, "renewed before expiry", *ff.db.tx.runs[run.ID].LeaseExpiresAt, deadline)
	ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL / 2)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "no repeat at half TTL", *ff.db.tx.runs[run.ID].LeaseExpiresAt, deadline)
	ff.clock.at = deadline
	check(t, ff.svc.Sweep(ctx))
	lost := ff.db.tx.runs[run.ID]
	equal(t, "lost", *lost.Outcome, domain.RunLeaseLost)
	equal(t, "fenced", lost.LeaseEpoch, run.LeaseEpoch+1)
	_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(run, artifact(domain.ArtifactCommit, "late")))
	equal(t, "late receipt", errors.Is(err, ErrStaleEpoch), true)
}
