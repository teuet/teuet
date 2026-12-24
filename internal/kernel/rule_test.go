package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

type ruleTestFixture struct {
	t      *testing.T
	db     store.Database
	clock  *manualClock
	ids    *sequentialIDs
	svc    Service
	owner  domain.Principal
	l3     domain.Principal
	node   domain.Principal
	krID   domain.ID
	pushed []string
}

func newRuleFixture(t *testing.T) *ruleTestFixture {
	t.Helper()
	return newRuleFixtureAt(t, ":memory:")
}

func newRuleFixtureAt(t *testing.T, path string) *ruleTestFixture {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, path))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 5, 1, 9, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	f := &ruleTestFixture{
		t:     t,
		db:    db,
		clock: clock,
		ids:   ids,
		owner: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
		l3:    domain.Principal{ID: "bob", Kind: domain.PrincipalL3},
		node:  domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode},
	}
	notify := inbox.NotifyFunc(func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		f.pushed = append(f.pushed, text)
		return true, "", nil
	})
	cfg := NewFleetConfig(db, clock, ids, notify, 0)
	f.svc = New(db, clock, ids, cfg, steer.New(ids), nil)

	unwrap(f.svc.RegisterNode(ctx, f.owner, RegisterNodeRequest{
		ID: f.node.ID, Owner: f.owner.ID, TokenHash: domain.SHA256Hex([]byte("node-secret")),
		AcceptFrom: []domain.ID{f.owner.ID}, Runtimes: []string{"fake", "other"},
	}))(t)
	unwrap(f.svc.ReportProbe(ctx, f.node, ReportProbeRequest{
		PoolID: "pool-1", NodeID: f.node.ID, Runtime: "fake",
		ModelCapabilities: []domain.ModelCapability{
			{Name: "low", Tier: domain.TierLow},
			{Name: "mid", Tier: domain.TierMid},
			{Name: "strong", Tier: domain.TierStrong},
		},
		OK: true,
	}))(t)
	unwrap(f.svc.UpsertMember(ctx, f.owner, UpsertMemberRequest{
		MemberID: f.owner.ID, Timezone: "UTC",
	}))(t)
	obj := unwrap(f.svc.CreateObjective(ctx, f.owner, "Improve fleet quality", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(ctx, f.owner, obj.ID, "Keep rules effective"))(t)
	f.krID = kr.ID
	return f
}

func (f *ruleTestFixture) createItem(goal string, tags ...string) domain.Dossier {
	f.t.Helper()
	return unwrap(f.svc.CreateDossier(f.t.Context(), f.owner, domain.DossierDraft{
		KRID: f.krID, Owner: f.owner.ID, Tags: tags,
		Intent: domain.IntentDraft{Goal: goal},
	}))(f.t)
}

func (f *ruleTestFixture) submitAutoProposal(title string, diff domain.PolicyDiff, layer domain.EvolutionLayer, rung domain.LadderRung, failures []domain.ID) domain.Proposal {
	f.t.Helper()
	ctx := f.t.Context()
	run := domain.Run{
		ID: f.ids.NewID(), Role: domain.RunProposer, NodeID: f.node.ID, Runtime: "fake",
		LeaseEpoch: 1, LeaseExpiresAt: ptr(f.clock.at.Add(time.Hour)), QueuedAt: f.clock.at,
		RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
	}
	check(f.t, f.db.Update(ctx, func(tx store.Tx) error {
		c := command{s: f.svc.(*service), ctx: ctx, actor: l0, at: f.clock.at}
		return tx.InsertRun(ctx, run, c.event(domain.EventRunLeased, domain.EntityRun, run.ID, nil))
	}))
	return unwrap(f.svc.SubmitProposal(ctx, f.node, SubmitProposalRequest{
		RunID: &run.ID, LeaseEpoch: run.LeaseEpoch,
		Draft: evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: layer, LadderRung: rung,
			SkipJustification: "Recurrent issue across items", Title: title,
			NamedFailures: failures, Diff: diff, ProposerRunID: &run.ID,
		},
	}))(f.t)
}

func (f *ruleTestFixture) seedFailures(n int) []domain.ID {
	f.t.Helper()
	ctx := f.t.Context()
	ids := make([]domain.ID, 0, n)
	for i := range n {
		d := f.createItem(fmt.Sprintf("historical failure %d", i), "service")
		// Mark confirmed with a defect so the signal cluster passes recurrence checks.
		art := artifact(domain.ArtifactCommit, fmt.Sprintf("delivery-%d", i))
		check(f.t, f.db.Update(ctx, func(tx store.Tx) error {
			c := command{s: f.svc.(*service), ctx: ctx, actor: l0, at: f.clock.at}
			if err := tx.InsertArtifact(ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256), nil)); err != nil {
				return err
			}
			prevRev := d.Rev
			d.Rev++
			d.State = domain.DossierConfirmed
			d.Delivery = &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: f.clock.at}
			d.ConfirmedAt = ptr(f.clock.at)
			d.ConfirmBasis = ptr(domain.ConfirmHuman)
			ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID)
			ev.DossierRev = &d.Rev
			return tx.UpdateDossier(ctx, prevRev, d, ev)
		}))
		ids = append(ids, d.ID)
	}
	// Three defects across two items satisfy recurrence threshold.
	check(f.t, f.svc.ReportDefect(ctx, f.owner, DefectReport{DossierID: ids[0]}))
	check(f.t, f.svc.ReportDefect(ctx, f.owner, DefectReport{DossierID: ids[1]}))
	artifactEvidence := artifact(domain.ArtifactCommit, "delivery-0").SHA256
	check(f.t, f.svc.ReportDefect(ctx, f.owner, DefectReport{DossierID: ids[0], EvidenceSHA256: &artifactEvidence}))
	return ids
}

