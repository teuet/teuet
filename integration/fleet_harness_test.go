package integration

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

// fleetStart is the injected kernel clock for M1 drills. It is distinct from the
// Phase 0 package epoch so those tests keep their own timeline.
var fleetStart = time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)

const m1Runtime = "fake"

type fleet struct {
	t      *testing.T
	db     store.Database
	path   string
	clock  *clock
	ids    *ids
	l0     kernel.Service
	broker broker.Broker
	nonces map[domain.ID]string
	kept   []kernel.PullLeaseResult // leased while a test asked for another run
}

func newFleet(t *testing.T) *fleet {
	t.Helper()
	f := openFleet(t, t.TempDir())
	f.configure(kernel.Config{})
	ctx := t.Context()
	o, err := f.l0.CreateObjective(ctx, owner, "Ship the M1 release gate", 1)
	check(t, err)
	_, err = f.l0.CreateKeyResult(ctx, owner, o.ID, "Deliver, fence, and confirm")
	check(t, err)
	return f
}

func openFleet(t *testing.T, root string) *fleet {
	t.Helper()
	path := filepath.Join(root, "ledger.sqlite")
	db := openTestLedger(t, path)
	id := newIDs(t)
	return &fleet{t: t, db: db, path: path, clock: &clock{at: fleetStart}, ids: id, broker: broker.New(id), nonces: make(map[domain.ID]string)}
}

func (f *fleet) configure(cfg kernel.Config) {
	cfg.Broker = f.broker
	cfg.Audit = cmp.Or[audit.Engine](cfg.Audit, testutil.QuietAudit{Engine: audit.New(f.ids)})
	f.l0 = kernel.New(f.db, f.clock, f.ids, cfg, steer.New(f.ids), work.New(f.ids))
}

func (f *fleet) ctx() context.Context { return f.t.Context() }

func (f *fleet) kr() domain.ID {
	f.t.Helper()
	var id domain.ID
	f.view(func(r store.Reader) error {
		krs, err := r.KeyResults(f.ctx())
		if err != nil {
			return err
		}
		if len(krs) != 1 {
			return fmt.Errorf("expected one key result, got %d", len(krs))
		}
		id = krs[0].ID
		return nil
	})
	return id
}

func (f *fleet) view(read func(store.Reader) error) {
	f.t.Helper()
	check(f.t, f.db.View(f.ctx(), read))
}

func (f *fleet) advance(d time.Duration) { f.clock.at = f.clock.at.Add(d) }

func (f *fleet) advanceWithSweeps(at time.Time) {
	f.t.Helper()
	testutil.AdvanceWithSweeps(f.t, &f.clock.at, f.l0.Sweep, at)
}

func (f *fleet) setCap(usd float64) {
	f.t.Helper()
	_, err := f.l0.SetRollingCap(f.ctx(), owner, kernel.SetRollingCapRequest{Scope: "team", DailyCapUSD: usd})
	check(f.t, err)
}

func (f *fleet) sweep() {
	f.t.Helper()
	check(f.t, f.l0.Sweep(f.ctx()))
}

func nodePrincipal(id domain.ID) domain.Principal {
	return domain.Principal{ID: id, Kind: domain.PrincipalNode}
}

func tokenHash(token string) domain.Hash {
	sum := sha256.Sum256([]byte(token))
	return domain.Hash(hex.EncodeToString(sum[:]))
}

func (f *fleet) registerNode(id domain.ID, repos []domain.ID) domain.Node {
	f.t.Helper()
	return f.registerRuntime(id, m1Runtime, repos...)
}

func (f *fleet) registerRuntime(id domain.ID, runtime string, repos ...domain.ID) domain.Node {
	f.t.Helper()
	node, err := f.l0.RegisterNode(f.ctx(), owner, kernel.RegisterNodeRequest{
		ID:           id,
		Owner:        owner.ID,
		TokenHash:    tokenHash("token-" + string(id)),
		AcceptFrom:   []domain.ID{owner.ID},
		Repos:        repos,
		Runtimes:     []string{runtime},
		QuotaSharing: domain.QuotaOwnOnly,
	})
	check(f.t, err)
	return node
}

