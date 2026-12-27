package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/steer"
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

func TestHeldMergesJoinStackWithoutOrdinaryLease(t *testing.T) {
	f := queuedFaultFixture(t)
	ctx := t.Context()
	first := f.queueItem("first-in-stack", false)
	second := f.queueItem("second-in-stack", false)
	third := f.queueItem("third-in-stack", false)
	check(t, f.svc.ReportDefect(ctx, owner, DefectReport{DossierID: f.faulty}))

	pull := f.pull()
	var batch merge.Batch
	check(t, json.Unmarshal([]byte(pull.Brief), &batch))
	var items []domain.ID
	for _, member := range batch.Candidates {
		items = append(items, member.DossierID)
	}
	if !slices.Equal(items, []domain.ID{first.ID, second.ID, third.ID}) {
		// The old path grants an ordinary merge, which owns the repository until its receipt.
		if len(batch.Candidates) == 1 {
			blocked := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID,
				Capacity: &domain.NodeCapacity{Verifiers: 2}}))(t)
			t.Fatalf("leased ordinary merge for %v with %d path claims, next lease while it was live = %v", items, len(pull.PathClaims), blocked.Run)
		}
		t.Fatalf("stack order = %v, want %v", items, []domain.ID{first.ID, second.ID, third.ID})
	}
	check(t, f.db.View(ctx, func(r store.Reader) error {
		for _, member := range batch.Candidates {
			rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &member.DossierID, Kinds: []domain.EventKind{domain.EventRunLeased}})
			if err != nil {
				return err
			}
			for _, row := range rows {
				run := unwrap(r.Run(ctx, row.EntityID))(t)
				if run.Role == domain.RunMerge && run.ID != member.LeaseRunID {
					t.Fatalf("item %s leased an ordinary merge before its stack", member.DossierID)
				}
			}
		}
		return nil
	}))
	f.mergeWaits(f.queueLaterMerge())
}

func TestHeldMergeProofsFollowBranchHead(t *testing.T) {
	for _, name := range []string{"pre-merge passes", "released hold proofs", "branch scan during proof"} {
		t.Run(name, func(t *testing.T) {
			f := queuedFaultFixture(t)
			ctx := t.Context()
			unused, _, _ := f.item()
			unwrap(f.svc.ApplySteer(ctx, owner, steer.Request{DossierID: unused.ID, BaseRev: &unused.Rev,
				Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
				Payload: domain.SteerPayload{Park: &domain.ParkReason{Text: "Separate delivery"}}}))(t)
			const target = "refs/heads/main"
			const oldHead = "1111111111111111111111111111111111111111"
			const newHead = "2222222222222222222222222222222222222222"
			const tree = "3333333333333333333333333333333333333333"
			check(t, f.svc.ReportDefect(ctx, owner, DefectReport{DossierID: f.faulty}))
			var ids []domain.ID
			priorLeases := map[domain.ID]bool{}
			var inFlight PullLeaseResult
			for _, id := range []domain.ID{"first", "second", "third"} {
				f.clock.at = f.clock.at.Add(time.Second)
				held := name != "pre-merge passes"
				var d domain.Dossier
				if held {
					d = f.queueItem(id, false)
				} else {
					d = f.queueItemWithProof(id, false, oldHead)
				}
				ids = append(ids, d.ID)
				if held {
					f.waiting = d.ID
					f.op = domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
					f.write(func(c command) {
						for _, run := range unwrap(c.tx.Runs(ctx, &d.ID))(t) {
							if run.Role == domain.RunMerge && run.EndedAt == nil {
								prepared := unwrap(c.prepareMergeLease(d, run, nil))(t)
								equal(t, "initial hold prepared", prepared, true)
							}
						}
					})
					lease := f.leaseVerifier()
					if name == "branch scan during proof" && id == "third" {
						inFlight = lease
					} else {
						f.recordProofOnBase(lease, domain.VerificationPass, replayed, replayed, oldHead)
						f.goesOn("")
						// Keep the proofs on the old head and postpone publication
						// while setting up the next receipt on that head.
						f.clock.at = lease.Run.LeasedAt.Add(30 * time.Minute)
						f.write(func(c command) {
							for _, id := range ids {
								for _, run := range unwrap(c.tx.Runs(ctx, &id))(t) {
									if run.Role == domain.RunMerge && run.EndedAt == nil {
										check(t, c.revokeRun(run, "postpone publication"))
									}
								}
							}
						})
					}
				}
				check(t, f.db.View(ctx, func(r store.Reader) error {
					runs, err := r.Runs(ctx, &d.ID)
					for _, run := range runs {
						priorLeases[run.ID] = run.LeasedAt != nil
					}
					return err
				}))
			}

			f.clock.at = f.clock.at.Add(time.Second)
			advance := f.confirmed("branch-advance", f.clock.at, domain.RepoTarget{RepoID: "repo-1"})
			f.write(func(c command) {
				if inFlight.Leased {
					repo := unwrap(c.tx.Repository(ctx, "repo-1"))(t)
					repo.Rev++
					repo.RefTips = []domain.GitTip{{Ref: target, OID: newHead}}
					repo.LastScanAt = &c.at
					check(t, c.tx.UpdateRepository(ctx, repo.Rev-1, repo,
						c.event(domain.EventRepoScanned, domain.EntityRepository, repo.ID, nil)))
					return
				}
				run := domain.Run{ID: f.ids.NewID(), DossierID: &advance.ID, Role: domain.RunMerge,
					IntentRev: 1, LeaseEpoch: 1, QueuedAt: c.at, EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}
				check(t, c.tx.InsertRun(ctx, run, c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &advance.ID)))
				effect := domain.SideEffect{OpID: domain.SideEffectOpID(advance.ID, 1, domain.ActionMerge, target),
					DossierID: advance.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: 1, Action: domain.ActionMerge,
					Target: target, State: domain.SideEffectCommitted, ResultRef: newHead, RequestedAt: c.at, UpdatedAt: c.at}
				check(t, c.tx.InsertSideEffect(ctx, effect, c.event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(effect.OpID), &advance.ID)))
			})

			if inFlight.Leased {
				f.recordProofOnBase(inFlight, domain.VerificationPass, replayed, replayed, oldHead)
				_, ask, active := f.item()
				equal(t, "stale receipt needs no authorization", ask.State, "")
				if !slices.Contains(active, domain.RunVerifier) || slices.Contains(active, domain.RunMerge) {
					t.Fatalf("active runs after a stale receipt = %v, want a verifier and no merge", active)
				}
			}
			f.sweep()
			pull := f.pull()
			var batch merge.Batch
			check(t, json.Unmarshal([]byte(pull.Brief), &batch))
			var members []domain.ID
			for _, candidate := range batch.Candidates {
				members = append(members, candidate.DossierID)
			}
			if !slices.Equal(members, ids) {
				t.Fatalf("first lease after the branch moved contained %v, want one stack with %v", members, ids)
			}

			log := artifact(domain.ArtifactLog, "checked stack")
			proof := &merge.BatchResult{Members: ids, Accepted: ids, BaseOID: newHead, Commit: replayed, Tree: tree,
				Attempts: []merge.BatchAttempt{{Members: ids, Commit: replayed, Tree: tree,
					Checks: []merge.BatchCheck{{Check: batch.Candidates[0].Checks[0], Result: domain.VerificationPass, Evidence: log.SHA256}}}}}
			grant := unwrap(f.svc.CheckSideEffect(ctx, f.node, CheckSideEffectRequest{
				DossierID: ids[0], RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, LeaseNonce: pull.LeaseNonce,
				IntentRev: 1, Action: domain.ActionMerge, Target: target,
				Publish: &MergeRefUpdate{RepoID: batch.RepoID, OldOID: newHead, NewOID: replayed,
					TreeOID: tree, Batch: proof, BatchEvidence: []domain.Artifact{log}},
			}))(t)
			equal(t, "one check authorizes the stack", grant.Allowed, true)
			for _, member := range batch.Candidates {
				op := domain.SideEffectOpID(member.DossierID, member.IntentRev, domain.ActionMerge, target)
				effect := unwrap(f.svc.RecordSideEffect(ctx, f.node, RecordSideEffectRequest{RunID: member.LeaseRunID,
					OpID: op, LeaseEpoch: pull.Run.LeaseEpoch, LeaseNonce: pull.LeaseNonce,
					State: domain.SideEffectCommitted, ResultRef: replayed}))(t)
				equal(t, "member landed in the checked stack", effect.ResultRef, replayed)
				unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: member.LeaseRunID, LeaseEpoch: pull.Run.LeaseEpoch,
					Outcome: domain.RunSucceeded, BatchChecked: true}))(t)
				check(t, f.db.View(ctx, func(r store.Reader) error {
					runs, err := r.Runs(ctx, &member.DossierID)
					for _, run := range runs {
						if !priorLeases[run.ID] && run.LeasedAt != nil && run.ID != member.LeaseRunID {
							t.Fatalf("unexpected lease for %s: %s %s", member.DossierID, run.Role, run.ID)
						}
					}
					if err != nil {
						return err
					}
					rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &member.DossierID,
						Kinds: []domain.EventKind{domain.EventSideEffectFenceRejected}})
					for _, row := range rows {
						if row.Detail.ReasonCode == authorizationRequired {
							t.Fatalf("%s hit the publication fence before its stack", member.DossierID)
						}
					}
					return err
				}))
			}
		})
	}
}

