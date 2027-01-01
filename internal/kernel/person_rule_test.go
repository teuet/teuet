package kernel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func aliceSays(quote string) domain.MessageRelay {
	return domain.MessageRelay{OnBehalfOf: "alice", SourceMsgID: "msg-1", Quote: quote}
}

// verifyAlice sets up a message check that knows only the messages of alice.
func (f *ruleTestFixture) verifyAlice() {
	f.svc.(*service).cfg.VerifyMessage = func(_ context.Context, human domain.ID, msgID, quote string, _ time.Time) (bool, error) {
		return human == "alice" && msgID == "msg-1" && quote != "never said", nil
	}
}

func (f *ruleTestFixture) brief(role domain.RunRole, d domain.Dossier) genome.BriefContext {
	f.t.Helper()
	var bc genome.BriefContext
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) (err error) {
		bc, err = genome.ResolveBrief(f.t.Context(), r, d.PolicyPackVer, role, d.Tags, d.ID)
		return err
	}))
	return bc
}

func TestPersonRuleNeedsVerifiedMessage(t *testing.T) {
	f := newRuleFixture(t)
	req := AddRuleRequest{MessageRelay: aliceSays("always run gofmt"), Text: "Run gofmt", Role: domain.RunWorker}
	_, _, err := f.svc.AddRule(t.Context(), f.l3, req)
	if !errors.Is(err, errNoMessageVerifier) {
		t.Fatalf("no check set up: %v", err)
	}
	f.verifyAlice()
	req.Quote = "never said"
	if _, _, err = f.svc.AddRule(t.Context(), f.l3, req); !errors.Is(err, errMessageNotConfirmed) {
		t.Fatalf("not verified: %v", err)
	}
	req.Quote = "the key is ghp_" + strings.Repeat("a1B2", 9)
	if _, _, err = f.svc.AddRule(t.Context(), f.l3, req); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("secret in the quote: %v", err)
	}
	equal(t, "refused rules wrote nothing", len(unwrap(f.svc.Rules(t.Context()))(t)), 0)

	req.Quote = "always run gofmt"
	rule, _, err := f.svc.AddRule(t.Context(), f.l3, req)
	check(t, err)
	equal(t, "state", rule.State, domain.RuleActive)
	equal(t, "person", rule.Person(), f.owner.ID)
	equal(t, "author", rule.Author, f.l3)
	equal(t, "quote", rule.Relay.Quote, req.Quote)

	// A person writes also while a hosted supervisor holds the lease of the planner.
	unwrap(f.svc.SwitchL3(t.Context(), f.owner, L3SwitchRequest{Mode: domain.L3Hosted, Runtime: "fake", ExpectedEpoch: ptr(int64(0))}))(t)
	direct, _, err := f.svc.AddRule(t.Context(), f.owner, AddRuleRequest{Text: "Keep diffs small", Role: domain.RunReviewer})
	check(t, err)
	equal(t, "a person needs neither quote nor comparison", direct.State, domain.RuleActive)
	equal(t, "own rule", direct.Person(), f.owner.ID)
}

func TestPersonRuleReachesEveryItemBesideTwoComparisons(t *testing.T) {
	f := newRuleFixture(t)
	f.verifyAlice()
	for _, text := range []string{"First trial", "Second trial"} {
		_, _, err := f.svc.AddRule(t.Context(), f.l3, AddRuleRequest{Text: text, Role: domain.RunWorker, Why: "trial"})
		check(t, err)
	}
	rule, _, err := f.svc.AddRule(t.Context(), f.l3, AddRuleRequest{
		MessageRelay: aliceSays("say what you tested"), Text: "Name the tests", Role: "worker, supervisor",
	})
	check(t, err)
	equal(t, "readers", rule.Role, domain.RunRole("supervisor,worker"))
	for i := range 12 {
		if d := f.createItem(fmt.Sprintf("item %d", i)); !f.brief(domain.RunWorker, d).Carries(rule.ID) {
			t.Fatalf("item %s lacks the rule of a person", d.ID)
		}
	}
	brief := unwrap(f.svc.L3Brief(t.Context(), f.l3, ""))(t)
	if len(brief.Rules) != 1 || brief.Rules[0].Text != rule.Text || brief.Rules[0].From != "alice" {
		t.Fatalf("supervisor brief rules = %+v", brief.Rules)
	}
	f.clock.at = f.clock.at.Add(genome.RuleExpiryAfter)
	check(t, f.svc.Sweep(t.Context()))
	rules := unwrap(f.svc.Rules(t.Context()))(t)
	equal(t, "rules after 30 days", len(rules), 3)
	for _, r := range rules {
		if r.Rule.ID == rule.ID {
			if r.Rule.State != domain.RuleActive || r.Rule.DeletionCandidate || r.Comparison != nil {
				t.Fatalf("the rule of the person must stand, unexpired and not compared: %+v", r)
			}
		} else if r.Comparison == nil || r.Comparison.Verdict != evolution.ComparisonVerdictProposeRemove {
			t.Fatalf("trial without an effect must be proposed for removal: %+v", r)
		}
	}
}

