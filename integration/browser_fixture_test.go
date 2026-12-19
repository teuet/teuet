package integration

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

const (
	webToken    = "fixture-web-token-123456789"
	webGoal     = "Review the release candidate"
	webQuestion = "Is the rollout window available?"
)

var snapshotSentinels = []string{"/home/fixture/release", "release.fixture.internal", webToken, "reviewer@example.invalid"}

type browserLedger struct {
	*m2Fleet
	cas       cas.Store
	objective domain.Objective
	dossier   domain.Dossier
	waiter    domain.Dossier
	ask       domain.Ask
	log       domain.Artifact
	delegated domain.Verdict
	proposal  domain.Proposal
}

func seedBrowserLedger(t *testing.T) browserLedger {
	t.Helper()
	root := t.TempDir()
	casRoot := filepath.Join(root, "cas")
	objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
	check(t, err)
	f := newM2FleetWithConfig(t, root, kernel.Config{CAS: objects, VerifyMessage: verifyFixtureRelay})
	_, err = f.promotePolicy(genome.PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
		SkipJustification: "The historical checks span repositories",
		Diff:              domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{ID: "old-review-rule", Text: "Check release notes"}}},
	})
	check(t, err)
	f.advance(genome.RuleExpiryAfter + time.Hour)
	g := newGitRepo(t)
	g.commitAt("Unclaimed release notes", f.clock.Now())
	repo := f.registerRepo(g)
	scan, err := observer.NewGit(casRoot).Scan(f.ctx(), repo)
	check(t, err)
	check(t, f.l0.Ingest(f.ctx(), scan))
	unclaimed := readValue(t, "unclaimed observation", f.now().Unclaimed)
	equal(t, "open unclaimed observation count", len(unclaimed), 1)

	check(t, f.l0.SetObjectivePriority(f.ctx(), owner, f.objective, 2))
	objective, err := f.l0.CreateObjective(f.ctx(), owner, "Publish safely from "+snapshotSentinels[0]+" on "+snapshotSentinels[1], 3)
	check(t, err)
	kr, err := f.l0.CreateKeyResult(f.ctx(), owner, objective.ID, "Verify Bearer "+webToken+" for "+snapshotSentinels[3])
	check(t, err)
	rootDossier := f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Resolve the prerequisite"}})
	waiter := f.create(domain.DossierDraft{
		KRID: kr.ID, Intent: domain.IntentDraft{Goal: "Wait on the upstream review"}, DependsOn: []domain.ID{rootDossier.ID},
	})
	d := f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Review the initial candidate"}, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
	})
	_, err = f.l0.ApplySteer(f.ctx(), owner, goalRequest(d, domain.IntentDraft{Goal: webGoal}))
	check(t, err)
	d = f.dossier(d.ID)
	log, err := objects.Put(f.ctx(), domain.ArtifactLog, 1, "", []byte("Release notes checked. Bearer "+webToken))
	check(t, err)
	equal(t, "fixture log was scanned", log.SecretScan, domain.ScanRedacted)
	d = f.seedWebDelivery(d, log)
	f.seedFinding(d, domain.FindingOpen)
	ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{d.ID},
		Question: webQuestion, Options: []string{"Approve", "Hold"},
	})
	check(t, err)

	l3a := domain.Principal{ID: "web-l3-a", Kind: domain.PrincipalL3}
	l3b := domain.Principal{ID: "web-l3-b", Kind: domain.PrincipalL3}
	issueTeamToken(t, f.l0, owner, owner.ID, webToken, domain.TokenScope{})
	issueTeamToken(t, f.l0, l3a, owner.ID, "fixture-web-l3-a", domain.TokenScope{})
	issueTeamToken(t, f.l0, l3b, owner.ID, "fixture-web-l3-b", domain.TokenScope{})
	_, err = f.l0.UpsertMember(f.ctx(), owner, kernel.UpsertMemberRequest{MemberID: owner.ID, Timezone: "UTC"})
	check(t, err)
	f.seedWebContest(rootDossier, l3a, l3b)

	_, err = f.l0.RecordVerdict(f.ctx(), l3a, relayedRejection(d, "browser-relayed"))
	check(t, err)
	grant, err := f.l0.CreateGrant(f.ctx(), owner, kernel.CreateGrantRequest{
		GranteeID: l3b.ID, Scope: "verdict:reject", Repos: []domain.ID{repo.ID},
	})
	check(t, err)
	delegatedReq := relayedRejection(d, "browser-delegated")
	delegatedReq.Provenance, delegatedReq.GrantRef = domain.VerdictL3Delegated, string(grant.ID)
	delegatedReq.OnBehalfOf, delegatedReq.SourceMsgID, delegatedReq.Quote = nil, "", ""
	delegated, err := f.l0.RecordVerdict(f.ctx(), l3b, delegatedReq)
	check(t, err)
	_, err = f.l0.DenyVerdict(f.ctx(), owner, kernel.DenyVerdictRequest{VerdictID: delegated.ID, Reason: "Superseded fixture judgment"})
	check(t, err)

	f.advance(20 * time.Minute)
	alerts := f.detectorAlerts()
	if len(alerts) == 0 {
		t.Fatal("browser fixture did not trigger a detector")
	}
	for i, basis := range []domain.Basis{domain.BasisMeasured, domain.BasisEstimated} {
		f.insertRun(domain.Run{
			DossierID: &waiter.ID, IntentRev: waiter.Intent.Rev, Role: domain.RunWorker,
			Runtime: m1Runtime, NodeID: "browser-node", LeaseEpoch: 1,
			RouterStateVer: "router-v1", PolicyPackVer: waiter.PolicyPackVer,
			Cost: new(float64(i + 1)), CostBasis: new(basis),
		})
	}
	proposal := f.seedWebProposal(d)
	return browserLedger{f, objects, objective, d, waiter, ask, log, delegated, proposal}
}

