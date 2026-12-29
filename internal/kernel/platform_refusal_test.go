package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// refusalFixture is one item and a node with the given pools, each named "<vendor>-<n>" and
// served by a runtime of its own.
type refusalFixture struct {
	l3HoldFixture
	id domain.ID
}

func newRefusalFixture(t *testing.T, pools ...string) refusalFixture {
	t.Helper()
	f := newL3HoldFixture(t)
	f.node = unwrap(f.svc.RegisterNode(f.ctx, owner, RegisterNodeRequest{
		ID: "node-2", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-2-token")), Runtimes: pools,
	}))(t)
	f.nodeActor = domain.Principal{ID: f.node.ID, Kind: domain.PrincipalNode}
	unwrap(f.svc.ReportProbe(f.ctx, domain.Principal{ID: "node", Kind: domain.PrincipalNode}, ReportProbeRequest{
		NodeID: "node", PoolID: "pool", Runtime: "test", Vendor: "alice", OK: true, Models: []string{"test-model"},
	}))(t)
	for _, name := range pools {
		vendor, _, _ := strings.Cut(name, "-")
		unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
			NodeID: f.node.ID, PoolID: domain.ID(name), Runtime: name, Vendor: vendor, OK: true, Models: []string{"test-model"},
		}))(t)
	}
	d := f.createDossier(t)
	check(t, f.svc.Sweep(f.ctx))
	return refusalFixture{f, d.ID}
}

func (f refusalFixture) item(t *testing.T) domain.Dossier {
	t.Helper()
	return unwrap(f.svc.Dossier(f.ctx, f.id))(t)
}

// lease returns the run either node gets and its vendor, or an empty vendor.
func (f refusalFixture) lease(t *testing.T) (domain.Run, string) {
	t.Helper()
	check(t, f.svc.Sweep(f.ctx))
	for _, node := range []domain.ID{f.node.ID, "node"} {
		pull := unwrap(f.svc.PullLease(f.ctx, domain.Principal{ID: node, Kind: domain.PrincipalNode}, PullLeaseRequest{NodeID: node}))(t)
		if pull.Leased {
			vendor, _, _ := strings.Cut(string(pull.Run.PoolID), "-")
			if vendor == "pool" {
				vendor = "alice"
			}
			return *pull.Run, vendor
		}
	}
	return domain.Run{}, ""
}

func (f refusalFixture) fail(t *testing.T, run domain.Run, class string) {
	t.Helper()
	unwrap(f.svc.RecordReceipt(f.ctx, domain.Principal{ID: run.NodeID, Kind: domain.PrincipalNode}, RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: class,
		ErrorMessage: "the platform stopped the run", SessionID: "session-" + string(run.ID),
	}))(t)
}

func (f refusalFixture) reviseGoal(t *testing.T, goal string) {
	t.Helper()
	d := f.item(t)
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: goal}},
	}))(t)
}

// checkFree checks that the refusals so far cost nothing and closed no pool.
func (f refusalFixture) checkFree(t *testing.T) {
	t.Helper()
	d := f.item(t)
	equal(t, "rework count", d.ReworkCount, 0)
	for _, a := range d.Attempts {
		if a.FailureClass == nil {
			continue
		}
		equal(t, "failure class", *a.FailureClass, domain.FailureEnvironment)
		equal(t, "counts against the budget", a.CountsAgainstBudget, false)
	}
	f.write(t, func(c command) error {
		pools, err := c.tx.Pools(c.ctx, nil)
		for _, p := range pools {
			equal(t, "circuit of "+string(p.ID), p.Circuit, domain.CircuitClosed)
		}
		return err
	})
}

func TestRefusedWorkGoesToAnotherVendorOnce(t *testing.T) {
	f := newRefusalFixture(t, "alice-1", "alice-2", "bob-1")
	// Two real environment failures: a refusal must not be the third that parks the item.
	for range 2 {
		run, _ := f.lease(t)
		f.fail(t, run, "environment")
	}
	refused, first := f.lease(t)
	f.fail(t, refused, "refused")
	f.checkFree(t)
	d := f.item(t)
	equal(t, "attempts", len(d.Attempts), 3)
	equal(t, "parked", d.State == domain.DossierParked, false)

	// The goal change replaces the queued run and brings the refused session as a hint.
	f.reviseGoal(t, "Ship the revised change")
	run, second := f.lease(t)
	if second == "" || second == first {
		t.Fatalf("after %s refused, the run went to %q", first, second)
	}
	equal(t, "session", run.SessionID, "")
	equal(t, "tier", *run.ModelTier, *refused.ModelTier)
}

