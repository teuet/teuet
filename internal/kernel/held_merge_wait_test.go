package kernel

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

func TestOrdinaryMergeWaitsForHeldRound(t *testing.T) {
	f := newHeldFixture(t)
	f.unknownRoundReach()
	second := f.queueItem("second-held", true)
	round := f.pullMerge(f.waiting)
	var batch merge.Batch
	check(t, json.Unmarshal([]byte(round.Brief), &batch))
	equal(t, "two deliveries checked together", len(batch.Candidates), 2)
	next := f.queueItem("next-held", true)
	ordinary := f.queueLaterMerge()
	f.mergeWaits(ordinary)
	f.checkRoundWait(ordinary, round.Run)

	f.clock.at = f.clock.at.Add(time.Second)
	secondOrdinary := f.queueItem("second-ordinary", false, "pkg/other.go")
	f.landHeldRound(round, batch)
	targeted := unwrap(f.svc.PullLease(t.Context(), f.node, acceptancePull(f.node.ID, next, domain.RunVerifier)))(t)
	equal(t, "a targeted verifier also yields to the drain", targeted.Leased, false)
	f.clock.at = f.clock.at.Add(time.Second)
	fresh := f.queueItem("fresh-ordinary", false, "pkg/other.go")
	f.write(func(c command) {
		fresh.Rev++
		fresh.Priority = ptr(0)
		ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, fresh.ID, &fresh.ID)
		ev.DossierRev = &fresh.Rev
		check(t, c.tx.UpdateDossier(c.ctx, fresh.Rev-1, fresh, ev))
	})
	f.landOrdinaryMerge(f.pullMerge(ordinary), "1111111111111111111111111111111111111111")
	f.landOrdinaryMerge(f.pullMerge(secondOrdinary.ID), "3333333333333333333333333333333333333333")
	for _, id := range []domain.ID{f.waiting, second.ID} {
		view := unwrap(f.svc.DossierView(t.Context(), id))(t)
		equal(t, "one round per held delivery", len(view.HeldMergeBatches), 1)
		equal(t, "held delivery landed", view.HeldMergeBatches[0].Tree, replayed)
	}
	view := unwrap(f.svc.DossierView(t.Context(), ordinary))(t)
	equal(t, "ordinary delivery landed", slices.ContainsFunc(view.SideEffects, func(effect domain.SideEffect) bool {
		return effect.State == domain.SideEffectCommitted && effect.Action == domain.ActionMerge
	}), true)
	equal(t, "the next held round can start", *f.pull().Run.DossierID, next.ID)
}

func TestOrdinaryMergeWaitEnds(t *testing.T) {
	for _, lost := range []bool{false, true} {
		name := "deadline"
		if lost {
			name = "lease lost"
		}
		t.Run(name, func(t *testing.T) {
			f := newHeldFixture(t)
			f.unknownRoundReach()
			round := f.leaseVerifier()
			ordinary := f.queueLaterMerge()
			deadline := round.Run.LeasedAt.Add(30 * time.Minute)
			f.mergeWaits(ordinary)
			if lost {
				f.clock.at = *round.Run.LeaseExpiresAt
			} else {
				for f.clock.at.Before(deadline.Add(-time.Second)) {
					f.clock.at = f.clock.at.Add(time.Minute)
					if f.clock.at.After(deadline.Add(-time.Second)) {
						f.clock.at = deadline.Add(-time.Second)
					}
					check(t, f.db.RecordHeartbeat(t.Context(), domain.NodeHeartbeat{NodeID: f.node.ID, LastSeenAt: f.clock.at},
						f.clock.at.Add(dispatch.LeaseTTL), []domain.LeaseHeartbeat{{RunID: round.Run.ID, LeaseEpoch: round.Run.LeaseEpoch}}))
				}
				f.mergeWaits(ordinary)
				f.checkRoundWait(ordinary, round.Run)
				f.write(func(c command) {
					d := unwrap(c.tx.Dossier(c.ctx, ordinary))(t)
					started := round.Run.LeasedAt.Add(-time.Minute)
					run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, IntentRev: d.Intent.Rev,
						QueuedAt: started, LeasedAt: &started, EndedAt: round.Run.LeasedAt,
						LeaseEpoch: 1, Outcome: ptr(domain.RunLeaseLost)}
					lease := c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID)
					lease.At = started
					lease.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
					check(t, c.tx.InsertRun(c.ctx, run, lease))
					check(t, c.sweepDetectors())
				})
				check(t, f.db.View(t.Context(), func(tx store.Reader) error {
					alerts, err := tx.Alerts(t.Context(), ptr(domain.AlertOpen))
					if slices.ContainsFunc(alerts, func(alert domain.Alert) bool {
						return (alert.Kind == domain.AlertDispatchStall || alert.Kind == domain.AlertMergeCheckSlow) &&
							slices.Contains(alert.DossierIDs, ordinary)
					}) {
						t.Error("a waiting ordinary merge raised a dispatch or slow check alert")
					}
					return err
				}))
				f.clock.at = deadline
			}
			f.pullMerge(ordinary)
		})
	}
}