func (f *fleet) reportProbe(node domain.ID, pool string, remaining int, ok bool, class string, retry *time.Time) domain.PoolSnapshot {
	f.t.Helper()
	rem := remaining
	capn := remaining
	if capn < 1 {
		capn = 1
	}
	var repos []domain.ID
	f.view(func(r store.Reader) error {
		n, err := r.Node(f.ctx(), node)
		if err != nil {
			return err
		}
		repos = append([]domain.ID{}, n.Repos...)
		return nil
	})
	req := kernel.ReportProbeRequest{
		PoolID: domain.ID(pool), NodeID: node, Runtime: m1Runtime,
		ModelCapabilities: fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh), AllowedRepos: repos,
		OK: ok, ErrorClass: class, RetryAt: retry,
		RemainingUnits: &rem, CapacityUnits: &capn,
	}
	snap, err := f.l0.ReportProbe(f.ctx(), nodePrincipal(node), req)
	check(f.t, err)
	return snap
}

func (f *fleet) openDossier(goal string, checks []domain.Check, targets []domain.RepoTarget, min *domain.ModelTier) domain.Dossier {
	f.t.Helper()
	d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID,
		Intent:       domain.IntentDraft{Goal: goal, Acceptance: checks},
		RepoTargets:  targets,
		MinModelTier: min,
	})
	check(f.t, err)
	return d
}

func (f *fleet) dossier(id domain.ID) domain.Dossier {
	f.t.Helper()
	d, err := f.l0.Dossier(f.ctx(), id)
	check(f.t, err)
	return d
}

func (f *fleet) viewDossier(id domain.ID) domain.DossierView {
	f.t.Helper()
	v, err := f.l0.DossierView(f.ctx(), id)
	check(f.t, err)
	return v
}

func (f *fleet) now() domain.NowView {
	f.t.Helper()
	v, err := f.l0.NowAll(f.ctx(), owner.ID)
	check(f.t, err)
	return v
}

func (f *fleet) audit() []domain.AuditRow {
	f.t.Helper()
	rows, err := f.l0.Audit(f.ctx(), store.AuditFilter{})
	check(f.t, err)
	return rows
}

func (f *fleet) runs(id domain.ID) []domain.Run {
	f.t.Helper()
	var out []domain.Run
	f.view(func(r store.Reader) error {
		var err error
		out, err = r.Runs(f.ctx(), &id)
		return err
	})
	return out
}

func (f *fleet) asks(id *domain.ID) []domain.Ask {
	f.t.Helper()
	var out []domain.Ask
	f.view(func(r store.Reader) error {
		var err error
		out, err = r.Asks(f.ctx(), id)
		return err
	})
	return out
}

func (f *fleet) pools() []domain.PoolSnapshot {
	f.t.Helper()
	var out []domain.PoolSnapshot
	f.view(func(r store.Reader) error {
		var err error
		out, err = r.Pools(f.ctx(), nil)
		return err
	})
	return out
}

func (f *fleet) pool(id domain.ID) domain.PoolSnapshot {
	f.t.Helper()
	for _, p := range f.pools() {
		if p.ID == id {
			return p
		}
	}
	f.t.Fatalf("pool %s not found", id)
	return domain.PoolSnapshot{}
}

func (f *fleet) heartbeat(node domain.ID, leases []domain.LeaseHeartbeat) {
	f.t.Helper()
	before := len(f.audit())
	_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(node), kernel.HeartbeatRequest{NodeID: node, Leases: leases})
	check(f.t, err)
	equal(f.t, "heartbeat audit rows", len(f.audit()), before)
}

