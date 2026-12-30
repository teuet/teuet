package kernel

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

func (f *ruleTestFixture) openAlerts() []domain.Alert {
	f.t.Helper()
	open := domain.AlertOpen
	var alerts []domain.Alert
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) error {
		var err error
		alerts, err = r.Alerts(f.t.Context(), &open)
		return err
	}))
	return alerts
}

func (f *ruleTestFixture) deliverWorkerRun(d domain.Dossier, seq int, tokens int64) {
	f.t.Helper()
	ctx := f.t.Context()
	// Comparison uses the completed worker's usage and delivery. Create the
	// lease directly so building each cohort doesn't repeatedly sweep the ledger.
	leased := testutil.SeedRun(f.t, f.db, d, domain.RunWorker, f.node.ID, f.clock.at)
	shipped, files := testutil.Bundle(f.t, fmt.Sprintf("%s-%d-%d", d.ID, d.Intent.Rev, seq))
	tok := tokens
	unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{
		RunID: leased.ID, LeaseEpoch: leased.LeaseEpoch, Outcome: domain.RunSucceeded,
		Tokens:         &tok,
		DeliverySHA256: &shipped[0].SHA256,
		BundleFiles:    files,
		Artifacts:      shipped,
	}))(f.t)
}

// finishComparedItem runs a worker on d, optionally rejects the first delivery, confirms d,
// and optionally records a post-merge defect.
func (f *ruleTestFixture) finishComparedItem(d domain.Dossier, firstPass bool, tokens int64, postMergeProblem bool) {
	f.t.Helper()
	ctx := f.t.Context()
	if !firstPass {
		f.deliverWorkerRun(d, 1, tokens)
		cur := unwrap(f.svc.Dossier(ctx, d.ID))(f.t)
		sev := domain.SeverityP1
		unwrap(f.svc.RecordVerdict(ctx, f.owner, VerdictRequest{
			DossierID: d.ID, IntentRev: cur.Intent.Rev, ArtifactSHA256: cur.Delivery.ArtifactSHA256,
			Decision: domain.DecisionReject, Severity: &sev, Reason: "needs rework", Provenance: domain.VerdictHuman,
			IdempotencyKey: fmt.Sprintf("rej-%s-%d", d.ID, cur.Intent.Rev),
		}))(f.t)
	}
	f.deliverWorkerRun(d, 2, tokens)
	cur := unwrap(f.svc.Dossier(ctx, d.ID))(f.t)
	reviewer := testutil.SeedRun(f.t, f.db, cur, domain.RunReviewer, f.node.ID, f.clock.at)
	unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{
		RunID: reviewer.ID, LeaseEpoch: reviewer.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: cur.Delivery.ArtifactSHA256, Decision: domain.DecisionApprove},
	}))(f.t)
	v := unwrap(f.svc.RecordVerdict(ctx, f.owner, VerdictRequest{
		DossierID: d.ID, IntentRev: cur.Intent.Rev, ArtifactSHA256: cur.Delivery.ArtifactSHA256,
		Decision: domain.DecisionApprove, Reason: "looks good", Provenance: domain.VerdictHuman,
		IdempotencyKey: fmt.Sprintf("app-%s-%d", d.ID, cur.Intent.Rev),
	}))(f.t)
	if v.OpenReason != "" {
		f.t.Fatalf("dossier %s not confirmed after approve: %s", d.ID, v.OpenReason)
	}
	if postMergeProblem {
		check(f.t, f.svc.ReportDefect(ctx, f.owner, DefectReport{DossierID: d.ID}))
	}
}

func (f *ruleTestFixture) createComparedItem(goal string) domain.Dossier {
	f.t.Helper()
	return unwrap(f.svc.CreateDossier(f.t.Context(), f.owner, domain.DossierDraft{
		KRID: f.krID, Owner: f.owner.ID,
		Intent: domain.IntentDraft{
			Goal:       goal,
			Acceptance: []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "owner check", Required: true}},
		},
	}))(f.t)
}

func (f *ruleTestFixture) createHalfItems(ruleID domain.ID, wantWith, wantWithout int) (with, without []domain.Dossier) {
	f.t.Helper()
	for i := 0; len(with) < wantWith || len(without) < wantWithout; i++ {
		d := f.createComparedItem(fmt.Sprintf("item-%d", i))
		if genome.ChangeApplies(domain.RuleComparing, ruleID, d.ID) {
			with = append(with, d)
		} else {
			without = append(without, d)
		}
		if i > 200 {
			f.t.Fatalf("failed to collect %d/%d items (got %d/%d)", wantWith, wantWithout, len(with), len(without))
		}
	}
	return with, without
}

