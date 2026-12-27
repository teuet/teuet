package kernel

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// heldFixture has a merge that waits because an item that landed the same file had a fault. The
// waiting delivery kept its approval after a conflict, so its own checks have not run on it.
type heldFixture struct {
	sampleFixture
	faulty, waiting domain.ID
	op              domain.Hash
}

func newHeldFixture(t *testing.T) heldFixture {
	return newFaultFixture(t, func(f heldFixture) {
		unwrap(f.svc.ReopenDossier(t.Context(), owner, ReopenRequest{DossierID: f.faulty, Reason: "an empty file crashes the import", Evidence: []string{"pkg/example.go:12"}}))(t)
	})
}

func newFaultFixture(t *testing.T, fault func(heldFixture)) heldFixture {
	f := queuedFaultFixture(t)
	fault(f)
	f.clock.at = f.clock.at.Add(time.Minute)
	f.refuseMerge()
	return f
}

func queuedFaultFixture(t *testing.T) heldFixture {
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
	})
	f.op = domain.SideEffectOpID(d.ID, 1, domain.ActionMerge, main)
	return f
}

func (f heldFixture) refuseMerge() {
	t := f.t
	const main = "refs/heads/main"
	d, _, _ := f.item()
	run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, IntentRev: 1, NodeID: f.node.ID, LeaseEpoch: 1,
		LeaseNonceHash: dispatch.LeaseNonceHash("nonce"), QueuedAt: f.clock.at, LeasedAt: &f.clock.at, LeaseExpiresAt: ptr(f.clock.at.Add(time.Hour))}
	f.write(func(c command) {
		lease := c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID)
		lease.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
		check(t, c.tx.InsertRun(c.ctx, run, lease))
	})
	held := unwrap(f.svc.CheckSideEffect(t.Context(), f.node, CheckSideEffectRequest{OpID: f.op, DossierID: d.ID, RunID: run.ID,
		LeaseEpoch: 1, LeaseNonce: "nonce", IntentRev: 1, Action: domain.ActionMerge, Target: main}))(t)
	equal(t, "a fresh fault holds a merge on the same code", held.Reason, authorizationRequired)
	log := artifact(domain.ArtifactLog, "held")
	unwrap(f.svc.RecordReceipt(t.Context(), f.node, RunReceipt{RunID: run.ID, LeaseEpoch: 1, Outcome: domain.RunFailed,
		ErrorClass: "failure", ErrorMessage: authorizationRequired, Artifacts: []domain.Artifact{log}}))(t)
	f.sweep()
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
	f.verifyTree(result, commit, commit)
}

func (f heldFixture) verifyTree(result domain.VerificationResult, commit, tree string) *domain.Run {
	f.t.Helper()
	lease := f.leaseVerifier()
	f.recordProof(lease, result, commit, tree)
	return lease.Run
}

func (f heldFixture) recordProof(lease PullLeaseResult, result domain.VerificationResult, commit, tree string) {
	f.recordProofOnBase(lease, result, commit, tree, replayed)
}