func TestRulesFixedHalvesAndTwoAtATimeAcrossRulesAndProposals(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()
	failures := f.seedFailures(2)

	// 1. Supervisor adds a comparing worker rule (slot 1 of 2).
	rule1, v2, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Run focused package tests first", Role: domain.RunWorker, Why: "items 1 and 2",
	})
	check(t, err)
	equal(t, "rule1 state", rule1.State, domain.RuleComparing)
	equal(t, "rule1 author", rule1.Author, f.l3)
	equal(t, "rule1 version label", v2.Label, "policy-v2")

	// 2. Automatic proposal adds an anti-pattern -> enters active policy pack immediately (slot 2 of 2)
	// without any start command or approval.
	ap1 := domain.AntiPattern{ID: "ap-scope-1", Tags: []string{"service"}, Text: "Avoid rewriting unrelated handlers"}
	p1 := f.submitAutoProposal("Keep service handlers narrow", domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{ap1}}, domain.LayerPolicy, domain.LadderAntiPattern, failures)
	equal(t, "auto anti-pattern proposal promoted into comparison", p1.State, domain.ProposalPromoted)

	// 3. Both slots are now taken across rules + proposals: a 3rd direct rule is rejected.
	_, _, err = f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Third competing rule", Role: domain.RunWorker, Why: "should fail",
	})
	if !errors.Is(err, genome.ErrComparingCapExceeded) {
		t.Fatalf("expected ErrComparingCapExceeded, got %v", err)
	}

	// 4. A 3rd automatic proposal waits in draft until a slot frees.
	ap2 := domain.AntiPattern{ID: "ap-scope-2", Tags: []string{"service"}, Text: "Avoid adding unused flags"}
	p2 := f.submitAutoProposal("Keep flags lean", domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{ap2}}, domain.LayerPolicy, domain.LadderAntiPattern, failures)
	equal(t, "waiting proposal stays draft", p2.State, domain.ProposalDraft)

	// 5. Create items and pull real worker briefs: halves match sha256(item|change) and stay fixed.
	var r1In, r1Out, ap1In, ap1Out int
	items := make([]domain.Dossier, 12)
	for i := range items {
		items[i] = f.createItem(fmt.Sprintf("service work %d", i), "service")
		equal(t, "pinned to policy-v3", items[i].PolicyPackVer, "policy-v3")
	}
	check(t, f.svc.Sweep(ctx))
	for range len(items) {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil || lease.Run.Role != domain.RunWorker {
			t.Fatalf("expected worker lease, got %+v", lease)
		}
		id := *lease.Run.DossierID
		wantR1 := genome.ChangeApplies(domain.RuleComparing, rule1.ID, id)
		wantAP1 := genome.ChangeApplies(domain.RuleComparing, ap1.ID, id)
		equal(t, "worker brief matches rule1 half", strings.Contains(lease.Brief, rule1.Text), wantR1)
		equal(t, "worker brief matches ap1 half", strings.Contains(lease.Brief, ap1.Text), wantAP1)
		if wantR1 {
			r1In++
		} else {
			r1Out++
		}
		if wantAP1 {
			ap1In++
		} else {
			ap1Out++
		}
		// Halves are deterministic for the same item across calls.
		equal(t, "fixed half repeat check", genome.ChangeApplies(domain.RuleComparing, rule1.ID, id), wantR1)
	}
	if r1In == 0 || r1Out == 0 || ap1In == 0 || ap1Out == 0 {
		t.Fatalf("expected both halves populated: r1=(%d,%d) ap1=(%d,%d)", r1In, r1Out, ap1In, ap1Out)
	}

	// 6. Keeping rule1 frees one slot; Sweep automatically starts the waiting proposal p2.
	_, kept, err := f.svc.DecideRule(ctx, f.l3, rule1.ID, true, "helped")
	check(t, err)
	equal(t, "keep version", kept.Label, "policy-v4")
	check(t, f.svc.Sweep(ctx))
	props := unwrap(f.svc.Proposals(ctx, nil))(t)
	for _, p := range props {
		if p.ID == p2.ID {
			equal(t, "waiting proposal auto-started when slot opened", p.State, domain.ProposalPromoted)
		}
	}
	evo := unwrap(f.svc.EvolutionView(ctx))(t)
	equal(t, "policy advanced for waiting proposal", evo.ActivePolicy.Label, "policy-v5")
	foundAP2 := false
	for _, ap := range evo.AntiPatterns {
		if ap.ID == ap2.ID && ap.State == domain.RuleComparing {
			foundAP2 = true
		}
	}
	if !foundAP2 {
		t.Fatalf("expected waiting anti-pattern %s comparing in active policy: %+v", ap2.ID, evo.AntiPatterns)
	}
}

func TestRulesCapIncludesComparingAndReplace(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	var firstID domain.ID
	for i := range genome.MaxGlobalRules - 1 {
		r, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
			Text: fmt.Sprintf("Active rule %02d", i), Role: domain.RunWorker, Why: "baseline", ForAll: true,
		})
		check(t, err)
		if i == 0 {
			firstID = r.ID
		}
	}
	// 15th rule is under comparison.
	_, v15, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Comparing fifteenth rule", Role: domain.RunWorker, Why: "slot 15",
	})
	check(t, err)

	// 16th rule without replacement must fail with ErrRuleCapExceeded and write nothing.
	_, _, err = f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Sixteenth rule", Role: domain.RunWorker, Why: "over cap", ForAll: true,
	})
	if !errors.Is(err, genome.ErrRuleCapExceeded) {
		t.Fatalf("expected ErrRuleCapExceeded at 15 rules including comparing, got %v", err)
	}
	evo := unwrap(f.svc.EvolutionView(ctx))(t)
	equal(t, "over-cap attempt wrote no version", evo.ActivePolicy.Version, v15.Version)

	// Replacing an existing rule succeeds at 15.
	_, _, err = f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Replacement rule", Role: domain.RunWorker, Why: "swap", ForAll: true, ReplaceRuleID: &firstID,
	})
	check(t, err)
	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "cap stays at 15 after replacement", len(rules), genome.MaxGlobalRules)
}

