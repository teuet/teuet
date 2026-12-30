package kernel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// Routing preserves the delivery and lets a leased reviewer finish unless asked to stop.
func TestRoutingSteerKeepsTheDelivery(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	node := ff.node
	node.Runtimes = append(node.Runtimes, "other")
	put(&ff.db.tx.nodes, node.ID, node)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "other-pool", NodeID: node.ID, Runtime: "other", Models: []string{"other-mid"}, AllowedRepos: []domain.ID{"repo-1"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)

	reviewer := func() (queued, ended []domain.Run) {
		for _, run := range unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t) {
			if run.Role != domain.RunReviewer {
				continue
			}
			if run.EndedAt == nil {
				queued = append(queued, run)
			} else {
				ended = append(ended, run)
			}
		}
		return queued, ended
	}
	pull := func() domain.Run {
		t.Helper()
		lease := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, acceptancePull(node.ID, d, domain.RunReviewer)))(t)
		if !lease.Leased {
			t.Fatal("no review was leased")
		}
		return *lease.Run
	}
	leased := pull()
	equal(t, "first review runtime", leased.Runtime, "other")
	before, _ := reviewer()

	caps := []string{"not:other"}
	result := ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{RequiredCapabilities: &caps})
	equal(t, "reviewer continues", result.ContinuingRuns[0], leased.ID)
	// A second exclusion still forbids the leased reviewer and --now ends it.
	caps = append(caps, "not:unused")
	d = ff.dossier(d.ID)
	result = unwrap(ff.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &caps}, Now: true,
	}))(t)
	equal(t, "reviewer ended", result.EndedRuns[0], leased.ID)
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := ff.dossier(d.ID)
	equal(t, "intent revision kept", after.Intent.Rev, d.Intent.Rev)
	equal(t, "delivery kept", after.Delivery.ArtifactSHA256, commit.SHA256)
	equal(t, "state kept", after.State, d.State)
	equal(t, "routing stored", after.RequiredCapabilities[0], "not:other")
	queued, ended := reviewer()
	if len(queued) != 1 || queued[0].LeaseEpoch != 0 || queued[0].IntentRev != d.Intent.Rev {
		t.Fatalf("queued reviewers = %+v, want one replacement", queued)
	}
	if len(ended) != 1 || ended[0].ID != before[0].ID {
		t.Fatalf("cancelled reviewers = %+v, want the first", ended)
	}
	equal(t, "replacement runtime", pull().Runtime, "fake")

	// A contradiction is refused up front.
	bad := []string{"fake", "not:fake"}
	if _, err := ff.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &after.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &bad},
	}); err == nil {
		t.Fatal("contradicting routing accepted")
	}
}

// A raised tier keeps a leased worker and replaces an incompatible queued worker.
func TestRoutingSteerReplacesRunsBelowMinTier(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "strong-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-strong"}, AllowedRepos: []domain.ID{"repo-1"},
		ModelCapabilities: []domain.ModelCapability{{Name: "fake-strong", Tier: domain.TierStrong}},
		OK:                true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	queued := func(role domain.RunRole) (out []domain.Run) {
		for _, run := range unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t) {
			if run.Role == role && run.EndedAt == nil {
				out = append(out, run)
			}
		}
		return out
	}
	beforeRev := queued(domain.RunReviewer)
	if len(beforeRev) != 1 {
		t.Fatalf("queued reviewers = %+v, want one", beforeRev)
	}

	// Raising min_model_tier must leave the queued reviewer untouched (worker-only floor).
	result := ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{MinModelTier: ptr(domain.TierHigh)})
	equal(t, "outcome", result.Outcome, steer.Applied)
	afterRev := queued(domain.RunReviewer)
	if len(afterRev) != 1 || afterRev[0].ID != beforeRev[0].ID {
		t.Fatalf("queued reviewers = %+v, want original run %s", afterRev, beforeRev[0].ID)
	}

	// A queued shadow worker carries a binding while the foreground worker is leased.
	d = ff.dossier(d.ID)
	d.State = domain.DossierRunning
	put(&ff.db.tx.dossiers, d.ID, d)
	worker := beforeRev[0]
	worker.Role = domain.RunWorker
	worker.LowestEffort = true
	worker.LeaseEpoch, worker.NodeID, worker.Runtime, worker.ModelTier = 1, ff.node.ID, "fake", ptr(string(domain.TierMid))
	put(&ff.db.tx.runs, worker.ID, worker)

	pending := worker
	pending.ID, pending.LeaseEpoch, pending.NodeID = "queued-worker", 0, ""
	pending.ShadowProposalID = ptr(domain.ID("proposal"))
	put(&ff.db.tx.runs, pending.ID, pending)
	result = ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{MinModelTier: ptr(domain.TierStrong)})
	equal(t, "running worker continues", result.ContinuingRuns[0], worker.ID)
	equal(t, "queued worker ended", result.EndedRuns[0], pending.ID)
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := ff.dossier(d.ID)
	equal(t, "intent revision kept", after.Intent.Rev, d.Intent.Rev)
	equal(t, "delivery kept", after.Delivery.ArtifactSHA256, commit.SHA256)
	result = unwrap(ff.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &after.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: ptr([]string{"not:unused"})}, Now: true,
	}))(t)
	equal(t, "running worker ended", result.EndedRuns[0], worker.ID)
	now := queued(domain.RunWorker)
	now = slices.DeleteFunc(now, func(run domain.Run) bool { return run.Kind == domain.KindShadow })
	if len(now) != 1 || now[0].ID == worker.ID || now[0].LeaseEpoch != 0 {
		t.Fatalf("queued workers = %+v, want one replacement", now)
	}
	if !now[0].LowestEffort {
		t.Fatal("replacement lost the lowest-effort request")
	}
}