func TestHeldRoundLetsRepairAndOtherBranchesMerge(t *testing.T) {
	f := newFaultFixture(t, func(f heldFixture) {
		check(t, f.svc.ReportDefect(t.Context(), owner, DefectReport{DossierID: f.faulty}))
	})
	f.unknownRoundReach()
	f.queueItem("second-held", true)
	round := f.pullMerge(f.waiting)
	f.clock.at = f.clock.at.Add(time.Second)
	other := f.queueItem("other-branch", false, "pkg/other.go")
	f.write(func(c command) {
		other.Rev++
		other.RepoTargets[0].Branch = "refs/heads/next"
		other.Intent.Acceptance = nil
		ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, other.ID, &other.ID)
		ev.DossierRev = &other.Rev
		check(t, c.tx.UpdateDossier(c.ctx, other.Rev-1, other, ev))
	})
	f.landOrdinaryMerge(f.pullMerge(other.ID), "3333333333333333333333333333333333333333")

	ordinary := f.queueLaterMerge()
	f.checkRoundWait(ordinary, round.Run)
	repair := f.queueItem("repair", false, "pkg/example.go")
	check(t, f.svc.ReportDefect(t.Context(), owner, DefectReport{DossierID: f.faulty, RepairedBy: &repair.ID}))
	f.pullMerge(repair.ID)

	d := f.queueItem("ordinary-verifier", false)
	f.write(func(c command) {
		run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunVerifier, QueuedAt: c.at}
		check(t, c.tx.InsertRun(c.ctx, run, c.event(domain.EventRunQueued, domain.EntityRun, run.ID, &d.ID)))
	})
	req := acceptancePull(f.node.ID, d, domain.RunVerifier)
	req.Capacity = &domain.NodeCapacity{Verifiers: 2}
	targeted := unwrap(f.svc.PullLease(t.Context(), f.node, req))(t)
	equal(t, "ordinary verifier waits for the held round", targeted.Leased, false)
}

func TestSingleHeldRoundKeepsTurnThroughPublication(t *testing.T) {
	f := newHeldFixture(t)
	f.unknownRoundReach()
	round := f.leaseVerifier()
	ordinary := f.queueLaterMerge()
	f.recordProof(round, domain.VerificationPass, replayed, replayed)
	f.checkRoundWait(ordinary, round.Run)
	publication := f.pullMerge(f.waiting)
	f.checkRoundWait(ordinary, round.Run)
	equal(t, "held publication leaves the ordinary merge slot free", len(publication.PathClaims), 0)
	f.landOrdinaryMerge(publication, replayed)
	f.pullMerge(ordinary)
}

