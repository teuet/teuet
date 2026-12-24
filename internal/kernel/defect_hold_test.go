package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// heldFixture has a merge that waits because an item that landed the same file was reopened. The
// waiting delivery kept its approval after a conflict, so its own checks have not run on it.
type heldFixture struct {
	sampleFixture
	faulty, waiting domain.ID
	op              domain.Hash
}

func newHeldFixture(t *testing.T) heldFixture {
	t.Helper()
	const main = "refs/heads/main"
	f := heldFixture{sampleFixture: newSampleFixture(t), faulty: "faulty-item", waiting: "waiting-item"}
	target := domain.RepoTarget{RepoID: "repo-1"}
	faulty, d := f.confirmed(f.faulty, sampleWeek, target), f.confirmed(f.waiting, sampleWeek, target)
	ended := func(c command, d domain.Dossier, role domain.RunRole, outcome domain.RunOutcome) domain.Run {
		run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: role, IntentRev: 1,
			LeaseEpoch: 1, QueuedAt: c.at, EndedAt: &c.at, Outcome: &outcome}
		lease := c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID)
		lease.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
		check(t, c.tx.InsertRun(c.ctx, run, lease))
		return run
	}
	f.write(func(c command) {
		faulty = f.delivery(c, faulty, "faulty", "pool-strong", "", "faulty patch", false)
		landed := domain.SideEffect{OpID: domain.SideEffectOpID(faulty.ID, 1, domain.ActionMerge, main), DossierID: faulty.ID, RunID: ended(c, faulty, domain.RunMerge, domain.RunSucceeded).ID,
			LeaseEpoch: 1, IntentRev: 1, Action: domain.ActionMerge, Target: main, State: domain.SideEffectCommitted, RequestedAt: c.at, UpdatedAt: c.at}
		check(t, c.tx.InsertSideEffect(c.ctx, landed, c.event(domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(landed.OpID), &faulty.ID)))

		d.State, d.ConfirmedAt, d.ConfirmBasis = domain.DossierDelivered, nil, nil
		d = f.delivery(c, d, "first", "pool-strong", "", "patch", false)
		f.review(c, d, domain.DecisionApprove)
		first := domain.ProbeResult{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: 1, DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1",
			RunID: ended(c, d, domain.RunVerifier, domain.RunSucceeded).ID, Result: domain.VerificationPass, EvidenceSHA256: d.Delivery.ArtifactSHA256, RecordedAt: c.at}
		ev := c.event(domain.EventProbeRecorded, domain.EntityProbe, first.ID, &d.ID)
		ev.Detail.RelatedIDs = []domain.ID{first.RunID}
		check(t, c.tx.InsertProbeResult(c.ctx, first, ev))
		d = f.delivery(c, d, "replayed", "pool-strong", "merge_conflict", "patch", false)
		unwrap(c.reopen(faulty, "an empty file crashes the import", []string{"pkg/example.go:12"}, nil))(t)
	})
	f.clock.at = f.clock.at.Add(time.Minute)
	f.write(func(c command) {
		run := ended(c, d, domain.RunMerge, domain.RunFailed)
		f.op = domain.SideEffectOpID(d.ID, 1, domain.ActionMerge, main)
		req := CheckSideEffectRequest{OpID: f.op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: 1, Action: domain.ActionMerge, Target: main}
		log := unwrap(c.policyDisposition(d, req))(t)
		equal(t, "a fresh fault holds a merge on the same code", log.Disposition.Kind, domain.DispositionHold)
		unwrap(c.persistSideEffectCheck(nil, d, run, req, true, authorizationRequired, log.Disposition.HeldPredicate, &log))(t)
		check(t, c.openAuthorizationAsk(d, f.op, mergeQuestion(main, log.Disposition.HeldPredicate)))
		done := c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, &d.ID)
		done.Detail.Changes = unwrap(fieldChange(nil, domain.ReceiptErrorMessageField, "", authorizationRequired))(t)
		check(t, c.tx.AppendEvent(c.ctx, done))
	})
	f.sweep()
	return f
}

