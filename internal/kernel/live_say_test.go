package kernel

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestLiveMessagesReportsEndedRuns(t *testing.T) {
	ctx := t.Context()
	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC))
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the feature"},
	}))(t)
	check(t, svc.Sweep(ctx))
	first := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "first lease", first.Leased, true)
	req := LiveMessagesRequest{NodeID: node.ID, RunIDs: []domain.ID{first.Run.ID}}
	active := unwrap(svc.LiveMessages(ctx, nodeActor, req))(t)
	wire := unwrap(json.Marshal(active))(t)
	if len(active.EndedRunIDs) != 0 || strings.Contains(string(wire), "ended_run_ids") {
		t.Fatalf("live-only response = %s, want ended run IDs omitted", wire)
	}

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("Take a different approach")},
	}))(t)
	check(t, svc.Sweep(ctx))
	next := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "next lease", next.Leased, true)
	req.RunIDs = append(req.RunIDs, next.Run.ID, "missing")
	ended := unwrap(svc.LiveMessages(ctx, nodeActor, req))(t)
	if !slices.Equal(ended.EndedRunIDs, []domain.ID{first.Run.ID}) {
		t.Fatalf("ended run IDs = %v, want [%s]", ended.EndedRunIDs, first.Run.ID)
	}
	bob := domain.Principal{Kind: domain.PrincipalNode, ID: "bob"}
	req.NodeID = bob.ID
	other := unwrap(svc.LiveMessages(ctx, bob, req))(t)
	equal(t, "ended runs visible to another node", len(other.EndedRunIDs), 0)
}

// TestSayRecordsLiveSteerAndHandsItToNode covers SPEC §2.7: `teuet say` (ApplySteer with Live set) records an append-only info
// steer targeted at the dossier's active worker run, attributed and audited exactly like
// any other info steer, and idempotent under the same action-token replay rule; L0 then
// hands it to the node on LiveMessages and records delivered_at once the node
// acknowledges it, never handing it out again afterward.
func TestSayRecordsLiveSteerAndHandsItToNode(t *testing.T) {
	ctx := context.Background()
	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC))

	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the feature"}}
	d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "worker lease", pull.Leased, true)
	run := *pull.Run

	const note = "focus on the edge case the ticket missed"
	result := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr(note)}, ActionToken: "say-1",
	}))(t)
	equal(t, "say outcome", result.Outcome, steer.Applied)
	if result.Steer == nil || !result.Steer.Live {
		t.Fatalf("expected a live steer, got %+v", result.Steer)
	}
	if result.Steer.TargetRunID == nil || *result.Steer.TargetRunID != run.ID {
		t.Fatalf("expected the say to auto-target the active worker run %q, got %+v", run.ID, result.Steer.TargetRunID)
	}
	if result.Steer.Author != owner {
		t.Fatalf("say must be attributed to its author, got %+v", result.Steer.Author)
	}

	// Replaying the same action token returns the original result rather than recording
	// a second steer (SPEC §11.2 idempotent action tokens).
	replay := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr(note)}, ActionToken: "say-1",
	}))(t)
	equal(t, "replay returns the same steer id", replay.Steer.ID, result.Steer.ID)

	// L0 hands the node its active lease's pending message.
	handed := unwrap(svc.LiveMessages(ctx, nodeActor, LiveMessagesRequest{NodeID: node.ID, RunIDs: []domain.ID{run.ID}}))(t)
	msgs := handed.Messages[run.ID]
	if len(msgs) != 1 || msgs[0].ID != result.Steer.ID || msgs[0].Payload.Note == nil || *msgs[0].Payload.Note != note {
		t.Fatalf("LiveMessages = %+v, want the one say note for run %q", handed.Messages, run.ID)
	}

	// The node acknowledges delivery; L0 records it and never hands it out again.
	unwrap(svc.LiveMessages(ctx, nodeActor, LiveMessagesRequest{NodeID: node.ID, Ack: []domain.ID{msgs[0].ID}}))(t)
	again := unwrap(svc.LiveMessages(ctx, nodeActor, LiveMessagesRequest{NodeID: node.ID, RunIDs: []domain.ID{run.ID}}))(t)
	if len(again.Messages[run.ID]) != 0 {
		t.Fatalf("delivered message handed out again: %+v", again.Messages[run.ID])
	}
}

