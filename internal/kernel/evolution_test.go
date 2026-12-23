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
	for _, tc := range []struct {
		name string
		p    domain.Proposal
		want string
	}{
		{"draft awaits slot", domain.Proposal{State: domain.ProposalDraft}, "awaiting comparison slot"},
		{"awaiting approval", domain.Proposal{State: domain.ProposalAwaitingApproval}, "awaiting human approval"},
		{"promoted is not blocked", domain.Proposal{State: domain.ProposalPromoted}, ""},
		{"rejected is not blocked", domain.Proposal{State: domain.ProposalRejected}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			equal(t, "blocked_on", proposalBlocker(tc.p), tc.want)
		})
	}
}