func TestGoalSteerFinishesRoundAndResumes(t *testing.T) {
	for _, now := range []bool{false, true} {
		t.Run(fmt.Sprint("now=", now), func(t *testing.T) {
			f := newRefusalFixture(t, "alice-1")
			run, _ := f.lease(t)
			d := f.item(t)
			run.SessionID = "alice-session"
			f.write(t, func(c command) error {
				ev := c.event(domain.EventRunQueued, domain.EntityRun, run.ID, run.DossierID)
				return c.tx.UpdateRun(c.ctx, run.LeaseEpoch, run, ev)
			})
			result := unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
				DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Now: now,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Write the revised report"}},
			}))(t)
			equal(t, "goal applies", result.Outcome, steer.Applied)
			if !now {
				equal(t, "leased worker continues", result.ContinuingRuns[0], run.ID)
				_, vendor := f.lease(t)
				equal(t, "new round waits", vendor, "")
			}
			actor := domain.Principal{ID: run.NodeID, Kind: domain.PrincipalNode}
			old := bundleReceipt(t, run, "old goal result")
			old.SessionID, old.ContextTokens = run.SessionID, ptr(int64(1000))
			_, err := f.svc.RecordReceipt(f.ctx, actor, old)
			if now {
				equal(t, "worker ended", result.EndedRuns[0], run.ID)
				equal(t, "old receipt fenced", errors.Is(err, ErrStaleEpoch), true)
				unwrap(f.svc.RecordReceipt(f.ctx, actor, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
					Outcome: domain.RunCancelled, SessionID: run.SessionID, Tokens: ptr(int64(5000)), ContextTokens: ptr(int64(1000))}))(t)
			} else {
				check(t, err)
			}
			revised := f.item(t)
			equal(t, "intent revision advances", revised.Intent.Rev, d.Intent.Rev+1)
			equal(t, "old delivery excluded", revised.Delivery == nil, true)
			next, _ := f.lease(t)
			equal(t, "previous worktree source", next.ResumeRunID, run.ID)
			equal(t, "same session", next.SessionID, run.SessionID)
			if !strings.Contains(next.ResumeBriefDelta, d.Intent.Goal) || !strings.Contains(next.ResumeBriefDelta, revised.Intent.Goal) {
				t.Fatalf("brief delta %q lacks both goals", next.ResumeBriefDelta)
			}
		})
	}
}

func TestSteerImmediateStops(t *testing.T) {
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer} {
		for _, stop := range []string{"refused", "auth", "park", "cancel", "goal"} {
			if role == domain.RunWorker && stop == "goal" {
				continue // covered by the finishing-round test
			}
			t.Run(string(role)+"/"+stop, func(t *testing.T) {
				f := newRefusalFixture(t, "alice-1", "bob-1")
				unwrap(f.svc.SetAutonomy(f.ctx, owner, domain.AutonomyPolicy{OtherVendorWaitMinutes: -1}))(t)
				run, _ := f.lease(t)
				if role == domain.RunReviewer {
					actor := domain.Principal{ID: run.NodeID, Kind: domain.PrincipalNode}
					unwrap(f.svc.RecordReceipt(f.ctx, actor, bundleReceipt(t, run, "alice result")))(t)
					run, _ = f.lease(t)
				}
				equal(t, "role", run.Role, role)
				d := f.item(t)
				switch stop {
				case "refused", "auth":
					f.fail(t, run, stop)
				case "goal":
					f.reviseGoal(t, "Review the revised report")
				default:
					req := steer.Request{DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerScope(stop)}
					if stop == "park" {
						req.Payload.Park = &domain.ParkReason{Text: "Wait for bob"}
					}
					unwrap(f.svc.ApplySteer(f.ctx, owner, req))(t)
				}
				f.write(t, func(c command) error {
					ended, err := c.tx.Run(c.ctx, run.ID)
					equal(t, "ended on the command clock", ended.EndedAt.Equal(c.at), true)
					return err
				})
			})
		}
	}
}