func (f heldFixture) recordProofOnBase(lease PullLeaseResult, result domain.VerificationResult, commit, tree, base string) {
	f.t.Helper()
	d, _, _ := f.item()
	log := artifact(domain.ArtifactLog, "log of "+string(lease.Run.ID))
	unwrap(f.svc.RecordReceipt(f.t.Context(), f.node, RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{log}, Probes: []ProbeEvidence{{DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1", EvidenceSHA256: log.SHA256, Result: result, TestedCommit: commit, TestedTree: tree, TargetCommit: base}}}))(f.t)
	f.sweep()
}

func (f heldFixture) leaseVerifier() PullLeaseResult {
	f.t.Helper()
	f.clock.at = f.clock.at.Add(time.Second)
	d, _, _ := f.item()
	lease := unwrap(f.svc.PullLease(f.t.Context(), f.node, acceptancePull(f.node.ID, d, domain.RunVerifier)))(f.t)
	if !lease.Leased {
		f.t.Fatal("the held merge has no verifier")
	}
	equal(f.t, "the checks run on the merged tree", strings.Contains(lease.Brief, `"replay":true`), true)
	return lease
}

// goesOn wants the merge queued, and its question in the state asked: none was opened when that is "".
func (f heldFixture) goesOn(asked domain.AskState) {
	f.t.Helper()
	_, ask, active := f.item()
	equal(f.t, "question", ask.State, asked)
	equal(f.t, "the merge is queued", slices.Contains(active, domain.RunMerge), true)
}

func (f heldFixture) queueLaterMerge() domain.ID {
	f.t.Helper()
	f.clock.at = f.clock.at.Add(time.Second)
	d := f.confirmed("later-item", f.clock.at, domain.RepoTarget{RepoID: "repo-1"})
	f.write(func(c command) {
		d.State, d.ConfirmedAt, d.ConfirmBasis = domain.DossierDelivered, nil, nil
		d.Intent.Acceptance = nil
		d = f.delivery(c, d, "later patch", "pool-strong", "", "another patch", false, "pkg/other.go")
		f.review(c, d, domain.DecisionApprove)
	})
	f.sweep()
	return d.ID
}

func (f heldFixture) pullMerge(want domain.ID) PullLeaseResult {
	f.t.Helper()
	lease := unwrap(f.svc.PullLease(f.t.Context(), f.node, PullLeaseRequest{NodeID: f.node.ID, Capacity: &domain.NodeCapacity{Verifiers: 2}}))(f.t)
	if !lease.Leased || lease.Run.Role != domain.RunMerge {
		f.t.Fatalf("want merge for %s, got %+v", want, lease.Run)
	}
	equal(f.t, "next merge", *lease.Run.DossierID, want)
	return lease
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

func (f heldFixture) queueItem(id domain.ID, held bool, paths ...string) domain.Dossier {
	return f.queueItemWithProof(id, held, "", paths...)
}

func (f heldFixture) queueItemWithProof(id domain.ID, held bool, base string, paths ...string) domain.Dossier {
	t, ctx := f.t, f.t.Context()
	t.Helper()
	const target = "refs/heads/main"
	d := f.confirmed(id, f.clock.at, domain.RepoTarget{RepoID: "repo-1"})
	f.write(func(c command) {
		d.State, d.ConfirmedAt, d.ConfirmBasis = domain.DossierDelivered, nil, nil
		d = f.delivery(c, d, string(id), "pool-strong", "", "patch", false, paths...)
		f.review(c, d, domain.DecisionApprove)
		roles := []domain.RunRole{domain.RunVerifier}
		next := domain.RunMerge
		if held {
			roles = append(roles, domain.RunMerge)
			next = domain.RunVerifier
		}
		for _, role := range roles {
			run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, IntentRev: d.Intent.Rev,
				Role: role, LeaseEpoch: 1, QueuedAt: c.at, LeasedAt: &c.at, EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}
			ev := c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID)
			ev.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
			check(t, c.tx.InsertRun(ctx, run, ev))
			if role == domain.RunVerifier {
				p := domain.ProbeResult{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: run.ID,
					DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1", EvidenceSHA256: d.Delivery.ArtifactSHA256,
					Result: domain.VerificationPass, RecordedAt: c.at}
				e := c.event(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &d.ID)
				if base != "" {
					rawBase, _ := json.Marshal(base)
					rawTree, _ := json.Marshal(replayed)
					e.Detail.Changes = []domain.FieldChange{{Field: domain.TargetCommitField, After: rawBase},
						{Field: domain.TestedTreeField, After: rawTree}}
				}
				check(t, c.tx.InsertProbeResult(ctx, p, e))
			} else {
				op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
				effect := domain.SideEffect{OpID: op, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: run.ID, LeaseEpoch: 1,
					Action: domain.ActionMerge, Target: target, State: domain.SideEffectFenceRejected, Reason: authorizationRequired,
					HeldPredicate: "the earlier delivery" + domain.DefectMergeHold + "an earlier time", RequestedAt: c.at, UpdatedAt: c.at}
				check(t, c.tx.InsertSideEffect(ctx, effect, c.event(domain.EventSideEffectFenceRejected, domain.EntitySideEffect, domain.ID(op), &d.ID)))
			}
		}
		queued := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: next, QueuedAt: c.at}
		check(t, c.tx.InsertRun(ctx, queued, c.event(domain.EventRunQueued, domain.EntityRun, queued.ID, &d.ID)))
	})
	return d
}

func TestUpgradeReleasesUnpublishedMergeStack(t *testing.T) {
	for _, granted := range []bool{false, true} {
		name := "checking"
		if granted {
			name = "publication granted"
		}
		t.Run(name, func(t *testing.T) {
			ff := newFleetFixture(t)
			d, req := setupGreenMerge(t, ff, "")
			req.Uncertainties = nil
			ctx := t.Context()
			runCmd(t, ff, func(c command) error {
				run, err := c.tx.Run(ctx, req.RunID)
				if err != nil {
					return err
				}
				run.Kind, run.LeasedAt, run.LeaseExpiresAt = domain.KindItem, &c.at, ptr(c.at.Add(time.Hour))
				batch := merge.Batch{TargetRef: req.Target, Candidates: []merge.Candidate{
					{DossierID: d.ID, LeaseRunID: run.ID, DeliverySHA256: d.Delivery.ArtifactSHA256},
				}}
				raw, err := json.Marshal(batch)
				if err != nil {
					return err
				}
				ev := c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID)
				ev.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
				ev.Detail.Changes = []domain.FieldChange{{Field: domain.HeldMergeBatchField, After: raw}}
				if err := c.tx.UpdateRun(ctx, run.LeaseEpoch, run, ev); err != nil {
					return err
				}
				if granted {
					req.Publish = &MergeRefUpdate{NewOID: strings.Repeat("a", 40)}
					_, err = c.persistSideEffectCheck(nil, d, run, req, true, "", "", nil)
				}
				return err
			})
			runCmd(t, ff, func(c command) error { return c.releaseMergeStacks() })
			run := unwrap(ff.db.tx.Run(ctx, req.RunID))(t)
			equal(t, "the stack lease stays live only if Git may publish", run.EndedAt == nil, granted)
			if granted {
				se := unwrap(ff.db.tx.SideEffect(ctx, req.OpID))(t)
				equal(t, "pending commit survives the upgrade", se.ResultRef, req.Publish.NewOID)
			} else {
				equal(t, "revocation recorded", *run.Outcome, domain.RunCancelled)
			}
		})
	}
}