// passReadingTime moves the clock to the moment items created now are read.
func (f *ruleTestFixture) passReadingTime() { f.clock.at = f.clock.at.Add(24 * time.Hour) }

func (f *ruleTestFixture) onlyComparison() domain.RuleComparison {
	f.t.Helper()
	rules := unwrap(f.svc.Rules(f.t.Context()))(f.t)
	if len(rules) != 1 || rules[0].Comparison == nil {
		f.t.Fatalf("want one compared rule, got %+v", rules)
	}
	return *rules[0].Comparison
}

func TestRuleComparisonBetterProposesKeep(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Verify edge cases before delivering", Role: domain.RunWorker, Why: "rework reduction",
	})
	check(t, err)

	with, without := f.createHalfItems(rule.ID, 7, 7)
	for _, d := range with {
		f.finishComparedItem(d, true, 1000, false)
	}
	for _, d := range without {
		f.finishComparedItem(d, false, 1500, false)
	}
	f.passReadingTime()

	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "rule count", len(rules), 1)
	comp := rules[0].Comparison
	if comp == nil {
		t.Fatal("missing comparison")
	}
	equal(t, "verdict", comp.Verdict, evolution.ComparisonVerdictProposeKeep)
	equal(t, "with items", comp.With.Items, len(with))
	equal(t, "without items", comp.Without.Items, len(without))
	if comp.With.FirstPassRate.Value == nil || *comp.With.FirstPassRate.Value != 1.0 {
		t.Fatalf("with first-pass = %+v, want 1.0", comp.With.FirstPassRate)
	}
	if comp.Without.FirstPassRate.Value == nil || *comp.Without.FirstPassRate.Value != 0.0 {
		t.Fatalf("without first-pass = %+v, want 0.0", comp.Without.FirstPassRate)
	}
	if comp.With.TokensPerClosed.Value == nil || *comp.With.TokensPerClosed.Value != 1000 {
		t.Fatalf("with tokens/closed = %+v, want 1000", comp.With.TokensPerClosed)
	}
	if comp.Without.TokensPerClosed.Value == nil || *comp.Without.TokensPerClosed.Value != 3000 {
		t.Fatalf("without tokens/closed = %+v, want 3000", comp.Without.TokensPerClosed)
	}

	// Shown in EvolutionView and in one line of the daily digest; rule stays comparing until supervisor decides.
	evo := unwrap(f.svc.EvolutionView(ctx))(t)
	equal(t, "evolution comparisons count", len(evo.Comparisons), 1)
	equal(t, "evolution comparison verdict", evo.Comparisons[0].Verdict, evolution.ComparisonVerdictProposeKeep)

	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, f.svc.Sweep(ctx))
	digestText := strings.Join(f.pushed, "\n")
	if !strings.Contains(digestText, "Rule comparisons:") || !strings.Contains(digestText, "propose to keep") {
		t.Fatalf("daily digest missing comparison line:\n%s", digestText)
	}
	equal(t, "rule still comparing", unwrap(f.svc.Rules(ctx))(t)[0].Rule.State, domain.RuleComparing)
}

func TestRuleComparisonWorseStopsAtOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		worseProb bool
	}{
		{"worse_first_pass", false},
		{"worse_post_merge_problems", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRuleFixture(t)
			ctx := t.Context()

			rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
				Text: "Harmful worker rule", Role: domain.RunWorker, Why: "trial",
			})
			check(t, err)

			with, without := f.createHalfItems(rule.ID, 7, 7)
			for _, d := range with {
				if tc.worseProb {
					f.finishComparedItem(d, true, 1000, true)
				} else {
					f.finishComparedItem(d, false, 1000, false)
				}
			}
			for _, d := range without {
				f.finishComparedItem(d, true, 1000, false)
			}

			// Before 7 days, the first sweep with enough evidence stops the rule and notifies the supervisor,
			// while preserving the stopped verdict and its numbers across teuet rules,
			// the daily digest, and the Evolution view.
			f.passReadingTime()
			check(t, f.svc.Sweep(ctx))

			// Active policy pack no longer carries the stopped rule.
			evo := unwrap(f.svc.EvolutionView(ctx))(t)
			equal(t, "worse rule removed from active pack", len(evo.GlobalRules), 0)
			equal(t, "evolution view preserves stopped comparison", len(evo.Comparisons), 1)
			equal(t, "evolution comparison verdict", evo.Comparisons[0].Verdict, evolution.ComparisonVerdictStopWorse)
			if evo.Comparisons[0].StoppedAt == nil {
				t.Fatal("stopped comparison missing StoppedAt")
			}

			// teuet rules keeps showing the stopped verdict and its numbers.
			rules := unwrap(f.svc.Rules(ctx))(t)
			equal(t, "stopped rule preserved in rules view", len(rules), 1)
			equal(t, "stopped rule state", rules[0].Rule.State, domain.RuleStopped)
			if rules[0].Comparison == nil || rules[0].Comparison.Verdict != evolution.ComparisonVerdictStopWorse {
				t.Fatalf("rules view missing stopped comparison: %+v", rules[0].Comparison)
			}
			equal(t, "stopped rule with items", rules[0].Comparison.With.Items, len(with))
			equal(t, "stopped rule without items", rules[0].Comparison.Without.Items, len(without))

			// Daily digest comparison line preserves the stopped verdict and numbers,
			// and a repeat sweep does not fail trying to remove the rule twice.
			f.clock.at = f.clock.at.Add(24 * time.Hour)
			check(t, f.svc.Sweep(ctx))
			digestText := strings.Join(f.pushed, "\n")
			if !strings.Contains(digestText, "Rule comparisons:") || !strings.Contains(digestText, "stopped:") {
				t.Fatalf("daily digest missing stopped comparison line:\n%s", digestText)
			}

			alerts := f.openAlerts()
			if !slices.ContainsFunc(alerts, func(a domain.Alert) bool {
				return a.Kind == domain.AlertRuleComparison && strings.Contains(a.Message, string(rule.ID)) && strings.Contains(a.Message, "stopped:")
			}) {
				t.Fatalf("supervisor not told about stopped worse rule: %+v", alerts)
			}
		})
	}
}

func TestRuleComparisonNothingShownAtSevenDays(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Neutral rule", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)

	with, without := f.createHalfItems(rule.ID, 6, 6)
	for i, d := range with {
		f.finishComparedItem(d, i%2 == 0, 1000, false)
	}
	for i, d := range without {
		f.finishComparedItem(d, i%2 == 0, 1000, false)
	}

	f.clock.at = f.clock.at.Add(genome.RuleCompareWindow)
	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "rule still listed for supervisor decision", len(rules), 1)
	comp := rules[0].Comparison
	if comp == nil {
		t.Fatal("missing comparison")
	}
	equal(t, "verdict", comp.Verdict, evolution.ComparisonVerdictProposeRemove)
	if !strings.Contains(comp.Summary, "no difference shown") {
		t.Fatalf("summary = %q, want 'no difference shown'", comp.Summary)
	}
	if comp.DetectableDiff.Value == nil || *comp.DetectableDiff.Value <= 0 || *comp.DetectableDiff.Value > 1 {
		t.Fatalf("detectable diff = %+v, want measured in (0,1]", comp.DetectableDiff)
	}
	if !strings.Contains(comp.Summary, "could detect >=") {
		t.Fatalf("summary missing detectable difference size: %q", comp.Summary)
	}
	// Never bare "no difference" without "shown".
	stripped := strings.ReplaceAll(comp.Summary, "no difference shown", "")
	if strings.Contains(stripped, "no difference") {
		t.Fatalf("summary contains bare 'no difference': %q", comp.Summary)
	}
}

