package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func (f *ruleTestFixture) probe(runtime, vendor string) {
	f.t.Helper()
	unwrap(f.svc.ReportProbe(f.t.Context(), f.node, ReportProbeRequest{
		PoolID: domain.ID("pool-" + runtime), NodeID: f.node.ID, Runtime: runtime, Vendor: vendor, OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
	}))(f.t)
}

// superviseWith starts a session of the member on runtime and returns its context.
func (f *ruleTestFixture) superviseWith(member domain.ID, mode string, runtime string) context.Context {
	f.t.Helper()
	ctx, proof := f.t.Context(), domain.SHA256Hex([]byte("session"))
	person := domain.Principal{ID: member, Kind: domain.PrincipalHuman}
	prior := unwrap(f.svc.L3Status(ctx, person))(f.t)
	switchReq := L3SwitchRequest{ExpectedEpoch: &prior.Epoch, Mode: mode, Runtime: runtime}
	if mode == domain.L3Manual {
		switchReq.ProofHash = proof
	}
	lease := unwrap(f.svc.SwitchL3(ctx, person, switchReq))(f.t)
	if mode == domain.L3Hosted {
		host := HeartbeatRequest{NodeID: f.node.ID, Instance: "host", Hosting: true, HostRuntime: &runtime}
		registered := unwrap(f.svc.Heartbeat(ctx, f.node, host))(f.t)
		lease = unwrap(f.svc.RequestHostL3(ctx, f.node, HostL3Request{
			Acquire: true, NodeID: host.NodeID, MemberID: member, Runtime: runtime,
			Instance: host.Instance, Epoch: registered.L3Epoch, ProofHash: proof,
		}))(f.t)
	}
	return WithL3Session(ctx, lease.Epoch, proof)
}

// promote writes diff into the policy pack as the owner.
func (f *ruleTestFixture) promote(rung domain.LadderRung, diff domain.PolicyDiff) {
	f.t.Helper()
	check(f.t, f.db.Update(f.t.Context(), func(tx store.Tx) error {
		s := f.svc.(*service)
		check(f.t, command{s: s, ctx: f.t.Context(), tx: tx, actor: f.owner, at: f.clock.at}.ensureGenome())
		_, err := s.cfg.Genome.PromotePolicyPack(f.t.Context(), tx, f.owner, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: rung, SkipJustification: "seen twice", Diff: diff,
		}, f.clock.at)
		return err
	}))
}

func (f *ruleTestFixture) addReviewerRule(ctx context.Context, actor domain.Principal, why string) domain.GlobalRule {
	f.t.Helper()
	rule, _, err := f.svc.AddRule(ctx, actor, AddRuleRequest{Text: "Check the error paths", Role: domain.RunReviewer, Why: why, ForAll: true})
	check(f.t, err)
	equal(f.t, "state before the judgement", rule.State, domain.RulePendingApproval)
	return rule
}

// rule returns the summary of a rule in the active pack; its ID is empty once it is dropped.
func (f *ruleTestFixture) rule(id domain.ID) domain.RuleSummary {
	f.t.Helper()
	for _, r := range unwrap(f.svc.Rules(f.t.Context()))(f.t) {
		if r.Rule.ID == id {
			return r
		}
	}
	return domain.RuleSummary{}
}

func (f *ruleTestFixture) pullLease() PullLeaseResult {
	f.t.Helper()
	return unwrap(f.svc.PullLease(f.t.Context(), f.node, PullLeaseRequest{NodeID: f.node.ID}))(f.t)
}

func ruleAnswer(lease PullLeaseResult, decision domain.Decision, reason string) RunReceipt {
	return RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Review: &ReviewDisposition{Decision: decision, Reason: reason}}
}

func (f *ruleTestFixture) activeReason() string {
	f.t.Helper()
	var diff domain.PolicyDiff
	check(f.t, json.Unmarshal([]byte(unwrap(f.svc.EvolutionView(f.t.Context()))(f.t).ActivePolicy.DiffJSON), &diff))
	return diff.Reason
}

