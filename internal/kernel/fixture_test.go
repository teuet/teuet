package kernel

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/reference"
)

var owner = domain.Principal{ID: "owner", Kind: domain.PrincipalHuman}

type manualClock struct{ at time.Time }

func (c *manualClock) Now() time.Time { return c.at }

// Advance to the next observation while the server keeps sweeping.
func (c *manualClock) advanceWithSweeps(t *testing.T, svc Service, at time.Time) {
	t.Helper()
	for c.at.Add(dispatch.LeaseTTL / 2).Before(at) {
		c.at = c.at.Add(dispatch.LeaseTTL / 2)
		check(t, svc.Sweep(t.Context()))
	}
	c.at = at
}

type sequentialIDs struct{ seq int }

func (ids *sequentialIDs) NewID() domain.ID {
	ids.seq++
	return domain.ID(fmt.Sprintf("id-%04d", ids.seq))
}

func must[T any](t *testing.T, value T, err error) T {
	t.Helper()
	check(t, err)
	return value
}

// unwrap lets call sites supply a multi-valued expression as the single argument.
func unwrap[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		return must(t, value, err)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t *testing.T, field string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", field, got, want)
	}
}

func ptr[T any](v T) *T { return &v }

type fixture struct {
	t     *testing.T
	db    *testStore
	store store.Store
	clock *manualClock
	ids   *sequentialIDs
	svc   Service
	kr    domain.KeyResult
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clock := &manualClock{at: time.Date(2030, 1, 15, 12, 0, 0, 123456789, time.FixedZone("fixture", 3600))}
	ids := &sequentialIDs{}
	db := &testStore{}
	svc := New(db, clock, ids, Config{},
		testSteer{ids: ids}, nil)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 2))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Result"))(t)
	return &fixture{t, db, db, clock, ids, svc, kr}
}

func (f *fixture) draft(deps ...domain.ID) domain.DossierDraft {
	return domain.DossierDraft{KRID: f.kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Deliver the fixture"}, DependsOn: deps}
}

func (f *fixture) create(deps ...domain.ID) domain.Dossier {
	f.t.Helper()
	return unwrap(f.svc.CreateDossier(f.t.Context(), owner, f.draft(deps...)))(f.t)
}

func (f *fixture) dossier(id domain.ID) domain.Dossier {
	f.t.Helper()
	return unwrap(f.svc.Dossier(f.t.Context(), id))(f.t)
}

func (f *fixture) backingStore() store.Store {
	if f.store != nil {
		return f.store
	}
	return f.db
}

func (f *fixture) start(d domain.Dossier, role domain.RunRole) domain.Run {
	f.t.Helper()
	return testutil.SeedRun(f.t, f.backingStore(), d, role, "node", f.clock.at)
}

func artifact(kind domain.ArtifactType, content string) domain.Artifact {
	hash := domain.SHA256Hex([]byte(string(kind) + "\x001\x00" + content))
	return domain.Artifact{SHA256: hash, CASRef: "cas:sha256:" + string(hash), Type: kind, SchemaVer: 1,
		Size: int64(len(content)), RetentionClass: "evidence", SecretScan: domain.ScanClean}
}

func actorFor(run domain.Run) domain.Principal {
	return domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
}

func receipt(run domain.Run, a domain.Artifact) RunReceipt {
	return RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{a}, DeliverySHA256: &a.SHA256, Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured),
		DeliveryBases: testutil.DeliveryBases(domain.Dossier{RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}})}
}

// bundleReceipt is a receipt that delivers a bundle of one file with content.
func bundleReceipt(t *testing.T, run domain.Run, content string) RunReceipt {
	t.Helper()
	artifacts, files := testutil.Bundle(t, content)
	req := receipt(run, artifacts[0])
	req.Artifacts, req.BundleFiles, req.ChangedPaths = artifacts, files, []string{files[0].Path}
	return req
}

// workReceipt delivers what an item of this kind owes: a commit, or a bundle without a repository.
func workReceipt(t *testing.T, d domain.Dossier, run domain.Run, content string) RunReceipt {
	t.Helper()
	if len(d.RepoTargets) == 0 {
		return bundleReceipt(t, run, content)
	}
	req := receipt(run, artifact(domain.ArtifactCommit, content))
	req.DeliveryBases = testutil.DeliveryBases(d)
	return req
}

// deliver delivers d and approves the delivery as its reviewer.
func (f *fixture) deliver(d domain.Dossier) domain.Dossier {
	f.t.Helper()
	return f.review(DeliverForTest(f.t, f.backingStore(), f.svc, d, f.clock.at))
}

func (f *fixture) review(d domain.Dossier) domain.Dossier {
	f.t.Helper()
	return ReviewForTest(f.t, f.backingStore(), f.svc, d, f.clock.at)
}

// online registers a machine that serves repos, with a model that suits every role.
func (f *fixture) online(repos ...domain.ID) {
	f.t.Helper()
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	unwrap(f.svc.RegisterNode(f.t.Context(), owner, RegisterNodeRequest{
		ID: node.ID, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node")), AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"fake"}, Repos: repos,
	}))(f.t)
	unwrap(f.svc.ReportProbe(f.t.Context(), node, ReportProbeRequest{
		PoolID: "pool", NodeID: node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierHigh}}, AllowedRepos: repos,
	}))(f.t)
}

// settle runs one sweep, which reads anew what the item waits on.
func (f *fixture) settle(d domain.Dossier) domain.Dossier {
	f.t.Helper()
	check(f.t, f.svc.Sweep(f.t.Context()))
	return f.dossier(d.ID)
}

// ReviewForTest records the approval of a reviewer run on the delivery of d.
func ReviewForTest(t *testing.T, db store.Store, svc Service, d domain.Dossier, at time.Time) domain.Dossier {
	t.Helper()
	ctx := t.Context()
	run := testutil.SeedRun(t, db, d, domain.RunReviewer, "node", at)
	req := approveReceipt(run, domain.Artifact{SHA256: d.Delivery.ArtifactSHA256})
	req.Cost, req.CostBasis = ptr(0.0), ptr(domain.BasisMeasured)
	unwrap(svc.RecordReceipt(ctx, actorFor(run), req))(t)
	return unwrap(svc.Dossier(ctx, d.ID))(t)
}

func DeliverForTest(t *testing.T, db store.Store, svc Service, d domain.Dossier, at time.Time) domain.Dossier {
	t.Helper()
	ctx := t.Context()
	run := testutil.SeedRun(t, db, d, domain.RunWorker, "node", at)
	req := workReceipt(t, d, run, string(run.ID))
	unwrap(svc.RecordReceipt(ctx, actorFor(run), req))(t)
	return unwrap(svc.Dossier(ctx, d.ID))(t)
}

func verdict(d domain.Dossier, key string, decision domain.Decision) VerdictRequest {
	return VerdictRequest{DossierID: d.ID, ArtifactSHA256: d.Delivery.ArtifactSHA256, IntentRev: d.Intent.Rev,
		Decision: decision, Provenance: domain.VerdictHuman, IdempotencyKey: key}
}

func (f *fixture) steer(d domain.Dossier, scope domain.SteerScope, payload domain.SteerPayload) steer.Result {
	f.t.Helper()
	return unwrap(f.svc.ApplySteer(f.t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: scope, Payload: payload,
	}))(f.t)
}

type testSteer struct {
	steer.Processor
	ids domain.IDGenerator
}

func (p testSteer) Apply(ctx context.Context, tx store.Tx, lifecycle steer.Lifecycle, actor domain.Principal, req steer.Request, at time.Time) (steer.Result, error) {
	d, err := tx.Dossier(ctx, req.DossierID)
	if err != nil {
		return steer.Result{}, err
	}
	e := domain.Steer{ID: p.ids.NewID(), DossierID: d.ID, Author: actor, Kind: req.Kind,
		Scope: req.Scope, BaseRev: req.BaseRev, Payload: req.Payload, CreatedAt: at}
	if req.Scope != domain.SteerInfo && req.BaseRev != nil && *req.BaseRev != d.Rev {
		row := domain.AuditRow{EventID: p.ids.NewID(), EntityKind: domain.EntitySteer, EntityID: e.ID,
			Kind: domain.EventSteerRejectedStale, DossierID: &d.ID, Actor: actor, At: at}
		delta, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, AfterRev: req.BaseRev, ThroughRev: &d.Rev})
		if err != nil {
			return steer.Result{}, err
		}
		return steer.Result{Outcome: steer.Stale, CurrentRev: d.Rev, Delta: delta}, tx.AppendEvent(ctx, row)
	}
	d, err = lifecycle.ApplySteerEffect(ctx, tx, d, e)
	return steer.Result{Outcome: steer.Applied, CurrentRev: d.Rev, Steer: &e}, err
}

