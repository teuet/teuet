package integration

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestM2RouterBanditAndRegression(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	d := f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Exercise a routing bucket"}, ComplexityTier: new(domain.ComplexityM),
		TaskType: "patch", Tags: []string{"service"},
	})
	score := func(run int) []genome.ScoredArm {
		t.Helper()
		var arms []genome.ScoredArm
		f.view(func(r store.Reader) (err error) {
			arms, err = f.genome.ScoreArms(f.ctx(), r, genome.ScoreRequest{
				Dossier: d, Role: domain.RunWorker, RunID: domain.ID(fmt.Sprint("run-", run)), Now: f.clock.Now(),
				Candidates: []genome.ArmCandidate{
					{Runtime: m1Runtime, Model: "mid", Tier: domain.TierMid},
					{Runtime: auditRuntime, Model: "mid", Tier: domain.TierMid},
				},
			})
			return err
		})
		equal(t, "scored arm count", len(arms), 2)
		return arms
	}
	observe := func(pass bool, runtime string) (domain.GenomeVersion, bool) {
		t.Helper()
		before := f.activeGenome(domain.TrackRouterState)
		run := f.insertRun(domain.Run{
			DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker, Runtime: runtime,
			NodeID: "worker-node", LeaseEpoch: 1, Model: new("mid"), ModelTier: new(string(domain.TierMid)),
			RouterStateVer: before.Label, PolicyPackVer: d.PolicyPackVer,
		})
		req := kernel.RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed,
			Cost: new(1.0), CostBasis: new(domain.BasisMeasured)}
		if pass {
			req.Outcome = domain.RunSucceeded
		}
		_, err := f.l0.RecordReceipt(f.ctx(), nodePrincipal(run.NodeID), req)
		check(t, err)
		after := f.activeGenome(domain.TrackRouterState)
		return after, before.Version != after.Version
	}
	seed := f.activeGenome(domain.TrackRouterState)
	_, applied := observe(true, m1Runtime)
	equal(t, "cold start does not apply", applied, false)
	equal(t, "seed stays active", f.activeGenome(domain.TrackRouterState).Label, seed.Label)
	equal(t, "cold bucket uses the static router", score(1)[0].StaticUsed, true)

	f.advance(genome.ShadowColdStartWindow)
	on := true
	_, err := f.l0.SetAutonomy(f.ctx(), owner, domain.AutonomyPolicy{LearnedRouting: &on})
	check(t, err)
	var parent domain.GenomeVersion
	// The first observation was accumulated in shadow during cold start.
	for i := 1; i < genome.MinRunsForAutoRouting; i++ {
		f.advance(time.Hour)
		var online bool
		parent, online = observe(i%4 != 0, m1Runtime)
		equal(t, "online update applied", online, true)
		step := decodeJSON[struct {
			Old float64 `json:"old_weight"`
			New float64 `json:"new_weight"`
		}](t, []byte(parent.DiffJSON))
		if step.Old <= 0 || math.Abs(step.New-step.Old) > step.Old*0.10+1e-12 {
			t.Fatalf("router step exceeds 10%% per hour: %+v", step)
		}
		if i == genome.MinRunsForAutoRouting-2 {
			equal(t, "static fallback before 30 runs", score(1)[0].StaticUsed, true)
		}
	}
	payload := decodeJSON[domain.RouterStatePayload](t, []byte(parent.PayloadJSON))
	if payload.ExplorationShare < 0.05 || payload.ExplorationShare > 0.10 {
		t.Fatalf("exploration share out of bounds: %g", payload.ExplorationShare)
	}
	var explored, exploited bool
	for attempt := 1; attempt <= 100; attempt++ {
		first := score(attempt)
		equal(t, "warm bucket uses the bandit", first[0].StaticUsed, false)
		if !reflect.DeepEqual(first, score(attempt)) {
			t.Fatalf("same seed and state produced different scores for attempt %d", attempt)
		}
		draw := slices.ContainsFunc(first, func(arm genome.ScoredArm) bool { return arm.Explored })
		explored, exploited = explored || draw, exploited || !draw
	}
	equal(t, "deterministic exploration observed", explored, true)
	equal(t, "deterministic exploitation observed", exploited, true)

	for i := range 9 {
		f.completedWorker(d, parent.Label, m1Runtime, i != 0, 1)
	}
	f.advance(time.Hour)
	current, applied := observe(true, m1Runtime) // Tenth parent-version sample.
	equal(t, "new router applied", applied, true)
	equal(t, "router parent", *current.ParentVer, parent.Version)
	for i := range 9 {
		f.completedWorker(d, current.Label, m1Runtime, i >= 2, 1)
	}
	equal(t, "sample below 10 does not roll back", f.routerRegression() == nil, true)
	f.completedWorker(d, current.Label, m1Runtime, true, 1)
	equal(t, "exactly twice baseline does not roll back", f.routerRegression() == nil, true)
	f.completedWorker(d, current.Label, m1Runtime, false, 1)
	restored := f.routerRegression()
	if restored == nil {
		t.Fatal("router regression above twice the baseline did not roll back")
	}
	equal(t, "rollback is monotonic", restored.Version, current.Version+1)
	equal(t, "rollback lineage", *restored.RolledBackFrom, current.Version)
	equal(t, "active router restored to parent payload", f.activeGenome(domain.TrackRouterState).SHA256, parent.SHA256)
	inbox := readValue(t, "rollback inbox", f.now().Inbox)
	equal(t, "rollback visible in inbox", slices.ContainsFunc(inbox, func(g domain.InboxGroup) bool {
		return g.Tier == domain.InboxP1 && g.RootCauseKey == "router_rollback:"+current.Label
	}), true)
	events := pairedEvents(t, f.db)
	equal(t, "paired rollback event", countEvents(events, domain.EventRouterRolledBack, domain.ID(restored.Label)), 1)
}