func (f *fleet) pull(node domain.ID) kernel.PullLeaseResult {
	f.t.Helper()
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), kernel.PullLeaseRequest{NodeID: node})
	check(f.t, err)
	if res.Leased {
		f.nonces[res.Run.ID] = res.LeaseNonce
	}
	return res
}

func (f *fleet) leaseContext(run domain.Run) context.Context {
	return nodeagent.WithLeaseNonce(f.ctx(), f.nonces[run.ID])
}

// pullVerifier leases the single delivery whose probe receipt the test will supply.
func (f *fleet) pullVerifier(node domain.ID, d domain.Dossier, artifact domain.Hash) domain.Run {
	f.t.Helper()
	return f.pullTarget(node, domain.RunVerifier, d, artifact)
}

// pullTarget leases the check or review of one delivery and leaves its landing queued.
func (f *fleet) pullTarget(node domain.ID, role domain.RunRole, d domain.Dossier, artifact domain.Hash) domain.Run {
	f.t.Helper()
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), kernel.PullLeaseRequest{
		NodeID: node,
		Target: &dispatch.AcceptanceTarget{Role: role, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: artifact},
	})
	check(f.t, err)
	if !res.Leased {
		f.t.Fatalf("expected %s for %s, got %+v", role, d.ID, res)
	}
	f.nonces[res.Run.ID] = res.LeaseNonce
	return *res.Run
}

// next leases on node the run that match accepts, or none. The landing, checks and review of a
// delivery start together, so other leases are kept for the call that asks for them.
func (f *fleet) next(node domain.ID, match func(domain.Run) bool) (kernel.PullLeaseResult, bool) {
	f.t.Helper()
	for i, kept := range f.kept {
		if kept.Run.NodeID == node && match(*kept.Run) && f.live(*kept.Run) {
			f.kept = slices.Delete(f.kept, i, i+1)
			return kept, true
		}
	}
	for {
		res := f.pull(node)
		if !res.Leased || match(*res.Run) {
			return res, res.Leased
		}
		f.kept = append(f.kept, res)
	}
}

func (f *fleet) live(run domain.Run) (live bool) {
	f.t.Helper()
	f.view(func(tx store.Reader) error {
		now, err := tx.Run(f.ctx(), run.ID)
		live = err == nil && now.EndedAt == nil && now.LeaseEpoch == run.LeaseEpoch
		return err
	})
	return live
}

func (f *fleet) pullRole(node domain.ID, role domain.RunRole) domain.Run {
	f.t.Helper()
	res, ok := f.next(node, func(run domain.Run) bool { return run.Role == role })
	if !ok {
		f.t.Fatalf("pull returned no %s lease", role)
	}
	return *res.Run
}

func measuredPtr(v float64) (*float64, *domain.Basis) {
	basis := domain.BasisMeasured
	return &v, &basis
}

func (f *fleet) receipt(node domain.ID, run domain.Run, req kernel.RunReceipt) domain.Run {
	f.t.Helper()
	req.RunID = run.ID
	req.LeaseEpoch = run.LeaseEpoch
	if req.DeliverySHA256 != nil && req.DeliveryBases == nil && run.DossierID != nil {
		req.DeliveryBases = testutil.DeliveryBases(f.dossier(*run.DossierID))
	}
	finished, err := f.l0.RecordReceipt(f.ctx(), nodePrincipal(node), req)
	check(f.t, err)
	return finished
}

func (f *fleet) succeed(node domain.ID, run domain.Run, artifacts []domain.Artifact, delivery *domain.Hash, probes []kernel.ProbeEvidence, cost float64) domain.Run {
	f.t.Helper()
	c, basis := measuredPtr(cost)
	return f.receipt(node, run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: artifacts, DeliverySHA256: delivery,
		Probes: probes, Cost: c, CostBasis: basis,
	})
}

