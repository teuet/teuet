package kernel

import (
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func TestProposalSubmissionFencesBeforeBootstrap(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
	run := domain.Run{
		ID: ids.NewID(), Role: domain.RunProposer, NodeID: "node", Runtime: "fake",
		LeaseEpoch: 2, LeaseExpiresAt: new(clock.at.Add(time.Minute)), StartedAt: clock.at,
		RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
	}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: svc.(*service), ctx: ctx, actor: l0, at: clock.at}
		return tx.InsertRun(ctx, run, c.event(domain.EventRunStarted, domain.EntityRun, run.ID, nil))
	}))
	node := domain.Principal{Kind: domain.PrincipalNode, ID: run.NodeID}
	wrongNode := domain.Principal{Kind: domain.PrincipalNode, ID: "other"}
	for _, tc := range []struct {
		name  string
		actor domain.Principal
		epoch int64
		id    *domain.ID
		want  error
	}{
		{"foreign node precedes stale epoch", wrongNode, 1, nil, ErrForbidden},
		{"zero epoch", node, 0, nil, ErrInvalid},
		{"stale epoch", node, 1, nil, ErrStaleEpoch},
		{"mismatched proposal attribution", node, 2, new(domain.ID("other")), ErrInvalid},
		{"authenticated forbidden mutation rolls back seed", node, 2, &run.ID, genome.ErrForbiddenZone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := SubmitProposalRequest{RunID: &run.ID, LeaseEpoch: tc.epoch}
			req.Draft.ProposerRunID = tc.id
			req.Draft.Diff.TargetFields = []string{"budget_caps"}
			_, err := svc.SubmitProposal(ctx, tc.actor, req)
			equal(t, "error class", errors.Is(err, tc.want), true)
		})
	}
	view := unwrap(svc.EvolutionView(ctx))(t)
	equal(t, "failed submissions left the ledger unseeded", len(view.PolicyVersions)+len(view.RouterTrajectory), 0)
	rows := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventForbiddenZoneBlocked}}))(t)
	equal(t, "only authenticated edit rejection was audited", len(rows), 1)
	equal(t, "authenticated proposer attribution", rows[0].Actor, actorFor(run))
}

func TestProposalBlockerHeadline(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	later := base.Add(time.Hour)
	expID := domain.ID("exp-1")
	canaryProp := func(id domain.ID, report *domain.CanaryReport) domain.Proposal {
		return domain.Proposal{ID: id, State: domain.ProposalCanary, Layer: domain.LayerPolicy, CanaryReport: report}
	}
	exps := []domain.Experiment{{ID: expID, ProposalID: "p-canary", WindowEndsAt: later.Add(time.Hour)}}
	cooldowns := []domain.LayerCooldown{{Layer: domain.LayerPolicy, Until: later.Add(time.Hour)}}
	for _, tc := range []struct {
		name       string
		p          domain.Proposal
		coldStart  bool
		cooldowns  []domain.LayerCooldown
		experiment []domain.Experiment
		want       string
	}{
		{"draft awaits replay", domain.Proposal{State: domain.ProposalDraft}, false, nil, nil, "awaiting replay"},
		{"shadowing awaits evidence", domain.Proposal{State: domain.ProposalShadowing}, false, nil, nil, "awaiting shadow evidence"},
		{"awaiting approval", domain.Proposal{State: domain.ProposalAwaitingApproval}, false, nil, nil, "awaiting human approval"},
		{"promoted is not blocked", domain.Proposal{State: domain.ProposalPromoted}, false, nil, nil, ""},
		{"rejected is not blocked", domain.Proposal{State: domain.ProposalRejected}, false, nil, nil, ""},
		{"canary during cold start", canaryProp("p-canary", nil), true, nil, exps, "router cold start in progress"},
		{"canary during layer cooldown", canaryProp("p-canary", nil), false, cooldowns, exps, "layer cooldown"},
		{"canary before experiment starts", canaryProp("p-canary", nil), false, nil, nil, "awaiting canary start"},
		{"canary gathering samples", canaryProp("p-canary", &domain.CanaryReport{InsufficientSample: true}), false, nil, exps, "canary gathering samples"},
		{"canary sufficient but never activated", canaryProp("p-canary",
			&domain.CanaryReport{Treatment: domain.ArmITTStats{ActivatedCount: 0}}), false, nil, exps, "candidate not yet activated"},
		{"canary window still open", canaryProp("p-canary",
			&domain.CanaryReport{Treatment: domain.ArmITTStats{ActivatedCount: 5}}), false, nil, exps, "canary window not elapsed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := proposalBlocker(tc.p, tc.coldStart, nil, tc.cooldowns, tc.experiment, later)
			equal(t, "blocked_on", got, tc.want)
		})
	}
}