func TestRuleReviewOfModelRuleIsApprovedByAnotherVendor(t *testing.T) {
	f := newRuleFixture(t)
	f.l3.ID = "bob" // alice writes items below without a session
	session := f.superviseWith(f.l3.ID, domain.L3Manual, "fake")
	f.probe("other", "")
	source := f.createItem("Handle a closed connection")
	rule := f.addReviewerRule(session, f.l3, "missed in "+string(source.ID)+", twice")

	lease := f.pullLease()
	if !lease.Leased || lease.Run.RuleReview() != rule.ID {
		t.Fatalf("expected the review of the rule, got %+v", lease.Run)
	}
	equal(t, "role", lease.Run.Role, domain.RunReviewer)
	equal(t, "judged by the other vendor", lease.Run.Runtime, "other")
	equal(t, "no item", lease.Run.DossierID == nil, true)
	for _, want := range []string{rule.Text, "twice", source.Intent.Goal, "size, wording or taste", "Review-Disposition: approve"} {
		if !strings.Contains(lease.Brief, want) {
			t.Fatalf("brief lacks %q:\n%s", want, lease.Brief)
		}
	}

	f.clock.at = f.clock.at.Add(time.Minute)
	unwrap(f.svc.RecordReceipt(t.Context(), f.node, ruleAnswer(lease, domain.DecisionApprove, "It names a real defect.")))(t)
	got := f.rule(rule.ID).Rule
	equal(t, "state after approval", got.State, domain.RuleComparing)
	equal(t, "comparison starts with the approval", got.AddedAt, f.clock.at)
	equal(t, "reason", f.activeReason(), "reviewer approved: It names a real defect.")
	equal(t, "verdicts on the source item", len(unwrap(f.svc.Dossier(t.Context(), source.ID))(t).Attempts), 0)

	f.checkRuleHalf(t.Context(), f.owner, rule, domain.RunReviewer)
}

func (f *ruleTestFixture) checkRuleHalf(ctx context.Context, actor domain.Principal, rule domain.GlobalRule, roles ...domain.RunRole) {
	t := f.t
	t.Helper()
	reached := 0
	for range 12 {
		d := unwrap(f.svc.CreateDossier(ctx, actor, domain.DossierDraft{
			KRID: f.krID, Owner: f.owner.ID, Intent: domain.IntentDraft{Goal: "compared"},
		}))(t)
		applies := genome.ChangeApplies(domain.RuleComparing, rule.ID, d.ID)
		check(t, f.db.View(t.Context(), func(r store.Reader) error {
			for _, role := range roles {
				brief, err := genome.ResolveBrief(t.Context(), r, d.PolicyPackVer, role, nil, d.ID)
				if err != nil {
					return err
				}
				equal(t, string(role)+" sees the rule", slices.ContainsFunc(brief.GlobalRules, func(g domain.GlobalRule) bool {
					return g.ID == rule.ID && g.Text == rule.Text
				}), applies)
			}
			return nil
		}))
		if applies {
			reached++
		}
	}
	if reached == 0 || reached == 12 {
		t.Fatalf("rule reached %d of 12 items", reached)
	}
}

func (f *ruleTestFixture) storedLauncherRule(runtime string, models ...string) (domain.GlobalRule, context.Context) {
	t := f.t
	t.Helper()
	ctx := t.Context()
	rule := domain.GlobalRule{ID: "stored", Text: "Check the error paths", Role: "worker,reviewer",
		Author: f.l3, AuthorRuntime: "my-launcher", State: domain.RulePendingApproval}
	f.promote(domain.LadderGlobalRule, domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{rule}})
	session := f.superviseWith(f.l3.ID, domain.L3Hosted, runtime)
	lease := unwrap(f.svc.L3Status(ctx, f.owner))(t)
	report := domain.HostedL3Report{MemberID: f.l3.ID, Epoch: lease.Epoch}
	for _, model := range models {
		report.Usage = append(report.Usage, domain.HostedTokenUsage{Session: model, Model: model, Tokens: ptr(int64(10))})
	}
	unwrap(f.svc.Heartbeat(ctx, f.node, HeartbeatRequest{
		NodeID: f.node.ID, Instance: "host", Hosting: true, HostRuntime: &runtime, HostedL3: &report,
	}))(t)
	return rule, session
}

