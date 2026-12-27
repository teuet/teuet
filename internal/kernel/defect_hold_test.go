package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestHeldOperationGoesOnByItself(t *testing.T) {
	f := newOperationFixture(t, 5)
	d := f.dossier(t)
	at := d.CreatedAt
	faulty := domain.Dossier{ID: "faulty-item", KRID: d.KRID, Owner: owner.ID, Rev: 1, State: domain.DossierConfirmed, WaitingOn: domain.WaitNone,
		ConfirmedAt: &at, ConfirmBasis: ptr(domain.ConfirmHuman), CreatedAt: at, LastEventAt: at, CreatedBy: owner,
		Intent: domain.Intent{Rev: 1, SHA256: domain.SHA256Hex([]byte("faulty")), IntentDraft: domain.IntentDraft{Goal: "alice sends the list"}}}
	f.write(t, func(c command) error {
		check(t, c.revokeRuns(d.ID, "test")) // queued before the fault
		list := artifact(domain.ArtifactCommit, "the list")
		check(t, c.tx.InsertArtifact(c.ctx, list, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(list.SHA256), nil)))
		faulty.Delivery = &domain.Delivery{ArtifactSHA256: list.SHA256, IntentRev: 1, DeliveredAt: at}
		created := c.event(domain.EventDossierCreated, domain.EntityDossier, faulty.ID, &faulty.ID)
		created.DossierRev = &faulty.Rev
		check(t, c.tx.InsertDossier(c.ctx, faulty, created))
		run := domain.Run{ID: "faulty-run", DossierID: &faulty.ID, Role: domain.RunWorker, IntentRev: 1, LeaseEpoch: 1,
			QueuedAt: c.at, EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}
		check(t, c.tx.InsertRun(c.ctx, run, c.event(domain.EventRunQueued, domain.EntityRun, run.ID, &faulty.ID)))
		se := domain.SideEffect{OpID: domain.SHA256Hex([]byte("faulty-op")), DossierID: faulty.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: 1,
			Action: domain.ActionDeploy, Target: "example.invalid/list", State: domain.SideEffectCommitted, RequestedAt: c.at, UpdatedAt: c.at}
		check(t, c.tx.InsertSideEffect(c.ctx, se, c.event(domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(se.OpID), &faulty.ID)))
		_, err := c.reopen(faulty, "the list misses bob", []string{"list.txt:2"}, nil)
		return err
	})
	check(t, f.svc.Sweep(f.ctx))
	f.question(t, domain.AskAuthorization)
	f.state(t, authorizationRequired)
	clock := f.svc.(*service).clock.(*manualClock)
	clock.at = clock.at.Add(time.Minute)
	unwrap(f.svc.CloseAsRight(f.ctx, owner, CloseAsRightRequest{DossierID: faulty.ID, Reason: "bob is on it", Evidence: []string{"list.txt:3"}}))(t)
	check(t, f.svc.Sweep(f.ctx))
	equal(t, "the operation is allowed to start", *f.lease(t, domain.RunWorker).Run.DossierID, f.id)
}
