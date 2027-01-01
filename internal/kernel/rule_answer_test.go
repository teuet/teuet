package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

var carol = domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}

func newAnswerFixture(t *testing.T) (*ruleTestFixture, domain.GlobalRule) {
	t.Helper()
	f := newRuleFixture(t)
	f.verifyAlice()
	rule, _, err := f.svc.AddRule(t.Context(), f.l3, AddRuleRequest{MessageRelay: aliceSays("run the tests"), Text: "Run the tests before delivery", Role: domain.RunWorker})
	check(t, err)
	return f, rule
}

func (f *ruleTestFixture) again(rule domain.ID, d domain.Dossier) domain.RuleRepetition {
	f.t.Helper()
	return unwrap(f.svc.RepeatRule(f.t.Context(), f.l3, RepeatRuleRequest{MessageRelay: aliceSays("I said so"), RuleID: rule, DossierID: &d.ID}))(f.t)
}

// pullProposer leases runs until the proposer comes.
func (f *ruleTestFixture) pullProposer() PullLeaseResult {
	f.t.Helper()
	for range 50 {
		lease := unwrap(f.svc.PullLease(f.t.Context(), f.node, PullLeaseRequest{NodeID: f.node.ID}))(f.t)
		if !lease.Leased {
			break
		}
		if lease.Run.Role == domain.RunProposer {
			return lease
		}
	}
	f.t.Fatal("no proposer run is queued")
	return PullLeaseResult{}
}

func (f *ruleTestFixture) endProposer(lease PullLeaseResult, outcome domain.RunOutcome, message string) {
	f.t.Helper()
	receipt := RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: outcome, ErrorMessage: message}
	if message != "" {
		receipt.ErrorClass = "failure"
	}
	unwrap(f.svc.RecordReceipt(f.t.Context(), f.node, receipt))(f.t)
}

func (f *ruleTestFixture) propose(lease PullLeaseResult, reasons map[domain.LadderRung]string, diff domain.PolicyDiff) (domain.Proposal, error) {
	return f.svc.SubmitProposal(f.t.Context(), f.node, SubmitProposalRequest{
		RunID: &lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
		Draft: evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Title: "Answer the repeated rule", SkipReasons: reasons, Diff: diff,
		},
	})
}

// answered has the rule ignored twice and leases the run this starts.
func (f *ruleTestFixture) answered(rule domain.GlobalRule) PullLeaseResult {
	f.t.Helper()
	d := f.createItem("ignores the rule", "go")
	f.again(rule.ID, d)
	f.again(rule.ID, d)
	return f.pullProposer()
}

var allReasons = map[domain.LadderRung]string{1: "no command sees it", 2: "every model does it", 3: "it is not bound to tags"}

func words(text string) domain.PolicyDiff {
	return domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{Text: text}}}
}