func TestHeldMergeQueueOrder(t *testing.T) {
	t.Run("proof restores the older place", func(t *testing.T) {
		f := newHeldFixture(t)
		f.queueLaterMerge()
		f.verify(domain.VerificationPass, replayed)
		lease := f.pullMerge(f.waiting)
		equal(t, "merge brief still carries the required check", strings.Contains(lease.Brief, "go test ./pkg"), true)
	})
	t.Run("a single check protects its branch", func(t *testing.T) {
		f := newHeldFixture(t)
		f.unknownRoundReach()
		f.leaseVerifier()
		f.mergeWaits(f.queueLaterMerge())
	})
}

func TestHeldMergeQueueOrderRequiresSameWork(t *testing.T) {
	for _, changed := range []string{"delivery", "goal revision", "target branch"} {
		t.Run(changed, func(t *testing.T) {
			f := newHeldFixture(t)
			later := f.queueLaterMerge()
			f.verify(domain.VerificationPass, replayed)
			f.clock.at = f.clock.at.Add(time.Second)
			f.write(func(c command) {
				d := unwrap(c.tx.Dossier(c.ctx, f.waiting))(t)
				if changed == "target branch" {
					d.RepoTargets[0].Branch = "refs/heads/next"
					d.Rev++
					ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID)
					ev.DossierRev = &d.Rev
					check(t, c.tx.UpdateDossier(c.ctx, d.Rev-1, d, ev))
					return
				}
				check(t, c.revokeRuns(d.ID, "test"))
				name := "revised delivery"
				if changed == "goal revision" {
					d.Intent.Rev++
					d.Intent.Goal = "Preserve the input after review"
					name = "replayed" // same artifact, new goal
				}
				d = f.delivery(c, d, name, "pool-strong", "", "patch", false)
				f.review(c, d, domain.DecisionApprove)
			})
			if changed != "target branch" {
				f.sweep()
				f.verify(domain.VerificationPass, replayed)
				f.goesOn("")
			}
			f.pullMerge(later)
		})
	}
}

func TestProofReleasedMergeChecksNewDefect(t *testing.T) {
	f := newHeldFixture(t)
	f.verify(domain.VerificationPass, replayed)
	lease := f.pullMerge(f.waiting)
	run := lease.Run
	req := CheckSideEffectRequest{OpID: f.op, DossierID: f.waiting, RunID: run.ID,
		LeaseEpoch: run.LeaseEpoch, LeaseNonce: lease.LeaseNonce, IntentRev: run.IntentRev, Action: domain.ActionMerge, Target: "refs/heads/main"}
	before := unwrap(f.svc.CheckSideEffect(t.Context(), f.node, req))(t)
	equal(t, "the merge passes preliminary authorization", before.Allowed, true)
	f.clock.at = f.clock.at.Add(time.Minute)
	fault := f.confirmed("new-fault", f.clock.at, domain.RepoTarget{RepoID: "repo-1", PathsHint: []string{"pkg/example.go"}})
	f.write(func(c command) {
		run := domain.Run{ID: f.ids.NewID(), DossierID: &fault.ID, Role: domain.RunMerge, IntentRev: fault.Intent.Rev,
			LeaseEpoch: 1, QueuedAt: c.at, EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}
		check(t, c.tx.InsertRun(c.ctx, run, c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &fault.ID)))
		se := domain.SideEffect{OpID: domain.SideEffectOpID(fault.ID, fault.Intent.Rev, domain.ActionMerge, "refs/heads/main"),
			DossierID: fault.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: fault.Intent.Rev, Action: domain.ActionMerge,
			Target: "refs/heads/main", State: domain.SideEffectCommitted, RequestedAt: c.at, UpdatedAt: c.at}
		check(t, c.tx.InsertSideEffect(c.ctx, se, c.event(domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(se.OpID), &fault.ID)))
	})
	check(t, f.svc.ReportDefect(t.Context(), owner, DefectReport{DossierID: fault.ID}))
	req.Publish = &MergeRefUpdate{NewOID: replayed, TreeOID: replayed}
	held := unwrap(f.svc.CheckSideEffect(t.Context(), f.node, req))(t)
	equal(t, "new defect holds the released merge at publication", held.Reason, authorizationRequired)
	equal(t, "the final fence refuses the update", held.Allowed, false)
}