func TestRuleComparisonTooFewItemsAndHumanRuleNeverCompared(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()

	// Human-authored rule is active immediately and NEVER put to a comparison.
	humanRule, _, err := f.svc.AddRule(ctx, f.owner, AddRuleRequest{
		Text: "Human rule applies directly", Role: domain.RunWorker, Why: "owner decision",
	})
	check(t, err)
	equal(t, "human rule state", humanRule.State, domain.RuleActive)
	for _, r := range unwrap(f.svc.Rules(ctx))(t) {
		if r.Rule.ID == humanRule.ID && r.Comparison != nil {
			t.Fatalf("human rule must not have a comparison: %+v", r.Comparison)
		}
	}

	// System-proposed rule with <5 items per half is never reported as proof, even with 100% vs 0%.
	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Small sample rule", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)

	var with, without []domain.Dossier
	for i := range 50 {
		if len(with) >= 3 && len(without) >= 3 {
			break
		}
		d := f.createComparedItem(fmt.Sprintf("small-%d", i))
		if genome.ChangeApplies(domain.RuleComparing, rule.ID, d.ID) {
			if len(with) < 3 {
				with = append(with, d)
			}
		} else if len(without) < 3 {
			without = append(without, d)
		}
	}
	for _, d := range with {
		f.finishComparedItem(d, true, 1000, false)
	}
	for _, d := range without {
		f.finishComparedItem(d, false, 1000, false)
	}

	f.passReadingTime()
	check(t, f.svc.Sweep(ctx))
	var comp *domain.RuleComparison
	for _, r := range unwrap(f.svc.Rules(ctx))(t) {
		if r.Rule.ID == rule.ID {
			comp = r.Comparison
		}
	}
	if comp == nil {
		t.Fatal("missing comparison")
	}
	equal(t, "small sample verdict", comp.Verdict, evolution.ComparisonVerdictTooFewItems)
	if comp.DetectableDiff.Value != nil {
		t.Fatalf("small sample detectable diff should be unavailable, got %+v", comp.DetectableDiff)
	}
}

func TestRuleComparisonGoalChangedItem(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Goal change check rule", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)

	var item domain.Dossier
	for i := range 20 {
		cand := f.createComparedItem(fmt.Sprintf("goal-change-%d", i))
		if genome.ChangeApplies(domain.RuleComparing, rule.ID, cand.ID) {
			item = cand
			break
		}
	}
	if item.ID == "" {
		t.Fatal("failed to find treatment item")
	}

	// Rev 1 fails delivery, then owner changes the goal to rev 2, which passes on its first delivery.
	f.deliverWorkerRun(item, 1, 500)
	cur := unwrap(f.svc.Dossier(ctx, item.ID))(t)
	sev := domain.SeverityP1
	unwrap(f.svc.RecordVerdict(ctx, f.owner, VerdictRequest{
		DossierID: item.ID, IntentRev: cur.Intent.Rev, ArtifactSHA256: cur.Delivery.ArtifactSHA256,
		Decision: domain.DecisionReject, Severity: &sev, Reason: "wrong goal", Provenance: domain.VerdictHuman,
		IdempotencyKey: fmt.Sprintf("rej-goal-%s-%d", item.ID, cur.Intent.Rev),
	}))(t)

	// Change the goal -> rev 2.
	cur = unwrap(f.svc.Dossier(ctx, item.ID))(t)
	unwrap(f.svc.ApplySteer(ctx, f.owner, steer.Request{
		DossierID: item.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{
			Goal:       "Revised goal",
			Acceptance: []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "owner check", Required: true}},
		}},
	}))(t)
	cur = unwrap(f.svc.Dossier(ctx, item.ID))(t)
	f.finishComparedItem(cur, true, 700, false)
	f.passReadingTime()

	comp := f.onlyComparison()
	// Item counted once (not twice) and accepted at first delivery of its confirmed goal revision.
	equal(t, "with enrolled items", comp.With.Items, 1)
	equal(t, "with compared items", comp.With.ComparedItems, 1)
	if comp.With.FirstPassRate.Value == nil || *comp.With.FirstPassRate.Value != 1.0 {
		t.Fatalf("goal-changed item first-pass = %+v, want 1.0", comp.With.FirstPassRate)
	}
}