func TestNotReachedProposesToWidenTheRule(t *testing.T) {
	f, _ := newAnswerFixture(t)
	ctx := t.Context()
	approve := func(id domain.ID) {
		t.Helper()
		_, _, err := f.svc.ApproveProposal(ctx, f.l3, ApproveProposalRequest{ProposalID: id})
		check(t, err)
	}
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		_, err := f.svc.(*service).cfg.Genome.PromotePolicyPack(ctx, tx, f.owner, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern, SkipJustification: "seed",
			Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{ID: "ap", Tags: []string{"web"}, Text: "No inline styles"}}},
		}, f.clock.at)
		return err
	}))
	first := f.again("ap", f.createItem("store work", "store"))
	second := f.again("ap", f.createItem("cli work", "cli"))
	equal(t, "case", second.Case, domain.RuleNotReached)
	again := f.again("ap", f.createItem("more cli work", "cli"))
	equal(t, "a covered item needs no second proposal", again.Widening.ID, second.Widening.ID)
	if _, _, err := f.svc.ApproveProposal(ctx, f.l3, ApproveProposalRequest{ProposalID: first.Widening.ID}); err == nil {
		t.Fatal("the wider proposal must replace the first one")
	}
	approve(second.Widening.ID)
	for _, tag := range []string{"web", "store", "cli"} {
		if !f.brief(domain.RunWorker, f.createItem("new "+tag, tag)).Carries("ap") {
			t.Fatalf("the hint does not reach items tagged %s", tag)
		}
	}

	own, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{MessageRelay: aliceSays("name the risk"), Text: "Name the risk", Role: domain.ReaderSupervisor})
	check(t, err)
	out := f.again(own.ID, f.createItem("risky item"))
	equal(t, "an item never gets a rule for supervisors", out.Case, domain.RuleNotReached)
	approve(out.Widening.ID)
	bc := f.brief(domain.RunWorker, f.createItem("next risky item"))
	if !bc.Carries(own.ID) {
		t.Fatal("the widened rule does not reach workers")
	}
	for _, r := range bc.GlobalRules {
		equal(t, "it stays the rule of alice", r.Person(), f.owner.ID)
	}

	older := f.createItem("older item")
	late, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{MessageRelay: aliceSays("late"), Text: "Late rule", Role: domain.RunWorker})
	check(t, err)
	if out := f.again(late.ID, older); out.Case != domain.RuleNotReached || out.Widening != nil {
		t.Fatalf("new items get the rule already: %+v", out)
	}
	check(t, f.svc.Sweep(ctx))
	equal(t, "no model run for a rule that was not reached", countProposerRuns(t, f.db), 0)
}

func TestSecondNotFollowedStartsOneProposer(t *testing.T) {
	f, rule := newAnswerFixture(t)
	ctx := t.Context()
	d := f.createItem("add the export", "go")
	runs := func(what string, want int) {
		t.Helper()
		check(t, f.svc.Sweep(ctx))
		equal(t, what, countProposerRuns(t, f.db), want)
	}
	f.again(rule.ID, d)
	runs("once is not enough", 0)
	f.again(rule.ID, d)
	equal(t, "the second time starts one at once", countProposerRuns(t, f.db), 1)
	runs("and only one", 1)
	lease := f.pullProposer()
	for _, want := range []string{rule.Text, "run the tests", "I said so", string(d.ID), "add the export", "skip_reasons"} {
		if !strings.Contains(lease.Brief, want) {
			t.Fatalf("brief lacks %q:\n%s", want, lease.Brief)
		}
	}
	f.endProposer(lease, domain.RunSucceeded, "")
	f.clock.at = f.clock.at.Add(2 * time.Hour)
	runs("no new evidence after a run without a proposal", 1)

	f.again(rule.ID, d)
	lease = f.pullProposer()
	if !strings.Contains(lease.Brief, "found no change justified") {
		t.Fatalf("brief lacks what the earlier run concluded:\n%s", lease.Brief)
	}
	f.again(rule.ID, d)
	runs("one run at a time", 2)
	f.endProposer(lease, domain.RunFailed, "decode proposer output: no JSON")
	runs("evidence that came during the run starts the next", 3)
	lease = f.pullProposer()
	if !strings.Contains(lease.Brief, "failed: decode proposer output") {
		t.Fatalf("brief lacks the failure:\n%s", lease.Brief)
	}
	f.endProposer(lease, domain.RunFailed, "quota")
	f.clock.at = f.clock.at.Add(2 * time.Hour)
	runs("no new evidence after a failure", 3)

	f.again(rule.ID, d)
	lease = f.pullProposer()
	p, err := f.propose(lease, nil, domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{{Name: "tests", Spec: "go test ./..."}}})
	check(t, err)
	f.endProposer(lease, domain.RunSucceeded, "")
	runs("no new evidence after a proposal", 4)
	_, _, err = f.svc.ApproveProposal(ctx, f.l3, ApproveProposalRequest{ProposalID: p.ID})
	check(t, err)
	runs("nor after its approval", 4)
	f.again(rule.ID, d)
	if lease = f.pullProposer(); !strings.Contains(lease.Brief, "go test ./...") || !strings.Contains(lease.Brief, "now promoted") {
		t.Fatalf("brief lacks the check in effect:\n%s", lease.Brief)
	}
}