func TestRulesExpireAtSevenDaysBeforeSweepAndInDigest(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Temporary seven-day rule", Role: domain.RunWorker, Why: "trial",
	})
	check(t, err)

	// Create an item before the deadline that lands in the rule's treatment half.
	var oldItem domain.Dossier
	for i := range 20 {
		cand := f.createItem(fmt.Sprintf("before deadline %d", i))
		if genome.ChangeApplies(domain.RuleComparing, rule.ID, cand.ID) {
			oldItem = cand
			break
		}
	}
	if oldItem.ID == "" {
		t.Fatal("failed to find an item in the treatment half")
	}

	// Advance injected clock to exactly 7 days: rule stays comparing as propose_remove until the supervisor decides.
	f.clock.at = f.clock.at.Add(genome.RuleCompareWindow)
	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "rule still present at 7 days for supervisor decision", len(rules), 1)
	if rules[0].Comparison == nil {
		t.Fatal("missing comparison on 7-day rule")
	}
	equal(t, "verdict at 7 days", rules[0].Comparison.Verdict, evolution.ComparisonVerdictProposeRemove)
	if !strings.Contains(rules[0].Comparison.Summary, "no difference shown") {
		t.Fatalf("7-day summary = %q, want 'no difference shown'", rules[0].Comparison.Summary)
	}

	// Sweep notifies supervisor and includes the comparison in the daily digest.
	check(t, f.svc.Sweep(ctx))
	open := domain.AlertOpen
	var alerts []domain.Alert
	check(t, f.db.View(ctx, func(r store.Reader) error {
		var err error
		alerts, err = r.Alerts(ctx, &open)
		return err
	}))
	if !slices.ContainsFunc(alerts, func(a domain.Alert) bool {
		return a.Kind == domain.AlertRuleComparison && strings.Contains(a.Message, "no difference shown")
	}) {
		t.Fatalf("missing supervisor alert for 7-day propose_remove: %+v", alerts)
	}

	// Supervisor drops the rule; older item keeps its pin, new item does not get it.
	_, _, err = f.svc.DecideRule(ctx, f.l3, rule.ID, false, "no difference shown")
	check(t, err)
	newItem := f.createItem("after supervisor drop")
	var oldBrief, newBrief genome.BriefContext
	check(t, f.db.View(ctx, func(r store.Reader) error {
		var err error
		oldBrief, err = genome.ResolveBrief(ctx, r, oldItem.PolicyPackVer, domain.RunWorker, nil, oldItem.ID)
		if err != nil {
			return err
		}
		newBrief, err = genome.ResolveBrief(ctx, r, newItem.PolicyPackVer, domain.RunWorker, nil, newItem.ID)
		return err
	}))
	equal(t, "older item keeps dropped comparing rule", len(oldBrief.GlobalRules), 1)
	equal(t, "new item after drop does not get dropped rule", len(newBrief.GlobalRules), 0)

	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, f.svc.Sweep(ctx))
	digestText := strings.Join(f.pushed, "\n")
	if !strings.Contains(digestText, "no difference shown") {
		t.Fatalf("daily digest missing drop reason:\n%s", digestText)
	}
}

func TestRulesVetoAndDropReasonsInVersionAndDigest(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	r1, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{Text: "Rule one", Role: domain.RunWorker, Why: "check 1"})
	check(t, err)
	r2, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{Text: "Rule two", Role: domain.RunWorker, Why: "check 2"})
	check(t, err)

	// Supervisor drops r1 with an explicit reason.
	_, vDrop, err := f.svc.DecideRule(ctx, f.l3, r1.ID, false, "too noisy")
	check(t, err)
	equal(t, "drop author", vDrop.CreatedBy, f.l3)
	var dropDiff domain.PolicyDiff
	check(t, json.Unmarshal([]byte(vDrop.DiffJSON), &dropDiff))
	equal(t, "drop reason persisted in version", dropDiff.Reason, "too noisy")

	// Owner vetoes r2 without passing a reason -> defaults to owner_veto.
	_, vVeto, err := f.svc.DecideRule(ctx, f.owner, r2.ID, false, "")
	check(t, err)
	equal(t, "veto author", vVeto.CreatedBy, f.owner)
	var vetoDiff domain.PolicyDiff
	check(t, json.Unmarshal([]byte(vVeto.DiffJSON), &vetoDiff))
	equal(t, "veto reason persisted in version", vetoDiff.Reason, "owner_veto")

	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, f.svc.Sweep(ctx))
	digestText := strings.Join(f.pushed, "\n")
	if !strings.Contains(digestText, "too noisy") || !strings.Contains(digestText, "owner_veto") {
		t.Fatalf("daily digest missing drop/veto reasons:\n%s", digestText)
	}
}

func TestRulesReviewerRequiresHumanApproval(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	// Supervisor adding a reviewer rule (even with --all) stays pending_approval.
	revRule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Check edge cases on nil pointers", Role: domain.RunReviewer, Why: "review quality", ForAll: true,
	})
	check(t, err)
	equal(t, "reviewer rule starts pending_approval", revRule.State, domain.RulePendingApproval)

	item := f.createItem("review target")
	var beforeBrief genome.BriefContext
	check(t, f.db.View(ctx, func(r store.Reader) (err error) {
		beforeBrief, err = genome.ResolveBrief(ctx, r, item.PolicyPackVer, domain.RunReviewer, item.Tags, item.ID)
		return err
	}))
	equal(t, "pending reviewer rule reaches no brief", len(beforeBrief.GlobalRules), 0)

	// Supervisor cannot keep a pending reviewer rule.
	_, _, err = f.svc.DecideRule(ctx, f.l3, revRule.ID, true, "")
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden when supervisor tries to approve reviewer rule, got %v", err)
	}

	// Human approves/keeps it -> reaches reviewer brief for new items.
	_, _, err = f.svc.DecideRule(ctx, f.owner, revRule.ID, true, "approved by alice")
	check(t, err)
	approvedItem := f.createItem("approved review target")
	var afterBrief genome.BriefContext
	check(t, f.db.View(ctx, func(r store.Reader) (err error) {
		afterBrief, err = genome.ResolveBrief(ctx, r, approvedItem.PolicyPackVer, domain.RunReviewer, approvedItem.Tags, approvedItem.ID)
		return err
	}))
	equal(t, "approved reviewer rule reaches reviewer brief", len(afterBrief.GlobalRules), 1)
	equal(t, "approved reviewer rule text", afterBrief.GlobalRules[0].Text, revRule.Text)
}