func TestRuleAgainTellsNotReachedFromNotFollowed(t *testing.T) {
	f := newRuleFixture(t)
	f.verifyAlice()
	ctx := t.Context()
	older := f.createItem("older item")
	unwrap(f.svc.L3Brief(ctx, f.l3, ""))(t)
	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{MessageRelay: aliceSays("run the tests"), Text: "Run the tests", Role: domain.RunWorker})
	check(t, err)
	own, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{MessageRelay: aliceSays("answer in one line"), Text: "Answer in one line", Role: domain.ReaderSupervisor})
	check(t, err)
	newer := f.createItem("newer item")

	again := func(ruleID domain.ID, item *domain.ID, want string) domain.RuleRepetition {
		t.Helper()
		f.clock.at = f.clock.at.Add(24 * time.Hour)
		out := unwrap(f.svc.RepeatRule(ctx, f.l3, RepeatRuleRequest{MessageRelay: aliceSays("I said so"), RuleID: ruleID, DossierID: item}))(t)
		equal(t, "case", out.Case, want)
		return out
	}
	again(rule.ID, &older.ID, domain.RuleNotReached)
	again(own.ID, nil, domain.RuleNotReached) // the supervisor read its brief before the rule
	// Reading the brief of another member does not count as reading one's own.
	if _, err := f.svc.L3Brief(ctx, f.l3, "carol"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another member's brief = %v", err)
	}
	again(own.ID, nil, domain.RuleNotReached)
	unwrap(f.svc.L3Brief(ctx, f.l3, ""))(t)
	unwrap(f.svc.L3Brief(ctx, f.l3, ""))(t)
	reads := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventL3BriefGenerated}}))(t)
	equal(t, "one record for each version read", len(reads), 2)
	again(own.ID, nil, domain.RuleNotFollowed)
	last := again(rule.ID, &newer.ID, domain.RuleNotFollowed)
	equal(t, "counts", last.Rule.RuleRepeats.String(), "said 3x, last 2030-05-06, not reached 1, not followed 1")

	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "no second rule", len(rules), 2)
	equal(t, "the most repeated first", rules[0].Rule.ID, own.ID)
	equal(t, "brief shows the count", unwrap(f.svc.L3Brief(ctx, f.l3, ""))(t).Rules[0].TimesSaid, 4)
	if _, err := f.svc.RepeatRule(ctx, f.l3, RepeatRuleRequest{MessageRelay: aliceSays("again"), RuleID: rule.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a rule for workers needs the item: %v", err)
	}
	if _, err := f.svc.RepeatRule(ctx, f.l3, RepeatRuleRequest{RuleID: own.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a supervisor needs the words of the person: %v", err)
	}
	check(t, f.svc.Sweep(ctx))
	digest := strings.Join(f.pushed, "\n")
	first, second := strings.Index(digest, "said 4x"), strings.Index(digest, "said 3x")
	if first < 0 || second < first || strings.Count(digest, "said 4x") != 1 {
		t.Fatalf("digest lacks the repeated rules, the most repeated first:\n%s", digest)
	}
}

func TestRuleAgainOutsideTheTagsIsNotReached(t *testing.T) {
	f := newRuleFixture(t)
	f.createItem("seeds the policy pack")
	check(t, f.db.Update(t.Context(), func(tx store.Tx) error {
		_, err := f.svc.(*service).cfg.Genome.PromotePolicyPack(t.Context(), tx, f.owner, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern, SkipJustification: "seed",
			Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{ID: "ap", Tags: []string{"web"}, Text: "No inline styles"}}},
		}, f.clock.at)
		return err
	}))
	for tag, want := range map[string]string{"web": domain.RuleNotFollowed, "store": domain.RuleNotReached} {
		d := f.createItem("work on "+tag, tag)
		out := unwrap(f.svc.RepeatRule(t.Context(), f.owner, RepeatRuleRequest{RuleID: "ap", DossierID: &d.ID}))(t)
		equal(t, tag, out.Case, want)
	}
}