func TestRuleComparisonParkedAndCancelledItems(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Park-inducing rule", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)

	with, without := f.createHalfItems(rule.ID, 6, 6)
	// Park and cancel all treatment items first, then confirm control items.
	for i, d := range with {
		cur := unwrap(f.svc.Dossier(ctx, d.ID))(t)
		scope := domain.SteerPark
		payload := domain.SteerPayload{Park: &domain.ParkReason{Text: "blocked"}}
		if i == 0 {
			scope = domain.SteerCancel
			payload = domain.SteerPayload{}
		}
		unwrap(f.svc.ApplySteer(ctx, f.owner, steer.Request{
			DossierID: cur.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: scope,
			Payload: payload,
		}))(t)
	}
	for _, d := range without {
		f.finishComparedItem(d, true, 1000, false)
	}
	f.passReadingTime()
	comp := f.onlyComparison()
	equal(t, "with enrolled includes parked & cancelled", comp.With.Items, len(with))
	equal(t, "parked & cancelled are compared", comp.With.ComparedItems, len(with))
	if comp.With.FirstPassRate.Value == nil || *comp.With.FirstPassRate.Value != 0.0 {
		t.Fatalf("with first-pass = %+v, want 0.0", comp.With.FirstPassRate)
	}
	if comp.With.TokensPerClosed.Value != nil {
		t.Fatalf("no treatment item closed, got tokens/closed %+v", comp.With.TokensPerClosed)
	}
	check(t, f.svc.Sweep(ctx))
	equal(t, "worse rule removed from active pack", len(unwrap(f.svc.EvolutionView(ctx))(t).GlobalRules), 0)
	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "stopped rule preserved in rules view", len(rules), 1)
	equal(t, "stopped rule state", rules[0].Rule.State, domain.RuleStopped)
	if rules[0].Comparison == nil || rules[0].Comparison.Verdict != evolution.ComparisonVerdictStopWorse {
		t.Fatalf("expected stopped comparison after park/cancel: %+v", rules[0].Comparison)
	}
	if !slices.ContainsFunc(f.openAlerts(), func(a domain.Alert) bool {
		return a.Kind == domain.AlertRuleComparison && strings.Contains(a.Message, "stopped:")
	}) {
		t.Fatalf("missing supervisor alert after park/cancel stop-loss")
	}
}

func TestRuleComparisonTwoRulesNameEachOther(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()

	r1, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{Text: "First concurrent rule", Role: domain.RunWorker, Why: "trial 1"})
	check(t, err)
	r2, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{Text: "Second concurrent rule", Role: domain.RunWorker, Why: "trial 2"})
	check(t, err)

	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "two rules listed", len(rules), 2)
	byID := map[domain.ID]*domain.RuleComparison{}
	for _, r := range rules {
		byID[r.Rule.ID] = r.Comparison
	}
	if !slices.Equal(byID[r1.ID].Concurrent, []domain.ID{r2.ID}) {
		t.Fatalf("r1 concurrent = %v, want [%s]", byID[r1.ID].Concurrent, r2.ID)
	}
	if !slices.Equal(byID[r2.ID].Concurrent, []domain.ID{r1.ID}) {
		t.Fatalf("r2 concurrent = %v, want [%s]", byID[r2.ID].Concurrent, r1.ID)
	}
	if !strings.Contains(evolution.FormatComparison(*byID[r1.ID]), string(r2.ID)) {
		t.Fatalf("formatted r1 missing r2 ID: %s", evolution.FormatComparison(*byID[r1.ID]))
	}

	// Daily digest line names both rules and their concurrent partners.
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, f.svc.Sweep(ctx))
	digestText := strings.Join(f.pushed, "\n")
	if !strings.Contains(digestText, "alongside "+string(r2.ID)) || !strings.Contains(digestText, "alongside "+string(r1.ID)) {
		t.Fatalf("daily digest missing concurrent rule names:\n%s", digestText)
	}
}

func TestRuleComparisonReadsUnfinishedItemsAfterOneDay(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()
	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Rule with slower treatment half", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)
	_, without := f.createHalfItems(rule.ID, 7, 7)
	for _, d := range without {
		f.finishComparedItem(d, true, 1000, false)
	}

	// Younger items are enrolled and not compared.
	f.clock.at = f.clock.at.Add(24*time.Hour - time.Second)
	check(t, f.svc.Sweep(ctx))
	comp := f.onlyComparison()
	equal(t, "verdict before one day", comp.Verdict, evolution.ComparisonVerdictTooFewItems)
	equal(t, "enrolled", comp.Without.Items, len(without))
	equal(t, "compared", comp.Without.ComparedItems, 0)

	// At one day unfinished items count as they stand.
	f.clock.at = f.clock.at.Add(time.Second)
	check(t, f.svc.Sweep(ctx))
	equal(t, "verdict at one day", f.onlyComparison().Verdict, evolution.ComparisonVerdictStopWorse)
}