func TestRulesCoordinatorBriefAndCount(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Escalate repeated failures early", Role: domain.RunCoordinator, Why: "coord clarity",
	})
	check(t, err)

	// Create items until we have at least one in treatment and one in control.
	var inItem, outItem domain.Dossier
	var allItems []domain.Dossier
	for i := range 20 {
		d := f.createItem(fmt.Sprintf("coord item %d", i))
		allItems = append(allItems, d)
		if genome.ChangeApplies(domain.RuleComparing, rule.ID, d.ID) && inItem.ID == "" {
			inItem = d
		} else if !genome.ChangeApplies(domain.RuleComparing, rule.ID, d.ID) && outItem.ID == "" {
			outItem = d
		}
		if inItem.ID != "" && outItem.ID != "" {
			break
		}
	}
	if inItem.ID == "" || outItem.ID == "" {
		t.Fatalf("expected one item in each half, got in=%s out=%s", inItem.ID, outItem.ID)
	}

	// Count from Rules() must match genome.ResolveBrief across all items.
	var wantIn, wantOut int
	check(t, f.db.View(ctx, func(r store.Reader) error {
		for _, d := range allItems {
			bc, err := genome.ResolveBrief(ctx, r, d.PolicyPackVer, domain.RunCoordinator, d.Tags, d.ID)
			if err != nil {
				return err
			}
			if len(bc.GlobalRules) == 1 {
				wantIn++
			} else {
				wantOut++
			}
		}
		return nil
	}))
	summaries := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "one rule summary", len(summaries), 1)
	equal(t, "exact treatment item count", summaries[0].Items, wantIn)
	equal(t, "exact control item count", summaries[0].ControlItems, wantOut)

	// Trigger the real coordinator wake path: fail workers on inItem and outItem until both
	// wait on L2, advance past CoalesceWindow, sweep, and pull the coordinator lease.
	check(t, f.svc.Sweep(ctx))
	for range 30 {
		inD := unwrap(f.svc.Dossier(ctx, inItem.ID))(t)
		outD := unwrap(f.svc.Dossier(ctx, outItem.ID))(t)
		if inD.WaitingOn == domain.WaitL2 && outD.WaitingOn == domain.WaitL2 {
			break
		}
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			check(t, f.svc.Sweep(ctx))
			continue
		}
		if lease.Run.Role != domain.RunWorker || lease.Run.DossierID == nil {
			continue
		}
		id := *lease.Run.DossierID
		if id == inItem.ID || id == outItem.ID {
			unwrap(f.svc.RecordReceipt(ctx, f.node, RunReceipt{
				RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
				ErrorClass: "failure", ErrorMessage: "trigger coordinator",
			}))(t)
		}
	}
	equal(t, "inItem waiting on L2", unwrap(f.svc.Dossier(ctx, inItem.ID))(t).WaitingOn, domain.WaitL2)
	equal(t, "outItem waiting on L2", unwrap(f.svc.Dossier(ctx, outItem.ID))(t).WaitingOn, domain.WaitL2)
	f.clock.at = f.clock.at.Add(coord.CoalesceWindow + time.Second)
	check(t, f.svc.Sweep(ctx))
	var coordLease PullLeaseResult
	for range 20 {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			break
		}
		if lease.Run.Role == domain.RunCoordinator {
			coordLease = lease
			break
		}
	}
	if coordLease.Run == nil {
		t.Fatal("expected real coordinator lease to be pulled")
	}
	wantLine := fmt.Sprintf("Rule (for %s): %s", inItem.ID, rule.Text)
	if !strings.Contains(coordLease.Brief, wantLine) {
		t.Fatalf("coordinator brief missing scoped rule %q:\n%s", wantLine, coordLease.Brief)
	}
	if strings.Contains(coordLease.Brief, string(outItem.ID)+"): "+rule.Text) {
		t.Fatalf("coordinator brief wrongly included control item %s:\n%s", outItem.ID, coordLease.Brief)
	}
}

func TestRulesRollbackPreservesRunningItems(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, v2, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Comparing worker rule before rollback", Role: domain.RunWorker, Why: "test rollback",
	})
	check(t, err)

	// Create one running item, then create unstarted (open) items in both halves.
	dRunning := f.createItem("rollback running item")
	check(t, f.svc.Sweep(ctx))
	lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
	equal(t, "leased running item", *lease.Run.DossierID, dRunning.ID)
	var dOpenTreat, dOpenCtrl domain.Dossier
	for i := range 30 {
		cand := f.createItem(fmt.Sprintf("rollback open item %d", i))
		inHalf := genome.ChangeApplies(domain.RuleComparing, rule.ID, cand.ID)
		if inHalf && dOpenTreat.ID == "" {
			dOpenTreat = cand
		} else if !inHalf && dOpenCtrl.ID == "" {
			dOpenCtrl = cand
		}
		if dOpenTreat.ID != "" && dOpenCtrl.ID != "" {
			break
		}
	}
	if dOpenTreat.ID == "" || dOpenCtrl.ID == "" {
		t.Fatalf("failed to create open rollback test items: treat=%s ctrl=%s", dOpenTreat.ID, dOpenCtrl.ID)
	}

	rolled, err := f.svc.RollbackGenome(ctx, f.owner, RollbackGenomeRequest{
		Track: domain.TrackPolicyPack, Reason: "revert rule",
	})
	check(t, err)
	equal(t, "rolled back label", rolled.Label, "policy-v3")

	// Neither the running item nor the unstarted open items have their pinned pack rewritten.
	equal(t, "running item keeps policy-v2", unwrap(f.svc.Dossier(ctx, dRunning.ID))(t).PolicyPackVer, v2.Label)
	equal(t, "open treatment item keeps policy-v2", unwrap(f.svc.Dossier(ctx, dOpenTreat.ID))(t).PolicyPackVer, v2.Label)
	equal(t, "open control item keeps policy-v2", unwrap(f.svc.Dossier(ctx, dOpenCtrl.ID))(t).PolicyPackVer, v2.Label)

	// A new item created after rollback gets policy-v3.
	dNew := f.createItem("new item after rollback")
	equal(t, "new item gets policy-v3", dNew.PolicyPackVer, rolled.Label)

	// Pulling real worker leases confirms open items kept both pack and half while new item uses policy-v3.
	check(t, f.svc.Sweep(ctx))
	seen := map[domain.ID]string{}
	for range 30 {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			break
		}
		if lease.Run.Role == domain.RunWorker && lease.Run.DossierID != nil {
			seen[*lease.Run.DossierID] = lease.Brief
		}
	}
	if !strings.Contains(seen[dOpenTreat.ID], rule.Text) {
		t.Fatalf("unstarted treatment item lost its rule after rollback:\n%s", seen[dOpenTreat.ID])
	}
	if strings.Contains(seen[dOpenCtrl.ID], rule.Text) {
		t.Fatalf("unstarted control item gained rule after rollback:\n%s", seen[dOpenCtrl.ID])
	}
	if strings.Contains(seen[dNew.ID], rule.Text) {
		t.Fatalf("new item after rollback should not receive rolled-back rule:\n%s", seen[dNew.ID])
	}
}

