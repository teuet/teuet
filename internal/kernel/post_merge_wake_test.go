package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
)

// A check that failed twice after the merge wakes L2 first. Patch and redesign settle it with
// rework; every other end opens the owner's question.
func TestPostMergeFailureWakesL2BeforeTheQuestion(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for _, tc := range []struct {
		decision domain.CoordinatorAction // "" when no coordinator run reports a decision
		state    domain.DossierState
		asks     bool
	}{
		{domain.CoordPatch, domain.DossierRunning, false},
		{domain.CoordRedesign, domain.DossierRunning, false},
		{domain.CoordEscalateIntent, domain.DossierDelivered, true},
		{domain.CoordStop, domain.DossierParked, true},
		{"", domain.DossierDelivered, true},
	} {
		t.Run("decision "+string(tc.decision), func(t *testing.T) {
			ff, d, commit := postMergeFixture(t)
			ctx := t.Context()
			objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
			restart := func() {
				ff.svc = New(ff.db, ff.clock, ff.ids, Config{
					Broker: broker.New(ff.ids), Dispatch: ff.dispatch, Coord: coord.New(ff.ids), Inbox: inbox.New(ff.ids), CAS: objects,
				}, testSteer{ids: ff.ids}, nil)
			}
			restart()
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
				PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
			}))(t)
			fail := func(name string) {
				t.Helper()
				lease := ff.leasePublishedVerifier(oid)
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(lease, commit, postMergeFailureEvidence(t, objects, oid, name), domain.VerificationFail)))(t)
			}
			questions := func() (n int) {
				for _, ask := range unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) {
					equal(t, "kind of question", strings.HasPrefix(ask.RootCauseKey, domain.PostMergeRegressionAskPrefix), true)
					if ask.State == domain.AskOpen {
						n++
					}
				}
				return n
			}
			fail("first failure")
			fail("second failure")
			restart()
			check(t, ff.svc.Sweep(ctx))
			equal(t, "L2 comes first", ff.dossier(d.ID).WaitingOn, domain.WaitL2)
			equal(t, "no question yet", questions(), 0)

			for range coord.MaxWakesPerCause {
				ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
				unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
				check(t, ff.svc.Sweep(ctx))
				run := pullReviewFixtureRole(t, ff, domain.RunCoordinator).Run
				done := RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed}
				if tc.decision != "" {
					res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
						RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
						Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: ff.dossier(d.ID).Rev, Decision: tc.decision, Brief: "bob breaks the check"},
					}))(t)
					equal(t, "applied", res.Applied, true)
					done.Outcome = domain.RunSucceeded
				}
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, done))(t)
				if tc.decision != "" {
					break
				}
			}
			restart()
			check(t, ff.svc.Sweep(ctx))
			equal(t, "state", ff.dossier(d.ID).State, tc.state)
			equal(t, "the owner is asked", questions() == 1, tc.asks)
			if !tc.asks {
				// The rework survives the sweeps although the delivery has merged and its review cleared.
				checkPostMergeWorkerBrief(t, ff, oid)
				return
			}
			if tc.decision == domain.CoordStop {
				equal(t, "reason", ff.dossier(d.ID).ParkReason.Text, "bob breaks the check")
			}
			for _, ask := range unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) {
				unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: postMergeRerunOption}))(t)
			}
			fail("third")
			equal(t, "one wake per delivery", ff.dossier(d.ID).WaitingOn, domain.WaitHuman)
			equal(t, "asked again", questions(), 1)
		})
	}
}