func TestHeldMergeAfterPreliminaryGrantUsesVerifier(t *testing.T) {
	f := queuedFaultFixture(t)
	ctx := t.Context()
	d := f.queueItem("held-item", false)
	lease := f.pullMerge(d.ID)
	req := CheckSideEffectRequest{DossierID: d.ID, RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
		LeaseNonce: lease.LeaseNonce, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main"}
	equal(t, "initial merge check", unwrap(f.svc.CheckSideEffect(ctx, f.node, req))(t).Allowed, true)
	check(t, f.svc.ReportDefect(ctx, owner, DefectReport{DossierID: f.faulty}))
	held := unwrap(f.svc.CheckSideEffect(ctx, f.node, req))(t)
	equal(t, "hold before the publication request", held.Reason, authorizationRequired)
	equal(t, "the hold replaces the preliminary grant", held.SideEffect.State, domain.SideEffectFenceRejected)
	log := artifact(domain.ArtifactLog, "held")
	unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
		Outcome: domain.RunFailed, ErrorClass: "failure", ErrorMessage: authorizationRequired, Artifacts: []domain.Artifact{log}}))(t)
	f.sweep()
	f.waiting = d.ID
	f.leaseVerifier()
}

func TestSingleHeldMergeUsesProofFromSamePull(t *testing.T) {
	f := queuedFaultFixture(t)
	ctx := t.Context()
	d := f.queueItem("held-item", false)
	f.waiting = d.ID
	f.op = domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	check(t, f.svc.ReportDefect(ctx, owner, DefectReport{DossierID: f.faulty}))
	lease := f.pull()
	if !lease.Leased || lease.Run.Role != domain.RunVerifier || !strings.Contains(lease.Brief, `"replay":true`) {
		t.Fatalf("want a single held verifier, got %v", lease.Run)
	}
	f.recordProof(lease, domain.VerificationPass, replayed, replayed)
	f.pullMerge(d.ID)
}

func TestHeldMergeResumesWhenDefectIsRepairedBeforeStack(t *testing.T) {
	f := queuedFaultFixture(t)
	ctx := t.Context()
	repair := f.closes("repair-item")
	d := f.queueItem("held-item", false)
	check(t, f.svc.ReportDefect(ctx, owner, DefectReport{DossierID: f.faulty}))
	pull := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID, Capacity: &domain.NodeCapacity{}}))(t)
	equal(t, "no capacity to check the held item", pull.Leased, false)
	f.waiting = d.ID
	f.op = domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	_, _, active := f.item()
	equal(t, "only a held verifier is queued", slices.Equal(active, []domain.RunRole{domain.RunVerifier}), true)

	f.queueLaterMerge()
	check(t, f.svc.ReportDefect(ctx, owner, DefectReport{DossierID: f.faulty, RepairedBy: &repair.ID}))
	lease := f.pullMerge(d.ID)
	equal(t, "ordinary merge still carries its required check", strings.Contains(lease.Brief, "go test ./pkg"), true)
	equal(t, "ordinary merge claims its repository", len(lease.PathClaims), 1)
	_, _, active = f.item()
	equal(t, "the old verifier is no longer queued", slices.Contains(active, domain.RunVerifier), false)
}

func TestHeldMergeReleasesAfterOldNodeFailure(t *testing.T) {
	f := newHeldFixture(t)
	ctx := t.Context()
	d, _, _ := f.item()
	const target = "refs/heads/main"
	const oldBase = "1111111111111111111111111111111111111111"
	const newBase = "2222222222222222222222222222222222222222"
	f.write(func(c command) {
		repo := unwrap(c.tx.Repository(ctx, "repo-1"))(t)
		repo.Rev++
		repo.RefTips = []domain.GitTip{{Ref: target, OID: oldBase}}
		repo.LastScanAt = &c.at
		check(t, c.tx.UpdateRepository(ctx, repo.Rev-1, repo,
			c.event(domain.EventRepoScanned, domain.EntityRepository, repo.ID, nil)))
	})
	record := func(lease PullLeaseResult, result domain.VerificationResult, base string) {
		t.Helper()
		log := artifact(domain.ArtifactLog, "check "+string(lease.Run.ID))
		var basis map[domain.ID]domain.ReplayBasis
		if base != "" {
			basis = map[domain.ID]domain.ReplayBasis{"repo-1": {Tree: replayed, Base: base}}
		}
		unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{log}, Probes: []ProbeEvidence{{
				DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1", EvidenceSHA256: log.SHA256,
				Result: result, TestedCommit: replayed, TestedTree: replayed, TargetCommit: base,
				ReplayBasis: basis,
			}},
		}))(t)
	}
	record(f.leaseVerifier(), domain.VerificationFail, "")
	_, question, _ := f.item()
	equal(t, "old node's failure opens a question", question.State, domain.AskOpen)

	f.clock.at = f.clock.at.Add(time.Second)
	advance := f.confirmed("branch-advance", f.clock.at, domain.RepoTarget{RepoID: "repo-1"})
	f.write(func(c command) {
		run := domain.Run{ID: f.ids.NewID(), DossierID: &advance.ID, Role: domain.RunMerge,
			IntentRev: 1, LeaseEpoch: 1, QueuedAt: c.at, EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}
		check(t, c.tx.InsertRun(ctx, run, c.event(domain.EventRunLeased, domain.EntityRun, run.ID, &advance.ID)))
		effect := domain.SideEffect{OpID: domain.SideEffectOpID(advance.ID, 1, domain.ActionMerge, target),
			DossierID: advance.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: 1, Action: domain.ActionMerge,
			Target: target, State: domain.SideEffectCommitted, ResultRef: newBase, RequestedAt: c.at, UpdatedAt: c.at}
		check(t, c.tx.InsertSideEffect(ctx, effect, c.event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(effect.OpID), &advance.ID)))
	})
	lease := f.leaseVerifier()
	f.clock.at = f.clock.at.Add(time.Second)
	f.write(func(c command) {
		check(t, c.tx.TouchRepository(ctx, "repo-1", c.at))
	})
	otherOp := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionDeploy, "example.invalid")
	f.write(func(c command) {
		check(t, c.openAuthorizationAsk(d, otherOp, "Authorize the deployment?"))
	})
	record(lease, domain.VerificationPass, newBase)
	_, withdrawn, active := f.item()
	equal(t, "the same question was withdrawn", withdrawn.ID, question.ID)
	equal(t, "the merge question was withdrawn", withdrawn.State, domain.AskWithdrawn)
	if slices.Contains(active, domain.RunVerifier) {
		t.Fatalf("proven delivery still has a verifier queued: %v", active)
	}
	check(t, f.db.View(ctx, func(r store.Reader) error {
		effect := unwrap(r.SideEffect(ctx, f.op))(t)
		equal(t, "the merge hold was released", effect.Reason, dispatch.DefectHoldProvedCode)
		asks := unwrap(r.Asks(ctx, &d.ID))(t)
		for _, ask := range asks {
			if isSideEffectAuthorizationAsk(ask, d.Owner, otherOp) {
				equal(t, "the unrelated question stays open", ask.State, domain.AskOpen)
				return nil
			}
		}
		t.Fatal("the unrelated question is missing")
		return nil
	}))
}