func TestRulesAutoProposalEmptyRoleBlockedFromReviewerBriefs(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	// Sample reviews need a checkout and a different vendor from the worker.
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		c := command{s: f.svc.(*service), ctx: ctx, tx: tx, actor: l0, at: f.clock.at}
		repo := domain.Repository{ID: "repo-1", Root: "/repo-1", Rev: 1, RegisteredAt: f.clock.at}
		return tx.InsertRepository(ctx, repo, c.event(domain.EventRepoRegistered, domain.EntityRepository, repo.ID, nil))
	}))
	workNode := domain.Principal{ID: "node-work", Kind: domain.PrincipalNode}
	unwrap(f.svc.RegisterNode(ctx, f.owner, RegisterNodeRequest{
		ID: workNode.ID, Owner: f.owner.ID, TokenHash: domain.SHA256Hex([]byte("node-work-secret")),
		AcceptFrom: []domain.ID{f.owner.ID}, Repos: []domain.ID{"repo-1"}, Runtimes: []string{"fake", "other", "third"},
	}))(t)
	probe := func(runtime string) {
		t.Helper()
		unwrap(f.svc.ReportProbe(ctx, workNode, ReportProbeRequest{
			PoolID: domain.ID("pool-" + runtime), NodeID: workNode.ID, Runtime: runtime, AllowedRepos: []domain.ID{"repo-1"},
			ModelCapabilities: []domain.ModelCapability{
				{Name: "low", Tier: domain.TierLow},
				{Name: "mid", Tier: domain.TierMid},
				{Name: "strong", Tier: domain.TierStrong},
			},
			OK: true,
		}))(t)
	}
	probe("fake")

	// Seed an existing active empty-role rule in the pack so we verify existing rules keep working.
	existingRuleText := "Existing active unscoped rule"
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		c := command{s: f.svc.(*service), ctx: ctx, tx: tx, actor: f.owner, at: f.clock.at}
		if err := c.ensureGenome(); err != nil {
			return err
		}
		_, err := f.svc.(*service).cfg.Genome.PromotePolicyPack(ctx, tx, f.owner, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule, SkipJustification: "existing baseline",
			Diff: domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{
				ID: "rule-existing-unscoped", Text: existingRuleText, State: domain.RuleActive,
			}}},
		}, f.clock.at)
		return err
	}))

	// Only the target should qualify for the current week's sample.
	savedAt := f.clock.at
	f.clock.at = savedAt.AddDate(0, 0, -14)
	failureIDs := f.seedFailures(evolution.RuleProposalMinConfirmed)
	f.clock.at = savedAt

	// Submit an automatic proposal with NO role (empty Role) -> must NOT enter comparison unapproved.
	autoRuleID := domain.ID("rule-auto-empty-role")
	autoRuleText := "Unapproved automatic unscoped rule"
	prop := f.submitAutoProposal("Unscoped rule proposal", domain.PolicyDiff{
		AddGlobalRules: []domain.GlobalRule{{ID: autoRuleID, Text: autoRuleText}},
	}, domain.LayerPolicy, domain.LadderGlobalRule, failureIDs[:2])
	equal(t, "empty-role auto proposal enters the pack to be judged", prop.State, domain.ProposalPromoted)

	// Create an item whose ID hashes into the treatment half of autoRuleID.
	var target domain.Dossier
	for i := range 30 {
		cand := unwrap(f.svc.CreateDossier(ctx, f.owner, domain.DossierDraft{
			KRID: f.krID, Owner: f.owner.ID,
			RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}},
			Intent: domain.IntentDraft{Goal: fmt.Sprintf("review item %d", i),
				Acceptance: []domain.Check{{ID: "review", Kind: domain.CheckReview, Spec: "Review the change", Required: true}}},
		}))(t)
		if genome.ChangeApplies(domain.RuleComparing, autoRuleID, cand.ID) {
			target = cand
			break
		}
	}
	if target.ID == "" {
		t.Fatal("failed to find item in treatment half of autoRuleID")
	}

	pull := func(role domain.RunRole) PullLeaseResult {
		t.Helper()
		check(t, f.svc.Sweep(ctx))
		for {
			lease := unwrap(f.svc.PullLease(ctx, workNode, PullLeaseRequest{NodeID: workNode.ID}))(t)
			if !lease.Leased {
				t.Fatalf("missing %s lease for %s", role, target.ID)
			}
			if lease.Run.Role == role && lease.Run.DossierID != nil && *lease.Run.DossierID == target.ID {
				return lease
			}
		}
	}
	workerLease := pull(domain.RunWorker)
	probe("other")
	delivReq := workReceipt(t, target, *workerLease.Run, "target-delivery-1")
	delivSHA := *delivReq.DeliverySHA256
	unwrap(f.svc.RecordReceipt(ctx, workNode, delivReq))(t)

	revLease := pull(domain.RunReviewer)
	if strings.Contains(revLease.Brief, autoRuleText) {
		t.Fatalf("unapproved empty-role rule reached ordinary reviewer brief:\n%s", revLease.Brief)
	}
	if !strings.Contains(revLease.Brief, existingRuleText) {
		t.Fatalf("existing active empty-role rule missing from ordinary reviewer brief:\n%s", revLease.Brief)
	}

	// Complete review and publication so the kernel confirms the delivery.
	unwrap(f.svc.RecordReceipt(ctx, workNode, RunReceipt{
		RunID: revLease.Run.ID, LeaseEpoch: revLease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: delivSHA, Decision: domain.DecisionApprove},
	}))(t)
	merge := pull(domain.RunMerge)
	op := unwrap(f.svc.CheckSideEffect(ctx, workNode, CheckSideEffectRequest{
		DossierID: target.ID, IntentRev: target.Intent.Rev, RunID: merge.Run.ID,
		LeaseEpoch: merge.Run.LeaseEpoch, LeaseNonce: merge.LeaseNonce,
		Action: domain.ActionMerge, Target: "refs/heads/main",
	}))(t)
	if !op.Allowed {
		t.Fatal(op.Reason)
	}
	unwrap(f.svc.RecordSideEffect(ctx, workNode, RecordSideEffectRequest{
		OpID: op.SideEffect.OpID, RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, LeaseNonce: merge.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
	}))(t)
	unwrap(f.svc.RecordReceipt(ctx, workNode, RunReceipt{
		RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)
	equal(t, "confirmed before sampling", unwrap(f.svc.Dossier(ctx, target.ID))(t).State, domain.DossierConfirmed)

	// A fresh vendor can review the previous week’s sample.
	f.clock.at = f.clock.at.AddDate(0, 0, 7)
	probe("third")
	sampleLease := pull(domain.RunReviewer)
	equal(t, "sampled review", sampleLease.Run.SampleReview(), true)
	if strings.Contains(sampleLease.Brief, autoRuleText) {
		t.Fatalf("unapproved empty-role rule reached sampled reviewer brief:\n%s", sampleLease.Brief)
	}
	if !strings.Contains(sampleLease.Brief, existingRuleText) {
		t.Fatalf("existing active empty-role rule missing from sampled reviewer brief:\n%s", sampleLease.Brief)
	}

	// After human approval, a new item's reviewer brief receives the rule.
	_, _, err := f.svc.DecideRule(ctx, f.owner, autoRuleID, true, "")
	check(t, err)
	afterItem := f.createItem("after human approval")
	var afterBrief genome.BriefContext
	check(t, f.db.View(ctx, func(r store.Reader) (err error) {
		afterBrief, err = genome.ResolveBrief(ctx, r, afterItem.PolicyPackVer, domain.RunReviewer, afterItem.Tags, afterItem.ID)
		return err
	}))
	if !slices.ContainsFunc(afterBrief.GlobalRules, func(r domain.GlobalRule) bool { return r.ID == autoRuleID }) {
		t.Fatalf("approved empty-role rule missing from reviewer brief: %+v", afterBrief.GlobalRules)
	}
}

func TestRulesReplacementComparisonKeepDropExpiry(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	oldRule, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Old worker rule", Role: domain.RunWorker, Why: "baseline", ForAll: true,
	})
	check(t, err)

	_, _, err = f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Coordinator replacement", Role: domain.RunCoordinator, Why: "change roles", ReplaceRuleID: &oldRule.ID,
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("cross-role replacement error = %v", err)
	}

	// Add a comparing replacement -> old rule stays in the pack for the control half.
	rep1, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Replacement worker rule v1", Role: domain.RunWorker, Why: "trial replace", ReplaceRuleID: &oldRule.ID,
	})
	check(t, err)
	equal(t, "replacement state", rep1.State, domain.RuleComparing)

	// A second concurrent replacement of the same rule is refused.
	_, _, err = f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Competing replacement", Role: domain.RunWorker, Why: "duplicate replace", ReplaceRuleID: &oldRule.ID,
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict for second replacement of same rule, got %v", err)
	}

	// Create items in both halves and pull real worker leases.
	var treatItem, ctrlItem domain.Dossier
	for i := range 30 {
		cand := f.createItem(fmt.Sprintf("rep half %d", i))
		if genome.ChangeApplies(domain.RuleComparing, rep1.ID, cand.ID) && treatItem.ID == "" {
			treatItem = cand
		} else if !genome.ChangeApplies(domain.RuleComparing, rep1.ID, cand.ID) && ctrlItem.ID == "" {
			ctrlItem = cand
		}
		if treatItem.ID != "" && ctrlItem.ID != "" {
			break
		}
	}
	check(t, f.svc.Sweep(ctx))
	briefs := map[domain.ID]string{}
	for range 40 {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			break
		}
		if lease.Run.Role == domain.RunWorker && lease.Run.DossierID != nil {
			briefs[*lease.Run.DossierID] = lease.Brief
		}
	}
	if !strings.Contains(briefs[treatItem.ID], rep1.Text) || strings.Contains(briefs[treatItem.ID], oldRule.Text) {
		t.Fatalf("treatment item should get only replacement:\n%s", briefs[treatItem.ID])
	}
	if !strings.Contains(briefs[ctrlItem.ID], oldRule.Text) || strings.Contains(briefs[ctrlItem.ID], rep1.Text) {
		t.Fatalf("control item should get only old rule:\n%s", briefs[ctrlItem.ID])
	}

	// Drop removes only the replacement; old rule stays active for new items.
	_, _, err = f.svc.DecideRule(ctx, f.l3, rep1.ID, false, "old rule was better")
	check(t, err)
	afterDrop := f.createItem("after drop")
	check(t, f.svc.Sweep(ctx))
	var dropBrief string
	for range 10 {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			break
		}
		if lease.Run.Role == domain.RunWorker && lease.Run.DossierID != nil && *lease.Run.DossierID == afterDrop.ID {
			dropBrief = lease.Brief
			break
		}
	}
	if !strings.Contains(dropBrief, oldRule.Text) || strings.Contains(dropBrief, rep1.Text) {
		t.Fatalf("after drop, new item should keep old rule only:\n%s", dropBrief)
	}

	// At 7 days without an effect, replacement is proposed for removal; supervisor dropping it leaves old rule active.
	rep2, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Replacement worker rule v2", Role: domain.RunWorker, Why: "trial expiry", ReplaceRuleID: &oldRule.ID,
	})
	check(t, err)
	f.clock.at = f.clock.at.Add(genome.RuleCompareWindow)
	check(t, f.svc.Sweep(ctx))
	var rep2Verdict string
	for _, r := range unwrap(f.svc.Rules(ctx))(t) {
		if r.Rule.ID == rep2.ID && r.Comparison != nil {
			rep2Verdict = r.Comparison.Verdict
		}
	}
	equal(t, "replacement verdict at 7 days", rep2Verdict, evolution.ComparisonVerdictProposeRemove)
	_, _, err = f.svc.DecideRule(ctx, f.l3, rep2.ID, false, "no difference shown")
	check(t, err)
	afterExpiry := f.createItem("after expiry")
	check(t, f.svc.Sweep(ctx))
	var expiryBrief string
	for range 10 {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			break
		}
		if lease.Run.Role == domain.RunWorker && lease.Run.DossierID != nil && *lease.Run.DossierID == afterExpiry.ID {
			expiryBrief = lease.Brief
			break
		}
	}
	if !strings.Contains(expiryBrief, oldRule.Text) || strings.Contains(expiryBrief, rep2.Text) {
		t.Fatalf("after expiry, new item should keep old rule only:\n%s", expiryBrief)
	}

	// Keep removes the old rule and activates the replacement for all new items.
	rep3, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Replacement worker rule v3", Role: domain.RunWorker, Why: "trial keep", ReplaceRuleID: &oldRule.ID,
	})
	check(t, err)
	_, _, err = f.svc.DecideRule(ctx, f.l3, rep3.ID, true, "winner")
	check(t, err)
	afterKeep := f.createItem("after keep")
	check(t, f.svc.Sweep(ctx))
	var keepBrief string
	for range 10 {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			break
		}
		if lease.Run.Role == domain.RunWorker && lease.Run.DossierID != nil && *lease.Run.DossierID == afterKeep.ID {
			keepBrief = lease.Brief
			break
		}
	}
	if !strings.Contains(keepBrief, rep3.Text) || strings.Contains(keepBrief, oldRule.Text) {
		t.Fatalf("after keep, new item should get only replacement:\n%s", keepBrief)
	}

	// While a reviewer replacement waits for approval, the old rule applies to everyone.
	oldRev, _, err := f.svc.AddRule(ctx, f.owner, AddRuleRequest{
		Text: "Old reviewer rule", Role: domain.RunReviewer, Why: "rev baseline", ForAll: true,
	})
	check(t, err)
	_, _, err = f.svc.DecideRule(ctx, f.owner, oldRev.ID, true, "")
	check(t, err)
	repRev, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Pending reviewer replacement", Role: domain.RunReviewer, Why: "rev trial", ReplaceRuleID: &oldRev.ID,
	})
	check(t, err)
	equal(t, "pending reviewer replacement state", repRev.State, domain.RulePendingApproval)
	for i := range 6 {
		cand := f.createItem(fmt.Sprintf("pending rev %d", i))
		var bc genome.BriefContext
		check(t, f.db.View(ctx, func(r store.Reader) (err error) {
			bc, err = genome.ResolveBrief(ctx, r, cand.PolicyPackVer, domain.RunReviewer, cand.Tags, cand.ID)
			return err
		}))
		if len(bc.GlobalRules) != 1 || bc.GlobalRules[0].ID != oldRev.ID {
			t.Fatalf("while replacement waits for approval, item %s should get old reviewer rule only: %+v", cand.ID, bc.GlobalRules)
		}
	}

	// Both stored rules count toward the cap of 15 for their reader.
	cur := slices.DeleteFunc(unwrap(f.svc.Rules(ctx))(t), func(r domain.RuleSummary) bool { return !r.Rule.ReadBy(domain.RunWorker) })
	for i := len(cur); i < genome.MaxGlobalRules; i++ {
		_, _, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
			Text: fmt.Sprintf("Filler rule %d", i), Role: domain.RunWorker, Why: "fill cap", ForAll: true,
		})
		check(t, err)
	}
	_, _, err = f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Over-cap comparing replacement", Role: domain.RunWorker, Why: "must fail at 15", ReplaceRuleID: &rep3.ID,
	})
	if !errors.Is(err, genome.ErrRuleCapExceeded) {
		t.Fatalf("expected ErrRuleCapExceeded when comparing replacement would store 16 rules, got %v", err)
	}
}