// A third vendor could take the item all along: only the retry gives it to anybody again.
func TestSecondRefusalAsksThePerson(t *testing.T) {
	f := newRefusalFixture(t, "alice-1", "alice-2", "bob-1", "third-1")
	refuse := func() string {
		t.Helper()
		run, vendor := f.lease(t)
		if vendor == "" {
			t.Fatal("no run was leased")
		}
		f.fail(t, run, "refused")
		return vendor
	}
	asked := func() domain.Ask {
		t.Helper()
		if run, vendor := f.lease(t); vendor != "" {
			t.Fatalf("%s got the refused item: %+v", vendor, run)
		}
		f.write(t, func(c command) error {
			runs, err := c.tx.Runs(c.ctx, &f.id)
			for _, run := range runs {
				equal(t, "run "+string(run.ID)+" ended", run.EndedAt != nil, true)
			}
			return err
		})
		equal(t, "waiting on", f.item(t).WaitingOn, domain.WaitL3)
		ask := openAskFor(t, f.svc, f.ctx, f.id)
		equal(t, "root cause", ask.RootCauseKey, dispatch.RefusedAskKey(f.id, domain.RunWorker))
		equal(t, "options", strings.Join(ask.Options, ","), "retry,cancel")
		return ask
	}
	a, b := refuse(), refuse()
	if a == b {
		t.Fatalf("%s got the item twice", a)
	}
	ask := asked()
	equal(t, "addressee", ask.Addressee, owner.ID)
	for _, want := range []string{"worker", min(a, b) + ", " + max(a, b), "not changed"} {
		if !strings.Contains(ask.Question, want) {
			t.Fatalf("question %q does not name %q", ask.Question, want)
		}
	}
	f.checkFree(t)

	f.reviseGoal(t, "Ship the revised change")
	ask = asked() // a new goal lifts nothing

	// The same holds when the pools of both vendors are gone from the candidates.
	f.write(t, func(c command) error {
		pools, err := c.tx.Pools(c.ctx, nil)
		if err != nil {
			return err
		}
		pools = slices.DeleteFunc(pools, func(p domain.PoolSnapshot) bool { return p.Vendor == a || p.Vendor == b })
		equal(t, "pools left", len(pools) > 0, true)
		res, err := c.s.cfg.Dispatch.Enqueue(c.ctx, c.tx, dispatch.EnqueueRequest{
			DossierID: f.id, Role: domain.RunWorker, Pools: pools, Now: c.at,
		})
		equal(t, "queued without their pools", res.Queued, false)
		equal(t, "cause", res.Cause, dispatch.PlatformRefused)
		return err
	})

	l3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	unwrap(f.svc.IssueToken(f.ctx, owner, IssueTokenRequest{
		Principal: l3, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("alice-l3-token")),
	}))(t)
	if _, err := f.svc.AnswerAsk(f.ctx, l3, AskAnswer{AskID: ask.ID, Option: "retry", Reason: "again"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an L3 without a grant answered: %v", err)
	}
	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)
	if a, b := refuse(), refuse(); a == b { // the retry opens every vendor, once each
		t.Fatalf("%s got the item twice after the retry", a)
	}
	asked()
	f.checkFree(t)
}

// Without another vendor the first refusal asks.
func TestRefusalWithoutAnotherVendorAsks(t *testing.T) {
	f := newRefusalFixture(t, "alice-1")
	run, _ := f.lease(t)
	f.fail(t, run, "refused")
	ask := openAskFor(t, f.svc, f.ctx, f.id)
	checkItemQuestion(t, f.item(t), ask.Question, "The platform refused to run the worker for safety reasons")
	equal(t, "root cause", ask.RootCauseKey, dispatch.RefusedAskKey(f.id, domain.RunWorker))
	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)
	_, vendor := f.lease(t)
	equal(t, "vendor after the retry", vendor, "alice")
}

// A refused review leaves the worker's vendors alone, and the author's vendor is no way out
// while the autonomy policy keeps reviews away from it.
func TestRefusedReview(t *testing.T) {
	f := newRefusalFixture(t, "alice-1", "bob-1")
	unwrap(f.svc.SetAutonomy(f.ctx, owner, domain.AutonomyPolicy{OtherVendorWaitMinutes: -1}))(t)
	work, author := f.lease(t)
	unwrap(f.svc.RecordReceipt(f.ctx, domain.Principal{ID: work.NodeID, Kind: domain.PrincipalNode}, bundleReceipt(t, work, "result")))(t)
	review, reviewer := f.lease(t)
	equal(t, "role", review.Role, domain.RunReviewer)
	equal(t, "another vendor reviews", reviewer != author, true)
	f.fail(t, review, "refused")
	ask := openAskFor(t, f.svc, f.ctx, f.id)
	equal(t, "root cause", ask.RootCauseKey, dispatch.RefusedAskKey(f.id, domain.RunReviewer))
	f.checkFree(t)
	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)
	again, vendor := f.lease(t)
	if again.Role == domain.RunAuditor { // the audit of the delivery may come first
		again, vendor = f.lease(t)
	}
	equal(t, "role after the retry", again.Role, domain.RunReviewer)
	equal(t, "vendor after the retry", vendor, reviewer)
}