// A runtime counts as one from the node's declaration on, before its first check opens a pool.
func TestRouteNowEndsRunsBeforeTheRuntimeIsChecked(t *testing.T) {
	for _, checked := range []bool{false, true} {
		t.Run(fmt.Sprint("checked=", checked), func(t *testing.T) { testRouteNow(t, checked) })
	}
}

func testRouteNow(t *testing.T, checked bool) {
	f := newRefusalFixture(t, "alice-1")
	run, _ := f.lease(t)
	f.write(t, func(c command) error {
		node, err := c.tx.Node(c.ctx, run.NodeID)
		if err != nil {
			return err
		}
		rev := node.Rev
		node.Rev, node.Runtimes = rev+1, append(node.Runtimes, "codex")
		return c.tx.UpdateNode(c.ctx, rev, node, c.event(domain.EventNodeDeclarationChanged, domain.EntityNode, node.ID, nil))
	})
	if checked {
		actor := domain.Principal{ID: run.NodeID, Kind: domain.PrincipalNode}
		unwrap(f.svc.ReportProbe(f.ctx, actor, ReportProbeRequest{
			PoolID: "codex-pool", NodeID: run.NodeID, Runtime: "codex", Models: []string{"codex-mid"}, AllowedRepos: []domain.ID{"*"},
			OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
		}))(t)
	}
	route := func(now bool) steer.Result {
		t.Helper()
		d := f.item(t)
		return unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Now: now,
			Payload: domain.SteerPayload{RequiredCapabilities: &[]string{"codex"}},
		}))(t)
	}
	result := route(false)
	equal(t, "run continues", slices.Equal(result.ContinuingRuns, []domain.ID{run.ID}), true)
	equal(t, "notice names --now", strings.Contains(result.RunNotice, "--now"), true)
	result = route(true) // the same routing again
	equal(t, "run ended", slices.Equal(result.EndedRuns, []domain.ID{run.ID}), true)
	equal(t, "no notice after --now", result.RunNotice, "")
	equal(t, "nothing left to end", len(route(true).EndedRuns), 0)
}

func TestRouteNowPrintsNoNoticeForAllowedRuns(t *testing.T) {
	f := newRefusalFixture(t, "alice-1")
	run, _ := f.lease(t)
	d := f.item(t)
	result := unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Now: true,
		Payload: domain.SteerPayload{RequiredCapabilities: &[]string{"not:unused"}},
	}))(t)
	equal(t, "allowed run continues", slices.Equal(result.ContinuingRuns, []domain.ID{run.ID}), true)
	equal(t, "no notice with --now", result.RunNotice, "")
}

// Naming the tier again with --now ends the run that the first correction let finish.
func TestRouteNowRepeatsTheTierAlone(t *testing.T) {
	f := newRefusalFixture(t, "alice-1")
	run, _ := f.lease(t)
	route := func(now bool) steer.Result {
		t.Helper()
		d := f.item(t)
		return unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Now: now,
			Payload: domain.SteerPayload{MinModelTier: ptr(domain.TierStrong)},
		}))(t)
	}
	equal(t, "run continues", slices.Equal(route(false).ContinuingRuns, []domain.ID{run.ID}), true)
	equal(t, "run ended", slices.Equal(route(true).EndedRuns, []domain.ID{run.ID}), true)
}

func TestRouteWarnsWhenOnlyAnotherRuntimeHasRoom(t *testing.T) {
	f := newRefusalFixture(t, "alice-1", "bob-1")
	probe := func(runtime string, units int) {
		t.Helper()
		unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
			NodeID: f.node.ID, PoolID: domain.ID(runtime), Runtime: runtime, OK: true,
			Models: []string{"test-model"}, RemainingUnits: &units, CapacityUnits: ptr(10),
		}))(t)
	}
	route := func(entries ...string) string {
		t.Helper()
		d := f.item(t)
		res := unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{RequiredCapabilities: &entries},
		}))(t)
		equal(t, "edit applied", res.Outcome, steer.Applied)
		equal(t, "entries saved as requested", slices.Equal(slices.Sorted(slices.Values(f.item(t).RequiredCapabilities)), slices.Sorted(slices.Values(entries))), true)
		return strings.Join(res.RoutingWarnings, "\n")
	}

	probe("alice-1", 0)
	if got := route("alice-1", "not:test"); !strings.Contains(got, "alice-1 cannot take this item now") ||
		!strings.Contains(got, "bob-1 can") || !strings.Contains(got, "prefer:alice-1") {
		t.Fatalf("routing warnings = %q, want the blocked runtime, alternative, and soft form", got)
	}
	equal(t, "no warning for a preference", route("prefer:alice-1", "not:test"), "")
	equal(t, "no warning for an excluded alternative", route("alice-1", "not:test", "not:bob-1"), "")
	probe("alice-1", 5)
	equal(t, "no warning for an available pin", route("alice-1", "not:test"), "")
}