func (f *m2Fleet) completedWorker(d domain.Dossier, router, runtime string, pass bool, cost float64) domain.Run {
	f.t.Helper()
	outcome := domain.RunFailed
	if pass {
		outcome = domain.RunSucceeded
	}
	return f.insertRun(domain.Run{
		DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker, Runtime: runtime,
		InstructionSurfaceDigest: f.instructionDigest,
		NodeID:                   "worker-node", LeaseEpoch: 1, Model: new("mid"), ModelTier: new(string(domain.TierMid)),
		RouterStateVer: router, PolicyPackVer: d.PolicyPackVer,
		Cost: &cost, CostBasis: new(domain.BasisMeasured), Outcome: &outcome, EndedAt: new(f.clock.Now()),
	})
}

func (f *m2Fleet) routerRegression() *domain.GenomeVersion {
	f.t.Helper()
	before := f.activeGenome(domain.TrackRouterState)
	f.sweep()
	after := f.activeGenome(domain.TrackRouterState)
	if after.Version == before.Version {
		return nil
	}
	return &after
}

func (f *m2Fleet) activeGenome(track domain.GenomeTrack) domain.GenomeVersion {
	f.t.Helper()
	var version domain.GenomeVersion
	f.view(func(r store.Reader) (err error) {
		version, err = r.ActiveGenome(f.ctx(), track)
		return err
	})
	return version
}

func (f *m2Fleet) promotePolicy(req genome.PromotePolicyRequest) (version domain.GenomeVersion, err error) {
	f.t.Helper()
	err = f.db.Update(f.ctx(), func(tx store.Tx) (err error) {
		version, err = f.genome.PromotePolicyPack(f.ctx(), tx, owner, req, f.clock.Now())
		return err
	})
	return version, err
}