// TestLiveMessageFallsBackToNextBriefWhenUnsupported covers requirement 3's fallback: a
// live say with no runtime to deliver to (nothing acknowledges it) is kept and becomes
// part of the dossier's next run brief rather than being lost, and is then recorded
// delivered so it does not appear a second time.
func TestLiveMessageFallsBackToNextBriefWhenUnsupported(t *testing.T) {
	ctx := context.Background()
	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 2, 0, 0, 0, 0, time.UTC))

	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the feature"}}
	d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "worker lease", pull.Leased, true)
	staleRun := *pull.Run

	const note = "the staging flag is now on by default"
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr(note)},
	}))(t)

	// Nothing ever delivers it live: an unrelated approach correction revokes the
	// active worker run and re-enqueues the dossier, exactly as it would if the message
	// simply never reached a running adapter (no CapabilityInject, or the run ended first).
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("Take a different approach")},
	}))(t)

	check(t, svc.Sweep(ctx))
	next := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "a fresh run is leased", next.Leased, true)
	if next.Run.ID == staleRun.ID {
		t.Fatalf("expected a fresh run, not the one revoked by the approach correction")
	}
	if !strings.Contains(next.Brief, note) {
		t.Fatalf("next run's brief missing the undelivered say note; got %q", next.Brief)
	}

	// Folding it into the brief delivers it: it never appears pending again.
	handed := unwrap(svc.LiveMessages(ctx, nodeActor, LiveMessagesRequest{NodeID: node.ID, RunIDs: []domain.ID{next.Run.ID}}))(t)
	if len(handed.Messages[next.Run.ID]) != 0 {
		t.Fatalf("say note still pending after it was folded into the brief: %+v", handed.Messages)
	}
}

func TestLiveMessagesStayWithTheLeasedNode(t *testing.T) {
	ctx := t.Context()
	svc, db, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC))
	other := domain.Principal{Kind: domain.PrincipalNode, ID: "other-node"}
	unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: other.ID, Owner: owner.ID, Runtimes: []string{"test"},
		TokenHash: domain.SHA256Hex([]byte(other.ID)),
	}))(t)
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the feature"},
	}))(t)
	check(t, svc.Sweep(ctx))
	lease := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "worker leased", lease.Leased, true)
	say := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
		Payload: domain.SteerPayload{Note: ptr("Check the rollout window")},
	}))(t)
	runIDs := []domain.ID{lease.Run.ID}
	ack := []domain.ID{say.Steer.ID}
	poll := func(actor domain.Principal, ack []domain.ID) int {
		t.Helper()
		result := unwrap(svc.LiveMessages(ctx, actor, LiveMessagesRequest{
			NodeID: actor.ID, RunIDs: runIDs, Ack: ack,
		}))(t)
		return len(result.Messages[lease.Run.ID])
	}
	equal(t, "lease holder sees the note", poll(nodeActor, nil), 1)
	if poll(other, nil) != 0 {
		t.Error("another node received the note")
	}
	poll(other, ack)
	if poll(nodeActor, nil) != 1 {
		t.Error("another node acknowledged the note")
	}

	svc.(*service).clock.(*manualClock).at = *lease.Run.LeaseExpiresAt
	if poll(nodeActor, nil) != 0 {
		t.Error("an expired lease received the note")
	}
	check(t, svc.Sweep(ctx))
	check(t, db.View(ctx, func(r store.Reader) error {
		run := unwrap(r.Run(ctx, lease.Run.ID))(t)
		if run.EndedAt == nil {
			t.Fatal("the expired lease should have ended")
		}
		return nil
	}))
	unwrap(svc.LiveMessages(ctx, nodeActor, LiveMessagesRequest{NodeID: node.ID, Ack: ack}))(t)
	check(t, db.View(ctx, func(r store.Reader) error {
		pending := unwrap(r.PendingLiveMessages(ctx, d.ID))(t)
		equal(t, "lease holder can acknowledge an injection after the run ends", len(pending), 0)
		return nil
	}))
}

func TestReviewerOnlySayWaitsForReviewer(t *testing.T) {
	for _, timing := range []string{"before worker lease", "after worker lease", "after delivery"} {
		t.Run(timing, func(t *testing.T) {
			ctx := t.Context()
			svc, db, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC))
			d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
				KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{
					Goal: "Ship the feature", Acceptance: []domain.Check{{ID: "review", Kind: domain.CheckReview, Spec: "Review the delivery", Required: true}},
				},
			}))(t)
			check(t, svc.Sweep(ctx))
			pull := func(role domain.RunRole) PullLeaseResult {
				t.Helper()
				lease := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, role)))(t)
				equal(t, "leased", lease.Leased, true)
				equal(t, "role", lease.Run.Role, role)
				return lease
			}
			var worker PullLeaseResult
			if timing == "after worker lease" {
				worker = pull(domain.RunWorker)
			}
			deliver := func() {
				t.Helper()
				unwrap(svc.RecordReceipt(ctx, actorFor(*worker.Run), bundleReceipt(t, *worker.Run, "feature bundle")))(t)
				d = unwrap(svc.Dossier(ctx, d.ID))(t)
			}
			if timing == "after delivery" {
				worker = pull(domain.RunWorker)
				deliver()
			}
			const note = "For the reviewer, check the boundary condition."
			say := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
				DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
				Payload: domain.SteerPayload{Note: ptr(note)},
			}))(t)
			if timing == "before worker lease" {
				worker = pull(domain.RunWorker)
			}
			if strings.Contains(worker.Brief, note) {
				t.Error("worker brief contains the reviewer note")
			}
			req := LiveMessagesRequest{NodeID: node.ID, RunIDs: []domain.ID{worker.Run.ID}}
			if result := unwrap(svc.LiveMessages(ctx, nodeActor, req))(t); len(result.Messages[worker.Run.ID]) != 0 {
				t.Error("worker live poll returned the reviewer note")
			}
			req.Ack = []domain.ID{say.Steer.ID}
			unwrap(svc.LiveMessages(ctx, nodeActor, req))(t)
			check(t, db.View(ctx, func(r store.Reader) error {
				pending := unwrap(r.PendingLiveMessages(ctx, d.ID))(t)
				if len(pending) != 1 || pending[0].ID != say.Steer.ID {
					t.Error("reviewer note should still be pending")
				}
				return nil
			}))

			if timing != "after delivery" {
				deliver()
			}
			unread := unwrap(svc.DossierView(ctx, d.ID))(t).NotesAfterDelivery
			if len(unread) != 1 || unread[0].ID != say.Steer.ID {
				t.Errorf("messages the delivery did not take into account = %+v, want the unread note", unread)
			}
			reviewer := pull(domain.RunReviewer)
			if !strings.Contains(reviewer.Brief, note) {
				t.Error("reviewer brief is missing the note")
			}
		})
	}
}