func TestAnswerGoesAlongTheLadder(t *testing.T) {
	f, rule := newAnswerFixture(t)
	lease := f.answered(rule)
	refused := func(want string, reasons map[domain.LadderRung]string, diff domain.PolicyDiff) {
		t.Helper()
		if _, err := f.propose(lease, reasons, diff); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Fatalf("want refusal %q, got %v", want, err)
		}
	}
	const other = "Paste the output of the test command into the evidence line"
	refused("rung 1", nil, words(other))
	refused("rung 3", map[domain.LadderRung]string{1: "x", 2: "y", 3: " "}, words(other))
	refused("rung 2", map[domain.LadderRung]string{1: "x"}, domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{Tags: []string{"go"}, Text: other}}})
	refused("stresses", allReasons, words("ALWAYS run the tests! It is very important: run the tests before EVERY delivery."))
	refused("stresses", allReasons, domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{Tags: []string{"go"}, Text: "You must run the tests"}}})
	p, err := f.propose(lease, allReasons, words(other))
	check(t, err)
	equal(t, "rung comes from the change", p.LadderRung, domain.LadderGlobalRule)
	equal(t, "reasons", p.SkipJustification, "1: no command sees it; 2: every model does it; 3: it is not bound to tags")
}

func TestProposerHearsRefusalAndRemoval(t *testing.T) {
	for _, outcome := range []string{"refusal", "removal"} {
		t.Run(outcome, func(t *testing.T) {
			f, rule := newAnswerFixture(t)
			ctx := t.Context()
			d := f.createItem("add the export", "go")
			f.again(rule.ID, d)
			f.again(rule.ID, d)
			lease := f.pullProposer()
			hint := domain.AntiPattern{ID: "race", Tags: []string{"go"}, Text: "The race detector needs cgo here"}
			if outcome == "refusal" {
				hint.Tags = []string{"web"}
			}
			p, err := f.propose(lease, allReasons, domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{hint}})
			var want string
			if outcome == "refusal" {
				if err == nil {
					t.Fatal("a hint for an absent tag was accepted")
				}
				f.endProposer(lease, domain.RunFailed, "submit proposal: "+err.Error())
				want = "failed: submit proposal: " + err.Error()
			} else {
				check(t, err)
				equal(t, "started", p.State, domain.ProposalPromoted)
				f.endProposer(lease, domain.RunSucceeded, "")
				_, _, err = f.svc.DecideRule(ctx, f.l3, hint.ID, false, "the hint never helped")
				check(t, err)
				want = "now removed (the hint never helped)"
			}
			f.again(rule.ID, d)
			lease = f.pullProposer()
			if !strings.Contains(lease.Brief, want) || strings.Contains(lease.Brief, "now promoted") {
				t.Fatalf("next run lacks %q or misstates the outcome: %s", want, lease.Brief)
			}
		})
	}
}

func TestHintForARepeatedRuleIsComparedAsARuleOfTheSystem(t *testing.T) {
	f, rule := newAnswerFixture(t)
	p, err := f.propose(f.answered(rule), allReasons, domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{Tags: []string{"go"}, Text: "The race detector needs cgo here"}}})
	check(t, err)
	equal(t, "hint", p.State, domain.ProposalPromoted)
	for _, r := range unwrap(f.svc.Rules(t.Context()))(t) {
		equal(t, "only the hint is compared", r.Comparison != nil, r.Kind == "anti_pattern")
		equal(t, "only the person's rule is measured by repetitions", r.Measure != nil, r.Rule.ID == rule.ID)
	}
}