func TestHeldMergeWithProofOnWrongBaseYieldsTheBranch(t *testing.T) {
	f := newFaultFixture(t, func(f heldFixture) {
		check(t, f.svc.ReportDefect(t.Context(), owner, DefectReport{DossierID: f.faulty}))
	})
	ctx := t.Context()
	const head = "1111111111111111111111111111111111111111"
	setHead := func(oid string) {
		t.Helper()
		f.clock.at = f.clock.at.Add(time.Second)
		f.write(func(c command) {
			repo := unwrap(c.tx.Repository(ctx, "repo-1"))(t)
			repo.Rev++
			repo.RefTips = []domain.GitTip{{Ref: "refs/heads/main", OID: oid}}
			repo.LastScanAt = &c.at
			check(t, c.tx.UpdateRepository(ctx, repo.Rev-1, repo,
				c.event(domain.EventRepoScanned, domain.EntityRepository, repo.ID, nil)))
		})
	}
	setHead(head)
	f.verify(domain.VerificationPass, replayed)
	_, blocked, active := f.item()
	equal(t, "the mismatch opens a question", blocked.State, domain.AskOpen)
	equal(t, "the question names the target head", strings.Contains(blocked.Question, head), true)
	equal(t, "no repeat on the same base", slices.Contains(active, domain.RunVerifier), false)

	first := f.queueItem("first-ready", false)
	second := f.queueItem("second-ready", false)
	f.sweep()
	f.sweep()
	_, stillBlocked, active := f.item()
	equal(t, "the question is only shown once", stillBlocked.ID, blocked.ID)
	equal(t, "sweeps do not repeat the checks", slices.Contains(active, domain.RunVerifier), false)
	pull := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID,
		Capacity: &domain.NodeCapacity{Verifiers: 2}}))(t)
	var batch merge.Batch
	check(t, json.Unmarshal([]byte(pull.Brief), &batch))
	var members []domain.ID
	for _, candidate := range batch.Candidates {
		members = append(members, candidate.DossierID)
	}
	if !slices.Equal(members, []domain.ID{first.ID, second.ID}) {
		t.Fatalf("next stack = %v (lease %v), want %v and %v", members, pull.Run, first.ID, second.ID)
	}

	setHead(replayed)
	f.sweep()
	f.goesOn(domain.AskWithdrawn)
}