func (f heldFixture) item() (d domain.Dossier, ask domain.Ask, active []domain.RunRole) {
	f.t.Helper()
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) error {
		d = unwrap(r.Dossier(f.t.Context(), f.waiting))(f.t)
		for _, a := range unwrap(r.Asks(f.t.Context(), &f.waiting))(f.t) {
			if a.RootCauseKey == domain.AboutAuthorization.Key(string(f.op)) {
				ask = a
			}
		}
		for _, run := range unwrap(r.Runs(f.t.Context(), &f.waiting))(f.t) {
			if run.EndedAt == nil {
				active = append(active, run.Role)
			}
		}
		return nil
	}))
	return d, ask, active
}

// replayed is a delivery commit replayed on the head of its branch.
const replayed = "0123456789012345678901234567890123456789"

// verify leases the verifier of the waiting delivery and reports result, tested on commit.
func (f heldFixture) verify(result domain.VerificationResult, commit string) {
	f.t.Helper()
	f.clock.at = f.clock.at.Add(time.Second)
	d, _, _ := f.item()
	lease := unwrap(f.svc.PullLease(f.t.Context(), f.node, acceptancePull(f.node.ID, d, domain.RunVerifier)))(f.t)
	if !lease.Leased {
		f.t.Fatal("the held merge has no verifier")
	}
	equal(f.t, "the checks run on the merged tree", strings.Contains(lease.Brief, `"replay":true`), true)
	log := artifact(domain.ArtifactLog, "log of "+string(lease.Run.ID))
	unwrap(f.svc.RecordReceipt(f.t.Context(), f.node, RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{log}, Probes: []ProbeEvidence{{DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1", EvidenceSHA256: log.SHA256, Result: result, TestedCommit: commit}}}))(f.t)
	f.sweep()
}

func (f heldFixture) goesOn() {
	f.t.Helper()
	_, ask, active := f.item()
	equal(f.t, "question", ask.State, domain.AskWithdrawn)
	equal(f.t, "the merge is queued", slices.Contains(active, domain.RunMerge), true)
}

func TestHeldMergeGoesOnByItself(t *testing.T) {
	t.Run("its checks pass", func(t *testing.T) {
		f := newHeldFixture(t)
		_, ask, active := f.item()
		equal(t, "question", ask.State, domain.AskOpen)
		equal(t, "only the checks run", slices.Equal(active, []domain.RunRole{domain.RunVerifier}), true)
		f.verify(domain.VerificationPass, replayed)
		f.goesOn()
	})
	t.Run("its checks pass only on the worker's own commit", func(t *testing.T) {
		f := newHeldFixture(t)
		f.verify(domain.VerificationPass, "")
		_, ask, active := f.item()
		equal(t, "question", ask.State, domain.AskOpen)
		equal(t, "the checks are not repeated", slices.Contains(active, domain.RunVerifier), false)
		equal(t, "no merge", slices.Contains(active, domain.RunMerge), false)
	})
	t.Run("its checks fail", func(t *testing.T) {
		f := newHeldFixture(t)
		f.verify(domain.VerificationFail, replayed)
		_, ask, _ := f.item()
		equal(t, "one failure is tried again", ask.State, domain.AskOpen)
		f.verify(domain.VerificationFail, replayed)
		d, ask, _ := f.item()
		equal(t, "state", d.State, domain.DossierRunning)
		equal(t, "the question does not hold the rework", ask.State, domain.AskWithdrawn)
	})
	t.Run("the item with the fault is closed again", func(t *testing.T) {
		f := newHeldFixture(t)
		f.clock.at = f.clock.at.Add(time.Minute)
		unwrap(f.svc.CloseAsRight(t.Context(), owner, CloseAsRightRequest{DossierID: f.faulty, Reason: "the import keeps it", Evidence: []string{"pkg/example.go:12"}}))(t)
		f.sweep()
		f.goesOn()
	})
	t.Run("the window ends", func(t *testing.T) {
		f := newHeldFixture(t)
		f.clock.at = f.clock.at.Add(48 * time.Hour)
		f.sweep()
		_, ask, active := f.item()
		equal(t, "still waits", ask.State != domain.AskWithdrawn, true)
		equal(t, "no merge", slices.Contains(active, domain.RunMerge), false)
	})
}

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