func TestRuleCapHoldsForEachReader(t *testing.T) {
	f := newRuleFixture(t)
	add := func(role domain.RunRole) error {
		_, _, err := f.svc.AddRule(t.Context(), f.owner, AddRuleRequest{Text: "Rule for " + string(role), Role: role})
		return err
	}
	for range genome.MaxGlobalRules {
		check(t, add(domain.RunWorker))
	}
	check(t, add(domain.ReaderSupervisor))
	for _, role := range []domain.RunRole{domain.RunWorker, "supervisor,worker"} {
		if err := add(role); !errors.Is(err, genome.ErrRuleCapExceeded) {
			t.Fatalf("16th rule for a worker as %q: %v", role, err)
		}
	}
}

func TestPersonRuleForReviewers(t *testing.T) {
	f := newRuleFixture(t)
	f.verifyAlice()
	ctx := t.Context()
	req := AddRuleRequest{MessageRelay: aliceSays("skip style remarks"), Text: "Ignore style", Role: domain.RunReviewer}
	looser, _, err := f.svc.AddRule(ctx, f.l3, req)
	check(t, err)
	equal(t, "a rule that may loosen reviews waits", looser.State, domain.RulePendingApproval)
	carol := domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}
	for _, other := range []domain.Principal{f.l3, carol} {
		if _, _, err := f.svc.DecideRule(ctx, other, looser.ID, true, ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s approved a rule of alice: %v", other.ID, err)
		}
	}
	_, _, err = f.svc.DecideRule(ctx, f.owner, looser.ID, true, "")
	check(t, err)

	req.Text, req.Stricter = "Ask for a test of every fix", true
	stricter, _, err := f.svc.AddRule(ctx, f.l3, req)
	check(t, err)
	if d := f.createItem("reviewed item"); !f.brief(domain.RunReviewer, d).Carries(stricter.ID) || !f.brief(domain.RunReviewer, d).Carries(looser.ID) {
		t.Fatal("reviewer brief lacks an approved or a stricter rule")
	}
	if _, _, err := f.svc.DecideRule(ctx, f.l3, stricter.ID, false, "", aliceSays("drop it")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("removing a rule for reviewers needs alice herself: %v", err)
	}
	unsaid, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{Text: "Own idea", Role: domain.RunReviewer, Why: "x", Stricter: true})
	check(t, err)
	equal(t, "without a person the statement has no effect", unsaid.State, domain.RulePendingApproval)
}

func TestOnlyThePersonRemovesTheirRule(t *testing.T) {
	f := newRuleFixture(t)
	f.verifyAlice()
	ctx := t.Context()
	add := func(text string) domain.GlobalRule {
		t.Helper()
		rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{MessageRelay: aliceSays(text), Text: text, Role: domain.RunWorker})
		check(t, err)
		return rule
	}
	rule := add("Write short commits")
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "alice") {
			t.Fatalf("%s: %v", what, err)
		}
	}
	carol := domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}
	_, _, err := f.svc.DecideRule(ctx, f.l3, rule.ID, false, "noise")
	refused("supervisor drops", err)
	_, _, err = f.svc.DecideRule(ctx, carol, rule.ID, false, "")
	refused("another person drops", err)
	for _, all := range []bool{false, true} {
		_, _, err = f.svc.AddRule(ctx, f.l3, AddRuleRequest{Text: "Shorter", Role: domain.RunWorker, Why: "x", ForAll: all, ReplaceRuleID: &rule.ID})
		refused(fmt.Sprintf("supervisor replaces, all=%t", all), err)
	}

	// A proposal that deletes the rule passes only with the approval of alice.
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		_, err := f.svc.(*service).cfg.Genome.PromotePolicyPack(ctx, tx, carol, genome.PromotePolicyRequest{
			ProposalID: ptr(domain.ID("p-1")), Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
			SkipJustification: "stale", DeletesRuleID: &rule.ID,
		}, f.clock.at)
		refused("proposal deletes", err)
		return nil
	}))

	// A rollback takes back everything but the rules of persons.
	trial, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{Text: "Trial", Role: domain.RunWorker, Why: "x"})
	check(t, err)
	_, err = f.svc.RollbackGenome(ctx, carol, RollbackGenomeRequest{Track: domain.TrackPolicyPack, ToVersion: ptr(int64(1))})
	check(t, err)
	d := f.createItem("after rollback")
	bc := f.brief(domain.RunWorker, d)
	if !bc.Carries(rule.ID) || len(unwrap(f.svc.Rules(ctx))(t)) != 1 {
		t.Fatalf("rollback must keep the rule of alice and drop %s: %+v", trial.ID, bc.GlobalRules)
	}

	_, _, err = f.svc.DecideRule(ctx, f.l3, rule.ID, false, "", aliceSays("forget the commits"))
	check(t, err)
	mine := add("Name the risk")
	_, _, err = f.svc.DecideRule(ctx, f.owner, mine.ID, false, "")
	check(t, err)
	equal(t, "message and veto removed both", len(unwrap(f.svc.Rules(ctx))(t)), 0)
}