func TestM2PolicyCooldownAndRollback(t *testing.T) {
	f := newM2Fleet(t, t.TempDir())
	baseline := f.activeGenome(domain.TrackPolicyPack)
	req := genome.PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
		SkipJustification: "A runtime choice cannot constrain the size of the change",
		Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{
			{ID: "scoped-rule", Tags: []string{"service"}, Text: "Reuse the existing response schema"},
		}},
	}
	// This exercises the real versioning and cooldown boundary independently of
	// the sibling's stubbed evidence funnel.
	promoted, err := f.promotePolicy(req)
	check(t, err)
	equal(t, "promoted policy", promoted.Label, "policy-v2")
	payload := decodeJSON[domain.PolicyPackPayload](t, []byte(promoted.PayloadJSON))
	equal(t, "promoted tag-scoped anti-pattern count", len(payload.AntiPatterns), 1)
	equal(t, "promoted tag", payload.AntiPatterns[0].Tags[0], "service")

	f.advance(genome.PromotionCooldown - time.Microsecond)
	_, err = f.promotePolicy(req)
	expectError(t, err, genome.ErrCooldownActive)
	view, err := f.l0.EvolutionView(f.ctx())
	check(t, err)
	equal(t, "layer cooldown count", len(view.LayerCooldowns), 1)
	equal(t, "cooldown duration", view.LayerCooldowns[0].Until.Sub(promoted.CreatedAt), 7*24*time.Hour)

	_, err = f.l0.RollbackGenome(f.ctx(), kernelActor, kernel.RollbackGenomeRequest{Track: domain.TrackPolicyPack})
	expectError(t, err, kernel.ErrForbidden)
	restored, err := f.l0.RollbackGenome(f.ctx(), owner, kernel.RollbackGenomeRequest{Track: domain.TrackPolicyPack})
	check(t, err)
	equal(t, "restored policy", restored.Label, "policy-v3")
	equal(t, "rollback lineage", *restored.RolledBackFrom, promoted.Version)
	equal(t, "restored policy payload", restored.PayloadJSON, baseline.PayloadJSON)
	equal(t, "restored policy hash", restored.SHA256, baseline.SHA256)
	events := pairedEvents(t, f.db)
	equal(t, "paired promotion", countEvents(events, domain.EventPolicyPromoted, domain.ID(promoted.Label)), 1)
	equal(t, "paired rollback", countEvents(events, domain.EventPolicyRolledBack, domain.ID(restored.Label)), 1)
}

func TestM2OneInOneOutAndStaleRules(t *testing.T) {
	f := newM2Fleet(t, t.TempDir())
	req := genome.PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
		SkipJustification: "The replayed failure spans independent stacks",
	}
	for i := range genome.MaxGlobalRules {
		req.Diff.AddGlobalRules = append(req.Diff.AddGlobalRules, domain.GlobalRule{
			ID: domain.ID(fmt.Sprintf("rule-%02d", i)), Text: fmt.Sprintf("Check acceptance condition %d", i),
		})
	}
	full, err := f.promotePolicy(req)
	check(t, err)
	f.advance(genome.PromotionCooldown)
	replacement := domain.GlobalRule{ID: "replacement", Text: "Verify the updated acceptance condition"}
	req.Diff.AddGlobalRules = []domain.GlobalRule{replacement}
	_, err = f.promotePolicy(req)
	expectError(t, err, genome.ErrRuleCapExceeded)
	equal(t, "over-cap change did not publish a policy", f.activeGenome(domain.TrackPolicyPack).Version, full.Version)
	req.ReplaceRuleID = new(domain.ID("rule-00"))
	newPolicy, err := f.promotePolicy(req)
	check(t, err)
	rules := decodeJSON[domain.PolicyPackPayload](t, []byte(newPolicy.PayloadJSON)).GlobalRules
	equal(t, "rule count after replacement", len(rules), genome.MaxGlobalRules)
	equal(t, "added replacement", slices.ContainsFunc(rules, func(r domain.GlobalRule) bool { return r.ID == replacement.ID }), true)
	equal(t, "removed old rule", slices.ContainsFunc(rules, func(r domain.GlobalRule) bool { return r.ID == *req.ReplaceRuleID }), false)

	f.advance(genome.RuleExpiryAfter - genome.PromotionCooldown)
	view, err := f.l0.EvolutionView(f.ctx())
	check(t, err)
	for _, rule := range view.GlobalRules {
		equal(t, string(rule.ID)+" deletion candidate", rule.DeletionCandidate, strings.HasPrefix(string(rule.ID), "rule-"))
	}
	equal(t, "projected rule count", len(view.GlobalRules), genome.MaxGlobalRules)
	pairedEvents(t, f.db)
}