// observeCommit links commit to d as the scan of a bound branch does.
func (f *fixture) observeCommit(d domain.Dossier, commit domain.Artifact) {
	f.t.Helper()
	svc := f.svc.(*service)
	f.db.tx.observations = []domain.Observation{{ID: "observation", RepoID: "repo-1", Ref: "refs/heads/alice"}}
	check(f.t, svc.update(f.t.Context(), l0, func(c command) error {
		if err := c.tx.InsertArtifact(c.ctx, commit, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(commit.SHA256), nil)); err != nil {
			return err
		}
		link := domain.ArtifactLink{ID: svc.ids.NewID(), DossierID: d.ID, ArtifactSHA256: commit.SHA256,
			IntentRev: d.Intent.Rev, ObservationID: ptr(domain.ID("observation")), LinkedAt: c.at}
		if err := c.tx.InsertArtifactLink(c.ctx, link, c.event(domain.EventArtifactLinked, domain.EntityLink, link.ID, &d.ID)); err != nil {
			return err
		}
		return svc.TryDeliverObserved(c.ctx, c.tx, l0, link, c.at)
	}))
}

type testStore struct {
	store.Store
	mu     sync.Mutex
	tx     testTx
	failOn domain.EventKind
}

func (s *testStore) View(_ context.Context, read func(store.Reader) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return read(&s.tx)
}

func (tx *testTx) RecordNodeHeartbeat(_ context.Context, report domain.NodeHeartbeat, leaseExpiresAt time.Time, leases []domain.LeaseHeartbeat, preserveWorker bool) error {
	nodeID, build, instance, version, upgradePolicy := report.NodeID, report.Build, report.Instance, report.Version, report.UpgradePolicy
	draining, at, capacity := report.Draining, report.LastSeenAt, report.Capacity
	if _, ok := tx.nodes[nodeID]; !ok {
		return store.ErrNotFound
	}
	hb := tx.heartbeats[nodeID]
	if (!preserveWorker || hb.Instance == "") && !(draining && hb.Instance != "" && instance != "" && hb.Instance != instance) {
		hb.NodeID, hb.LastSeenAt, hb.Capacity = nodeID, at, capacity
		if build != "" && build != hb.Build {
			hb.Build, hb.BuildChangedAt = build, &at
		}
		// instance_changed_at, superseded_instance, and superseded_since mirror
		// RecordNodeHeartbeat's SQL CASE logic (SPEC §5.1 node_duplicate): a pure
		// function of the stored row and this heartbeat's own (instance, draining, at).
		if instance != hb.Instance {
			hb.InstanceChangedAt = at
			switch {
			case hb.Draining || hb.Instance == "":
				hb.SupersededSince = time.Time{}
			case instance == hb.SupersededInstance && !hb.SupersededSince.IsZero():
			default:
				hb.SupersededSince = at
			}
			if hb.Draining {
				hb.SupersededInstance = ""
			} else {
				hb.SupersededInstance = hb.Instance
			}
		}
		hb.Instance, hb.Draining = instance, draining
		if version != "" {
			hb.Version = version
		}
		if upgradePolicy != "" {
			hb.UpgradePolicy = upgradePolicy
		}
		put(&tx.heartbeats, nodeID, hb)
	}
	for _, lh := range leases {
		run, ok := tx.runs[lh.RunID]
		if !ok || run.NodeID != nodeID || run.LeaseEpoch != lh.LeaseEpoch || run.EndedAt != nil {
			continue
		}
		if run.LeaseExpiresAt != nil && at.Before(*run.LeaseExpiresAt) && leaseExpiresAt.After(*run.LeaseExpiresAt) {
			exp := leaseExpiresAt
			run.LeaseExpiresAt = &exp
		}
		// The session id is set once, the first heartbeat that carries it (SPEC §8.3, §8.7): unaudited, like lease_expires_at and last_event_at above it.
		if lh.SessionID != "" && run.SessionID == "" {
			run.SessionID = lh.SessionID
		}
		tx.runs[lh.RunID] = run
	}
	return nil
}

func (s *testStore) RecordL3Heartbeat(_ context.Context, member domain.ID, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	hb := s.tx.l3heartbeats[member]
	if hb.LastSeenAt.After(at) {
		at = hb.LastSeenAt
	}
	hb.MemberID, hb.LastSeenAt = member, at
	put(&s.tx.l3heartbeats, member, hb)
	return nil
}