func (f *fleet) approveReview(node domain.ID, run domain.Run, artifact domain.Hash, evidence []domain.Artifact) {
	f.t.Helper()
	cost, basis := measuredPtr(0)
	if len(evidence) == 0 {
		evidence = []domain.Artifact{fixtureArtifact(domain.ArtifactLog, "delivery.txt:1 reviewed")}
	}
	f.receipt(node, run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: evidence, Cost: cost, CostBasis: basis,
		Review: &kernel.ReviewDisposition{ArtifactSHA256: artifact, Decision: domain.DecisionApprove},
	})
}

type kernelClient struct {
	f    *fleet
	node domain.Principal
	// beats lets the agent's own heartbeats reach L0, for a node driven by Run. RunOnce sends
	// them by the wall clock, so only a run on a slow machine lasts long enough for one, and it
	// changes which node and pool L0 leases to. Such a test sends its own with fleet.heartbeat.
	beats bool
}

func (c kernelClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	return c.f.l0.PullLease(ctx, c.node, req)
}
func (c kernelClient) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	return c.f.l0.RequestHostL3(ctx, c.node, req)
}
func (c kernelClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	if !c.beats {
		return kernel.HeartbeatResult{}, nil
	}
	return c.f.l0.Heartbeat(ctx, c.node, req)
}
func (c kernelClient) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	return c.f.l0.LiveMessages(ctx, c.node, req)
}
func (c kernelClient) SyncNodeDeclaration(ctx context.Context, req kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	return c.f.l0.SyncNodeDeclaration(ctx, c.node, req)
}
func (c kernelClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	return c.f.l0.ReportProbe(ctx, c.node, req)
}
func (c kernelClient) ReportLoginChallenge(ctx context.Context, req kernel.ReportLoginChallengeRequest) (domain.Alert, error) {
	return c.f.l0.ReportLoginChallenge(ctx, c.node, req)
}
func (c kernelClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	return c.f.l0.RecordReceipt(ctx, c.node, req)
}
func (c kernelClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	return c.f.l0.CheckSideEffect(ctx, c.node, req)
}
func (c kernelClient) ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	return c.f.l0.ResolveSideEffect(ctx, c.node, req)
}

func (c kernelClient) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	return c.f.l0.RecordSideEffect(ctx, c.node, req)
}
func (c kernelClient) ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	return c.f.l0.ApplyCoordinatorDecision(ctx, c.node, req)
}
func (c kernelClient) SubmitAuditFindings(ctx context.Context, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	return c.f.l0.SubmitAuditFindings(ctx, c.node, req)
}
func (c kernelClient) SubmitProposal(ctx context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
	return c.f.l0.SubmitProposal(ctx, c.node, req)
}
func (c kernelClient) RecordShadowResult(ctx context.Context, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error) {
	return c.f.l0.RecordShadowResult(ctx, c.node, req)
}
func (c kernelClient) RepositoryIDs(ctx context.Context) ([]domain.ID, error) {
	repos, err := c.f.l0.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]domain.ID, len(repos))
	for i, repo := range repos {
		ids[i] = repo.ID
	}
	return ids, nil
}

func (f *fleet) runner(node domain.ID) merge.Runner {
	client := kernelClient{f: f, node: nodePrincipal(node)}
	return merge.NewRunner(nodeagent.NewLocalGit(client), nodeagent.NewFence(client))
}

func (f *fleet) registerRepo(g gitRepo) domain.Repository {
	f.t.Helper()
	obs := observer.NewGit(filepath.Join(filepath.Dir(f.path), "cas"))
	root, err := obs.Discover(f.ctx(), g.root)
	check(f.t, err)
	repo, err := f.l0.RegisterRepositoryWithOptions(f.ctx(), owner, work.RegisterRequest{Root: root, All: true})
	check(f.t, err)
	return repo
}

func (f *fleet) sideEffect(actor domain.Principal, run domain.Run, d domain.Dossier, epoch int64) kernel.CheckSideEffectResult {
	f.t.Helper()
	res, err := f.l0.CheckSideEffect(f.ctx(), actor, kernel.CheckSideEffectRequest{
		DossierID: d.ID, RunID: run.ID, LeaseEpoch: epoch, LeaseNonce: f.nonces[run.ID], IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main",
	})
	check(f.t, err)
	return res
}