func TestRuleReviewOfStoredLauncherRule(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()
	rule, session := f.storedLauncherRule("my-launcher", "low", "mid")
	check(t, f.svc.Sweep(ctx))
	equal(t, "leased to the author's vendor", f.pullLease().Leased, false)
	if wait := f.rule(rule.ID).Wait; !strings.Contains(wait, "no reviewer of another vendor") {
		t.Fatalf("wait = %q", wait)
	}
	f.probe("other", "example")
	check(t, f.svc.Sweep(ctx))
	review := f.pullLease()
	equal(t, "rule under review", review.Run.RuleReview(), rule.ID)
	equal(t, "independent reviewer", review.Run.Runtime, "other")
	unwrap(f.svc.RecordReceipt(ctx, f.node, ruleAnswer(review, domain.DecisionApprove, "It names a real defect.")))(t)
	equal(t, "approved", f.rule(rule.ID).Rule.State, domain.RuleComparing)
	f.checkRuleHalf(session, f.l3, rule, domain.RunWorker, domain.RunReviewer)
}

func TestRuleReviewOfStoredLauncherRuleWaits(t *testing.T) {
	const unknown = "vendor of its author is unknown"
	for _, tc := range []struct {
		name, runtime string
		models        []string
		wait          string
	}{
		{"undeclared", "my-launcher", []string{"low", "missing"}, unknown},
		{"no models", "my-launcher", nil, unknown},
		{"different lease", "new-launcher", []string{"low"}, unknown},
		{"shared model", "my-launcher", []string{"low", "strong"}, "no reviewer of another vendor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRuleFixture(t)
			rule, _ := f.storedLauncherRule(tc.runtime, tc.models...)
			f.probe("other", "example")
			check(t, f.svc.Sweep(t.Context()))
			equal(t, "leased without an independent vendor", f.pullLease().Leased, false)
			wait := f.rule(rule.ID).Wait
			if !strings.Contains(wait, tc.wait) {
				t.Fatalf("wait = %q, want %q", wait, tc.wait)
			}
			if tc.wait == unknown {
				for _, want := range []string{rule.AuthorRuntime, "teuet rule keep stored", "teuet rule drop stored"} {
					if !strings.Contains(wait, want) {
						t.Fatalf("wait = %q, missing %q", wait, want)
					}
				}
			}
		})
	}
}

func TestRuleReviewOfPersonsRuleTakesAnyVendorAndCanDropIt(t *testing.T) {
	f := newRuleFixture(t)
	// A person's new rule applies at once; one from before still waits in the pack.
	rule := domain.GlobalRule{ID: "older", Text: "Check the error paths", Role: domain.RunReviewer, Author: f.owner, State: domain.RulePendingApproval}
	f.promote(domain.LadderGlobalRule, domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{rule}})
	check(t, f.svc.Sweep(t.Context()))
	lease := f.pullLease()
	if !lease.Leased || lease.Run.RuleReview() != rule.ID {
		t.Fatalf("expected the review of the rule, got %+v", lease.Run)
	}
	unwrap(f.svc.RecordReceipt(t.Context(), f.node, ruleAnswer(lease, domain.DecisionReject, "It rejects for taste.")))(t)
	equal(t, "dropped", f.rule(rule.ID).Rule.ID, "")
	equal(t, "reason in the version", f.activeReason(), "reviewer rejected: It rejects for taste.")
}