func TestStricterCheckBySupervisorLooserChangeByThePerson(t *testing.T) {
	f, rule := newAnswerFixture(t)
	ctx := t.Context()
	script := domain.VerifierScript{ID: "tests", Name: "tests", Spec: "go test ./..."}
	approve := func(actor domain.Principal, p domain.Proposal) error {
		_, _, err := f.svc.ApproveProposal(ctx, actor, ApproveProposalRequest{ProposalID: p.ID})
		return err
	}
	lease := f.answered(rule)
	p, err := f.propose(lease, nil, domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{script}})
	check(t, err)
	equal(t, "waits", p.State, domain.ProposalAwaitingApproval)
	equal(t, "for the supervisor", unwrap(f.svc.EvolutionView(ctx))(t).ProposalBlockers[p.ID], "awaiting approval by the supervisor")
	alerts := func() (n int) {
		check(t, f.db.View(ctx, func(r store.Reader) error {
			open, err := r.Alerts(ctx, ptr(domain.AlertOpen))
			for _, a := range open {
				if strings.Contains(a.Message, "teuet proposal approve") {
					n++
				}
			}
			return err
		}))
		return n
	}
	equal(t, "somebody is told", alerts(), 1)
	check(t, approve(f.l3, p))
	equal(t, "alert after approval", alerts(), 0)
	f.endProposer(lease, domain.RunSucceeded, "")

	for _, diff := range []domain.PolicyDiff{
		{AddVerifierScripts: []domain.VerifierScript{{ID: "tests", Name: "tests", Spec: "true"}}},
		{RemoveVerifierIDs: []domain.ID{"tests"}},
		{RemoveGlobalRuleIDs: []domain.ID{rule.ID}},
		words("Paste the output of the test command"),
	} {
		lease = f.answered(rule)
		p, err := f.propose(lease, allReasons, diff)
		check(t, err)
		equal(t, "waits for the person", unwrap(f.svc.EvolutionView(ctx))(t).ProposalBlockers[p.ID], "awaiting approval by alice")
		for _, other := range []domain.Principal{f.l3, carol} {
			if err := approve(other, p); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s approved %+v: %v", other, diff, err)
			}
			if _, err := f.svc.RejectProposal(ctx, other, RejectProposalRequest{ProposalID: p.ID, Reason: "no"}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s rejected %+v: %v", other, diff, err)
			}
		}
		// The pending decision belongs to the person even with a hosted selection.
		if len(diff.AddGlobalRules) > 0 {
			unwrap(f.svc.SwitchL3(ctx, f.owner, L3SwitchRequest{Mode: domain.L3Hosted, ExpectedEpoch: new(int64)}))(t)
		}
		_, err = f.svc.RejectProposal(ctx, f.owner, RejectProposalRequest{ProposalID: p.ID, Reason: "no"})
		check(t, err)
		f.endProposer(lease, domain.RunSucceeded, "")
	}
	_, _, err = f.svc.DecideRule(ctx, f.owner, rule.ID, false, "")
	check(t, err)
	equal(t, "the check goes with its rule", len(unwrap(f.svc.EvolutionView(ctx))(t).VerifierScripts), 0)
}