func (f *m2Fleet) seedWebDelivery(d domain.Dossier, log domain.Artifact) domain.Dossier {
	f.t.Helper()
	run := f.completedWorker(d, "router-v1", m1Runtime, true, 0.25)
	f.update(func(tx store.Tx) error {
		if err := tx.InsertArtifact(f.ctx(), log, f.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(log.SHA256), &d.ID)); err != nil {
			return err
		}
		link := domain.ArtifactLink{
			ID: f.ids.NewID(), ArtifactSHA256: log.SHA256, DossierID: d.ID, IntentRev: d.Intent.Rev,
			RunID: &run.ID, LinkedAt: f.clock.Now(),
		}
		return tx.InsertArtifactLink(f.ctx(), link, f.event(domain.EventArtifactLinked, domain.EntityLink, link.ID, &d.ID))
	})
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitNone
	d.Delivery = &domain.Delivery{ArtifactSHA256: log.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: f.clock.Now()}
	d.Attempts = []domain.Attempt{{
		AttemptNo: 1, IntentRev: d.Intent.Rev, Approach: "Reuse the original checklist",
		RunIDs: []domain.ID{run.ID}, ArtifactHashes: []domain.Hash{log.SHA256},
		FailureClass: new(domain.FailureWrongApproach), CountsAgainstBudget: true,
	}}
	return f.recordSnapshot(d)
}

func (f *m2Fleet) seedWebContest(d domain.Dossier, a, b domain.Principal) {
	f.t.Helper()
	first, err := f.l0.ApplySteer(f.ctx(), a, approachSteer(d, "Review the summary"))
	check(f.t, err)
	second, err := f.l0.ApplySteer(f.ctx(), b, approachSteer(f.dossier(d.ID), "Review raw evidence", first.Steer.ID))
	check(f.t, err)
	contested, err := f.l0.ApplySteer(f.ctx(), a, approachSteer(f.dossier(d.ID), "Review the summary", second.Steer.ID))
	check(f.t, err)
	equal(f.t, "seeded team contest", contested.Outcome, steer.Contested)
}

func (f *m2Fleet) seedWebProposal(d domain.Dossier) domain.Proposal {
	f.t.Helper()
	now := f.clock.Now()
	draft := scopedProposal([]domain.ID{d.ID})
	proposal := domain.Proposal{
		ID: f.ids.NewID(), Track: domain.TrackPolicyPack, Layer: draft.Layer, LadderRung: draft.LadderRung,
		SkipJustification: draft.SkipJustification, Title: "Scope the release checklist", Diff: draft.Diff,
		NamedFailures: draft.NamedFailures, CreatedBy: owner, BaseGenomeVer: f.activeGenome(domain.TrackPolicyPack).Version,
		ReplayReport: &domain.ReplayReport{Passed: true, TotalCases: 1, NamedCasesImproved: []domain.ID{d.ID}, EvaluatedAt: now},
		ShadowReport: &domain.ShadowReport{Passed: true, PairedCount: 1, EvaluatedAt: now},
		CanaryReport: &domain.CanaryReport{Passed: true, CostLowerOrSimpler: true, EvaluatedAt: now},
		State:        domain.ProposalAwaitingApproval, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertProposal(f.ctx(), proposal, f.event(domain.EventProposalCreated, domain.EntityProposal, proposal.ID, nil))
	})
	return proposal
}