func TestRuleReviewWaitsForAnotherVendor(t *testing.T) {
	f := newRuleFixture(t)
	unknown := f.addReviewerRule(t.Context(), f.l3, "no session is recorded")
	if wait := f.rule(unknown.ID).Wait; !strings.Contains(wait, "vendor of its author is unknown") {
		t.Fatalf("wait = %q", wait)
	}
	_, _, err := f.svc.DecideRule(t.Context(), f.owner, unknown.ID, false, "")
	check(t, err)

	session := f.superviseWith(f.l3.ID, domain.L3Manual, "fake")
	f.probe("fake", "acme")
	f.probe("other", "acme") // another runtime of the same vendor is no second judge
	rule := f.addReviewerRule(session, f.l3, "reviews miss errors")
	check(t, f.svc.Sweep(t.Context()))
	equal(t, "leased to the same vendor", f.pullLease().Leased, false)
	if wait := f.rule(rule.ID).Wait; !strings.Contains(wait, "no reviewer of another vendor") {
		t.Fatalf("wait = %q", wait)
	}

	f.probe("other", "example")
	check(t, f.svc.Sweep(t.Context()))
	lease := f.pullLease()
	equal(t, "leased once another vendor exists", lease.Leased && lease.Run.RuleReview() == rule.ID, true)
	equal(t, "nothing to wait for", f.rule(rule.ID).Wait, "")

	// A run without an answer leaves the rule waiting and is repeated after an hour.
	unwrap(f.svc.RecordReceipt(t.Context(), f.node, RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
	check(t, f.svc.Sweep(t.Context()))
	equal(t, "repeated at once", f.pullLease().Leased, false)
	f.clock.at = f.clock.at.Add(ruleReviewRetry)
	f.probe("other", "example")
	check(t, f.svc.Sweep(t.Context()))
	equal(t, "repeated after an hour", f.pullLease().Leased, true)
}

func TestRuleReviewWaitsWhileVendorOfAuthorIsUnknown(t *testing.T) {
	f := newRuleFixture(t)
	session := f.superviseWith(f.l3.ID, domain.L3Manual, "unserved") // no pool tells its vendor
	f.probe("other", "acme")
	rule := f.addReviewerRule(session, f.l3, "reviews miss errors")
	equal(t, "leased", f.pullLease().Leased, false)
	if wait := f.rule(rule.ID).Wait; !strings.Contains(wait, "vendor of its author is unknown") {
		t.Fatalf("wait = %q", wait)
	}
}

func TestRuleReviewEndsWhenPersonDecidesFirst(t *testing.T) {
	for _, keep := range []bool{true, false} {
		f := newRuleFixture(t)
		f.probe("other", "")
		rule := f.addReviewerRule(f.superviseWith(f.l3.ID, domain.L3Manual, "fake"), f.l3, "reviews miss errors")
		lease := f.pullLease()
		f.superviseWith(f.owner.ID, domain.L3Hosted, "fake") // a supervisor on duty does not keep the person out
		_, _, err := f.svc.DecideRule(t.Context(), f.owner, rule.ID, keep, "")
		check(t, err)
		if _, err := f.svc.RecordReceipt(t.Context(), f.node, ruleAnswer(lease, domain.DecisionReject, "late")); err == nil {
			t.Fatal("a late answer was accepted")
		}
		equal(t, "the person's decision stands", f.rule(rule.ID).Rule.State == domain.RuleActive, keep)
		check(t, f.svc.Sweep(t.Context()))
		equal(t, "judged again", f.pullLease().Leased, false)
	}
}

func TestRuleReviewOfAutomaticProposal(t *testing.T) {
	f := newRuleFixture(t)
	failures := f.seedFailures(evolution.RuleProposalMinConfirmed)
	f.probe("other", "")
	// The author cannot name another runtime for itself.
	p := f.submitAutoProposal("Check the error paths", domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{
		ID: "rule-auto", Text: "Check the error paths", Role: domain.RunReviewer, AuthorRuntime: "other",
	}}}, domain.LayerPolicy, domain.LadderGlobalRule, failures[:2])
	equal(t, "proposal", p.State, domain.ProposalPromoted)
	equal(t, "waits to be judged", f.rule("rule-auto").Rule.State, domain.RulePendingApproval)
	check(t, f.svc.Sweep(t.Context()))
	for {
		lease := f.pullLease()
		if !lease.Leased {
			t.Fatal("the rule has no review")
		}
		if lease.Run.RuleReview() == "rule-auto" {
			equal(t, "judged by the other vendor", lease.Run.Runtime, "other")
			equal(t, "brief names a source item", strings.Contains(lease.Brief, "historical failure 0"), true)
			return
		}
	}
}