func TestCheckOfARuleStandsBesideTheChecksOfAnItem(t *testing.T) {
	f, rule := newAnswerFixture(t)
	ctx := t.Context()
	older := f.createItem("older", "go")
	lease := f.answered(rule)
	p, err := f.propose(lease, nil, domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{{ID: "tests", Name: "tests", Tags: []string{"go"}, Spec: "go test ./..."}}})
	check(t, err)
	_, _, err = f.svc.ApproveProposal(ctx, f.l3, ApproveProposalRequest{ProposalID: p.ID})
	check(t, err)

	own := domain.Check{ID: "tests", Kind: domain.CheckProbe, Required: true, Spec: "make lint"}
	create := func(acceptance []domain.Check, tag string) domain.Dossier {
		t.Helper()
		return unwrap(f.svc.CreateDossier(ctx, carol, domain.DossierDraft{
			KRID: f.krID, Owner: carol.ID, Tags: []string{tag}, Intent: domain.IntentDraft{Goal: "export", Acceptance: acceptance},
		}))(t)
	}
	specs := func(d domain.Dossier) string {
		t.Helper()
		var out []string
		for _, c := range d.Intent.Acceptance {
			if !c.Required {
				t.Fatalf("check %s is not required", c.ID)
			}
			out = append(out, c.Spec)
		}
		return strings.Join(out, "; ")
	}
	revise := func(d domain.Dossier, acceptance []domain.Check) domain.Dossier {
		t.Helper()
		principal := domain.Principal{ID: d.Owner, Kind: domain.PrincipalHuman}
		unwrap(f.svc.ApplySteer(ctx, principal, steer.Request{
			DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, BaseRev: &d.Rev,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "export again", Acceptance: acceptance}},
		}))(t)
		return unwrap(f.svc.Dossier(ctx, d.ID))(t)
	}
	d := create([]domain.Check{own}, "Go")
	equal(t, "both checks", specs(d), "make lint; go test ./...")
	equal(t, "a copied goal holds it once", specs(create(d.Intent.Acceptance, "go")), "make lint; go test ./...")
	equal(t, "other tags", specs(create([]domain.Check{own}, "docs")), "make lint")
	d = revise(d, []domain.Check{own})
	equal(t, "a revision keeps it", specs(d), "make lint; go test ./...")
	cleared := unwrap(f.svc.ApplySteer(ctx, carol, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, BaseRev: &d.Rev,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Acceptance: []domain.Check{}}},
	}))(t)
	equal(t, "clearing names the item's own check", slices.Equal(cleared.Checks.Removed, []domain.Check{own}), true)
	d = unwrap(f.svc.Dossier(ctx, d.ID))(t)
	equal(t, "clearing leaves the rule's check", specs(d), "go test ./...")
	equal(t, "and names it", slices.Equal(cleared.Checks.Kept, d.Intent.Acceptance), true)
	equal(t, "an older item keeps its policy", specs(revise(older, []domain.Check{own})), "make lint")

	clash := own
	clash.ID = "rule-check-tests"
	both := create([]domain.Check{clash}, "go")
	equal(t, "an own check with the ID of the rule's", specs(both), "make lint; go test ./...")
	equal(t, "its ID stays", both.Intent.Acceptance[0], clash)
	equal(t, "a copied goal with both", specs(create(both.Intent.Acceptance, "go")), "make lint; go test ./...")
	both = revise(both, both.Intent.Acceptance)
	equal(t, "a revision with both", specs(both), "make lint; go test ./...")
	forged := own
	forged.RuleID = rule.ID
	equal(t, "a caller cannot name a rule", create([]domain.Check{forged}, "docs").Intent.Acceptance[0], own)
	copied := create([]domain.Check{own}, "go")

	_, _, err = f.svc.DecideRule(ctx, f.owner, rule.ID, false, "")
	check(t, err)
	equal(t, "it leaves with its rule", specs(revise(d, []domain.Check{own, {ID: "more", Kind: domain.CheckProbe, Required: true, Spec: "true"}})), "make lint; true")
	equal(t, "a submitted copy leaves with its rule", specs(revise(copied, copied.Intent.Acceptance)), "make lint")
	bare := slices.Clone(both.Intent.Acceptance)
	for i := range bare {
		bare[i].RuleID = ""
	}
	both = revise(both, bare)
	equal(t, "the own check with the same ID stays", slices.Equal(both.Intent.Acceptance, []domain.Check{clash}), true)
	kept := domain.Check{ID: "rule-check-tests", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}
	equal(t, "without its rule the same check is the item's own", slices.Equal(revise(both, []domain.Check{kept}).Intent.Acceptance, []domain.Check{kept}), true)
}