// These ledger-only fixtures exercise an unconditional wait. The Git-backed
// integration checks cover commands whose reach can be compared on the node.
func (f heldFixture) unknownRoundReach() {
	f.t.Helper()
	f.write(func(c command) {
		d := unwrap(c.tx.Dossier(c.ctx, f.waiting))(f.t)
		d.Rev++
		d.Intent.Acceptance[0].Spec = "go test ./pkg/..."
		ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID)
		ev.DossierRev = &d.Rev
		check(f.t, c.tx.UpdateDossier(c.ctx, d.Rev-1, d, ev))
	})
}

func (f heldFixture) checkRoundWait(id domain.ID, round *domain.Run) {
	t, ctx := f.t, f.t.Context()
	t.Helper()
	view := unwrap(f.svc.DossierView(ctx, id))(t)
	now := unwrap(f.svc.Now(ctx, owner.ID))(t)
	i := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID == id })
	if view.Wait == nil || i < 0 || now.Status[i].Group != domain.StatusWaiting {
		t.Fatalf("ordinary merge has no round wait in show or status")
	}
	for _, detail := range []*domain.WaitDetail{view.Wait.Detail, now.Status[i].Detail} {
		if !detail.HeldRound() || detail.RunID != round.ID || detail.Ref != *round.DossierID ||
			detail.Until == nil || !detail.Until.Equal(round.LeasedAt.Add(30*time.Minute)) {
			t.Fatalf("wait = %+v, want round %s with its deadline", detail, round.ID)
		}
	}
}

func (f heldFixture) mergeWaits(id domain.ID) {
	f.t.Helper()
	pull := f.pull()
	if pull.Leased && pull.Run.Role == domain.RunMerge && *pull.Run.DossierID == id {
		f.t.Fatal("ordinary merge received a lease during a held round")
	}
}

func (f heldFixture) landHeldRound(round PullLeaseResult, batch merge.Batch) {
	t, ctx := f.t, f.t.Context()
	t.Helper()
	var ids []domain.ID
	var checks []merge.BatchCheck
	log := artifact(domain.ArtifactLog, "checks passed")
	for _, member := range batch.Candidates {
		ids = append(ids, member.DossierID)
		for _, command := range member.Checks {
			if !slices.ContainsFunc(checks, func(c merge.BatchCheck) bool { return c.Check == command }) {
				checks = append(checks, merge.BatchCheck{Check: command, Result: domain.VerificationPass, Evidence: log.SHA256})
			}
		}
	}
	const base = "2222222222222222222222222222222222222222"
	proof := merge.BatchResult{Members: ids, Accepted: ids, BaseOID: base, Commit: replayed, Tree: replayed,
		Attempts: []merge.BatchAttempt{{Members: ids, Commit: replayed, Tree: replayed, Checks: checks}}}
	granted := unwrap(f.svc.CheckSideEffect(ctx, f.node, CheckSideEffectRequest{RunID: round.Run.ID, DossierID: ids[0],
		IntentRev: round.Run.IntentRev, LeaseEpoch: round.Run.LeaseEpoch, LeaseNonce: round.LeaseNonce,
		Action: domain.ActionMerge, Target: batch.TargetRef,
		Publish: &MergeRefUpdate{RepoID: batch.RepoID, OldOID: base, NewOID: replayed, TreeOID: replayed, Batch: &proof, BatchEvidence: []domain.Artifact{log}}}))(t)
	equal(t, "batch publication allowed", granted.Allowed, true)
	for _, member := range batch.Candidates {
		op := domain.SideEffectOpID(member.DossierID, member.IntentRev, domain.ActionMerge, batch.TargetRef)
		unwrap(f.svc.RecordSideEffect(ctx, f.node, RecordSideEffectRequest{RunID: member.LeaseRunID, OpID: op,
			LeaseEpoch: round.Run.LeaseEpoch, LeaseNonce: round.LeaseNonce, State: domain.SideEffectCommitted, ResultRef: replayed}))(t)
		unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: member.LeaseRunID, LeaseEpoch: round.Run.LeaseEpoch,
			Outcome: domain.RunSucceeded, BatchChecked: true}))(t)
	}
}