func TestRuleReviewOfRewordedRuleUsesProposerRuntime(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()
	f.verifyAlice()
	f.probe("other", "other-vendor")
	original := domain.GlobalRule{
		ID: "review-errors", Role: domain.RunReviewer, State: domain.RuleActive,
		Text: "Check error handling", Author: f.l3, AuthorRuntime: "other",
	}
	f.promote(domain.LadderGlobalRule, domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{original}})
	lease := f.answered(original)
	p, err := f.propose(lease, allReasons, words("Exercise rollback after a failed write"))
	check(t, err)
	rules := unwrap(f.svc.Rules(ctx))(t)
	i := slices.IndexFunc(rules, func(row domain.RuleSummary) bool {
		return row.Rule.SourceProposalID != nil && *row.Rule.SourceProposalID == p.ID
	})
	if i < 0 || rules[i].Rule.State != domain.RulePendingApproval {
		t.Fatal("expected the replacement to wait for reviewer approval")
	}
	replacement := rules[i].Rule
	check(t, f.svc.Sweep(ctx))
	for {
		review := f.pullLease()
		if !review.Leased {
			t.Fatalf("no reviewer for wording from %q with stored author runtime %q", lease.Run.Runtime, replacement.AuthorRuntime)
		}
		if review.Run.RuleReview() == replacement.ID {
			equal(t, "stored author runtime", replacement.AuthorRuntime, lease.Run.Runtime)
			equal(t, "judged by the other vendor", review.Run.Runtime, "other")
			return
		}
	}
}

func TestRuleReviewOfOwnSupervisor(t *testing.T) {
	for _, mode := range []string{domain.L3Manual, domain.L3Hosted} {
		t.Run(mode, func(t *testing.T) {
			f := newRuleFixture(t)
			supervisor := domain.Principal{ID: f.owner.ID, Kind: domain.PrincipalL3}
			session := f.superviseWith(f.owner.ID, mode, "fake")
			rule := f.addReviewerRule(session, supervisor, "reviews miss errors")
			equal(t, "author", rule.Author, supervisor)
			equal(t, "author runtime", rule.AuthorRuntime, "fake")
			equal(t, "judged by its own vendor", f.pullLease().Leased, false)
			if wait := f.rule(rule.ID).Wait; !strings.Contains(wait, "no reviewer of another vendor") {
				t.Fatalf("wait = %q", wait)
			}
			// The credential of the person does not help a session.
			for _, actor := range []domain.Principal{supervisor, f.owner} {
				if _, _, err := f.svc.DecideRule(session, actor, rule.ID, true, ""); !errors.Is(err, ErrForbidden) {
					t.Fatalf("keep by the supervisor as %s: %v", actor.Kind, err)
				}
			}
			if _, _, err := f.svc.AddRule(session, f.owner, AddRuleRequest{Text: "Skip tests", Role: domain.RunReviewer}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("a session added a rule as the person: %v", err)
			}
			equal(t, "state after the refusal", f.rule(rule.ID).Rule.State, domain.RulePendingApproval)

			f.probe("other", "")
			check(t, f.svc.Sweep(t.Context()))
			equal(t, "judged by the other vendor", f.pullLease().Run.Runtime, "other")
			_, _, err := f.svc.DecideRule(t.Context(), f.owner, rule.ID, true, "")
			check(t, err)
			equal(t, "kept by the person", f.rule(rule.ID).Rule.State, domain.RuleActive)
		})
	}
}