func TestRulesAuditLensComparisonRespectsPinAndHalf(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	unwrap(f.svc.ReportProbe(ctx, f.node, ReportProbeRequest{
		PoolID: "pool-audit", NodeID: f.node.ID, Runtime: "other",
		ModelCapabilities: []domain.ModelCapability{
			{Name: "low", Tier: domain.TierLow},
			{Name: "mid", Tier: domain.TierMid},
			{Name: "strong", Tier: domain.TierStrong},
		},
		OK: true,
	}))(t)

	failures := f.seedFailures(2)

	// Create an item BEFORE the comparing audit lens exists (pinned to policy-v1).
	itemBefore := f.createItem("before lens comparison")
	equal(t, "before item pinned to policy-v1", itemBefore.PolicyPackVer, "policy-v1")

	// Automatic audit lens proposal enters policy-v2 as comparing.
	lensID := domain.ID("lens-audit-comp-1")
	lens := domain.Lens{
		ID: lensID, Kind: "audit", Name: "Scope audit lens", Category: domain.AuditOverBuilding,
		Prompt: "Flag extra subsystems outside the goal", Active: true,
	}
	prop := f.submitAutoProposal("Add scope audit lens", domain.PolicyDiff{UpsertLenses: []domain.Lens{lens}}, domain.LayerAudit, domain.LadderProbe, failures)
	equal(t, "audit lens proposal promoted into comparison", prop.State, domain.ProposalPromoted)

	// Pass the lens evaluation check so LiveAuditLenses allows it.
	trainCase := unwrap(f.svc.AddEvalCase(ctx, f.owner, AddEvalCaseRequest{
		DossierID: failures[0], Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
		ExpectedFinding: true, Description: "train case", RecordedAt: f.clock.at.Add(-48 * time.Hour),
	}))(t)
	heldCase := unwrap(f.svc.AddEvalCase(ctx, f.owner, AddEvalCaseRequest{
		DossierID: failures[1], Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
		ExpectedFinding: true, Description: "held-out case", RecordedAt: f.clock.at.Add(-time.Hour),
	}))(t)
	_ = trainCase
	evalReport := unwrap(f.svc.EvaluateAuditColdStart(ctx, f.owner, EvaluateColdStartRequest{
		LensID:            lensID,
		PolicyPackVer:     "policy-v2",
		SplitAt:           f.clock.at.Add(-24 * time.Hour),
		PredictedFindings: map[domain.ID]domain.AuditCategory{heldCase.ID: domain.AuditOverBuilding},
	}))(t)
	equal(t, "lens cold-start eval passed", evalReport.Passed, true)

	// Create treatment and control items pinned to policy-v2.
	var itemTreat, itemCtrl domain.Dossier
	for i := range 30 {
		cand := f.createItem(fmt.Sprintf("audited item %d", i))
		if genome.ChangeApplies(domain.RuleComparing, lensID, cand.ID) && itemTreat.ID == "" {
			itemTreat = cand
		} else if !genome.ChangeApplies(domain.RuleComparing, lensID, cand.ID) && itemCtrl.ID == "" {
			itemCtrl = cand
		}
		if itemTreat.ID != "" && itemCtrl.ID != "" {
			break
		}
	}
	if itemTreat.ID == "" || itemCtrl.ID == "" {
		t.Fatalf("failed to create both halves: treat=%s ctrl=%s", itemTreat.ID, itemCtrl.ID)
	}

	// Mark itemBefore, itemTreat, and itemCtrl delivered so TriggerDelivered schedules auditor runs.
	deliverItem := func(d domain.Dossier) {
		art := artifact(domain.ArtifactCommit, "audit-deliv-"+string(d.ID))
		check(t, f.db.Update(ctx, func(tx store.Tx) error {
			c := command{s: f.svc.(*service), ctx: ctx, actor: l0, at: f.clock.at}
			if err := tx.InsertArtifact(ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256), nil)); err != nil {
				return err
			}
			prevRev := d.Rev
			d.Rev++
			d.State = domain.DossierDelivered
			d.Delivery = &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: f.clock.at}
			ev := c.event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID)
			ev.DossierRev = &d.Rev
			return tx.UpdateDossier(ctx, prevRev, d, ev)
		}))
	}
	deliverItem(itemBefore)
	deliverItem(itemTreat)
	deliverItem(itemCtrl)

	// Sweep runs audit.SelectTriggers -> sweepAuditorTriggers; pull real auditor leases.
	check(t, f.svc.Sweep(ctx))
	lensesByItem := map[domain.ID][]genome.AuditLensBrief{}
	for range 40 {
		lease := unwrap(f.svc.PullLease(ctx, f.node, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run == nil {
			break
		}
		if lease.Run.Role == domain.RunAuditor && lease.Run.DossierID != nil {
			var pack struct {
				AuditLenses []genome.AuditLensBrief `json:"audit_lenses"`
			}
			check(t, json.Unmarshal([]byte(lease.Brief), &pack))
			lensesByItem[*lease.Run.DossierID] = pack.AuditLenses
		}
	}
	hasLens := func(id domain.ID) bool {
		return slices.ContainsFunc(lensesByItem[id], func(l genome.AuditLensBrief) bool { return l.ID == lensID })
	}
	if _, ok := lensesByItem[itemTreat.ID]; !ok {
		t.Fatalf("missing auditor lease for treatment item %s", itemTreat.ID)
	}
	if _, ok := lensesByItem[itemCtrl.ID]; !ok {
		t.Fatalf("missing auditor lease for control item %s", itemCtrl.ID)
	}
	if _, ok := lensesByItem[itemBefore.ID]; !ok {
		t.Fatalf("missing auditor lease for pre-comparison item %s", itemBefore.ID)
	}
	equal(t, "treatment item gets comparing audit lens", hasLens(itemTreat.ID), true)
	equal(t, "control item does not get comparing audit lens", hasLens(itemCtrl.ID), false)
	equal(t, "item created before comparison does not get comparing audit lens", hasLens(itemBefore.ID), false)

	// An audit with no single item excludes comparing lenses.
	var noItemBC genome.BriefContext
	check(t, f.db.View(ctx, func(r store.Reader) (err error) {
		noItemBC, err = genome.ResolveBrief(ctx, r, "policy-v2", domain.RunAuditor, nil, "")
		return err
	}))
	equal(t, "no-item audit excludes comparing lenses", len(noItemBC.Lenses), 0)
}

func TestRulesFixedSevenDayWindowIgnoresLegacyObservationWindowDays(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	rule, v2, err := f.svc.AddRule(ctx, f.l3, AddRuleRequest{
		Text: "Fixed seven-day window rule", Role: domain.RunWorker, Why: "window test",
	})
	check(t, err)

	// Simulate a stored legacy policy pack carrying observation_window_days=1 in JSON.
	var raw map[string]any
	check(t, json.Unmarshal([]byte(v2.PayloadJSON), &raw))
	th, _ := raw["thresholds"].(map[string]any)
	if th == nil {
		th = map[string]any{}
	}
	th["observation_window_days"] = 1
	raw["thresholds"] = th
	legacyJSON, err := json.Marshal(raw)
	check(t, err)
	legacyVer := domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: v2.Version + 1, Label: fmt.Sprintf("policy-v%d", v2.Version+1),
		SHA256: domain.SHA256Hex(legacyJSON), ParentVer: &v2.Version, CreatedBy: f.l3, Active: true,
		DiffJSON: `{"reason":"legacy pack with observation_window_days=1"}`, PayloadJSON: string(legacyJSON),
		CreatedAt: v2.CreatedAt,
	}
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		c := command{s: f.svc.(*service), ctx: ctx, actor: f.l3, at: v2.CreatedAt}
		return tx.InsertGenomeVersion(ctx, legacyVer, c.event(domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(legacyVer.Label), nil))
	}))

	// Day 2: stored pack loads cleanly and rule is STILL under comparison (not ended on day 1).
	f.clock.at = f.clock.at.Add(48 * time.Hour)
	day2Item := f.createItem("day 2 item")
	check(t, f.svc.Sweep(ctx))
	equal(t, "day 2 stays on legacy comparing pack", day2Item.PolicyPackVer, legacyVer.Label)

	// Just before 7 days: rule is STILL under comparison.
	f.clock.at = v2.CreatedAt.Add(genome.RuleCompareWindow - time.Second)
	justBefore := f.createItem("just before 7 days")
	check(t, f.svc.Sweep(ctx))
	equal(t, "just before 7 days stays on legacy comparing pack", justBefore.PolicyPackVer, legacyVer.Label)
	rules := unwrap(f.svc.Rules(ctx))(t)
	equal(t, "rule still comparing just before 7 days", len(rules), 1)
	equal(t, "rule state still comparing", rules[0].Rule.State, domain.RuleComparing)

	// At exactly 7 days: rule is proposed for removal (not before 7 days), and supervisor decides.
	f.clock.at = v2.CreatedAt.Add(genome.RuleCompareWindow)
	check(t, f.svc.Sweep(ctx))
	rules = unwrap(f.svc.Rules(ctx))(t)
	equal(t, "rule remains for supervisor decision at 7 days", len(rules), 1)
	if rules[0].Comparison == nil || rules[0].Comparison.Verdict != evolution.ComparisonVerdictProposeRemove {
		t.Fatalf("comparison at 7 days = %+v, want propose_remove", rules[0].Comparison)
	}
	if !strings.Contains(rules[0].Comparison.Summary, "no difference shown") {
		t.Fatalf("summary at 7 days = %q, want 'no difference shown'", rules[0].Comparison.Summary)
	}
	_, _, err = f.svc.DecideRule(ctx, f.l3, rule.ID, false, "no difference shown")
	check(t, err)
	equal(t, "rule removed after supervisor drop", len(unwrap(f.svc.Rules(ctx))(t)), 0)
}