func TestPolicyRollbackKeepsCurrentChecksOfAPersonsRule(t *testing.T) {
	f, rule := newAnswerFixture(t)
	ctx := t.Context()
	lease := f.answered(rule)
	script := domain.VerifierScript{ID: "export", Name: "Export check", Spec: "make check-export", Tags: []string{"go"}}
	p, err := f.propose(lease, nil, domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{script}})
	check(t, err)
	_, withCheck, err := f.svc.ApproveProposal(ctx, f.l3, ApproveProposalRequest{ProposalID: p.ID})
	check(t, err)
	f.endProposer(lease, domain.RunSucceeded, "")
	assertChecked := func(goal string) {
		t.Helper()
		d := f.createItem(goal, "go")
		if !slices.ContainsFunc(d.Intent.Acceptance, func(c domain.Check) bool {
			return c.RuleID == rule.ID && c.Kind == domain.CheckProbe && c.Required && c.Spec == script.Spec
		}) {
			t.Fatalf("%s under %s has no required check for rule %s", goal, d.PolicyPackVer, rule.ID)
		}
	}
	assertChecked("before rollback")
	_, err = f.svc.RollbackGenome(ctx, carol, RollbackGenomeRequest{Track: domain.TrackPolicyPack})
	check(t, err)
	equal(t, "rule text", f.rule(rule.ID).Rule.Text, rule.Text)
	assertChecked("after rollback")

	lease = f.answered(rule)
	p, err = f.propose(lease, allReasons, domain.PolicyDiff{RemoveVerifierIDs: []domain.ID{script.ID}})
	check(t, err)
	_, _, err = f.svc.ApproveProposal(ctx, f.owner, ApproveProposalRequest{ProposalID: p.ID})
	check(t, err)
	_, err = f.svc.RollbackGenome(ctx, carol, RollbackGenomeRequest{Track: domain.TrackPolicyPack, ToVersion: &withCheck.Version})
	check(t, err)
	d := f.createItem("after rolling back to the removed check", "go")
	if slices.ContainsFunc(d.Intent.Acceptance, func(c domain.Check) bool { return c.RuleID == rule.ID }) {
		t.Fatalf("rollback restored the removed check: %+v", d.Intent.Acceptance)
	}
}