// deliverThroughMerge records a delivery, passes its checks and review, and returns
// the leased merge run.
func (f *fleet) deliverThroughMerge(node domain.ID, d domain.Dossier, workerCost float64) (domain.Run, domain.Dossier) {
	f.t.Helper()
	f.sweep()
	worker := f.pullRole(node, domain.RunWorker)
	art := fixtureArtifact(domain.ArtifactCommit, "m1 delivery "+string(d.ID))
	f.succeed(node, worker, []domain.Artifact{art}, &art.SHA256, nil, workerCost)
	d = f.dossier(d.ID)
	equal(f.t, "worker delivery", d.State, domain.DossierDelivered)
	if dispatch.NeedsVerifier(f.dossier(d.ID)) {
		f.passRequiredChecks(node, f.dossier(d.ID))
	}
	reviewer := f.pullRole(node, domain.RunReviewer)
	note := fixtureArtifact(domain.ArtifactReview, "non-blocking review note "+string(d.ID))
	f.approveReview(node, reviewer, d.Delivery.ArtifactSHA256, []domain.Artifact{note})
	return f.pullRole(node, domain.RunMerge), f.dossier(d.ID)
}

// passRequiredChecks leases the verifier and records a pass for every required command check.
func (f *fleet) passRequiredChecks(node domain.ID, d domain.Dossier) {
	f.t.Helper()
	verifier := f.pullRole(node, domain.RunVerifier)
	evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "required checks pass "+string(d.ID))
	var probes []kernel.ProbeEvidence
	for _, c := range d.Intent.Acceptance {
		if c.Required && c.Kind.IsCommand() {
			probes = append(probes, kernel.ProbeEvidence{DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: c.ID,
				EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass})
		}
	}
	f.succeed(node, verifier, []domain.Artifact{evidence}, nil, probes, 0)
}

func protectableRepo(t *testing.T) (gitRepo, string, string) {
	t.Helper()
	g := newGitRepo(t)
	base := g.commit("protected base")
	g.run("checkout", "-q", "-b", "fleet/m1-delivery")
	path := filepath.Join(g.root, "delivery.txt")
	check(t, os.WriteFile(path, []byte("delivered\n"), 0o600))
	g.run("add", "delivery.txt")
	g.run("commit", "--quiet", "-m", "fleet delivery")
	tip := g.run("rev-parse", "HEAD")
	g.run("checkout", "-q", "main")
	equal(t, "protected ref stays at the base", g.run("rev-parse", "HEAD"), base)
	return g, base, tip
}

func mergeCandidate(d domain.Dossier, run domain.Run, tip string) merge.Candidate {
	return merge.Candidate{
		DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: run.ID,
		Branch: "refs/heads/fleet/m1-delivery", CommitOID: tip, TargetRef: "refs/heads/main",
	}
}

func countEvents(audit []domain.AuditRow, kind domain.EventKind, entity domain.ID) int {
	n := 0
	for _, row := range audit {
		if row.Kind == kind && (entity == "" || row.EntityID == entity) {
			n++
		}
	}
	return n
}