func TestRuleComparisonEarlierReportsInOneHalfStopNothing(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()
	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Rule whose half reports first", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)
	with, without := f.createHalfItems(rule.ID, 7, 7)
	for _, d := range slices.Concat(with, without) {
		f.finishComparedItem(d, true, 1000, false)
	}
	for _, half := range [][]domain.Dossier{with, without, nil} {
		for _, d := range half {
			check(t, f.svc.ReportDefect(ctx, f.owner, DefectReport{DossierID: d.ID}))
		}
		check(t, f.svc.Sweep(ctx))
		if comp := f.onlyComparison(); comp.StoppedAt != nil {
			t.Fatalf("stopped although both halves get the same problems: %s", comp.Summary)
		}
		f.clock.at = f.clock.at.Add(12 * time.Hour)
	}
	comp := f.onlyComparison()
	equal(t, "with problems", *comp.With.PostMergeProblems.Value, 1.0)
	equal(t, "without problems", *comp.Without.PostMergeProblems.Value, 1.0)
}

func TestRuleComparisonLaterReopeningChangesNoResult(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()
	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Rule with a reopened item", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)
	with, without := f.createHalfItems(rule.ID, 6, 6)
	for _, d := range slices.Concat(with, without) {
		f.finishComparedItem(d, true, 1000, false)
	}
	f.passReadingTime()
	before := f.onlyComparison()

	f.clock.at = f.clock.at.Add(time.Second)
	unwrap(f.svc.ReopenDossier(ctx, f.owner, ReopenRequest{DossierID: with[0].ID, Reason: "missed a case", Evidence: []string{"log"}}))(t)
	after := f.onlyComparison()
	equal(t, "first-pass share", *after.With.FirstPassRate.Value, *before.With.FirstPassRate.Value)
	equal(t, "problems", *after.With.PostMergeProblems.Value, *before.With.PostMergeProblems.Value)
	equal(t, "tokens", *after.With.TokensPerClosed.Value, *before.With.TokensPerClosed.Value)
	equal(t, "summary", after.Summary, before.Summary)
}

func TestRuleComparisonCountsLandedDeliveryProblems(t *testing.T) {
	t.Parallel()
	t.Run("SQLite", func(t *testing.T) { testLandedDeliveryProblems(t, newRuleFixture) })
	t.Run("Postgres", func(t *testing.T) {
		testLandedDeliveryProblems(t, func(t *testing.T) *ruleTestFixture {
			return newRuleFixtureOn(t, openSweepPostgres(t))
		})
	})
}

