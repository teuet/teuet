package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

func TestDecisionsValidationRedactionAndCrossMemberUpstreamArtifact(t *testing.T) {
	f := newFixture(t)
	f.svc.(*service).steering = steer.New(f.ids)
	ctx := t.Context()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}

	// Alice owns upstream item U; Bob owns downstream item D depending on U; unrelated item X.
	u := f.deliver(unwrap(f.svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: f.kr.ID, Owner: alice.ID,
		Intent: domain.IntentDraft{Title: "Upstream by alice", Goal: "Deliver spec"},
	}))(t))
	d := unwrap(f.svc.CreateDossier(ctx, bob, domain.DossierDraft{
		KRID: f.kr.ID, Owner: bob.ID, DependsOn: []domain.ID{u.ID},
		Intent: domain.IntentDraft{Title: "Downstream by bob", Goal: "Use spec"},
	}))(t)
	unrelated := f.deliver(unwrap(f.svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: f.kr.ID, Owner: alice.ID,
		Intent: domain.IntentDraft{Title: "Unrelated", Goal: "Other"},
	}))(t))

	// Node with active lease on Bob's downstream item D can read Alice's upstream artifact, not unrelated.
	f.svc.(*service).cfg.CAS = teamCAS{body: []byte("upstream bundle")}
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	run := f.start(d, domain.RunWorker)
	run.LeaseExpiresAt = ptr(f.clock.at.Add(time.Minute))
	f.db.tx.runs[run.ID] = run

	got, err := f.svc.NodeArtifact(ctx, node, u.Delivery.ArtifactSHA256)
	if err != nil || string(got) != "upstream bundle" {
		t.Fatalf("NodeArtifact(direct upstream) = %q, %v; want upstream bundle", got, err)
	}
	if _, err := f.svc.NodeArtifact(ctx, node, unrelated.Delivery.ArtifactSHA256); !errors.Is(err, ErrForbidden) {
		t.Fatalf("NodeArtifact(unrelated) err = %v, want ErrForbidden", err)
	}

	// Record a decision containing a secret on U, then verify Decisions redacts it.
	secretNote := "Use token ghp_123456789012345678901234567890123456 for staging"
	res1 := unwrap(f.svc.ApplySteer(ctx, alice, steer.Request{
		DossierID: u.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly,
		Payload: domain.SteerPayload{Note: &secretNote, Decision: true},
	}))(t)
	decs := unwrap(f.svc.Decisions(ctx, &f.kr.ID))(t)
	if len(decs) != 1 || decs[0].ID != res1.Steer.ID {
		t.Fatalf("Decisions = %+v, want 1 decision", decs)
	}
	if strings.Contains(decs[0].Text, "ghp_123456789012345678901234567890123456") {
		t.Fatalf("Decisions did not redact secret: %q", decs[0].Text)
	}

	// Replace the decision from another item (D by bob).
	repNote := "Use OIDC instead of static token"
	res2 := unwrap(f.svc.ApplySteer(ctx, bob, steer.Request{
		DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly,
		Payload: domain.SteerPayload{Note: &repNote, Decision: true, Replaces: &res1.Steer.ID},
	}))(t)
	decs = unwrap(f.svc.Decisions(ctx, nil))(t)
	if len(decs) != 1 || decs[0].ID != res2.Steer.ID || decs[0].Text != repNote || decs[0].Author.ID != "bob" {
		t.Fatalf("Decisions after replace = %+v, want only %s", decs, res2.Steer.ID)
	}

	// Validation errors: unknown replaced ID, non-info scope.
	missing := domain.ID("steer-missing")
	if _, err := f.svc.ApplySteer(ctx, bob, steer.Request{
		DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly,
		Payload: domain.SteerPayload{Note: &repNote, Decision: true, Replaces: &missing},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown replaces err = %v, want ErrInvalid", err)
	}
	if _, err := f.svc.ApplySteer(ctx, bob, steer.Request{
		DossierID: d.ID, Scope: domain.SteerPriority, Kind: domain.SteerStateMutating, BaseRev: &d.Rev,
		Payload: domain.SteerPayload{Decision: true},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("non-info decision err = %v, want ErrInvalid", err)
	}
}

// A live message is typed into the running session, so a decision cannot be one: it would reach the
// model beside the reference.
func TestDecisionIsNeverLive(t *testing.T) {
	ctx := t.Context()
	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 3, 0, 0, 0, 0, time.UTC))
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Title: "API", Goal: "Build API"},
	}))(t)
	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	say := func(text string, decision, live bool) error {
		_, err := svc.ApplySteer(ctx, owner, steer.Request{
			DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: live,
			Payload: domain.SteerPayload{Note: &text, Decision: decision},
		})
		return err
	}
	if err := say("Use JSON", true, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a live decision = %v, want ErrInvalid", err)
	}
	check(t, say("Use JSON", true, false))
	check(t, say("Mind the tests", false, true))
	handed := unwrap(svc.LiveMessages(ctx, nodeActor, LiveMessagesRequest{NodeID: node.ID, RunIDs: []domain.ID{pull.Run.ID}}))(t)
	if msgs := handed.Messages[pull.Run.ID]; len(msgs) != 1 || *msgs[0].Payload.Note != "Mind the tests" {
		t.Fatalf("live messages = %+v, want the note only", msgs)
	}
}
