package integration

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

const (
	verifiedMessage = "fixture-message"
	relayedQuote    = "Please reject the outdated delivery from /home/fixture/private"
)

func verifyFixtureRelay(_ context.Context, human domain.ID, msg, quote string, at time.Time) (bool, error) {
	return human == owner.ID && msg == verifiedMessage && quote == relayedQuote && !at.Before(fleetStart), nil
}

func TestM3HTTPMultiL3ConflictAndRelay(t *testing.T) {
	t.Parallel()
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{VerifyMessage: verifyFixtureRelay})
	g, _, _ := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("conflict-node", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "conflict-pool", 8, true, "", nil)

	const humanRaw, aRaw, bRaw = "m3-conflict-human", "m3-conflict-l3-a", "m3-conflict-l3-b"
	issueTeamToken(t, f.l0, owner, owner.ID, humanRaw, domain.TokenScope{})
	rawTokens := []string{aRaw, bRaw}
	for i, id := range []domain.ID{"l3-a", "l3-b"} {
		issueTeamToken(t, f.l0, domain.Principal{ID: id, Kind: domain.PrincipalL3}, owner.ID, rawTokens[i], domain.TokenScope{})
	}
	server := teamServer(t, api.Config{Service: f.l0, Clock: f.clock})
	human := teamClient(t, server, humanRaw)
	var clients [2]*api.Client
	var statuses [2]int
	for i, raw := range rawTokens {
		clients[i] = teamClient(t, server, raw, func(status int) { statuses[i] = status })
	}

	d := f.openDossier("Reconcile two L3 work plans", nil, nil, nil)
	equal(t, "initial dossier revision", d.Rev, 1)
	start := make(chan struct{})
	type submission struct {
		index  int
		result steer.Result
		err    error
	}
	out := make(chan submission, len(clients))
	requests := []steer.Request{approachSteer(d, "Stream records"), {
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPriority,
		Payload: domain.SteerPayload{Priority: new(2)},
	}}
	for _, c := range clients {
		view, err := c.DossierView(f.ctx(), d.ID)
		check(t, err)
		equal(t, "L3 observed dossier revision", view.Dossier.Rev, d.Rev)
	}
	for i, c := range clients {
		go func() {
			<-start
			result, err := c.ApplySteer(f.ctx(), requests[i])
			out <- submission{i, result, err}
		}()
	}
	close(start)
	won, lost := <-out, <-out
	if won.err != nil {
		won, lost = lost, won
	}
	check(t, won.err)
	expectError(t, lost.err, store.ErrConflict)
	equal(t, "CAS winner HTTP status", statuses[won.index], http.StatusOK)
	equal(t, "CAS loser HTTP status", statuses[lost.index], http.StatusConflict)
	equal(t, "CAS winner", won.result.Outcome, steer.Applied)
	equal(t, "CAS loser", lost.result.Outcome, steer.Stale)
	equal(t, "winning revision", won.result.CurrentRev, 2)
	if won.result.Steer == nil {
		t.Fatal("winning response omitted the applied steer")
	}
	if !slices.ContainsFunc(lost.result.Delta, func(row domain.AuditRow) bool {
		return row.DossierRev != nil && *row.DossierRev == 2 && row.EntityID == d.ID && slices.Contains(row.Detail.RelatedIDs, won.result.Steer.ID)
	}) {
		t.Fatalf("stale reply omitted the winning steer: %+v", lost.result)
	}
	retry := requests[lost.index]
	retry.BaseRev = &lost.result.CurrentRev
	rebased, err := clients[lost.index].ApplySteer(f.ctx(), retry)
	check(t, err)
	equal(t, "orthogonal rebase outcome", rebased.Outcome, steer.Applied)
	equal(t, "rebased revision", rebased.CurrentRev, 3)
	d = f.dossier(d.ID)
	equal(t, "applied approach", d.Approach, "Stream records")
	if d.Priority == nil {
		t.Fatal("orthogonal priority change missing")
	}
	equal(t, "applied priority", *d.Priority, 2)
	second, err := clients[1].ApplySteer(f.ctx(), approachSteer(d, "Buffer records"))
	check(t, err)
	equal(t, "supervisor update applied", second.Outcome, steer.Applied)

	run, d, _ := f.deliverThroughMerge(node.ID, f.dossier(d.ID), 0.05)
	edge := teamClient(t, server, "token-"+string(node.ID))
	fence := kernel.CheckSideEffectRequest{
		RunID: run.ID, DossierID: d.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: f.nonces[run.ID], IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main",
	}
	// The human must authorize the irreversible effect.
	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, fence.Action, fence.Target)
	ask, err := human.OpenAsk(f.ctx(), kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: "side_effect_authorization:" + string(opID),
		Question:     "Authorize publishing the reviewed records?", Options: []string{"approve", "deny"},
	})
	check(t, err)
	_, err = human.AnswerAsk(f.ctx(), kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
	check(t, err)
	allowed, err := edge.CheckSideEffect(f.ctx(), fence)
	check(t, err)
	if !allowed.Allowed {
		t.Fatalf("authorized effect is still fenced: %+v", allowed)
	}

	view, err := human.TeamView(f.ctx(), kernel.TeamFilter{DossierID: &d.ID})
	check(t, err)
	equal(t, "team steer count", len(view.Steers.Items), 3)

	delivery := f.dossier(d.ID)
	req := relayedRejection(delivery, "conflict-drill-relay")
	req.SourceMsgID = "unverified-message"
	_, err = clients[0].RecordVerdict(f.ctx(), req)
	expectError(t, err, kernel.ErrForbidden)
	req.SourceMsgID = verifiedMessage
	verdict, err := clients[0].RecordVerdict(f.ctx(), req)
	check(t, err)
	equal(t, "relayed rejection takes effect", f.dossier(delivery.ID).State, domain.DossierRunning)
	_, err = clients[1].DenyVerdict(f.ctx(), kernel.DenyVerdictRequest{VerdictID: verdict.ID})
	expectError(t, err, kernel.ErrForbidden)
	denied, err := human.DenyVerdict(f.ctx(), kernel.DenyVerdictRequest{VerdictID: verdict.ID, Reason: "The message referred to a separate delivery"})
	check(t, err)
	if denied.DeniedAt == nil {
		t.Fatal("denial timestamp missing")
	}
	equal(t, "denial restores delivery", f.dossier(delivery.ID).State, domain.DossierDelivered)
	audit := pairedEvents(t, f.db)
	equal(t, "provenance rejection is durable", countEvents(audit, domain.EventVerdictRejectedProvenance, ""), 1)
	equal(t, "verified verdict recorded once", countEvents(audit, domain.EventVerdictRecorded, verdict.ID), 1)
	equal(t, "denial is durable", countEvents(audit, domain.EventVerdictDenied, verdict.ID), 1)
}

func approachSteer(d domain.Dossier, approach string) steer.Request {
	return steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: &approach},
	}
}

func relayedRejection(d domain.Dossier, key string) kernel.VerdictRequest {
	return kernel.VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
		Decision: domain.DecisionReject, Provenance: domain.VerdictHumanRelayed, OnBehalfOf: &owner.ID,
		SourceMsgID: verifiedMessage, Quote: relayedQuote, Reason: "The delivery is outdated", IdempotencyKey: key,
	}
}