func (s *testStore) Update(ctx context.Context, write func(store.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.tx
	tx.objectives = maps.Clone(tx.objectives)
	tx.krs = maps.Clone(tx.krs)
	tx.dossiers = maps.Clone(tx.dossiers)
	tx.runs = maps.Clone(tx.runs)
	tx.artifacts = maps.Clone(tx.artifacts)
	tx.asks = maps.Clone(tx.asks)
	tx.links = slices.Clone(tx.links)
	tx.probes = slices.Clone(tx.probes)
	tx.verdicts = slices.Clone(tx.verdicts)
	tx.steers = slices.Clone(tx.steers)
	tx.nodes = maps.Clone(tx.nodes)
	tx.tokens = maps.Clone(tx.tokens)
	tx.members = maps.Clone(tx.members)
	tx.grants = maps.Clone(tx.grants)
	tx.heartbeats = maps.Clone(tx.heartbeats)
	tx.l3heartbeats = maps.Clone(tx.l3heartbeats)
	tx.pools = maps.Clone(tx.pools)
	tx.pathClaims = maps.Clone(tx.pathClaims)
	tx.sideEffects = maps.Clone(tx.sideEffects)
	tx.alerts = maps.Clone(tx.alerts)
	tx.digests = maps.Clone(tx.digests)
	tx.wakeTriggers = maps.Clone(tx.wakeTriggers)
	tx.shardLocks = maps.Clone(tx.shardLocks)
	tx.hostedL3Leases = maps.Clone(tx.hostedL3Leases)
	tx.hostedL3Heartbeats = maps.Clone(tx.hostedL3Heartbeats)
	tx.l3Journals = maps.Clone(tx.l3Journals)
	for id, versions := range tx.l3Journals {
		tx.l3Journals[id] = slices.Clone(versions)
	}
	tx.budgets = maps.Clone(tx.budgets)
	tx.limits = maps.Clone(tx.limits)
	tx.findings = slices.Clone(tx.findings)
	tx.events = slices.Clone(tx.events)
	tx.failOn = s.failOn
	if err := write(&tx); err != nil {
		return err
	}
	if tx.err != nil {
		return tx.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.tx = tx
	return nil
}

func (tx *testTx) MemoryPeaks(context.Context, domain.ID, domain.ID, domain.RunRole) ([]uint64, error) {
	return nil, nil
}

func (tx *testTx) ResourceReport(_ context.Context, w domain.TimeRange) (*domain.ResourceReport, error) {
	tx.resourceReads++
	return &domain.ResourceReport{Window: w}, nil
}

type testTx struct {
	store.Tx

	proposals          []domain.Proposal
	blindSamples       []domain.BlindSample
	evalCases          []domain.EvalCase
	objectives         map[domain.ID]domain.Objective
	krs                map[domain.ID]domain.KeyResult
	dossiers           map[domain.ID]domain.Dossier
	runs               map[domain.ID]domain.Run
	artifacts          map[domain.Hash]domain.Artifact
	asks               map[domain.ID]domain.Ask
	links              []domain.ArtifactLink
	probes             []domain.ProbeResult
	verdicts           []domain.Verdict
	repositories       []domain.Repository
	observations       []domain.Observation
	nodes              map[domain.ID]domain.Node
	tokens             map[domain.ID]domain.PrincipalToken
	members            map[domain.ID]domain.TeamMember
	grants             map[domain.ID]domain.AuthorizationGrant
	steers             []domain.Steer
	former             []domain.FormerHandle
	genomes            map[domain.GenomeTrack]domain.GenomeVersion
	heartbeats         map[domain.ID]domain.NodeHeartbeat
	l3heartbeats       map[domain.ID]domain.L3Heartbeat
	pools              map[domain.ID]domain.PoolSnapshot
	pathClaims         map[domain.ID]domain.PathClaim
	sideEffects        map[domain.Hash]domain.SideEffect
	alerts             map[domain.ID]domain.Alert
	digests            map[domain.ID]domain.Digest
	wakeTriggers       map[domain.ID]domain.WakeTrigger
	shardLocks         map[string]domain.ShardLock
	hostedL3Leases     map[domain.ID]domain.HostedL3Lease
	hostedL3Heartbeats map[domain.ID]domain.HostedL3Heartbeat
	l3Journals         map[domain.ID][]domain.L3Journal
	budgets            map[string]domain.BudgetPolicy
	limits             map[domain.ID]domain.RunLimit
	findings           []domain.AuditFinding
	events             []domain.AuditRow
	failOn             domain.EventKind
	err                error
	auditCalls         int // counts Audit() calls filtered to EventNodeRetired, to pin retiredNodes' per-transaction cache
	acceptanceReads    int
	// teamScanCalls counts AllSteers/VerdictsOf/Audit calls, the full-history scans TeamView's
	// bounded history pages (SPEC §14.1) must avoid once a cached aggregate or an indexed Recent*
	// query covers the same read.
	teamScanCalls    int
	headlineReads    int
	resourceReads    int
	dossierReads     int
	runReads         int
	metricAuditReads int
	allVerdictsCalls int // counts VerdictsOf() calls, to pin EfficiencyView's cache (see efficiency_cache_test.go)
	allSteersCalls   int // counts AllSteers() calls, to pin loadDecisions' bulk read (see efficiency_cache_test.go)
	// grantCalls and grantsCalls count Grant() (per-id) and Grants() (bulk) reads, to pin
	// TeamView's delegated-verdict resolution to one bulk read regardless of page size (see
	// views_budget_live_test.go).
	grantCalls  int
	grantsCalls int
}

func get[K comparable, V any](rows map[K]V, key K) (V, error) {
	row, ok := rows[key]
	if !ok {
		return row, store.ErrNotFound
	}
	return row, nil
}

func ordered[V any](rows map[domain.ID]V) []V {
	out := make([]V, 0, len(rows))
	for _, id := range slices.Sorted(maps.Keys(rows)) {
		out = append(out, rows[id])
	}
	return out
}

func (tx *testTx) Objective(_ context.Context, id domain.ID) (domain.Objective, error) {
	return get(tx.objectives, id)
}

func (tx *testTx) KeyResult(_ context.Context, id domain.ID) (domain.KeyResult, error) {
	return get(tx.krs, id)
}

func (tx *testTx) Dossier(_ context.Context, id domain.ID) (domain.Dossier, error) {
	return get(tx.dossiers, id)
}

func (tx *testTx) MetricDossiers(ctx context.Context) ([]domain.Dossier, error) {
	return tx.Dossiers(ctx)
}

func (tx *testTx) MetricRuns(ctx context.Context, _ domain.TimeRange, _ []domain.ID, _ domain.TimeRange) ([]domain.Run, error) {
	return tx.Runs(ctx, nil)
}

func (tx *testTx) Dossiers(context.Context) ([]domain.Dossier, error) {
	tx.dossierReads++
	return ordered(tx.dossiers), nil
}

func (tx *testTx) FoldedDossiers(_ context.Context, parent domain.ID) ([]domain.Dossier, error) {
	return slices.DeleteFunc(ordered(tx.dossiers), func(d domain.Dossier) bool {
		return d.FoldedInto == nil || *d.FoldedInto != parent
	}), nil
}

func (tx *testTx) DossierHandleID(_ context.Context, handle domain.ID) (domain.ID, error) {
	for _, h := range tx.former {
		if h.Kind == domain.EntityDossier && strings.EqualFold(h.Handle, string(handle)) {
			return h.ID, nil
		}
	}
	for _, d := range tx.dossiers {
		if d.FoldedInto == nil && strings.EqualFold(d.Handle.Handle, string(handle)) {
			return d.ID, nil
		}
	}
	return "", nil
}

func (tx *testTx) DossierIDSuffix(_ context.Context, suffix domain.ID) ([]domain.ID, error) {
	var candidates []domain.ID
	for _, e := range tx.events {
		if e.Kind == domain.EventDossierCreated && e.EntityKind == domain.EntityDossier && strings.HasSuffix(string(e.EntityID), string(suffix)) {
			candidates = append(candidates, e.EntityID)
		}
	}
	return domain.OrderedIDs(candidates), nil
}

func (tx *testTx) DerivedTitlePeers(_ context.Context, kr domain.ID) ([]domain.DAGNode, error) {
	var nodes []domain.DAGNode
	for _, d := range ordered(tx.dossiers) {
		if d.KRID == kr && d.FoldedInto == nil && d.Intent.Title == "" {
			nodes = append(nodes, domain.DAGNode{DossierID: d.ID, KRID: kr, Goal: d.Intent.Goal, Handle: d.Handle.Handle})
		}
	}
	return nodes, nil
}

func (tx *testTx) KRLandings(context.Context) (map[domain.ID]time.Time, error) {
	out := map[domain.ID]time.Time{}
	for _, d := range tx.dossiers {
		if d.State == domain.DossierConfirmed && d.FoldedInto == nil && d.LastEventAt.After(out[d.KRID]) {
			out[d.KRID] = d.LastEventAt
		}
	}
	return out, nil
}

func (tx *testTx) PoolProfiles(ctx context.Context, pools []domain.PoolSnapshot) ([]store.PoolProfile, error) {
	runs, _ := tx.Runs(ctx, nil)
	latest := map[domain.ID]domain.Run{}
	for _, pool := range pools {
		for _, r := range runs {
			if r.PoolID != pool.ID || r.Runtime != pool.Runtime || r.NodeID == "" || modelNameOf(r.Model) == "" {
				continue
			}
			prev := latest[pool.ID]
			if prev.ID == "" || r.QueuedAt.After(prev.QueuedAt) || r.QueuedAt.Equal(prev.QueuedAt) && r.ID > prev.ID {
				latest[pool.ID] = r
			}
		}
	}
	var out []store.PoolProfile
	for id, route := range latest {
		p := store.PoolProfile{PoolID: id, Model: *route.Model, Effort: route.Effort}
		var times []int64
		for _, r := range runs {
			d, ok := tx.dossiers[ptrID(r.DossierID)]
			if !ok || r.Outcome == nil || r.EndedAt == nil || profileKey(r) != profileKey(route) {
				continue
			}
			p.Runs++
			if *r.Outcome == domain.RunSucceeded {
				p.Successes++
			}
			if d.ConfirmedAt != nil && d.ConfirmedAt.After(r.QueuedAt) {
				times = append(times, d.ConfirmedAt.Sub(r.QueuedAt).Microseconds())
			}
		}
		if len(times) > 0 {
			slices.Sort(times)
			p.Low, p.High = &times[(len(times)-1)/2], &times[len(times)/2]
		}
		if p.Runs > 0 {
			out = append(out, p)
		}
	}
	return out, nil
}

func (tx *testTx) ActiveDossiers(context.Context) ([]domain.Dossier, error) {
	rows := ordered(tx.dossiers)
	return slices.DeleteFunc(rows, func(d domain.Dossier) bool { return domain.TerminalState(d.State) }), nil
}

// classified gives the rows their kind, as the store does when it reads them.
func classified(runs []domain.Run) []domain.Run {
	for i := range runs {
		runs[i] = runs[i].Classified()
	}
	return runs
}

func (tx *testTx) Run(_ context.Context, id domain.ID) (domain.Run, error) {
	run, err := get(tx.runs, id)
	return run.Classified(), err
}

func (tx *testTx) Runs(_ context.Context, dossier *domain.ID) ([]domain.Run, error) {
	tx.runReads++
	rows := classified(ordered(tx.runs))
	return slices.DeleteFunc(rows, func(r domain.Run) bool { return dossier != nil && !sameOptional(r.DossierID, dossier) }), nil
}

func (tx *testTx) PipelineEvents(ctx context.Context, ids []domain.ID) ([]domain.AuditRow, error) {
	return tx.Audit(ctx, store.AuditFilter{DossierIDs: ids, Kinds: slices.Concat(pipelineAuditKinds, []domain.EventKind{domain.EventProbeRecorded, domain.EventDossierReopened, domain.EventDossierStateChanged})})
}

func (tx *testTx) PipelineRuns(ctx context.Context, scopes []store.PipelineScope) ([]store.PipelineRun, error) {
	var out []store.PipelineRun
	for _, scope := range scopes {
		runs, err := tx.Runs(ctx, &scope.ID)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			if r.Kind == domain.KindShadow || scope.WorkersOnly && r.Role != domain.RunWorker || scope.Rev != 0 && (r.IntentRev != scope.Rev || !scope.WorkersOnly && r.EndedAt != nil && r.QueuedAt.UnixMicro() < scope.Since) {
				continue
			}
			out = append(out, store.PipelineRun{Run: r})
		}
	}
	return out, nil
}

func (tx *testTx) WorkingSeconds(ctx context.Context, at time.Time) (map[domain.ID]float64, error) {
	runs, err := tx.Runs(ctx, nil)
	totals := map[domain.ID]float64{}
	unfinished := map[domain.ID]bool{}
	for _, run := range runs {
		if run.DossierID == nil || run.Kind.In(domain.KindShadow, domain.KindSample) {
			continue
		}
		id := *run.DossierID
		d := tx.dossiers[id]
		if d.State != domain.DossierConfirmed || d.ComplexityTier == nil || d.ConfirmedAt == nil || !d.ConfirmedAt.Before(at) {
			continue
		}
		if run.EndedAt == nil {
			unfinished[id] = true
		} else if elapsed, ok := run.WorkingTime(*run.EndedAt); ok {
			totals[id] += elapsed.Seconds()
		}
	}
	for id := range unfinished {
		delete(totals, id)
	}
	return totals, err
}

func (tx *testTx) TokenWasteRuns(ctx context.Context, baseline, day, end time.Time) ([]domain.Run, error) {
	runs, err := tx.Runs(ctx, nil)
	recent := map[domain.ID]bool{}
	for _, r := range runs {
		if r.DossierID != nil && r.LeasedAt != nil && r.EndedAt != nil && r.EndedAt.After(day) && !r.EndedAt.After(end) {
			recent[*r.DossierID] = true
		}
	}
	return slices.DeleteFunc(runs, func(r domain.Run) bool {
		return r.EndedAt == nil || r.EndedAt.After(end) || !r.EndedAt.After(baseline) && (r.DossierID == nil || !recent[*r.DossierID])
	}), err
}

func (tx *testTx) DossiersByID(ctx context.Context, ids []domain.ID) ([]domain.Dossier, error) {
	dossiers, err := tx.Dossiers(ctx)
	return slices.DeleteFunc(dossiers, func(d domain.Dossier) bool { return !slices.Contains(ids, d.ID) }), err
}

func (tx *testTx) ActiveRuns(context.Context) ([]domain.Run, error) {
	rows := classified(ordered(tx.runs))
	return slices.DeleteFunc(rows, func(r domain.Run) bool { return r.EndedAt != nil }), nil
}

func (tx *testTx) Artifact(_ context.Context, sha domain.Hash) (domain.Artifact, error) {
	return get(tx.artifacts, sha)
}

func (tx *testTx) Artifacts(context.Context) ([]domain.Artifact, error) {
	out := make([]domain.Artifact, 0, len(tx.artifacts))
	for _, sha := range slices.Sorted(maps.Keys(tx.artifacts)) {
		out = append(out, tx.artifacts[sha])
	}
	return out, nil
}

// ofItems keeps the rows of the given items, or every row when ids is nil.
func ofItems[T any](rows []T, ids []domain.ID, item func(T) domain.ID) ([]T, error) {
	return slices.DeleteFunc(slices.Clone(rows), func(row T) bool { return ids != nil && !slices.Contains(ids, item(row)) }), nil
}

func (tx *testTx) NotesOf(_ context.Context, ids []domain.ID) ([]store.Note, error) {
	var notes []store.Note
	for _, link := range tx.links {
		if kind := tx.artifacts[link.ArtifactSHA256].Type; kind == domain.ArtifactPlan || kind == domain.ArtifactDesign {
			notes = append(notes, store.Note{ArtifactLink: link, Type: kind})
		}
	}
	return ofItems(notes, ids, func(n store.Note) domain.ID { return n.DossierID })
}

func (tx *testTx) ProbeResultsOf(_ context.Context, ids []domain.ID) ([]domain.ProbeResult, error) {
	return ofItems(tx.probes, ids, func(p domain.ProbeResult) domain.ID { return p.DossierID })
}

func (tx *testTx) AuditFindingsOf(_ context.Context, ids []domain.ID) ([]domain.AuditFinding, error) {
	return ofItems(tx.findings, ids, func(f domain.AuditFinding) domain.ID { return f.DossierID })
}

func (tx *testTx) PendingFindings(context.Context) ([]domain.AuditFinding, error) {
	return slices.DeleteFunc(slices.Clone(tx.findings), func(f domain.AuditFinding) bool { return !f.ForSupervisor() }), nil
}

func (tx *testTx) RunsOf(_ context.Context, ids []domain.ID, since time.Time) ([]domain.Run, error) {
	return slices.DeleteFunc(classified(ordered(tx.runs)), func(r domain.Run) bool {
		return !slices.Contains(ids, ptrID(r.DossierID)) && r.EndedAt != nil && r.EndedAt.Before(since)
	}), nil
}

func (tx *testTx) PendingAsks(ctx context.Context) ([]domain.Ask, error) { return tx.Asks(ctx, nil) }

func (tx *testTx) ArtifactLinks(_ context.Context, id domain.ID) ([]domain.ArtifactLink, error) {
	return slices.DeleteFunc(slices.Clone(tx.links), func(link domain.ArtifactLink) bool { return link.DossierID != id }), nil
}

func (tx *testTx) ProbeResultsByID(_ context.Context, ids []domain.ID) ([]domain.ProbeResult, error) {
	return slices.DeleteFunc(slices.Clone(tx.probes), func(p domain.ProbeResult) bool { return !slices.Contains(ids, p.ID) }), nil
}

func (tx *testTx) ProbeResultsIn(ctx context.Context, id domain.ID, w domain.TimeRange) ([]domain.ProbeResult, error) {
	rows, err := tx.ProbeResults(ctx, id)
	return slices.DeleteFunc(rows, func(row domain.ProbeResult) bool {
		return (!w.From.IsZero() && row.RecordedAt.Before(w.From)) || (!w.To.IsZero() && !row.RecordedAt.Before(w.To))
	}), err
}

func (tx *testTx) ProbeResults(_ context.Context, id domain.ID) ([]domain.ProbeResult, error) {
	return slices.DeleteFunc(slices.Clone(tx.probes), func(p domain.ProbeResult) bool { return p.DossierID != id }), nil
}

func (tx *testTx) VerdictsIn(ctx context.Context, id domain.ID, w domain.TimeRange) ([]domain.Verdict, error) {
	rows, err := tx.Verdicts(ctx, id)
	return slices.DeleteFunc(rows, func(row domain.Verdict) bool {
		return (!w.From.IsZero() && row.CreatedAt.Before(w.From)) || (!w.To.IsZero() && !row.CreatedAt.Before(w.To))
	}), err
}

func (tx *testTx) Verdicts(_ context.Context, id domain.ID) ([]domain.Verdict, error) {
	return slices.DeleteFunc(slices.Clone(tx.verdicts), func(v domain.Verdict) bool { return v.DossierID != id }), nil
}

func (tx *testTx) VerdictByKey(_ context.Context, id domain.ID, key string) (domain.Verdict, error) {
	for _, v := range tx.verdicts {
		if v.Principal.ID == id && v.IdempotencyKey == key {
			return v, nil
		}
	}
	return domain.Verdict{}, store.ErrNotFound
}

func (tx *testTx) Ask(_ context.Context, id domain.ID) (domain.Ask, error) {
	return get(tx.asks, id)
}

func (tx *testTx) Asks(_ context.Context, dossier *domain.ID) ([]domain.Ask, error) {
	return slices.DeleteFunc(ordered(tx.asks), func(a domain.Ask) bool {
		return dossier != nil && !slices.Contains(a.DossierIDs, *dossier)
	}), nil
}

func (tx *testTx) OldestPressingAsk(_ context.Context, owner domain.ID) (time.Time, error) {
	var at time.Time
	for _, a := range tx.asks {
		if a.Addressee == owner && a.State == domain.AskOpen && (a.Tier == domain.InboxP0 || a.Tier == domain.InboxP1) &&
			(at.IsZero() || a.OpenedAt.Before(at)) {
			at = a.OpenedAt
		}
	}
	return at, nil
}

func (tx *testTx) Steer(_ context.Context, id domain.ID) (domain.Steer, error) {
	for _, s := range tx.steers {
		if s.ID == id {
			return s, nil
		}
	}
	return domain.Steer{}, store.ErrNotFound
}

func (tx *testTx) PendingLiveMessages(_ context.Context, dossier domain.ID) ([]domain.Steer, error) {
	var out []domain.Steer
	for _, s := range tx.steers {
		if s.DossierID == dossier && s.Live && s.DeliveredAt == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

func (tx *testTx) MarkLiveMessagesDelivered(_ context.Context, ids []domain.ID, at time.Time) error {
	for i := range tx.steers {
		if slices.Contains(ids, tx.steers[i].ID) && tx.steers[i].DeliveredAt == nil {
			when := at
			tx.steers[i].DeliveredAt = &when
		}
	}
	return nil
}

func (tx *testTx) Repository(_ context.Context, id domain.ID) (domain.Repository, error) {
	for _, repo := range tx.repositories {
		if repo.ID == id {
			return repo, nil
		}
	}
	return domain.Repository{}, store.ErrNotFound
}

func (tx *testTx) Repositories(context.Context) ([]domain.Repository, error) {
	return slices.Clone(tx.repositories), nil
}

func (tx *testTx) Observation(_ context.Context, id domain.ID) (domain.Observation, error) {
	for _, obs := range tx.observations {
		if obs.ID == id {
			return obs, nil
		}
	}
	return domain.Observation{}, store.ErrNotFound
}

func (tx *testTx) Observations(_ context.Context, repo *domain.ID) ([]domain.Observation, error) {
	return slices.DeleteFunc(slices.Clone(tx.observations), func(obs domain.Observation) bool {
		return repo != nil && obs.RepoID != *repo
	}), nil
}

func (tx *testTx) Audit(_ context.Context, f store.AuditFilter) ([]domain.AuditRow, error) {
	if f.MetricActions != nil || slices.Contains(f.Kinds, domain.EventHostedTokenUsage) {
		tx.metricAuditReads++
	}
	if slices.Contains(f.Kinds, domain.EventFindingDismissed) && slices.Contains(f.Kinds, domain.EventProbeRecorded) {
		tx.acceptanceReads++
	}
	if slices.Contains(f.Kinds, domain.EventNodeRetired) {
		tx.auditCalls++
	}
	if slices.Equal(f.Kinds, []domain.EventKind{domain.EventHostedTokenUsage}) {
		tx.headlineReads++
	}
	if slices.Equal(f.Kinds, teamDecisionAuditKinds) {
		tx.teamScanCalls++
	}
	return slices.DeleteFunc(slices.Clone(tx.events[min(f.AfterPosition, int64(len(tx.events))):]), func(ev domain.AuditRow) bool {
		return (!slices.Contains(f.HistoryKinds, ev.Kind) && !f.IncludesAction(ev)) || (f.TokenItem != "" && (ev.Detail.TokenIncrease == nil || f.TokenItem != ev.Detail.TokenIncrease.Item)) ||
			(f.EntityID != nil && *f.EntityID != ev.EntityID) ||
			(len(f.EntityIDs) > 0 && !slices.Contains(f.EntityIDs, ev.EntityID)) ||
			(len(f.At) > 0 && !slices.Contains(f.At, ev.At.UnixMicro())) || (f.DossierID != nil && !sameOptional(f.DossierID, ev.DossierID)) ||
			(len(f.DossierIDs) > 0 && (ev.DossierID == nil || !slices.Contains(f.DossierIDs, *ev.DossierID))) ||
			(len(f.Kinds) != 0 && !slices.Contains(f.Kinds, ev.Kind)) ||
			(f.AfterRev != nil && (ev.DossierRev == nil || *ev.DossierRev <= *f.AfterRev)) ||
			(f.ThroughRev != nil && (ev.DossierRev == nil || *ev.DossierRev > *f.ThroughRev)) ||
			((!f.Window.From.IsZero() && ev.At.Before(f.Window.From) || !f.Window.To.IsZero() && !ev.At.Before(f.Window.To)) &&
				!slices.Contains(f.HistoryKinds, ev.Kind))
	}), nil
}

func (tx *testTx) LatestAudit(ctx context.Context, f store.AuditFilter) (domain.AuditRow, error) {
	rows, err := tx.Audit(ctx, f)
	if err != nil {
		return domain.AuditRow{}, err
	}
	if len(rows) == 0 {
		return domain.AuditRow{}, store.ErrNotFound
	}
	return rows[len(rows)-1], nil
}

func (tx *testTx) Outbox(_ context.Context, after int64, limit int) ([]domain.OutboxRow, error) {
	out := []domain.OutboxRow{}
	for i, ev := range tx.events {
		if int64(i+1) > after && len(out) < limit {
			out = append(out, domain.OutboxRow{Cursor: int64(i + 1), Event: ev})
		}
	}
	return out, nil
}

// The fixture keeps its entire outbox.
func (tx *testTx) OutboxRetentionCursor(context.Context, time.Time) (int64, error) { return 0, nil }

// LatestCursor mirrors Outbox's cursor numbering: the fixture's outbox never prunes, so the
// latest cursor is just the event count.
func (tx *testTx) LatestAuditPosition(context.Context) (int64, error) {
	return int64(len(tx.events)), nil
}

func (tx *testTx) LatestCursor(context.Context) (int64, error) { return int64(len(tx.events)), nil }

func (tx *testTx) AppendEvent(_ context.Context, ev domain.AuditRow) error {
	if ev.Kind == tx.failOn {
		tx.err = fmt.Errorf("injected event failure: %s", ev.Kind)
		return tx.err
	}
	tx.events = append(tx.events, ev)
	return nil
}

func put[K comparable, V any](rows *map[K]V, key K, value V) {
	if *rows == nil {
		*rows = make(map[K]V)
	}
	(*rows)[key] = value
}

func (tx *testTx) InsertObjective(ctx context.Context, row domain.Objective, ev domain.AuditRow) error {
	put(&tx.objectives, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) SetObjectivePriority(ctx context.Context, id domain.ID, priority int, ev domain.AuditRow) error {
	row := tx.objectives[id]
	row.Priority = priority
	return tx.InsertObjective(ctx, row, ev)
}

func (tx *testTx) InsertKeyResult(ctx context.Context, row domain.KeyResult, ev domain.AuditRow) error {
	put(&tx.krs, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertDossier(ctx context.Context, row domain.Dossier, ev domain.AuditRow) error {
	put(&tx.dossiers, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateDossier(ctx context.Context, base domain.Revision, row domain.Dossier, ev domain.AuditRow) error {
	if tx.dossiers[row.ID].Rev != base || row.Rev != base+1 {
		tx.err = store.ErrConflict
		return tx.err
	}
	return tx.InsertDossier(ctx, row, ev)
}

func (tx *testTx) TouchDossier(ctx context.Context, id domain.ID, ev domain.AuditRow) error {
	row := tx.dossiers[id]
	if !ev.At.After(row.LastEventAt) {
		return nil
	}
	row.LastEventAt = ev.At
	return tx.InsertDossier(ctx, row, ev)
}

func (tx *testTx) InsertRun(ctx context.Context, row domain.Run, ev domain.AuditRow) error {
	put(&tx.runs, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateRun(ctx context.Context, epoch int64, row domain.Run, ev domain.AuditRow) error {
	if tx.runs[row.ID].LeaseEpoch != epoch {
		tx.err = store.ErrConflict
		return tx.err
	}
	return tx.InsertRun(ctx, row, ev)
}

func (tx *testTx) InsertArtifact(ctx context.Context, row domain.Artifact, ev domain.AuditRow) error {
	put(&tx.artifacts, row.SHA256, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertArtifactLink(ctx context.Context, link domain.ArtifactLink, ev domain.AuditRow) error {
	tx.links = append(tx.links, link)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertProbeResult(ctx context.Context, row domain.ProbeResult, ev domain.AuditRow) error {
	tx.probes = append(tx.probes, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertVerdict(ctx context.Context, row domain.Verdict, ev domain.AuditRow) error {
	tx.verdicts = append(tx.verdicts, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertAsk(ctx context.Context, row domain.Ask, ev domain.AuditRow) error {
	put(&tx.asks, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateAsk(ctx context.Context, state domain.AskState, row domain.Ask, ev domain.AuditRow) error {
	answered := row.AnswerVerdict != nil || row.AnswerOption != nil // the ledger's CHECK on asks
	if tx.asks[row.ID].State != state || (row.State == domain.AskAnswered) != answered {
		tx.err = store.ErrConflict
		return tx.err
	}
	return tx.InsertAsk(ctx, row, ev)
}

func (tx *testTx) Objectives(context.Context) ([]domain.Objective, error) {
	return ordered(tx.objectives), nil
}

func (tx *testTx) KeyResults(context.Context) ([]domain.KeyResult, error) {
	return ordered(tx.krs), nil
}

func (tx *testTx) Node(_ context.Context, id domain.ID) (domain.Node, error) {
	return get(tx.nodes, id)
}

func (tx *testTx) NodeByTokenHash(_ context.Context, hash domain.Hash) (domain.Node, error) {
	for _, n := range ordered(tx.nodes) {
		if n.TokenHash == hash {
			return n, nil
		}
	}
	return domain.Node{}, store.ErrNotFound
}

func (tx *testTx) Nodes(context.Context) ([]domain.Node, error) {
	return ordered(tx.nodes), nil
}

func (tx *testTx) NodeHeartbeat(_ context.Context, id domain.ID) (domain.NodeHeartbeat, error) {
	return get(tx.heartbeats, id)
}

func (tx *testTx) NodeHeartbeats(context.Context) ([]domain.NodeHeartbeat, error) {
	return ordered(tx.heartbeats), nil
}

func (tx *testTx) L3Heartbeats(context.Context) ([]domain.L3Heartbeat, error) {
	return ordered(tx.l3heartbeats), nil
}

func (tx *testTx) Pool(_ context.Context, id domain.ID) (domain.PoolSnapshot, error) {
	return get(tx.pools, id)
}

func (tx *testTx) Pools(_ context.Context, nodeID *domain.ID) ([]domain.PoolSnapshot, error) {
	rows := ordered(tx.pools)
	return slices.DeleteFunc(rows, func(p domain.PoolSnapshot) bool { return nodeID != nil && p.NodeID != *nodeID }), nil
}

func (tx *testTx) PathClaims(_ context.Context, repoID *domain.ID) ([]domain.PathClaim, error) {
	rows := ordered(tx.pathClaims)
	return slices.DeleteFunc(rows, func(c domain.PathClaim) bool { return repoID != nil && c.RepoID != *repoID }), nil
}

func (tx *testTx) ActivePathClaims(ctx context.Context) ([]domain.PathClaim, error) {
	rows, err := tx.PathClaims(ctx, nil)
	return slices.DeleteFunc(rows, func(c domain.PathClaim) bool { return c.ReleasedAt != nil }), err
}

func (tx *testTx) DossierPathClaims(ctx context.Context, id domain.ID) ([]domain.PathClaim, error) {
	rows, err := tx.PathClaims(ctx, nil)
	return slices.DeleteFunc(rows, func(c domain.PathClaim) bool { return c.DossierID != id }), err
}

func (tx *testTx) SideEffect(_ context.Context, opID domain.Hash) (domain.SideEffect, error) {
	return get(tx.sideEffects, opID)
}

func (tx *testTx) SideEffects(_ context.Context, filter store.SideEffectFilter) ([]domain.SideEffect, error) {
	out := make([]domain.SideEffect, 0, len(tx.sideEffects))
	for _, k := range slices.Sorted(maps.Keys(tx.sideEffects)) {
		se := tx.sideEffects[k]
		if filter.DossierID != nil && se.DossierID != *filter.DossierID || filter.DossierIDs != nil && !slices.Contains(filter.DossierIDs, se.DossierID) {
			continue
		}
		if filter.Scope == store.SideEffectsAll || merge.ExternalOpen(se) || landingUnrecorded(se) ||
			filter.Scope == store.SideEffectsMergeProbesOrRequested && se.State == domain.SideEffectRequested {
			out = append(out, se)
		}
	}
	return out, nil
}

func (tx *testTx) Alert(_ context.Context, id domain.ID) (domain.Alert, error) {
	return get(tx.alerts, id)
}

func (tx *testTx) Alerts(_ context.Context, state *domain.AlertState) ([]domain.Alert, error) {
	rows := ordered(tx.alerts)
	return slices.DeleteFunc(rows, func(a domain.Alert) bool { return state != nil && a.State != *state }), nil
}

func (tx *testTx) LatestAlertsByRoot(_ context.Context, prefix string) ([]domain.Alert, error) {
	latest := map[string]domain.Alert{}
	for _, a := range ordered(tx.alerts) {
		if strings.HasPrefix(a.RootCauseKey, prefix) && !a.OpenedAt.Before(latest[a.RootCauseKey].OpenedAt) {
			latest[a.RootCauseKey] = a
		}
	}
	return slices.Collect(maps.Values(latest)), nil
}

func (tx *testTx) AcceptedShareAlert(_ context.Context, root, cause string) (domain.Alert, error) {
	var found domain.Alert
	for _, a := range ordered(tx.alerts) {
		if a.State == domain.AlertResolved && a.RootCauseKey == root && a.Answer != nil &&
			a.Answer.Option == "accepted" && a.Answer.Cause == cause && !a.OpenedAt.Before(found.OpenedAt) {
			found = a
		}
	}
	if found.ID == "" {
		return found, store.ErrNotFound
	}
	return found, nil
}

func (tx *testTx) Digests(_ context.Context, kind string) ([]domain.Digest, error) {
	rows := ordered(tx.digests)
	return slices.DeleteFunc(rows, func(d domain.Digest) bool { return kind != "" && d.Kind != kind }), nil
}

func (tx *testTx) WakeTriggers(_ context.Context, shardKey string, pendingOnly bool) ([]domain.WakeTrigger, error) {
	rows := ordered(tx.wakeTriggers)
	return slices.DeleteFunc(rows, func(w domain.WakeTrigger) bool {
		return (shardKey != "" && w.ShardKey != shardKey) || (pendingOnly && w.ConsumedByRunID != nil)
	}), nil
}

func (tx *testTx) ShardLock(_ context.Context, shardKey string) (domain.ShardLock, error) {
	return get(tx.shardLocks, shardKey)
}

func (tx *testTx) ShardLocks(context.Context) ([]domain.ShardLock, error) {
	out := make([]domain.ShardLock, 0, len(tx.shardLocks))
	for _, k := range slices.Sorted(maps.Keys(tx.shardLocks)) {
		out = append(out, tx.shardLocks[k])
	}
	return out, nil
}

func (tx *testTx) HostedL3Lease(_ context.Context, memberID domain.ID) (domain.HostedL3Lease, error) {
	return get(tx.hostedL3Leases, memberID)
}

func (tx *testTx) HostedL3Leases(context.Context) ([]domain.HostedL3Lease, error) {
	return ordered(tx.hostedL3Leases), nil
}

func (tx *testTx) HostedL3Heartbeat(_ context.Context, memberID domain.ID) (domain.HostedL3Heartbeat, error) {
	return get(tx.hostedL3Heartbeats, memberID)
}

func (tx *testTx) HostedL3Heartbeats(context.Context) ([]domain.HostedL3Heartbeat, error) {
	return ordered(tx.hostedL3Heartbeats), nil
}

func (tx *testTx) RecordHostInstance(_ context.Context, hb domain.NodeHeartbeat) error {
	tx.heartbeats[hb.NodeID] = hb
	return nil
}

func (tx *testTx) RecordHostedL3Heartbeat(_ context.Context, hb domain.HostedL3Heartbeat) error {
	put(&tx.hostedL3Heartbeats, hb.MemberID, hb)
	return nil
}

func (tx *testTx) UpsertHostedL3Lease(ctx context.Context, expectedEpoch int64, lease domain.HostedL3Lease, ev domain.AuditRow) error {
	cur, ok := tx.hostedL3Leases[lease.MemberID]
	if !ok && expectedEpoch != 0 {
		tx.err = store.ErrConflict
		return tx.err
	}
	if ok && cur.Epoch != expectedEpoch {
		tx.err = store.ErrConflict
		return tx.err
	}
	put(&tx.hostedL3Leases, lease.MemberID, lease)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) RenewHostedL3Lease(_ context.Context, lease domain.HostedL3Lease) error {
	if cur, ok := tx.hostedL3Leases[lease.MemberID]; !ok || cur.Epoch != lease.Epoch {
		tx.err = store.ErrConflict
		return tx.err
	}
	put(&tx.hostedL3Leases, lease.MemberID, lease)
	return nil
}

func (tx *testTx) LatestL3Journal(_ context.Context, memberID domain.ID) (domain.L3Journal, error) {
	versions := tx.l3Journals[memberID]
	if len(versions) == 0 {
		return domain.L3Journal{}, store.ErrNotFound
	}
	return versions[len(versions)-1], nil
}

func (tx *testTx) L3Journals(_ context.Context, memberID domain.ID) ([]domain.L3Journal, error) {
	return slices.Clone(tx.l3Journals[memberID]), nil
}

func (tx *testTx) RecentL3Journals(_ context.Context, memberID domain.ID, limit int) ([]domain.L3Journal, error) {
	rows := tx.l3Journals[memberID]
	out := make([]domain.L3Journal, 0, min(len(rows), max(0, limit)))
	for i := len(rows) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, rows[i])
	}
	return out, nil
}

func (tx *testTx) InsertL3Journal(ctx context.Context, h domain.L3Journal, ev domain.AuditRow) error {
	if tx.l3Journals == nil {
		tx.l3Journals = make(map[domain.ID][]domain.L3Journal)
	}
	tx.l3Journals[h.MemberID] = append(tx.l3Journals[h.MemberID], h)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) BudgetPolicy(_ context.Context, scope string) (domain.BudgetPolicy, error) {
	return get(tx.budgets, scope)
}

func (tx *testTx) BudgetPolicies(context.Context) ([]domain.BudgetPolicy, error) {
	out := make([]domain.BudgetPolicy, 0, len(tx.budgets))
	for _, k := range slices.Sorted(maps.Keys(tx.budgets)) {
		out = append(out, tx.budgets[k])
	}
	return out, nil
}

func (tx *testTx) InsertNode(ctx context.Context, row domain.Node, ev domain.AuditRow) error {
	for _, existing := range tx.nodes {
		if existing.ID == row.ID || existing.TokenHash == row.TokenHash {
			tx.err = store.ErrConflict
			return tx.err
		}
	}
	put(&tx.nodes, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateNode(ctx context.Context, base domain.Revision, row domain.Node, ev domain.AuditRow) error {
	if tx.nodes[row.ID].Rev != base || row.Rev != base+1 {
		tx.err = store.ErrConflict
		return tx.err
	}
	put(&tx.nodes, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpsertPool(ctx context.Context, row domain.PoolSnapshot, ev domain.AuditRow) error {
	put(&tx.pools, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertPathClaim(ctx context.Context, row domain.PathClaim, ev domain.AuditRow) error {
	put(&tx.pathClaims, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) ReleasePathClaim(ctx context.Context, id domain.ID, releasedAt time.Time, ev domain.AuditRow) error {
	cl, ok := tx.pathClaims[id]
	if !ok {
		tx.err = store.ErrNotFound
		return tx.err
	}
	cl.ReleasedAt = &releasedAt
	tx.pathClaims[id] = cl
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertRepository(ctx context.Context, repo domain.Repository, ev domain.AuditRow) error {
	tx.repositories = append(slices.Clone(tx.repositories), repo)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateRepository(ctx context.Context, base domain.Revision, repo domain.Repository, ev domain.AuditRow) error {
	i := slices.IndexFunc(tx.repositories, func(r domain.Repository) bool { return r.ID == repo.ID && r.Rev == base })
	if i < 0 {
		return store.ErrConflict
	}
	tx.repositories = slices.Clone(tx.repositories)
	tx.repositories[i] = repo
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertSideEffect(ctx context.Context, row domain.SideEffect, ev domain.AuditRow) error {
	if _, exists := tx.sideEffects[row.OpID]; exists {
		tx.err = store.ErrConflict
		return tx.err
	}
	put(&tx.sideEffects, row.OpID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateSideEffect(ctx context.Context, expected domain.SideEffectState, row domain.SideEffect, ev domain.AuditRow) error {
	cur, ok := tx.sideEffects[row.OpID]
	if !ok || cur.State != expected {
		tx.err = store.ErrConflict
		return tx.err
	}
	tx.sideEffects[row.OpID] = row
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertAlert(ctx context.Context, row domain.Alert, ev domain.AuditRow) error {
	if row.State == domain.AlertOpen {
		for _, a := range tx.alerts {
			if a.State == domain.AlertOpen && a.Kind == row.Kind && a.RootCauseKey == row.RootCauseKey {
				tx.err = store.ErrConflict
				return tx.err
			}
		}
	}
	put(&tx.alerts, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateAlert(ctx context.Context, expected domain.AlertState, row domain.Alert, ev domain.AuditRow) error {
	cur, ok := tx.alerts[row.ID]
	if !ok || cur.State != expected {
		tx.err = store.ErrConflict
		return tx.err
	}
	tx.alerts[row.ID] = row
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertDigest(ctx context.Context, row domain.Digest, ev domain.AuditRow) error {
	for _, d := range tx.digests {
		if d.Kind == row.Kind && d.Addressee == row.Addressee && d.PeriodKey == row.PeriodKey {
			tx.err = store.ErrConflict
			return tx.err
		}
	}
	put(&tx.digests, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpdateDigestDelivery(ctx context.Context, id domain.ID, delivered bool, reason string, ev domain.AuditRow) error {
	row, ok := tx.digests[id]
	if !ok || row.Delivered {
		return store.ErrConflict
	}
	row.Delivered, row.Unavailable = delivered, reason
	tx.digests[id] = row
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertWakeTrigger(ctx context.Context, row domain.WakeTrigger, ev domain.AuditRow) error {
	put(&tx.wakeTriggers, row.ID, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) ConsumeWakeTriggers(ctx context.Context, triggerIDs []domain.ID, runID domain.ID, consumedAt time.Time, ev domain.AuditRow) error {
	for _, id := range triggerIDs {
		tr, ok := tx.wakeTriggers[id]
		if !ok || tr.ConsumedByRunID != nil {
			tx.err = store.ErrConflict
			return tx.err
		}
		r := runID
		t := consumedAt
		tr.ConsumedByRunID = &r
		tr.ConsumedAt = &t
		tx.wakeTriggers[id] = tr
	}
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) ResolvePendingWakeTriggers(ctx context.Context, dossierID domain.ID, ev domain.AuditRow) error {
	for id, trigger := range tx.wakeTriggers {
		if trigger.DossierID == dossierID && trigger.ConsumedByRunID == nil {
			delete(tx.wakeTriggers, id)
		}
	}
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpsertShardLock(ctx context.Context, expectedEpoch int64, lock domain.ShardLock, ev domain.AuditRow) error {
	cur, ok := tx.shardLocks[lock.ShardKey]
	if !ok && expectedEpoch != 0 {
		tx.err = store.ErrConflict
		return tx.err
	}
	if ok && cur.Epoch != expectedEpoch {
		tx.err = store.ErrConflict
		return tx.err
	}
	put(&tx.shardLocks, lock.ShardKey, lock)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) UpsertBudgetPolicy(ctx context.Context, row domain.BudgetPolicy, ev domain.AuditRow) error {
	put(&tx.budgets, row.Scope, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) AuditFindings(_ context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error) {
	if dossierID == nil {
		return slices.Clone(tx.findings), nil
	}
	var out []domain.AuditFinding
	for _, f := range tx.findings {
		if f.DossierID == *dossierID {
			out = append(out, f)
		}
	}
	return out, nil
}

func (tx *testTx) DossierAlerts(_ context.Context, id domain.ID) ([]domain.Alert, error) {
	return slices.DeleteFunc(ordered(tx.alerts), func(a domain.Alert) bool {
		return a.State != domain.AlertOpen || !slices.Contains(a.DossierIDs, id)
	}), nil
}

func (tx *testTx) NextOrdinal(_ context.Context, kind domain.EntityKind, parent domain.ID) (int, error) {
	n := 0
	if kind == domain.EntityObjective {
		return len(tx.objectives) + 1, nil
	}
	for _, kr := range tx.krs {
		if kind == domain.EntityKeyResult && kr.ObjectiveID == parent {
			n = max(n, kr.Ordinal)
		}
	}
	for _, d := range tx.dossiers {
		if kind == domain.EntityDossier && d.KRID == parent {
			n = max(n, d.Ordinal)
		}
	}
	for _, h := range tx.former {
		if h.Kind == kind && h.ParentID == parent {
			n = max(n, h.Ordinal)
		}
	}
	return n + 1, nil
}

// SetObjective mirrors the store: a handle change (renumbering) keeps the old handle and rehomes
// every live Key Result and dossier under it.
func (tx *testTx) SetObjective(ctx context.Context, row domain.Objective, ev domain.AuditRow) error {
	old := tx.objectives[row.ID]
	if old.Handle.Handle != row.Handle.Handle {
		tx.former = append(tx.former, domain.FormerHandle{Handle: old.Handle.Handle, Kind: domain.EntityObjective, ID: row.ID, Ordinal: old.Ordinal})
		for krID, kr := range tx.krs {
			if kr.ObjectiveID != row.ID {
				continue
			}
			tx.former = append(tx.former, domain.FormerHandle{Handle: kr.Handle.Handle, Kind: domain.EntityKeyResult, ID: krID, ParentID: row.ID, Ordinal: kr.Ordinal})
			kr.Handle = domain.NewHandle(row.Handle.Handle, "KR", kr.Ordinal)
			tx.krs[krID] = kr
			for dID, d := range tx.dossiers {
				if d.KRID != krID {
					continue
				}
				tx.former = append(tx.former, domain.FormerHandle{Handle: d.Handle.Handle, Kind: domain.EntityDossier, ID: dID, ParentID: krID, Ordinal: d.Ordinal})
				d.Handle = domain.NewHandle(kr.Handle.Handle, "W", d.Ordinal)
				tx.dossiers[dID] = d
			}
		}
	}
	return tx.InsertObjective(ctx, row, ev)
}

// SetKeyResult mirrors the store: a handle change keeps the old handles and rehomes the dossiers.
func (tx *testTx) SetKeyResult(ctx context.Context, row domain.KeyResult, ev domain.AuditRow) error {
	old := tx.krs[row.ID]
	if old.Handle.Handle != row.Handle.Handle {
		tx.former = append(tx.former, domain.FormerHandle{Handle: old.Handle.Handle, Kind: domain.EntityKeyResult, ID: row.ID, ParentID: old.ObjectiveID, Ordinal: old.Ordinal})
		for id, d := range tx.dossiers {
			if d.KRID == row.ID {
				tx.former = append(tx.former, domain.FormerHandle{Handle: d.Handle.Handle, Kind: domain.EntityDossier, ID: id, ParentID: row.ID, Ordinal: d.Ordinal})
				d.Handle = domain.NewHandle(row.Handle.Handle, "W", d.Ordinal)
				tx.dossiers[id] = d
			}
		}
	}
	return tx.InsertKeyResult(ctx, row, ev)
}

func (tx *testTx) DeleteKeyResult(ctx context.Context, id domain.ID, ev domain.AuditRow) error {
	delete(tx.krs, id)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) DeleteObjective(ctx context.Context, id domain.ID, ev domain.AuditRow) error {
	delete(tx.objectives, id)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) RememberHandle(_ context.Context, h domain.FormerHandle) error {
	tx.former = append(tx.former, h)
	return nil
}

func (tx *testTx) FormerHandles(context.Context) ([]domain.FormerHandle, error) {
	return slices.Clone(tx.former), nil
}

// The narrow SQLite planning fixture starts with no managed members.
func (sqlitePlanningTx) HostedL3Lease(context.Context, domain.ID) (domain.HostedL3Lease, error) {
	return domain.HostedL3Lease{}, store.ErrNotFound
}

// Interleave a takeover after the command enters L0 but before it obtains
// the writer lock. Checking only a preflight snapshot would accept the write.
type switchBeforeWrite struct {
	store.Store
	before func()
}

func (s switchBeforeWrite) Update(ctx context.Context, apply func(store.Tx) error) error {
	s.before()
	return s.Store.Update(ctx, apply)
}

func BeforeWriteForTest(db store.Store, before func()) store.Store {
	return switchBeforeWrite{db, before}
}

// countedAttempts gives d n attempts of its current goal revision that count against the rework budget.
func countedAttempts(d domain.Dossier, n int) []domain.Attempt {
	var out []domain.Attempt
	for i := 1; i <= n; i++ {
		out = append(out, domain.Attempt{AttemptNo: i, IntentRev: d.Intent.Rev, CountsAgainstBudget: true})
	}
	return out
}

func (tx *testTx) RunLimits(context.Context) ([]domain.RunLimit, error) {
	out := make([]domain.RunLimit, 0, len(tx.limits))
	for _, k := range slices.Sorted(maps.Keys(tx.limits)) {
		out = append(out, tx.limits[k])
	}
	return out, nil
}

func (tx *testTx) SetRunLimit(ctx context.Context, scope domain.ID, limit *domain.RunLimit, ev domain.AuditRow) error {
	if limit == nil {
		delete(tx.limits, scope)
	} else {
		put(&tx.limits, scope, *limit)
	}
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) RecallContext(ctx context.Context, terms []string, cap int) (int, map[string]int, string, error) {
	rows, err := tx.Dossiers(ctx)
	if err != nil {
		return 0, nil, "", err
	}
	known, err := tx.LatestL3Journal(ctx, domain.KnownMemberID)
	if errors.Is(err, store.ErrNotFound) {
		err = nil
	}
	total := len(rows)
	if cap > 0 {
		total = min(cap, total)
	}
	return total, reference.RecallFrequencies(rows, terms, cap), known.Content, err
}

func (tx *testTx) RecallSources(ctx context.Context, terms []string) ([]store.RecallSource, error) {
	rows, err := tx.Dossiers(ctx)
	return reference.RecallSources(rows, terms), err
}

func (tx *testTx) RecallHistory(ctx context.Context, ids []domain.ID) ([]domain.AuditRow, error) {
	return tx.Audit(ctx, store.RecallHistoryFilter(ids))
}

func (tx *testTx) RecallLabel(ctx context.Context, id domain.ID) (domain.DossierState, string, error) {
	d, err := tx.Dossier(ctx, id)
	return d.State, d.Intent.Title, err
}

func (tx *testTx) RecallChanges(ctx context.Context, after time.Time, except domain.ID, files []string, limit int) ([]domain.AuditRow, error) {
	rows, err := tx.Dossiers(ctx)
	return reference.RecallChanges(rows, tx.events, after, except, files, limit), err
}

func (tx *testTx) ReferenceDecisions(_ context.Context, items, upstream, krs []domain.ID, limit int) ([]domain.Steer, error) {
	return reference.ReferenceDecisions(tx.dossiers, tx.steers, items, upstream, krs, limit), nil
}

func (tx *testTx) GoalDossiers(ctx context.Context, limit int) ([]domain.Dossier, error) {
	return tx.Dossiers(ctx)
}

func (tx *testTx) EvidenceIDs(ctx context.Context, f store.AuditFilter) ([]domain.ID, error) {
	rows, err := tx.Audit(ctx, f)
	var ids []domain.ID
	for _, row := range rows {
		ids = append(ids, row.EventID)
	}
	return ids, err
}

func (tx *testTx) LastConfirmed(_ context.Context, from, to time.Time) (domain.Dossier, error) {
	var last domain.Dossier
	for _, d := range ordered(tx.dossiers) {
		if d.State == domain.DossierConfirmed && d.ConfirmedAt != nil && !d.ConfirmedAt.Before(from) && !d.ConfirmedAt.After(to) &&
			(last.ConfirmedAt == nil || d.ConfirmedAt.After(*last.ConfirmedAt)) {
			last = d
		}
	}
	return last, nil
}

func (tx *testTx) ClosedProgress(ctx context.Context) (map[domain.ID]domain.KRProgress, error) {
	samples, err := tx.BlindSamples(ctx, "")
	items := ordered(tx.dossiers)
	checks := closedChecks(items, samples)
	out := map[domain.ID]domain.KRProgress{}
	for _, d := range items {
		if d.FoldedInto != nil {
			continue
		}
		p := out[d.KRID]
		p.Checks = checks[d.KRID]
		switch d.State {
		case domain.DossierConfirmed:
			p.ConfirmedCount++
		case domain.DossierCancelled:
			p.CancelledCount++
		}
		out[d.KRID] = p
	}
	return out, err
}

// countChecks splits the confirmed items of each Key Result by the newest blind sample that covers
// their present delivery.
func closedChecks(dossiers []domain.Dossier, samples []domain.BlindSample) map[domain.ID]domain.ClosedChecks {
	closed := make(map[domain.ID]domain.Dossier)
	for _, d := range dossiers {
		if d.State == domain.DossierConfirmed && d.FoldedInto == nil {
			closed[d.ID] = d
		}
	}
	newest := make(map[domain.ID]domain.BlindSample)
	for _, s := range samples {
		if s.Covers(closed[s.DossierID]) && s.SelectedAt.After(newest[s.DossierID].SelectedAt) {
			newest[s.DossierID] = s
		}
	}
	checks := make(map[domain.ID]domain.ClosedChecks)
	for _, d := range closed {
		n := checks[d.KRID]
		switch state := newest[d.ID].State; {
		case state == domain.BlindSampleMissedDrift:
			n.Wrong++
		case state == domain.BlindSampleReviewedClean, state == domain.BlindSampleWronglyJudged:
			n.Right++
		case len(d.RepoTargets) != 1:
			n.Impossible++
		default:
			n.NotYet++
		}
		checks[d.KRID] = n
	}
	return checks
}

func (tx *testTx) ProfileDossiers(context.Context) (map[domain.ID]domain.Dossier, error) {
	return tx.dossiers, nil
}