func TestTwoWordingsOfAPersonsRule(t *testing.T) {
	const newer = "Paste the output of the test command into the evidence line"
	start := func(t *testing.T) (*ruleTestFixture, domain.GlobalRule, domain.GlobalRule) {
		f, rule := newAnswerFixture(t)
		lease := f.answered(rule)
		p, err := f.propose(lease, allReasons, words(newer))
		check(t, err)
		f.endProposer(lease, domain.RunSucceeded, "")
		_, _, err = f.svc.ApproveProposal(t.Context(), f.owner, ApproveProposalRequest{ProposalID: p.ID})
		check(t, err)
		for _, r := range unwrap(f.svc.Rules(t.Context()))(t) {
			if r.Rule.Text == newer {
				return f, rule, r.Rule
			}
		}
		t.Fatal("the second wording is not compared")
		return nil, rule, rule
	}
	comparison := func(f *ruleTestFixture, id domain.ID) domain.RuleComparison {
		f.t.Helper()
		for _, r := range unwrap(f.svc.Rules(f.t.Context()))(f.t) {
			if r.Rule.ID == id && r.Comparison != nil {
				return *r.Comparison
			}
		}
		f.t.Fatalf("no comparison of %s", id)
		return domain.RuleComparison{}
	}

	t.Run("few cases keep the older", func(t *testing.T) {
		f, rule, trial := start(t)
		var with, without []domain.Dossier
		for len(with) < 3 || len(without) < 3 {
			d := f.createItem("work")
			texts := f.brief(domain.RunWorker, d).GlobalRules
			equal(t, "each item gets one wording", len(texts), 1)
			if texts[0].ID == trial.ID {
				with = append(with, d)
			} else {
				without = append(without, d)
			}
		}
		equal(t, "a new wording not followed is a repetition of the rule", f.again(rule.ID, with[0]).Case, domain.RuleNotFollowed)
		equal(t, "either ID names the rule", f.again(trial.ID, without[0]).Rule.Rule.ID, rule.ID)
		check(t, f.svc.Sweep(t.Context()))
		equal(t, "no further proposer while the wordings are compared", countProposerRuns(t, f.db), 1)
		f.clock.at = f.clock.at.Add(genome.RuleCompareWindow)
		check(t, f.svc.Sweep(t.Context()))
		c := comparison(f, trial.ID)
		line := evolution.FormatComparison(c)
		want := fmt.Sprintf("not followed in 1 of %d items with the new words and in 1 of %d with the older words", len(with), len(without))
		if c.Verdict != evolution.ComparisonVerdictKeepOlder || !strings.Contains(line, want) || !strings.Contains(line, "too few cases") || strings.Contains(line, "first-pass") {
			t.Fatalf("comparison = %+v\n%s", c, line)
		}
		for range 6 {
			equal(t, "wording of a new item", f.brief(domain.RunWorker, f.createItem("later")).GlobalRules[0].Text, rule.Text)
		}
	})

	t.Run("supervisors keep the older while items are compared", func(t *testing.T) {
		f := newRuleFixture(t)
		f.verifyAlice()
		ctx := t.Context()
		rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{MessageRelay: aliceSays("run the tests"), Text: "Run the tests before delivery", Role: domain.ReaderSupervisor})
		check(t, err)
		approve := func(id domain.ID, by domain.Principal) {
			t.Helper()
			_, _, err := f.svc.ApproveProposal(ctx, by, ApproveProposalRequest{ProposalID: id})
			check(t, err)
		}
		missed := f.again(rule.ID, f.createItem("not reached"))
		approve(missed.Widening.ID, f.l3)
		p, err := f.propose(f.answered(rule), allReasons, words(newer))
		check(t, err)
		approve(p.ID, f.owner)
		seen := map[string]bool{}
		for range 40 {
			got := f.brief(domain.RunWorker, f.createItem("work")).GlobalRules
			equal(t, "each item gets one wording", len(got), 1)
			seen[got[0].Text] = true
		}
		equal(t, "items get either wording", len(seen), 2)
		supervisor := func() string {
			t.Helper()
			var bc genome.BriefContext
			check(t, f.db.View(ctx, func(r store.Reader) (err error) {
				bc, err = genome.ResolveBrief(ctx, r, "", domain.ReaderSupervisor, nil, "")
				return err
			}))
			equal(t, "rules of the supervisor", len(bc.GlobalRules), 1)
			return bc.GlobalRules[0].Text
		}
		equal(t, "supervisor", supervisor(), rule.Text)
		f.clock.at = f.clock.at.Add(genome.RuleCompareWindow)
		check(t, f.svc.Sweep(ctx))
		equal(t, "too few cases", f.brief(domain.RunWorker, f.createItem("later")).GlobalRules[0].Text, rule.Text)
		equal(t, "supervisor after it", supervisor(), rule.Text)
	})

	t.Run("clearly better waits for the person", func(t *testing.T) {
		f, rule, trial := start(t)
		n := 0
		for i := 0; n < 30 || i < 60; i++ {
			d := f.createItem("work")
			if !genome.ChangeApplies(domain.RuleComparing, trial.ID, d.ID) {
				f.again(rule.ID, d)
				n++
			}
		}
		f.clock.at = f.clock.at.Add(genome.RuleCompareWindow)
		check(t, f.svc.Sweep(t.Context()))
		equal(t, "verdict", comparison(f, trial.ID).Verdict, evolution.ComparisonVerdictProposeKeep)
		if _, _, err := f.svc.DecideRule(t.Context(), f.l3, trial.ID, true, ""); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("the supervisor replaced a rule of alice: %v", err)
		}
		kept, _, err := f.svc.DecideRule(t.Context(), f.owner, trial.ID, true, "")
		check(t, err)
		equal(t, "the rule lives on", kept.ID, rule.ID)
		f.clock.at = f.clock.at.Add(time.Hour)
		f.again(rule.ID, f.createItem("after the change"))
		rules := unwrap(f.svc.Rules(t.Context()))(t)
		equal(t, "one rule", len(rules), 1)
		equal(t, "words", rules[0].Rule.Text, newer)
		m := rules[0].Measure
		equal(t, "repetitions before", m.Before.Repeated, n+2)
		equal(t, "since", m.Since, domain.RuleUse{Repeated: 1, Items: 1})
	})
}