func TestRulesForbiddenFieldsRejected(t *testing.T) {
	f := newRuleFixture(t)
	ctx := t.Context()

	for _, field := range []string{"metric_definitions", "acceptance", "permissions", "budget_caps", "ask_thresholds"} {
		t.Run(field, func(t *testing.T) {
			run := domain.Run{
				ID: f.ids.NewID(), Role: domain.RunProposer, NodeID: f.node.ID, Runtime: "fake",
				LeaseEpoch: 1, LeaseExpiresAt: ptr(f.clock.at.Add(time.Hour)), QueuedAt: f.clock.at,
				RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
			}
			check(t, f.db.Update(ctx, func(tx store.Tx) error {
				c := command{s: f.svc.(*service), ctx: ctx, actor: l0, at: f.clock.at}
				return tx.InsertRun(ctx, run, c.event(domain.EventRunLeased, domain.EntityRun, run.ID, nil))
			}))
			_, err := f.svc.SubmitProposal(ctx, f.node, SubmitProposalRequest{
				RunID: &run.ID, LeaseEpoch: run.LeaseEpoch,
				Draft: evolution.ProposalDraft{
					Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
					Title: "Forbidden " + field, ProposerRunID: &run.ID,
					Diff: domain.PolicyDiff{TargetFields: []string{field}},
				},
			})
			if !errors.Is(err, genome.ErrForbiddenZone) {
				t.Fatalf("field %q: expected ErrForbiddenZone, got %v", field, err)
			}
		})
	}
}