func TestHeldMergeGoesOnByItself(t *testing.T) {
	t.Run("conflict with the current tip returns to rebase", func(t *testing.T) {
		f := newHeldFixture(t)
		ctx := t.Context()
		d, _, _ := f.item()
		before := unwrap(f.svc.DossierView(ctx, d.ID))(t)
		lease := unwrap(f.svc.PullLease(ctx, f.node, acceptancePull(f.node.ID, d, domain.RunVerifier)))(t)
		if !lease.Leased || !strings.Contains(lease.Brief, `"replay":true`) {
			t.Fatalf("expected a held replay lease, got %+v", lease)
		}
		receipt := RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			ReplayConflict: &ReplayConflict{DeliverySHA256: d.Delivery.ArtifactSHA256, BaseOID: replayed, Paths: []string{"example.go"}}}
		unwrap(f.svc.RecordReceipt(ctx, f.node, receipt))(t)
		unwrap(f.svc.RecordReceipt(ctx, f.node, receipt))(t)
		f.sweep()
		d, ask, active := f.item()
		equal(t, "state", d.State, domain.DossierRunning)
		equal(t, "question", ask.State, "")
		equal(t, "only the worker runs", slices.Equal(active, []domain.RunRole{domain.RunWorker}), true)
		equal(t, "rebase names conflicting file and target", strings.Contains(d.Approach, "example.go") && strings.Contains(d.Approach, replayed), true)
		after := unwrap(f.svc.DossierView(ctx, d.ID))(t)
		equal(t, "probe count", len(after.CurrentProbes), len(before.CurrentProbes))
	})
	t.Run("its checks pass", func(t *testing.T) {
		f := newHeldFixture(t)
		_, ask, active := f.item()
		equal(t, "nobody is asked", ask.State, "")
		equal(t, "only the checks run", slices.Equal(active, []domain.RunRole{domain.RunVerifier}), true)
		wait, _ := nowWait(t, &fixture{svc: f.svc}, f.waiting)
		equal(t, "waits for nobody", wait.WaitingOn, domain.WaitNone)
		if !strings.HasPrefix(wait.Detail.Token, "the required checks of this merge on the merged tree, because item ") {
			t.Errorf("the wait reads %q", wait.Detail.Token)
		}
		f.verify(domain.VerificationPass, replayed)
		f.goesOn("")
	})
	for _, tree := range []string{"", replayed} {
		name := "the repetition reports the tree"
		if tree == "" {
			name = "both passes lack the tree"
		}
		t.Run(name, func(t *testing.T) {
			f := newHeldFixture(t)
			first := f.verifyTree(domain.VerificationPass, replayed, "")
			f.sweep()
			_, ask, active := f.item()
			equal(t, "nobody is asked", ask.State, "")
			equal(t, "no merge is queued", slices.Contains(active, domain.RunMerge), false)
			equal(t, "one verifier is queued", len(slices.DeleteFunc(active, func(role domain.RunRole) bool {
				return role != domain.RunVerifier
			})), 1)

			retry := f.verifyTree(domain.VerificationPass, replayed, tree)
			if retry.FailoverFrom == nil || *retry.FailoverFrom != first.ID {
				t.Fatalf("expected retry to avoid the node from run %s", first.ID)
			}
			if tree != "" {
				f.goesOn("")
				return
			}
			f.sweep()
			_, ask, active = f.item()
			equal(t, "question", ask.State, domain.AskOpen)
			equal(t, "no third verifier is queued", slices.Contains(active, domain.RunVerifier), false)
			equal(t, "no merge is queued", slices.Contains(active, domain.RunMerge), false)
			if !strings.HasSuffix(ask.Question, "The node does not report the checked tree and target commit and should be upgraded.") {
				t.Errorf("the question reads %q", ask.Question)
			}
			check(t, f.db.View(t.Context(), func(r store.Reader) error {
				asks := unwrap(r.Asks(t.Context(), &f.waiting))(t)
				equal(t, "one question", len(asks), 1)
				return nil
			}))
		})
	}
	t.Run("its checks fail", func(t *testing.T) {
		f := newHeldFixture(t)
		f.verify(domain.VerificationFail, replayed)
		_, ask, active := f.item()
		equal(t, "no merge after failure", slices.Contains(active, domain.RunMerge), false)
		equal(t, "a failure is asked about", ask.State, domain.AskOpen)
		if !strings.HasSuffix(ask.Question, "These checks failed or cannot run.") {
			t.Errorf("the question reads %q", ask.Question)
		}
		f.verify(domain.VerificationFail, replayed) // the one repetition runs beside the question
		d, ask, _ := f.item()
		equal(t, "state", d.State, domain.DossierRunning)
		equal(t, "the question does not hold the rework", ask.State, domain.AskWithdrawn)
	})
	t.Run("its checks pass when repeated", func(t *testing.T) {
		f := newHeldFixture(t)
		f.verify(domain.VerificationFail, replayed)
		f.verify(domain.VerificationPass, replayed)
		f.goesOn(domain.AskWithdrawn)
	})
	t.Run("its checks cannot run", func(t *testing.T) {
		f := newHeldFixture(t)
		for _, backoff := range environmentRetryBackoff {
			_, ask, _ := f.item()
			equal(t, "nobody is asked while they are repeated", ask.State, "")
			f.verify(domain.VerificationInconclusive, replayed)
			f.clock.at = f.clock.at.Add(backoff)
			f.sweep()
		}
		_, ask, active := f.item()
		equal(t, "question", ask.State, domain.AskOpen)
		equal(t, "no merge", slices.Contains(active, domain.RunMerge), false)
	})
	t.Run("a merge denied for an earlier delivery asks again", func(t *testing.T) {
		f := newHeldFixture(t)
		f.write(func(c command) {
			d := unwrap(c.tx.Dossier(c.ctx, f.waiting))(t)
			earlier := c
			earlier.at = c.at.Add(-time.Hour)
			check(t, earlier.openAuthorizationAsk(d, f.op, "Authorize the protected merge?"))
			ask := unwrap(c.tx.Asks(c.ctx, &d.ID))(t)[0]
			unwrap(earlier.recordClosedAsk(ask, domain.AskAnswered, ptr("deny"), nil, false, ""))(t)
		})
		f.verify(domain.VerificationFail, replayed)
		open := 0
		check(t, f.db.View(t.Context(), func(r store.Reader) error {
			for _, ask := range unwrap(r.Asks(t.Context(), &f.waiting))(t) {
				if ask.State == domain.AskOpen {
					open++
				}
			}
			return nil
		}))
		equal(t, "open questions", open, 1)
	})
	t.Run("the fault is repaired in another item", func(t *testing.T) {
		report := func(f heldFixture, repair *domain.ID) {
			check(t, f.svc.ReportDefect(t.Context(), owner, DefectReport{DossierID: f.faulty, RepairedBy: repair}))
		}
		f := newFaultFixture(t, func(f heldFixture) { report(f, nil) })
		repair := f.closes("repair-item").ID
		unwrap(f.svc.ReopenDossier(t.Context(), owner, ReopenRequest{DossierID: repair, Reason: "not done", Evidence: []string{"pkg/example.go:12"}}))(t)
		report(f, &repair)
		f.sweep()
		_, _, active := f.item()
		equal(t, "held until the repair is closed", slices.Contains(active, domain.RunMerge), false)
		f.clock.at = f.clock.at.Add(time.Minute)
		unwrap(f.svc.CloseAsRight(t.Context(), owner, CloseAsRightRequest{DossierID: repair, Reason: "it is done", Evidence: []string{"pkg/example.go:12"}}))(t)
		f.sweep()
		f.goesOn("")
	})
	t.Run("another fault of the item is not repaired", func(t *testing.T) {
		f := newFaultFixture(t, func(f heldFixture) {
			evidence := unwrap(f.svc.Dossier(t.Context(), f.faulty))(t).Delivery.ArtifactSHA256
			check(t, f.svc.ReportDefect(t.Context(), owner, DefectReport{DossierID: f.faulty, EvidenceSHA256: &evidence}))
			repair := f.closes("repair-item").ID
			check(t, f.svc.ReportDefect(t.Context(), owner, DefectReport{DossierID: f.faulty, RepairedBy: &repair}))
		})
		_, _, active := f.item()
		equal(t, "only the checks run", slices.Equal(active, []domain.RunRole{domain.RunVerifier}), true)
	})
	t.Run("the item with the fault is closed again", func(t *testing.T) {
		f := newHeldFixture(t)
		f.clock.at = f.clock.at.Add(time.Minute)
		unwrap(f.svc.CloseAsRight(t.Context(), owner, CloseAsRightRequest{DossierID: f.faulty, Reason: "the import keeps it", Evidence: []string{"pkg/example.go:12"}}))(t)
		f.sweep()
		f.goesOn("")
	})
	t.Run("the window ends", func(t *testing.T) {
		f := newHeldFixture(t)
		f.clock.at = f.clock.at.Add(48 * time.Hour)
		f.sweep()
		_, _, active := f.item()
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

func TestHeldMergeBatchGrantAndEvidence(t *testing.T) {
	f := newHeldFixture(t)
	ctx := t.Context()
	const target = "refs/heads/main"
	lead, _, _ := f.item()
	ids := []domain.ID{lead.ID}
	for i := range 9 {
		d := f.queueItem(domain.ID(fmt.Sprintf("queued-%d", i)), true)
		ids = append(ids, d.ID)
	}
	pull := f.pull()
	if pull.Run == nil || pull.Run.Role != domain.RunMerge {
		t.Fatalf("wanted merged hold queue, got %+v", pull)
	}
	var batch merge.Batch
	check(t, json.Unmarshal([]byte(pull.Brief), &batch))
	var members []domain.ID
	for _, member := range batch.Candidates {
		members = append(members, member.DossierID)
	}
	if !slices.Equal(members, ids) {
		t.Fatalf("queued order = %v, want %v", members, ids)
	}
	const tree = "9876543210987654321098765432109876543210"
	f.clock.at = f.clock.at.Add(time.Second)
	late := f.queueItem("late", true)
	waiting := unwrap(f.svc.PullLease(ctx, f.node, acceptancePull(f.node.ID, late, domain.RunVerifier)))(t)
	equal(t, "late held verifier waits for the batch", waiting.Leased, false)
	waitSince := f.clock.at
	var leases []domain.LeaseHeartbeat
	for _, member := range batch.Candidates {
		leases = append(leases, domain.LeaseHeartbeat{RunID: member.LeaseRunID, LeaseEpoch: pull.Run.LeaseEpoch})
	}
	check(t, f.db.RecordHeartbeat(ctx, domain.NodeHeartbeat{NodeID: f.node.ID, LastSeenAt: f.clock.at},
		f.clock.at.Add(time.Hour), leases))
	f.clock.at = f.clock.at.Add(16 * time.Minute)
	check(t, f.db.RecordHeartbeat(ctx, domain.NodeHeartbeat{NodeID: f.node.ID, LastSeenAt: f.clock.at},
		f.clock.at.Add(dispatch.LeaseTTL), leases))
	verifierStalls := func() []domain.ID {
		f.write(func(c command) { check(t, c.sweepDetectors()) })
		var ids []domain.ID
		check(t, f.db.View(ctx, func(r store.Reader) error {
			alerts, err := r.Alerts(ctx, ptr(domain.AlertOpen))
			for _, a := range alerts {
				if a.RootCauseKey == "dispatch_stall:verifier" {
					ids = append(ids, a.DossierIDs...)
				}
			}
			return err
		}))
		return ids
	}
	if stalled := verifierStalls(); len(stalled) != 0 {
		t.Fatalf("verifier stall during a live stack: %v", stalled)
	}
	view := unwrap(f.svc.DossierView(ctx, late.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Ref != lead.ID || !view.Wait.Since.Equal(waitSince) {
		t.Fatalf("show wait = %+v, want lead %s since %s", view.Wait, lead.ID, waitSince)
	}
	now := unwrap(f.svc.Now(ctx, owner.ID))(t)
	i := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID == late.ID })
	if i < 0 || now.Status[i].Detail == nil || now.Status[i].Detail.Ref != lead.ID ||
		!now.Status[i].Since.Equal(waitSince) || now.Status[i].Group != domain.StatusWaiting {
		t.Fatalf("status has no wait for %s naming lead %s since %s", late.ID, lead.ID, waitSince)
	}
	// Evaluate the expired lease before the sweep records its loss. Roll back
	// the alert so the rest of the test can finish the live stack.
	rollback := errors.New("roll back the lease expiry check")
	err := f.db.Update(ctx, func(tx store.Tx) error {
		result, err := f.svc.cfg.Audit.RunDetectors(ctx, tx, nil, nil, waitSince.Add(time.Hour))
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(result.Opened, func(a domain.Alert) bool {
			return a.RootCauseKey == "dispatch_stall:verifier" && slices.Equal(a.DossierIDs, []domain.ID{late.ID})
		}) {
			t.Error("queued verifier did not raise a stall when the stack lease expired")
		}
		return rollback
	})
	equal(t, "lease expiry check rolled back", errors.Is(err, rollback), true)

	ordinary := f.queueItem("ordinary", false, "pkg/other.go")
	f.mergeWaits(ordinary.ID)

	first := batch.Candidates[0]
	const newHead = "1111111111111111111111111111111111111111"
	proof := merge.BatchResult{Members: ids, BaseOID: tree, Commit: replayed, Tree: tree, Accepted: ids,
		Attempts: []merge.BatchAttempt{{Members: ids, Commit: replayed, Tree: tree, Checks: []merge.BatchCheck{
			{Check: first.Checks[0], Result: domain.VerificationPass},
		}}}}
	req := CheckSideEffectRequest{RunID: pull.Run.ID, DossierID: first.DossierID, IntentRev: first.IntentRev,
		LeaseEpoch: pull.Run.LeaseEpoch, LeaseNonce: pull.LeaseNonce, Action: domain.ActionMerge, Target: target,
		Publish: &MergeRefUpdate{RepoID: batch.RepoID, OldOID: tree, NewOID: replayed, TreeOID: tree, Batch: &proof}}
	equal(t, "the original batch was permitted", unwrap(f.svc.CheckSideEffect(ctx, f.node, req))(t).Allowed, true)
	for _, member := range batch.Candidates {
		op := domain.SideEffectOpID(member.DossierID, member.IntentRev, domain.ActionMerge, target)
		unwrap(f.svc.RecordSideEffect(ctx, f.node, RecordSideEffectRequest{RunID: member.LeaseRunID,
			OpID: op, LeaseEpoch: pull.Run.LeaseEpoch, LeaseNonce: pull.LeaseNonce,
			State: domain.SideEffectFenceRejected, Reason: merge.ReasonStaleBase}))(t)
	}
	moved := merge.BatchResult{Members: ids, BaseOID: tree, Commit: tree, MovedTo: newHead}
	req.Publish = &MergeRefUpdate{RepoID: batch.RepoID, OldOID: tree, NewOID: tree, Batch: &moved}
	equal(t, "branch movement recorded", unwrap(f.svc.CheckSideEffect(ctx, f.node, req))(t).Allowed, true)
	for _, member := range batch.Candidates {
		unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: member.LeaseRunID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
		view := unwrap(f.svc.DossierView(ctx, member.DossierID))(t)
		equal(t, "new head shown", view.HeldMergeBatches[0].MovedTo, newHead)
	}
	if stalled := verifierStalls(); !slices.Equal(stalled, []domain.ID{late.ID}) {
		t.Fatalf("verifier stalls after the stack ended = %v, want %s", stalled, late.ID)
	}
	f.sweep()
	ordinaryPull := f.pullMerge(ordinary.ID)
	f.landOrdinaryMerge(ordinaryPull, newHead)
	pull = f.pull()
	if !pull.Leased || pull.Run.Role != domain.RunMerge {
		t.Fatalf("wanted a fresh batch after branch movement, got %+v", pull)
	}
	batch = merge.Batch{}
	check(t, json.Unmarshal([]byte(pull.Brief), &batch))
	ids = append([]domain.ID{late.ID}, ids...)
	members = nil
	for _, member := range batch.Candidates {
		members = append(members, member.DossierID)
	}
	if !slices.Equal(members, ids) {
		t.Fatalf("fresh batch order = %v, want %v", members, ids)
	}

	log := artifact(domain.ArtifactLog, "shared tests passed")
	first = batch.Candidates[0]
	bad := ids[len(ids)-1]
	good := ids[:len(ids)-1]
	failed := artifact(domain.ArtifactAcceptanceReceipt, `{"stdout":"isolated failure"}`)
	discarded := artifact(domain.ArtifactAcceptanceReceipt, `{"stdout":"whole batch failed"}`)
	const landed = "2222222222222222222222222222222222222222"
	const landedTree = "3333333333333333333333333333333333333333"
	const advanced = "4444444444444444444444444444444444444444"
	batchResult := &merge.BatchResult{Members: ids, BaseOID: newHead, Commit: replayed, Tree: tree, Accepted: good, Failed: []domain.ID{bad},
		Replay: &merge.BatchReplay{BaseOID: advanced, Commit: landed, Tree: landedTree,
			Commits: []string{advanced}, Reason: "no changes outside documentation"},
		Attempts: []merge.BatchAttempt{
			{Members: ids, Commit: tree, Tree: tree, Checks: []merge.BatchCheck{
				{Check: first.Checks[0], Result: domain.VerificationFail, Evidence: discarded.SHA256},
			}},
			{Members: good, Commit: replayed, Tree: tree, Checks: []merge.BatchCheck{
				{Check: first.Checks[0], Result: domain.VerificationPass, Evidence: log.SHA256},
				{Check: domain.Check{ID: domain.ScopedCheckID}, Result: domain.VerificationPass, BrokenOnBase: []string{"example.invalid/m/b"}},
			}},
			{Members: ids, Commit: landed, Tree: landedTree, Checks: []merge.BatchCheck{
				{Check: first.Checks[0], Result: domain.VerificationFail, Evidence: failed.SHA256,
					Execution: &domain.CheckExecution{ExitCode: 2, Duration: 4 * time.Second}},
			}},
		}}
	req = CheckSideEffectRequest{RunID: pull.Run.ID, DossierID: first.DossierID, IntentRev: first.IntentRev,
		LeaseEpoch: pull.Run.LeaseEpoch, LeaseNonce: pull.LeaseNonce, Action: domain.ActionMerge, Target: target,
		Publish: &MergeRefUpdate{RepoID: "repo-1", OldOID: advanced, NewOID: landed, TreeOID: landedTree, Batch: batchResult, BatchEvidence: []domain.Artifact{log, failed, discarded}}}
	req.Publish.TreeOID = tree
	if _, err := f.svc.CheckSideEffect(ctx, f.node, req); err == nil {
		t.Fatal("batch proof authorized a different tree")
	}
	req.Publish.TreeOID = landedTree
	granted := unwrap(f.svc.CheckSideEffect(ctx, f.node, req))(t)
	equal(t, "batch authorized", granted.Allowed, true)
	rows := unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &lead.ID, Kinds: []domain.EventKind{domain.EventHeldMergeChecked}}))(t)
	for _, row := range rows {
		for _, change := range row.Detail.Changes {
			if strings.Contains(string(change.After), string(failed.SHA256)) || strings.Contains(string(change.After), string(discarded.SHA256)) {
				t.Fatal("the lead's batch history contains another item's output reference")
			}
		}
	}
	for _, member := range batch.Candidates {
		if member.DossierID == bad {
			continue
		}
		op := domain.SideEffectOpID(member.DossierID, member.IntentRev, domain.ActionMerge, target)
		effect := unwrap(f.svc.RecordSideEffect(ctx, f.node, RecordSideEffectRequest{RunID: member.LeaseRunID,
			OpID: op, LeaseEpoch: pull.Run.LeaseEpoch, LeaseNonce: pull.LeaseNonce, State: domain.SideEffectCommitted, ResultRef: landed}))(t)
		equal(t, "landed replay", effect.ResultRef, landed)
		unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: member.LeaseRunID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunSucceeded, BatchChecked: true}))(t)
		view := unwrap(f.svc.DossierView(ctx, member.DossierID))(t)
		later := view.HeldMergeBatches[len(view.HeldMergeBatches)-1]
		equal(t, "accepted item has no rejection", later.Rejection, "")
		equal(t, "accepted item owns no failing output", slices.ContainsFunc(view.Artifacts, func(a domain.Artifact) bool {
			return a.SHA256 == failed.SHA256 || a.SHA256 == discarded.SHA256
		}), false)
		equal(t, "checked tree shown", later.Tree, tree)
		equal(t, "landed tree shown", later.LandedTree, landedTree)
		equal(t, "intervening commits shown", slices.Equal(later.SkippedCommits, []string{advanced}), true)
		equal(t, "broken base package shown", slices.Equal(later.BrokenOnBase, []string{"example.invalid/m/b"}), true)
		equal(t, "split check shown", slices.Equal(later.FailedChecks, []domain.ID{first.Checks[0].ID}), true)
		equal(t, "proof uses the checked commit", view.ProbeCommits[view.CurrentProbes[0].ID], replayed)
		for _, run := range view.Runs {
			if run.Role == domain.RunVerifier && run.EndedAt == nil {
				t.Fatalf("%s queued another verifier after the batch proved its tree", member.DossierID)
			}
		}
	}
	member := batch.Candidates[len(batch.Candidates)-1]
	op := domain.SideEffectOpID(bad, member.IntentRev, domain.ActionMerge, target)
	effect := func() domain.SideEffect {
		var se domain.SideEffect
		check(t, f.db.View(ctx, func(r store.Reader) error {
			se = unwrap(r.SideEffect(ctx, op))(t)
			return nil
		}))
		return se
	}
	equal(t, "bad merge stays held", effect().Reason, authorizationRequired)
	before := unwrap(f.svc.DossierView(ctx, bad))(t)
	equal(t, "before the target is confirmed", before.CurrentProbes[0].Result, domain.VerificationPass)
	unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{RunID: member.LeaseRunID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunSucceeded, BatchChecked: true}))(t)
	after := unwrap(f.svc.DossierView(ctx, bad))(t)
	equal(t, "bad merge stays held after good ones land", effect().Reason, authorizationRequired)
	equal(t, "failed check recorded", after.CurrentProbes[0].EvidenceSHA256, failed.SHA256)
	equal(t, "failed item owns the isolated output", slices.ContainsFunc(after.Artifacts, func(a domain.Artifact) bool {
		return a.SHA256 == failed.SHA256
	}), true)
	equal(t, "failed item owns no earlier output", slices.ContainsFunc(after.Artifacts, func(a domain.Artifact) bool {
		return a.SHA256 == discarded.SHA256
	}), false)
	rejection := after.HeldMergeBatches[len(after.HeldMergeBatches)-1].Rejection
	if !strings.Contains(rejection, "exit code 2 after 4s") || !strings.Contains(rejection, failed.CASRef) {
		t.Fatalf("batch rejection: %q", rejection)
	}
	equal(t, "failed item shown", slices.Equal(after.HeldMergeBatches[len(after.HeldMergeBatches)-1].Failed, []domain.ID{bad}), true)
}