func near(t *testing.T, label string, got, want float64) {
	t.Helper()
	const tol = 1e-6
	if got < want-tol || got > want+tol {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func ledgerDSN(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	u.RawQuery = url.Values{
		"_foreign_keys": {"on"},
		"_busy_timeout": {"5000"},
		"_pragma":       {"recursive_triggers(1)", "synchronous(FULL)"},
		"_txlock":       {"immediate"},
	}.Encode()
	return u.String()
}

func probeFake(t *testing.T, bin string, env map[string]string) plugin.ProbeResponse {
	t.Helper()
	rt := startFake(t, bin)
	resp, err := rt.Probe(t.Context(), plugin.ProbeRequest{Env: env})
	check(t, err)
	return resp
}

func startFake(t *testing.T, bin string) plugin.Runtime {
	t.Helper()
	rt, err := plugin.NewHost().StartRuntime(t.Context(), bin)
	check(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

func quotaFromFake(t *testing.T, bin string, msg string, retry time.Time) plugin.RuntimeError {
	t.Helper()
	rt := startFake(t, bin)
	var got *plugin.RuntimeError
	err := rt.Start(t.Context(), plugin.StartRequest{
		RunID: "m1-quota", LeaseEpoch: 1, CWD: t.TempDir(), Prompt: "quota drill", Model: "mid",
		Env: map[string]string{
			"TEUET_FAKE_MODE":      "quota",
			"TEUET_FAKE_ERROR_MSG": msg,
			"TEUET_FAKE_RETRY_AT":  retry.UTC().Format(time.RFC3339),
			"TEUET_FAKE_NO_USAGE":  "1",
		},
	}, func(ev plugin.Event) error {
		if ev.Error != nil {
			cp := *ev.Error
			got = &cp
		}
		return nil
	})
	check(t, err)
	if got == nil || got.Class != plugin.ErrorQuota {
		t.Fatalf("fake adapter quota event = %+v", got)
	}
	return *got
}

func (p *cliFixture) authorizeMerge(dossier domain.ID, target string) {
	p.t.Helper()
	opID := domain.SideEffectOpID(dossier, 1, domain.ActionMerge, target)
	ask := decodeID(p.t, p.runJSON("ask", "open", "--kind", "authorization",
		"--dossier", string(dossier), "--root-cause", "side_effect_authorization:"+string(opID),
		"--question", "Publish the reviewed delivery?", "--option", "approve", "--option", "deny"))
	p.runJSON("ask", "answer", "--ask", string(ask), "--option", "approve")
}

type m1Now struct {
	AsOf  time.Time `json:"as_of"`
	Nodes struct {
		Value []struct {
			ID            domain.ID `json:"id"`
			LastHeartbeat struct {
				Value *time.Time `json:"value"`
			} `json:"last_heartbeat"`
			Healthy bool `json:"healthy"`
		} `json:"value"`
	} `json:"nodes"`
	Pools struct {
		Value []struct {
			ID      domain.ID           `json:"id"`
			Circuit domain.CircuitState `json:"circuit"`
		} `json:"value"`
	} `json:"pools"`
	Budget struct {
		Value *float64 `json:"value"`
	} `json:"budget_remaining_usd"`
}

type m1Show struct {
	Dossier struct {
		State        domain.DossierState  `json:"state"`
		ConfirmBasis *domain.ConfirmBasis `json:"confirm_basis"`
		ReworkCount  int                  `json:"rework_count"`
	} `json:"dossier"`
	Attempts []domain.Attempt `json:"attempts"`
	Runs     []struct {
		ID         domain.ID          `json:"id"`
		Role       domain.RunRole     `json:"role"`
		LeaseEpoch int64              `json:"lease_epoch"`
		Outcome    *domain.RunOutcome `json:"outcome"`
	} `json:"runs"`
}

func (p *cliFixture) showFleetDossier(id domain.ID) m1Show {
	p.t.Helper()
	return decodeJSON[m1Show](p.t, p.runJSON("dossier", "show", "--dossier", string(id)))
}

func (p *cliFixture) snapshot() m1Now {
	p.t.Helper()
	return decodeJSON[m1Now](p.t, p.runJSON("status"))
}

func decodeID(t *testing.T, raw []byte) domain.ID {
	t.Helper()
	body := decodeJSON[struct{ ID domain.ID }](t, raw)
	if body.ID == "" {
		t.Fatalf("missing id in %s", raw)
	}
	return body.ID
}

func mustOutcome(t *testing.T, run domain.Run) domain.RunOutcome {
	t.Helper()
	if run.Outcome == nil {
		t.Fatalf("run %s has no outcome", run.ID)
	}
	return *run.Outcome
}