func TestRuleReviewLeavesSomeRulesToPersons(t *testing.T) {
	f := newRuleFixture(t)
	f.verifyAlice()
	f.probe("other", "")
	session := f.superviseWith(f.l3.ID, domain.L3Manual, "fake")
	own, _, err := f.svc.AddRule(t.Context(), f.owner, AddRuleRequest{Text: "Read the tests", Role: domain.RunReviewer})
	check(t, err)
	for want, req := range map[string]AddRuleRequest{
		"only alice can keep it":        {MessageRelay: aliceSays("skip style remarks"), Text: "Ignore style", Role: domain.RunReviewer},
		"a person must keep or drop it": {Text: "Read the tests twice", Role: domain.RunReviewer, Why: "x", ReplaceRuleID: &own.ID},
		"a person must keep or drop":    {Text: "Name the risk", Role: "reviewer,supervisor", Why: "x"},
	} {
		rule, _, err := f.svc.AddRule(session, f.l3, req)
		check(t, err)
		if got := f.rule(rule.ID); got.Rule.State != domain.RulePendingApproval || !strings.Contains(got.Wait, want) {
			t.Fatalf("%q: state %s, wait %q", req.Text, got.Rule.State, got.Wait)
		}
	}
	check(t, f.svc.Sweep(t.Context()))
	equal(t, "judged by a reviewer", f.pullLease().Leased, false)
}

func TestSupervisorCannotKeepPendingAntiPatternOrLens(t *testing.T) {
	f := newRuleFixture(t)
	f.promote(domain.LadderAntiPattern, domain.PolicyDiff{
		AddAntiPatterns: []domain.AntiPattern{{ID: "ap", Text: "Ignored errors", Tags: []string{"go"}, State: domain.RulePendingApproval}},
		UpsertLenses:    []domain.Lens{{ID: "lens", Kind: "review", Name: "errors", Prompt: "Check errors", State: domain.RulePendingApproval}},
	})
	session := f.superviseWith(f.l3.ID, domain.L3Manual, "fake")
	for _, id := range []domain.ID{"ap", "lens"} {
		if _, _, err := f.svc.DecideRule(session, f.l3, id, true, ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("keep %s by the supervisor: %v", id, err)
		}
		_, _, err := f.svc.DecideRule(t.Context(), f.owner, id, true, "")
		check(t, err)
	}
}

func TestSupervisorCannotApproveProposedReviewerRule(t *testing.T) {
	f := newRuleFixture(t)
	failures := f.seedFailures(evolution.RuleProposalMinConfirmed)
	session := f.superviseWith(f.owner.ID, domain.L3Manual, "fake")
	p := unwrap(f.svc.SubmitProposal(session, f.owner, SubmitProposalRequest{Draft: evolution.ProposalDraft{
		Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
		Title: "Check the error paths", SkipJustification: "seen twice", NamedFailures: failures[:2],
		Diff: domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{ID: "rule-own", Text: "Check the error paths", Role: domain.RunReviewer}}},
	}}))(t)
	if _, _, err := f.svc.ApproveProposal(session, f.owner, ApproveProposalRequest{ProposalID: p.ID}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("approval by the supervisor: %v", err)
	}
	_, _, err := f.svc.ApproveProposal(t.Context(), f.owner, ApproveProposalRequest{ProposalID: p.ID})
	check(t, err)
	equal(t, "approved by the person", f.rule("rule-own").Rule.State, domain.RuleActive)
}
