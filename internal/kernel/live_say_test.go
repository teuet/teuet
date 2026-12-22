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