func testLandedDeliveryProblems(t *testing.T, fixture func(*testing.T) *ruleTestFixture) {
	for _, tc := range []struct {
		name string
		want float64
	}{
		{"required check failed", 1},
		{"rejected", 1},
		{"at cutoff", 1},
		{"goal revised after cutoff", 1},
		{"before landing at the same time", 0},
		{"uncommitted", 0},
		{"optional check failed", 0},
		{"different artifact", 0},
		{"different goal revision", 0},
		{"after cutoff", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t)
			ctx := t.Context()
			_, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
				Text: "Rule with delivery problems on the target", Role: domain.RunWorker, Why: "trial",
			})
			check(t, err)
			repo := domain.Repository{ID: "repo-1", Root: "/example/repo", Rev: 1, RegisteredAt: f.clock.at}
			check(t, f.db.Update(ctx, func(tx store.Tx) error {
				return tx.InsertRepository(ctx, repo, processorEvent(f.ids, domain.EventRepoRegistered, domain.EntityRepository, repo.ID, nil, f.clock.at))
			}))
			d := unwrap(f.svc.CreateDossier(ctx, f.owner, domain.DossierDraft{
				KRID: f.krID, Owner: f.owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
				Intent: domain.IntentDraft{Goal: "Deliver to the target", Acceptance: []domain.Check{
					{ID: "required", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
					{ID: "optional", Kind: domain.CheckMutation, Spec: `{"command":"go test ./...","assertion":"answer"}`},
				}},
			}))(t)
			worker := testutil.SeedRun(t, f.db, d, domain.RunWorker, f.node.ID, f.clock.at)
			other := artifact(domain.ArtifactCommit, "other commit")
			req := workReceipt(t, d, worker, "delivered commit")
			req.Artifacts = append(req.Artifacts, other)
			unwrap(f.svc.RecordReceipt(ctx, f.node, req))(t)
			d = unwrap(f.svc.Dossier(ctx, d.ID))(t)

			merge := testutil.SeedRun(t, f.db, d, domain.RunMerge, f.node.ID, f.clock.at)
			verifier := testutil.SeedRun(t, f.db, d, domain.RunVerifier, f.node.ID, f.clock.at)
			check(t, f.db.Update(ctx, func(tx store.Tx) error {
				event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
					return processorEvent(f.ids, kind, entity, id, &d.ID, f.clock.at)
				}
				commit := func() error {
					const target = "refs/heads/main"
					se := domain.SideEffect{
						OpID:      domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target),
						DossierID: d.ID, RunID: merge.ID, LeaseEpoch: merge.LeaseEpoch, IntentRev: d.Intent.Rev,
						Action: domain.ActionMerge, Target: target, State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
						RequestedAt: f.clock.at, UpdatedAt: f.clock.at,
					}
					return tx.InsertSideEffect(ctx, se, event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(se.OpID)))
				}
				if tc.name != "before landing at the same time" && tc.name != "uncommitted" {
					if err := commit(); err != nil {
						return err
					}
				}
				if tc.name == "at cutoff" {
					f.clock.at = d.CreatedAt.Add(24 * time.Hour)
				}
				if tc.name == "after cutoff" {
					f.clock.at = d.CreatedAt.Add(24*time.Hour + time.Second)
				}
				if tc.name == "rejected" {
					v := domain.Verdict{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: *req.DeliverySHA256,
						Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Principal: f.owner, CreatedAt: f.clock.at, IdempotencyKey: "reject"}
					return tx.InsertVerdict(ctx, v, event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID))
				}
				p := domain.ProbeResult{ID: f.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev,
					DeliverySHA256: *req.DeliverySHA256, EvidenceSHA256: other.SHA256, RunID: verifier.ID,
					CheckID: "required", Result: domain.VerificationFail, RecordedAt: f.clock.at}
				switch tc.name {
				case "different artifact":
					p.DeliverySHA256 = other.SHA256
				case "different goal revision":
					p.IntentRev++
				case "optional check failed":
					p.CheckID = "optional"
				}
				if err := tx.InsertProbeResult(ctx, p, event(domain.EventProbeRecorded, domain.EntityProbe, p.ID)); err != nil {
					return err
				}
				if tc.name == "before landing at the same time" {
					return commit()
				}
				return nil
			}))
			f.clock.at = d.CreatedAt.Add(25 * time.Hour)
			if tc.name == "goal revised after cutoff" {
				unwrap(f.svc.ApplySteer(ctx, f.owner, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
					Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal"}},
				}))(t)
			}
			comp := f.onlyComparison()
			half := comp.Without
			if genome.ChangeApplies(domain.RuleComparing, comp.ChangeID, d.ID) {
				half = comp.With
			}
			if half.PostMergeProblems.Value == nil || *half.PostMergeProblems.Value != tc.want {
				t.Fatalf("problem share = %s, want %.0f", evolution.FormatComparison(comp), tc.want)
			}
		})
	}
}

func TestRuleComparisonPostMergeCheckFailureRegressions(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Rule causing post-merge probe regressions", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)

	with, without := f.createHalfItems(rule.ID, 7, 7)
	for _, d := range without {
		f.finishComparedItem(d, true, 1000, false)
	}
	// Treatment items land (delivered) and suffer repeated post-merge required-check failures
	// routed through wakeForRegressions (EventRuleApplied post_merge_failure) and
	// notePostMergeRegressions (post_merge_regression Ask), with no manual defect or reopen.
	for i, d := range with {
		f.deliverWorkerRun(d, 1, 1000)
		cur := unwrap(f.svc.Dossier(ctx, d.ID))(t)
		check(t, f.db.Update(ctx, func(tx store.Tx) error {
			if i%2 == 0 {
				ev := domain.AuditRow{
					EventID:    f.ids.NewID(),
					Kind:       domain.EventRuleApplied,
					EntityKind: domain.EntityDossier,
					EntityID:   cur.ID,
					DossierID:  &cur.ID,
					Actor:      l0,
					At:         f.clock.at,
					Detail: domain.EventDetail{
						ReasonCode: string(domain.WakePostMergeFailure) + ":woke_l2",
						RelatedIDs: []domain.ID{domain.ID(cur.Delivery.ArtifactSHA256)},
					},
				}
				return tx.AppendEvent(ctx, ev)
			}
			ask := domain.Ask{
				ID:             f.ids.NewID(),
				Kind:           domain.AskProductTradeoff,
				Addressee:      f.owner.ID,
				DossierIDs:     []domain.ID{cur.ID},
				RootCauseKey:   fmt.Sprintf("%s:probe-1:%s:run-%d", domain.AboutRegression, cur.Delivery.ArtifactSHA256, i),
				Question:       "Required check probe-1 failed again on the merged delivery.",
				Options:        []string{"rerun_check", "no_action"},
				Deadline:       f.clock.at.Add(24 * time.Hour),
				TimeoutDefault: domain.TimeoutKeepWaiting,
				Tier:           domain.InboxP1,
				State:          domain.AskOpen,
				OpenedAt:       f.clock.at,
			}
			ev := domain.AuditRow{
				EventID:    f.ids.NewID(),
				Kind:       domain.EventAskOpened,
				EntityKind: domain.EntityAsk,
				EntityID:   ask.ID,
				DossierID:  &cur.ID,
				Actor:      l0,
				At:         f.clock.at,
			}
			return tx.InsertAsk(ctx, ask, ev)
		}))
	}

	f.passReadingTime()
	check(t, f.svc.Sweep(ctx))
	comp := f.onlyComparison()
	equal(t, "verdict stopped for post-merge regressions", comp.Verdict, evolution.ComparisonVerdictStopWorse)
	if comp.With.PostMergeProblems.Value == nil || *comp.With.PostMergeProblems.Value != 1.0 {
		t.Fatalf("with post-merge problems = %+v, want 1.0", comp.With.PostMergeProblems)
	}
	if comp.Without.PostMergeProblems.Value == nil || *comp.Without.PostMergeProblems.Value != 0.0 {
		t.Fatalf("without post-merge problems = %+v, want 0.0", comp.Without.PostMergeProblems)
	}
	equal(t, "removed from active pack", len(unwrap(f.svc.EvolutionView(ctx))(t).GlobalRules), 0)
}