func TestMeasureCountsOnlyItemsThatCarriedTheRule(t *testing.T) {
	f := newRuleFixture(t)
	older := f.createItem("older than the rule")
	f.verifyAlice()
	rule, _, err := f.svc.AddRule(t.Context(), f.l3, AddRuleRequest{MessageRelay: aliceSays("run the tests"), Text: "Run the tests before delivery", Role: domain.RunWorker})
	check(t, err)
	equal(t, "case", f.again(rule.ID, older).Case, domain.RuleNotReached)
	f.again(rule.ID, f.createItem("carries the rule"))
	got := unwrap(f.svc.Rules(t.Context()))(t)[0]
	equal(t, "the totals hold both", got.RuleRepeats.NotReached+got.RuleRepeats.NotFollowed, 2)
	equal(t, "the measure holds the item that carried it", got.Measure.Since, domain.RuleUse{Repeated: 1, Items: 1})
}

func TestRuleAdditionsAndRepetitionsAreCorrections(t *testing.T) {
	f, rule := newAnswerFixture(t)
	f.again(rule.ID, f.createItem("ignores the rule"))
	_, _, err := f.svc.AddRule(t.Context(), f.l3, AddRuleRequest{Text: "Own idea", Role: domain.RunWorker, Why: "trial"})
	check(t, err)
	f.clock.at = f.clock.at.Add(time.Minute)
	rows := unwrap(f.svc.Audit(t.Context(), store.AuditFilter{}))(t)
	n := 0
	for _, row := range rows {
		if _, ok := metrics.ClassifyCorrection(row, domain.Steer{}, domain.Verdict{}, f.clock.at); ok {
			n++
		}
	}
	equal(t, "one addition and one repetition of a person", n, 2)
}

type auditFilterRecorder struct {
	store.Store
	filters *[]store.AuditFilter
}

func (s *auditFilterRecorder) Update(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.Update(ctx, func(tx store.Tx) error {
		return fn(auditFilterTx{Tx: tx, filters: s.filters})
	})
}

type auditFilterTx struct {
	store.Tx
	filters *[]store.AuditFilter
}

func (tx auditFilterTx) Audit(ctx context.Context, f store.AuditFilter) ([]domain.AuditRow, error) {
	*tx.filters = append(*tx.filters, f)
	return tx.Tx.Audit(ctx, f)
}

func TestRepeatedRuleTriggersUsesKindLookupAndKeepsRewordedRepeats(t *testing.T) {
	f, rule := newAnswerFixture(t)
	ctx := t.Context()
	_, _, err := f.svc.AddRule(ctx, f.owner, AddRuleRequest{Text: "Second active rule", Role: domain.RunWorker, Why: "second"})
	check(t, err)
	d := f.createItem("add the export", "go")
	f.again(rule.ID, d)
	f.clock.at = f.clock.at.Add(time.Hour)
	reworded, _, err := f.svc.AddRule(ctx, f.owner, AddRuleRequest{
		Text: "Run tests before delivery", Role: domain.RunWorker, Why: "clearer", ReplaceRuleID: &rule.ID,
	})
	check(t, err)
	equal(t, "reworded rule keeps ID", reworded.ID, rule.ID)

	var filters []store.AuditFilter
	s := f.svc.(*service)
	s.db = &auditFilterRecorder{Store: f.db, filters: &filters}

	f.again(rule.ID, d)
	equal(t, "second repetition across rewording starts proposer", countProposerRuns(t, f.db), 1)

	var repeatQueries []store.AuditFilter
	for _, filter := range filters {
		if slices.Equal(filter.Kinds, []domain.EventKind{domain.EventRuleRepeated}) && filter.DossierID == nil {
			repeatQueries = append(repeatQueries, filter)
		}
	}
	if len(repeatQueries) == 0 {
		t.Fatal("expected EventRuleRepeated audit query")
	}
	for _, q := range repeatQueries {
		if !q.Window.From.IsZero() {
			t.Fatalf("repeatedRuleTriggers must not force audit_window range scan with Window.From=%v", q.Window.From)
		}
	}
}