func TestSayKeepsDelivery(t *testing.T) {
	ctx := t.Context()
	svc, db, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC))
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{
			Goal: "Ship the feature", Acceptance: []domain.Check{
				{ID: "review", Kind: domain.CheckReview, Spec: "Review the delivery", Required: true},
				{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true},
			},
		},
	}))(t)
	check(t, svc.Sweep(ctx))
	worker := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunWorker)))(t)
	equal(t, "worker leased", worker.Leased, true)
	unwrap(svc.RecordReceipt(ctx, actorFor(*worker.Run), bundleReceipt(t, *worker.Run, "feature bundle")))(t)
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	before := d
	equal(t, "original delivery", before.State, domain.DossierDelivered)

	verifier := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunVerifier)))(t)
	equal(t, "verifier leased", verifier.Leased, true)
	evidence := probeReceipt(*verifier.Run, d, domain.VerificationPass)
	evidence.Probes[0].CheckID = "probe"
	unwrap(svc.RecordReceipt(ctx, nodeActor, evidence))(t)
	reviewer := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunReviewer)))(t)
	equal(t, "reviewer leased", reviewer.Leased, true)
	const note = "The rollout starts Monday"
	req := steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr(note)},
	}
	kept := unwrap(svc.ApplySteer(ctx, owner, req))(t)
	after := unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "delivery after say", after.State, domain.DossierDelivered)
	equal(t, "original delivery stays", *after.Delivery, *before.Delivery)
	equal(t, "no worker targeted", kept.Steer.TargetRunID == nil, true)
	run := func(id domain.ID) domain.Run {
		for _, r := range runsFor(t, db, d.ID) {
			if r.ID == id {
				return r
			}
		}
		t.Fatalf("run %s missing", id)
		return domain.Run{}
	}
	active := run(reviewer.Run.ID)
	equal(t, "review keeps its lease", active.LeaseEpoch, reviewer.Run.LeaseEpoch)
	equal(t, "review stays active", active.EndedAt == nil, true)

	bob := domain.Principal{Kind: domain.PrincipalHuman, ID: "bob"}
	const remark = "Will this affect Tuesday too?"
	req.Payload = domain.SteerPayload{Note: ptr(remark), Rework: true}
	kept = unwrap(svc.ApplySteer(ctx, bob, req))(t)
	equal(t, "other member's words remain a remark", kept.Steer.Payload.Remark, true)
	equal(t, "remark cannot take back a delivery", kept.DeliveryTakenBack, false)
	view := unwrap(svc.DossierView(ctx, d.ID))(t)
	equal(t, "both notes visible for confirmation", len(view.NotesAfterDelivery), 2)
	equal(t, "late owner note", *view.NotesAfterDelivery[0].Payload.Note, note)
	equal(t, "late remark", *view.NotesAfterDelivery[1].Payload.Note, remark)

	const rework = "Move the rollout to Tuesday"
	req.Payload.Note = ptr(rework)
	req.ActionToken = "rework-once"
	supervisor := domain.Principal{Kind: domain.PrincipalL3, ID: owner.ID}
	takenBack := unwrap(svc.ApplySteer(ctx, supervisor, req))(t)
	equal(t, "explicit rework reports withdrawal", takenBack.DeliveryTakenBack, true)
	equal(t, "delivery returned to work", unwrap(svc.Dossier(ctx, d.ID))(t).State, domain.DossierRunning)
	equal(t, "review lease ended", run(reviewer.Run.ID).EndedAt == nil, false)
	replay := unwrap(svc.ApplySteer(ctx, supervisor, req))(t)
	equal(t, "retry reports same withdrawal", replay.DeliveryTakenBack, true)
	equal(t, "retry does not append a message", replay.Steer.ID, takenBack.Steer.ID)
	next := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunWorker)))(t)
	equal(t, "worker resumed", next.Leased, true)
	if !strings.Contains(next.Brief, note) || !strings.Contains(next.Brief, rework) || strings.Contains(next.Brief, remark) {
		t.Fatalf("worker brief did not preserve the owner messages and isolate the remark: %q", next.Brief)
	}
}