type comparisonReadStore struct {
	store.Store
	items []domain.ID
}

func (s *comparisonReadStore) Update(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.Update(ctx, func(tx store.Tx) error {
		return fn(comparisonReadTx{Tx: tx, items: &s.items})
	})
}

type comparisonReadTx struct {
	store.Tx
	items *[]domain.ID
}

func (tx comparisonReadTx) Audit(ctx context.Context, f store.AuditFilter) ([]domain.AuditRow, error) {
	if slices.Equal(f.Kinds, []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened, domain.EventRuleApplied}) {
		if f.DossierID == nil || f.Window.From.IsZero() || f.Window.To.IsZero() {
			*tx.items = append(*tx.items, "unbounded")
		} else {
			*tx.items = append(*tx.items, *f.DossierID)
		}
	}
	return tx.Tx.Audit(ctx, f)
}

func TestSweepComparisonReadsOnlyMatureEnrolledItems(t *testing.T) {
	t.Parallel()
	f := newRuleFixture(t)
	ctx := t.Context()
	unenrolled := f.createComparedItem("A task from before the rule")
	_, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Write the expected behavior down first", Role: domain.RunWorker, Why: "comparison",
	})
	check(t, err)
	item := f.createComparedItem("An item enrolled in the comparison")
	for _, d := range []domain.Dossier{unenrolled, item} {
		unwrap(f.svc.OpenAsk(ctx, f.owner, askRequest(d)))(t)
	}
	r := &comparisonReadStore{Store: f.db}
	s := f.svc.(*service)
	s.db = r
	s.cfg.Notifier = nil // Count the decision path without the daily report.
	check(t, s.Sweep(ctx))
	equal(t, "reads before the cutoff", len(r.items), 0)

	f.passReadingTime()
	check(t, s.Sweep(ctx))
	if !slices.Equal(r.items, []domain.ID{item.ID}) {
		t.Fatalf("reads at the cutoff = %v, want only %s", r.items, item.ID)
	}
	r.items = nil
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		return tx.AppendEvent(ctx, processorEvent(f.ids, domain.EventDefectReported, domain.EntityDossier, unenrolled.ID, &unenrolled.ID, f.clock.at))
	}))
	check(t, s.Sweep(ctx))
	equal(t, "reads after unrelated evidence", len(r.items), 0)

	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		return tx.AppendEvent(ctx, processorEvent(f.ids, domain.EventDefectReported, domain.EntityDossier, item.ID, &item.ID, f.clock.at))
	}))
	check(t, s.Sweep(ctx))
	if !slices.Equal(r.items, []domain.ID{item.ID}) {
		t.Fatalf("reads after enrolled evidence = %v, want only %s", r.items, item.ID)
	}
}
