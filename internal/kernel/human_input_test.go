package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

func (f *fixture) run(id domain.ID) domain.Run {
	f.t.Helper()
	return unwrap(f.db.tx.Run(f.t.Context(), id))(f.t)
}

func TestCorrectionInvalidatesOnlyAffectedRuns(t *testing.T) {
	f := newFixture(t)
	d, other := f.create(), f.create()
	affected := f.start(d, domain.RunWorker)
	unaffected := f.start(f.dossier(d.ID), domain.RunReviewer)
	parallel := f.start(other, domain.RunWorker)

	f.steer(f.dossier(d.ID), domain.SteerApproach, domain.SteerPayload{Approach: ptr("use the v2 API"), Invalidates: []domain.ID{affected.ID}})

	if f.run(affected.ID).EndedAt == nil || f.run(affected.ID).LeaseEpoch != affected.LeaseEpoch+1 {
		t.Fatal("the affected run must be revoked with its lease epoch bumped (K6)")
	}
	equal(t, "unaffected run of the same dossier", f.run(unaffected.ID).EndedAt == nil, true)
	equal(t, "parallel dossier's run", f.run(parallel.ID).EndedAt == nil, true)

	// K6: the revoked run's late receipt and a steer on a stale base are both rejected.
	late := bundleReceipt(t, affected, "late")
	if _, err := f.svc.RecordReceipt(t.Context(), actorFor(affected), late); err == nil {
		t.Fatal("a stale-epoch receipt must be rejected")
	}
	res := unwrap(f.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("stale")},
	}))(t)
	equal(t, "stale base outcome", res.Outcome, steer.Stale)

	// A correction cannot name a run that is not active on the dossier.
	rev := f.dossier(d.ID).Rev
	_, err := f.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("again"), Invalidates: []domain.ID{parallel.ID}},
	})
	if err == nil {
		t.Fatal("invalidating another dossier's run must be rejected")
	}
}

func TestExplicitStopHonoredOptionalContextDoesNotAuthorize(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	run := f.start(d, domain.RunWorker)
	d = f.dossier(d.ID)

	// Optional context is recorded and changes nothing: no run revoked, no state change, no release.
	note := "FYI: the reviewer prefers short names"
	unwrap(f.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: &note},
	}))(t)
	equal(t, "context leaves the run active", f.run(run.ID).EndedAt == nil, true)
	equal(t, "context leaves the state", f.dossier(d.ID).State, d.State)

	// An explicit stop is honored.
	f.steer(f.dossier(d.ID), domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "human said stop"}})
	equal(t, "stop parks the dossier", f.dossier(d.ID).State, domain.DossierParked)
	equal(t, "stop revokes the run", f.run(run.ID).EndedAt != nil, true)
}

func TestEscalationRequiresUniquelyHumanAndHeldEffect(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := ff.create()
	put(&ff.db.tx.sideEffects, "op-held", domain.SideEffect{
		OpID: "op-held", DossierID: d.ID, Action: domain.ActionMerge, State: domain.SideEffectFenceRejected,
		Reason: authorizationRequired, HeldPredicate: "key decision accepted", RequestedAt: ff.clock.at,
	})
	ask := func(key, uniquelyHuman string) (domain.Ask, error) {
		return ff.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{d.ID}, RootCauseKey: key,
			Question: "Ship v1 or wait for v2?", Options: []string{"ship v1", "wait for v2"}, UniquelyHuman: uniquelyHuman,
		})
	}
	if _, err := ask(domain.AboutHumanContext.Key("op-held"), " "); err == nil {
		t.Fatal("an escalation without uniquely_human must be rejected")
	}
	if _, err := ask(domain.AboutHumanContext.Key("op-unknown"), "customer contract date"); err == nil {
		t.Fatal("an escalation must answer a policy Hold")
	}
	got, err := ask(domain.AboutHumanContext.Key("op-held"), "the customer's contract date")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "recorded uniquely_human", got.UniquelyHuman, "the customer's contract date")
	stored := unwrap(ff.db.tx.Ask(ctx, got.ID))(t)
	equal(t, "persisted uniquely_human", stored.UniquelyHuman, got.UniquelyHuman)
	equal(t, "an ordinary ask needs no uniquely_human", unwrapErr(ask("other-key", "")), nil)
}

func unwrapErr(_ domain.Ask, err error) error { return err }