func TestHeldMergeRechecksLegacyScopedQuestion(t *testing.T) {
	for _, tc := range []struct {
		name          string
		legacy, fails bool
	}{
		{name: "passes", legacy: true},
		{name: "fails", legacy: true, fails: true},
		{name: "current failures do not get the upgrade retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeldFixture(t)
			d, _, _ := f.item()
			old := *f.leaseVerifier().Run
			f.clock.at = f.clock.at.Add(time.Second)
			const target = "refs/heads/main"
			f.write(func(c command) {
				old.Role, old.EndedAt, old.Outcome = domain.RunMerge, &c.at, ptr(domain.RunSucceeded)
				check(t, c.tx.UpdateRun(c.ctx, old.LeaseEpoch, old, c.event(domain.EventRunCompleted, domain.EntityRun, old.ID, &d.ID)))
				scoped := domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: "go test ./old", Required: tc.legacy}
				manifest := merge.Batch{TargetRef: target, Candidates: []merge.Candidate{
					{DossierID: d.ID, LeaseRunID: old.ID, DeliverySHA256: d.Delivery.ArtifactSHA256, Checks: d.Intent.Acceptance},
				}}
				raw, err := json.Marshal(manifest)
				check(t, err)
				ev := c.event(domain.EventRunLeased, domain.EntityRun, old.ID, &d.ID)
				ev.Detail.Changes = []domain.FieldChange{{Field: domain.HeldMergeBatchField, After: raw}}
				check(t, c.tx.AppendEvent(c.ctx, ev))
				check(t, c.recordHeldBatchResult(old.ID, manifest, merge.BatchResult{Failed: []domain.ID{d.ID},
					Attempts: []merge.BatchAttempt{{Members: []domain.ID{d.ID}, Checks: []merge.BatchCheck{
						{Check: scoped, Result: domain.VerificationFail},
					}}}}))
				unwrap(c.completeHeldBatchCheck(d, old))(t)
			})
			_, original, _ := f.item()
			equal(t, "legacy question is open", original.State, domain.AskOpen)
			f.sweep()
			f.sweep()
			_, _, active := f.item()
			if !tc.legacy {
				equal(t, "current failure still waits for authorization", slices.Contains(active, domain.RunVerifier) || slices.Contains(active, domain.RunMerge), false)
				return
			}
			equal(t, "one verifier queued", slices.Equal(active, []domain.RunRole{domain.RunVerifier}), true)
			lease := f.leaseVerifier()
			equal(t, "checked by itself", lease.Run.Role, domain.RunVerifier)
			log := artifact(domain.ArtifactLog, "current check")
			probe := ProbeEvidence{DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1",
				EvidenceSHA256: log.SHA256, Result: domain.VerificationPass, TestedCommit: replayed, TestedTree: replayed, TargetCommit: "1111111111111111111111111111111111111111"}
			probes := []ProbeEvidence{probe}
			if tc.fails {
				probe.CheckID, probe.Result = domain.ScopedCheckID, domain.VerificationFail
				probes = append(probes, probe)
			}
			req := RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
				Artifacts: []domain.Artifact{log}, Probes: probes}
			unwrap(f.svc.RecordReceipt(t.Context(), f.node, req))(t)
			unwrap(f.svc.RecordReceipt(t.Context(), f.node, req))(t)
			f.sweep()
			f.sweep()
			_, ask, active := f.item()
			equal(t, "same question", ask.ID, original.ID)
			equal(t, "no human answer", ask.AnswerOption == nil && ask.AnswerVerdict == nil, true)
			if tc.fails {
				equal(t, "question remains open", ask.State, domain.AskOpen)
				equal(t, "current failure named", strings.Contains(ask.Question, "scoped-go-test") && strings.Contains(ask.Question, replayed), true)
				equal(t, "no second check or merge", slices.Contains(active, domain.RunVerifier) || slices.Contains(active, domain.RunMerge), false)
				return
			}
			f.goesOn(domain.AskWithdrawn)
			mergeLease := f.pullMerge(d.ID)
			granted := unwrap(f.svc.CheckSideEffect(t.Context(), f.node, CheckSideEffectRequest{
				OpID: f.op, DossierID: d.ID, RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch,
				LeaseNonce: mergeLease.LeaseNonce, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
				Publish: &MergeRefUpdate{RepoID: "repo-1", OldOID: "1111111111111111111111111111111111111111", NewOID: replayed, TreeOID: replayed},
			}))(t)
			equal(t, "merge is authorized by current proof", granted.Allowed, true)
			landed := unwrap(f.svc.RecordSideEffect(t.Context(), f.node, RecordSideEffectRequest{
				OpID: f.op, RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch, LeaseNonce: mergeLease.LeaseNonce,
				State: domain.SideEffectCommitted, ResultRef: replayed,
			}))(t)
			equal(t, "the checked commit lands", landed.ResultRef, replayed)
		})
	}
}