func (f heldFixture) landOrdinaryMerge(lease PullLeaseResult, commit string) {
	t, ctx := f.t, f.t.Context()
	t.Helper()
	var batch merge.Batch
	check(t, json.Unmarshal([]byte(lease.Brief), &batch))
	target := batch.TargetRef
	run := lease.Run
	op := domain.SideEffectOpID(*run.DossierID, run.IntentRev, domain.ActionMerge, target)
	granted := unwrap(f.svc.CheckSideEffect(ctx, f.node, CheckSideEffectRequest{OpID: op, RunID: run.ID, DossierID: *run.DossierID,
		IntentRev: run.IntentRev, LeaseEpoch: run.LeaseEpoch, LeaseNonce: lease.LeaseNonce, Action: domain.ActionMerge, Target: target}))(t)
	equal(t, "ordinary publication allowed", granted.Allowed, true)
	unwrap(f.svc.RecordSideEffect(ctx, f.node, RecordSideEffectRequest{RunID: run.ID, OpID: op, LeaseEpoch: run.LeaseEpoch,
		LeaseNonce: lease.LeaseNonce, State: domain.SideEffectCommitted, ResultRef: commit}))(t)
	unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
		Outcome: domain.RunSucceeded}))(t)
}

func TestHeldAndOrdinaryChecksShareStack(t *testing.T) {
	f := newHeldFixture(t)
	d := f.queueItem("ordinary-check", false, "unrelated.txt")
	f.write(func(c command) {
		runs := unwrap(c.tx.Runs(c.ctx, &d.ID))(t)
		for _, run := range runs {
			if run.Role == domain.RunMerge && run.LeaseEpoch == 0 && run.EndedAt == nil {
				run.LeaseEpoch, run.LeasedAt, run.EndedAt = 1, &c.at, &c.at
				run.Outcome = ptr(domain.RunFailed)
				lease := c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID)
				lease.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
				check(t, c.tx.UpdateRun(c.ctx, 0, run, lease))
				const target = "refs/heads/main"
				op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
				event := c.event(domain.EventSideEffectFenceRejected, domain.EntitySideEffect, domain.ID(op), &d.ID)
				event.Detail.ReasonCode, event.Detail.RelatedIDs = merge.ReasonVerifyReplay, []domain.ID{run.ID}
				check(t, c.tx.InsertSideEffect(c.ctx, domain.SideEffect{OpID: op, DossierID: d.ID, IntentRev: d.Intent.Rev,
					RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Action: domain.ActionMerge, Target: target,
					State: domain.SideEffectFenceRejected, Reason: merge.ReasonVerifyReplay, RequestedAt: c.at, UpdatedAt: c.at}, event))
				verifier := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunVerifier, QueuedAt: c.at}
				check(t, c.tx.InsertRun(c.ctx, verifier, c.event(domain.EventRunQueued, domain.EntityRun, verifier.ID, &d.ID)))
				return
			}
		}
		t.Fatal("ordinary delivery was not queued")
	})
	round := f.pullMerge(f.waiting)
	var batch merge.Batch
	check(t, json.Unmarshal([]byte(round.Brief), &batch))
	var members []domain.ID
	for _, candidate := range batch.Candidates {
		members = append(members, candidate.DossierID)
	}
	equal(t, "held and ordinary in queue order", slices.Equal(members, []domain.ID{f.waiting, d.ID}), true)
	f.landHeldRound(round, batch)
	for _, id := range members {
		view := unwrap(f.svc.DossierView(t.Context(), id))(t)
		equal(t, "proof and landing recorded", len(view.HeldMergeBatches), 1)
		equal(t, "published", slices.ContainsFunc(view.SideEffects, func(effect domain.SideEffect) bool {
			return effect.Action == domain.ActionMerge && effect.State == domain.SideEffectCommitted
		}), true)
	}
}
