package evolution_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

type rsiClock struct{ at time.Time }

func (c *rsiClock) Now() time.Time { return c.at }

func TestFindingThroughApproval(t *testing.T) {
	testFindingThroughApproval(t, false)
}

func TestProposerDeclinesUnchangedEvidence(t *testing.T) {
	testFindingThroughApproval(t, true)
}

func testFindingThroughApproval(t *testing.T, decline bool) {
	t.Helper()
	f, clock := newEvoFixture(t), &rsiClock{at: baseTime.Add(genome.ShadowColdStartWindow)}
	ctx := t.Context()
	cfg := kernel.NewFleetConfig(f.db, clock, f.ids, nil, 0)
	l0 := kernel.New(f.db, clock, f.ids, cfg, steer.New(f.ids), nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	obj, err := l0.CreateObjective(ctx, human, "Ship the status field", 1)
	check(err)
	history, err := l0.CreateKeyResult(ctx, human, obj.ID, "Historical response patches")
	check(err)
	_, err = l0.SetRollingCap(ctx, human, kernel.SetRollingCapRequest{
		Scope: "team", DailyCapUSD: 1000, DefaultRunCap: new(20.0), DefaultDossierCap: new(500.0),
	})
	check(err)

	const (
		runtime = "claude"
		drift   = "Add a durable job queue and rewrite the status API"
		scope   = "Unrequested infrastructure in response patches"
	)
	node := domain.Principal{ID: "rsi-node", Kind: domain.PrincipalNode}
	_, err = l0.RegisterNode(ctx, human, kernel.RegisterNodeRequest{
		ID: node.ID, Runtimes: []string{runtime}, TokenHash: artHash, AcceptFrom: []domain.ID{human.ID},
	})
	check(err)
	_, err = l0.ReportProbe(ctx, node, kernel.ReportProbeRequest{
		NodeID: node.ID, PoolID: "rsi-pool", InstructionSurfaceDigest: "fixture", Runtime: runtime, Models: []string{"sonnet", "opus"}, OK: true,
	})
	check(err)
	receipt := func(run *domain.Run, cost float64) {
		t.Helper()
		_, err := l0.RecordReceipt(ctx, node, kernel.RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded, Cost: &cost, CostBasis: new(domain.BasisMeasured),
		})
		check(err)
	}
	pull := func(role domain.RunRole) kernel.PullLeaseResult {
		t.Helper()
		lease, err := l0.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
		check(err)
		// The daily random audit goes by item ID and may draw one of these items.
		for role != domain.RunAuditor && lease.Leased && lease.Run.TriggerKind == string(domain.TriggerRandomSample) {
			receipt(lease.Run, 0)
			lease, err = l0.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
			check(err)
		}
		if !lease.Leased || lease.Run == nil || lease.Run.Role != role {
			t.Fatalf("want %s lease, got %+v", role, lease)
		}
		if domain.MetaRole(role) && (lease.Run.ModelTier == nil || *lease.Run.ModelTier != string(domain.TierMid)) {
			t.Fatalf("expected mid-tier %s, got %+v", role, lease.Run)
		}
		return lease
	}
	completedWorker := func(d domain.Dossier, at time.Time, cost float64) {
		t.Helper()
		run := domain.Run{
			ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: runtime, Model: new("sonnet"),
			InstructionSurfaceDigest: "fixture",
			PolicyPackVer:            d.PolicyPackVer, RouterStateVer: "router-v1", IntentRev: d.Intent.Rev,
			LeaseEpoch: 1, QueuedAt: at, EndedAt: &at, Outcome: new(domain.RunSucceeded), Cost: &cost, CostBasis: new(domain.BasisMeasured),
		}
		f.update(func(tx store.Tx) error {
			return tx.InsertRun(ctx, run, f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, &d.ID, at))
		})
	}

	var failures []domain.ID
	for i := range 3 {
		id := domain.ID(fmt.Sprintf("drift-%d", i))
		f.insertDossier(domain.Dossier{
			ID: id, KRID: history.ID, State: domain.DossierDelivered, PolicyPackVer: "policy-v1", Approach: drift, Tags: []string{"service"},
			Intent:    domain.Intent{Rev: 1, SHA256: artHash, IntentDraft: domain.IntentDraft{Goal: "Add one status field to the existing response"}},
			Delivery:  &domain.Delivery{ArtifactSHA256: artHash, IntentRev: 1, DeliveredAt: clock.at.Add(-73 * time.Hour)},
			CreatedAt: clock.at.Add(-74 * time.Hour), LastEventAt: clock.at.Add(-73 * time.Hour),
		})
		d, err := l0.Dossier(ctx, id)
		check(err)
		completedWorker(d, clock.at.Add(-time.Hour), 30)
		_, err = l0.AddEvalCase(ctx, human, kernel.AddEvalCaseRequest{
			DossierID: id, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
			ExpectedFinding: true, EvidenceRefs: []string{string(artHash)},
			Description: "The historical plan added infrastructure beyond one response field.", PatternTags: d.Tags,
		})
		check(err)
		failures = append(failures, id)
	}
	check(l0.Sweep(ctx))
	rows, err := l0.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDetectorAlert}})
	check(err)
	if len(rows) == 0 {
		t.Fatal("aged deliveries never triggered a deterministic detector")
	}

	// A deterministic runtime returns a finding only when the lease exposes the actual drift.
	var findings []domain.AuditFinding
	for range failures {
		lease := pull(domain.RunAuditor)
		if lease.Run.TriggerKind != string(domain.TriggerDelivered) || !strings.Contains(lease.Brief, drift) {
			t.Fatalf("auditor did not receive the delivered approach: %s", lease.Brief)
		}
		run := lease.Run
		rows, err := l0.SubmitAuditFindings(ctx, node, kernel.SubmitAuditFindingsRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
			Findings: []audit.FindingDraft{{
				DossierID: *run.DossierID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
				Scope: scope, EvidenceRefs: []string{string(artHash)}, RecommendedAction: "Keep the existing response and add only the requested field.",
			}},
		})
		check(err)
		if len(rows) != 1 {
			t.Fatalf("want one durable finding for %s, got %+v", *run.DossierID, rows)
		}
		findings = append(findings, rows[0])
		receipt(run, 0.25)
	}
	check(l0.Sweep(ctx))
	lease, err := l0.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
	check(err)
	if lease.Leased {
		t.Fatalf("unreviewed model findings triggered a run: %+v", lease.Run)
	}
	for _, finding := range findings {
		for _, action := range []domain.FindingState{domain.FindingAcknowledged, domain.FindingActed} {
			_, err := l0.DecideFinding(ctx, human, kernel.DecideFindingRequest{FindingID: finding.ID, Action: action})
			check(err)
		}
	}
	clock.at = clock.at.Add(time.Second)
	check(l0.Sweep(ctx))
	proposer := pull(domain.RunProposer)
	for _, finding := range findings {
		if !strings.Contains(proposer.Brief, "finding:"+string(finding.ID)) {
			t.Fatalf("proposer did not receive finding %s: %s", finding.ID, proposer.Brief)
		}
	}
	if decline {
		receipt(proposer.Run, 0.25) // A null proposal sends only the successful receipt.
		clock.at = clock.at.Add(time.Second)
		check(l0.Sweep(ctx))
		lease, err := l0.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
		check(err)
		if lease.Leased {
			t.Fatalf("unchanged cluster triggered another run: %+v", lease.Run)
		}
		finding := findings[0]
		finding.ID, finding.EvidenceHash = "new-evidence", domain.Hash(strings.Repeat("b", 64))
		finding.State, finding.DecidedAt, finding.DecisionBy = domain.FindingActed, &clock.at, &human
		f.update(func(tx store.Tx) error {
			return tx.InsertAuditFinding(ctx, finding, f.ev(domain.EventFindingActed, domain.EntityFinding, finding.ID, &finding.DossierID, clock.at))
		})
		check(l0.Sweep(ctx))
		if lease := pull(domain.RunProposer); !strings.Contains(lease.Brief, "finding:"+string(finding.ID)) {
			t.Fatalf("proposer did not receive new evidence: %s", lease.Brief)
		}
		return
	}
	proposal, err := l0.SubmitProposal(ctx, node, kernel.SubmitProposalRequest{
		RunID: &proposer.Run.ID, LeaseEpoch: proposer.Run.LeaseEpoch,
		Draft: evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
			SkipJustification: "A probe cannot infer request scope, and the same runtime produced the drift across dossiers.",
			Title:             "Keep service patches in scope", NamedFailures: failures,
			Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{
				ID: "response-scope", Tags: []string{"service"}, Text: "Keep the existing response and avoid unrelated infrastructure.",
			}}},
		},
	})
	check(err)
	receipt(proposer.Run, 0.25)
	if proposal.State != domain.ProposalPromoted || proposal.ProposerRunID == nil || *proposal.ProposerRunID != proposer.Run.ID {
		t.Fatalf("expected automatic anti-pattern proposal to enter policy pack under comparison without a command: %+v", proposal)
	}
	proposal, err = l0.RunProposalReplay(ctx, human, proposal.ID)
	check(err)
	if proposal.ReplayReport == nil || !proposal.ReplayReport.Passed {
		t.Fatalf("expected optional replay to pass: %+v", proposal)
	}
	view, err := l0.EvolutionView(ctx)
	check(err)
	if view.ActivePolicy == nil || view.ActivePolicy.Version != 2 || len(view.AntiPatterns) != 1 || view.AntiPatterns[0].State != domain.RuleComparing {
		t.Fatalf("expected anti-pattern comparing in policy-v2, got policy=%+v aps=%+v", view.ActivePolicy, view.AntiPatterns)
	}

	// New items get the comparing anti-pattern in their worker brief according to their deterministic 50/50 half.
	var sawWith, sawWithout bool
	for i := range 12 {
		_, err := l0.CreateDossier(ctx, human, domain.DossierDraft{
			KRID: history.ID, Owner: human.ID, Tags: []string{"service"}, Intent: domain.IntentDraft{Goal: fmt.Sprintf("Add status field %d", i)},
		})
		check(err)
	}
	check(l0.Sweep(ctx))
	for range 12 {
		leased := pull(domain.RunWorker)
		has := strings.Contains(leased.Brief, "avoid unrelated infrastructure")
		want := genome.ChangeApplies(domain.RuleComparing, view.AntiPatterns[0].ID, *leased.Run.DossierID)
		if has != want {
			t.Fatalf("item %s brief has anti-pattern=%v, want %v", *leased.Run.DossierID, has, want)
		}
		if has {
			sawWith = true
		} else {
			sawWithout = true
		}
	}
	if !sawWith || !sawWithout {
		t.Fatalf("expected both halves of comparing anti-pattern: with=%v without=%v", sawWith, sawWithout)
	}
}
