package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/reference"
)

type seqIDs struct {
	prefix string
	next   int
}

func (g *seqIDs) NewID() domain.ID {
	g.next++
	if g.prefix == "" {
		return domain.ID(fmt.Sprintf("id-%04d", g.next))
	}
	return domain.ID(fmt.Sprintf("%s-%04d", g.prefix, g.next))
}

type fakeTx struct {
	store.Tx
	objectives map[domain.ID]domain.Objective
	limits     []domain.RunLimit
	beats      []domain.NodeHeartbeat
	krs        map[domain.ID]domain.KeyResult
	dossiers   map[domain.ID]domain.Dossier
	runs       map[domain.ID]domain.Run
	artifacts  map[domain.Hash]domain.Artifact
	links      []domain.ArtifactLink

	verdicts []domain.Verdict
	findings []domain.AuditFinding
	asks     map[domain.ID]domain.Ask

	repos map[domain.ID]domain.Repository
	nodes map[domain.ID]domain.Node

	pools        map[domain.ID]domain.PoolSnapshot
	claims       map[domain.ID]domain.PathClaim
	policies     map[string]domain.BudgetPolicy
	proposals    map[domain.ID]domain.Proposal
	observations []domain.Observation
	sideEffects  []domain.SideEffect
	audit        []domain.AuditRow
	probes       []domain.ProbeResult
	steers       []domain.Steer
	alerts       []domain.Alert
	triggers     []domain.WakeTrigger
	l3Journals   map[domain.ID][]domain.L3Journal
	policyPack   string // payload of the active policy pack, none when empty
}

// endsWith records the receipt of a run whose session holds tokens.
func (f *fakeTx) endsWith(run domain.Run, tokens int64) {
	raw, _ := json.Marshal(tokens)
	f.audit = append(f.audit, domain.AuditRow{Kind: domain.EventRunCompleted, EntityID: run.ID, DossierID: run.DossierID, At: *run.EndedAt,
		Detail: domain.EventDetail{ReasonCode: run.ErrorClass, Changes: []domain.FieldChange{{Field: domain.ReceiptContextField, After: raw}}}})
}

func (f *fakeTx) LatestL3Journal(_ context.Context, memberID domain.ID) (domain.L3Journal, error) {
	rows := f.l3Journals[memberID]
	if len(rows) == 0 {
		return domain.L3Journal{}, store.ErrNotFound
	}
	return rows[len(rows)-1], nil
}

func (f *fakeTx) L3Journals(_ context.Context, memberID domain.ID) ([]domain.L3Journal, error) {
	return append([]domain.L3Journal(nil), f.l3Journals[memberID]...), nil
}

func (f *fakeTx) RecentL3Journals(_ context.Context, memberID domain.ID, limit int) ([]domain.L3Journal, error) {
	rows := f.l3Journals[memberID]
	out := make([]domain.L3Journal, 0, min(len(rows), max(0, limit)))
	for i := len(rows) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, rows[i])
	}
	return out, nil
}

func (f *fakeTx) ActiveGenome(_ context.Context, track domain.GenomeTrack) (domain.GenomeVersion, error) {
	if track != domain.TrackPolicyPack || f.policyPack == "" {
		return domain.GenomeVersion{}, store.ErrNotFound
	}
	return domain.GenomeVersion{Track: track, PayloadJSON: f.policyPack}, nil
}

func newFakeTx() *fakeTx {
	return &fakeTx{
		objectives: make(map[domain.ID]domain.Objective),
		krs:        make(map[domain.ID]domain.KeyResult),
		dossiers:   make(map[domain.ID]domain.Dossier),
		runs:       make(map[domain.ID]domain.Run),
		artifacts:  make(map[domain.Hash]domain.Artifact),
		asks:       make(map[domain.ID]domain.Ask),
		repos:      make(map[domain.ID]domain.Repository),
		nodes:      make(map[domain.ID]domain.Node),

		pools:     make(map[domain.ID]domain.PoolSnapshot),
		claims:    make(map[domain.ID]domain.PathClaim),
		policies:  make(map[string]domain.BudgetPolicy),
		proposals: make(map[domain.ID]domain.Proposal),
	}
}

func (f *fakeTx) recordEvent(e domain.AuditRow) error {
	if e.EventID == "" || e.Kind == "" || e.EntityKind == "" || e.EntityID == "" || e.Actor.ID == "" {
		return fmt.Errorf("incomplete audit row: %w", store.ErrConflict)
	}
	f.audit = append(f.audit, e)

	return nil
}

func (f *fakeTx) Objectives(_ context.Context) ([]domain.Objective, error) {
	out := make([]domain.Objective, 0, len(f.objectives))
	for _, o := range f.objectives {
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b domain.Objective) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) KeyResult(_ context.Context, id domain.ID) (domain.KeyResult, error) {
	kr, ok := f.krs[id]
	if !ok {
		return domain.KeyResult{}, store.ErrNotFound
	}
	return kr, nil
}

func (f *fakeTx) RunLimits(context.Context) ([]domain.RunLimit, error) { return f.limits, nil }

func (f *fakeTx) KeyResults(_ context.Context) ([]domain.KeyResult, error) {
	out := make([]domain.KeyResult, 0, len(f.krs))
	for _, kr := range f.krs {
		out = append(out, kr)
	}
	slices.SortFunc(out, func(a, b domain.KeyResult) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) Dossier(_ context.Context, id domain.ID) (domain.Dossier, error) {
	d, ok := f.dossiers[id]
	if !ok {
		return domain.Dossier{}, store.ErrNotFound
	}
	return d, nil
}

func (f *fakeTx) Dossiers(_ context.Context) ([]domain.Dossier, error) {
	out := make([]domain.Dossier, 0, len(f.dossiers))
	for _, d := range f.dossiers {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b domain.Dossier) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) Run(_ context.Context, id domain.ID) (domain.Run, error) {
	r, ok := f.runs[id]
	if !ok {
		return domain.Run{}, store.ErrNotFound
	}
	return r.Classified(), nil
}

func (f *fakeTx) Runs(_ context.Context, dossierID *domain.ID) ([]domain.Run, error) {
	out := make([]domain.Run, 0, len(f.runs))
	for _, r := range f.runs {
		if dossierID != nil && (r.DossierID == nil || *r.DossierID != *dossierID) {
			continue
		}
		out = append(out, r.Classified())
	}
	slices.SortFunc(out, func(a, b domain.Run) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) ActiveRuns(_ context.Context) ([]domain.Run, error) {
	out := make([]domain.Run, 0, len(f.runs))
	for _, r := range f.runs {
		if r.EndedAt != nil {
			continue
		}
		out = append(out, r.Classified())
	}
	slices.SortFunc(out, func(a, b domain.Run) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) RecentResourceRuns(_ context.Context, repo domain.ID, role domain.RunRole) ([]domain.Run, error) {
	var runs []domain.Run
	for _, run := range f.runs {
		if run.MemoryRepo == repo && run.Role == role && run.EndedAt != nil && run.LeaseEpoch > 0 {
			runs = append(runs, run.Classified())
		}
	}
	slices.SortFunc(runs, func(a, b domain.Run) int {
		if order := b.EndedAt.Compare(*a.EndedAt); order != 0 {
			return order
		}
		return strings.Compare(string(b.ID), string(a.ID))
	})
	return runs[:min(16, len(runs))], nil
}

func (f *fakeTx) ActiveDossiers(_ context.Context) ([]domain.Dossier, error) {
	out := make([]domain.Dossier, 0, len(f.dossiers))
	for _, d := range f.dossiers {
		if domain.TerminalState(d.State) {
			continue
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b domain.Dossier) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) Artifact(_ context.Context, h domain.Hash) (domain.Artifact, error) {
	a, ok := f.artifacts[h]
	if !ok {
		return domain.Artifact{}, store.ErrNotFound
	}
	return a, nil
}

func (f *fakeTx) Proposal(_ context.Context, id domain.ID) (domain.Proposal, error) {
	p, ok := f.proposals[id]
	if !ok {
		return domain.Proposal{}, store.ErrNotFound
	}
	return p, nil
}

func (f *fakeTx) ArtifactLinks(_ context.Context, dossierID domain.ID) ([]domain.ArtifactLink, error) {
	var out []domain.ArtifactLink
	for _, l := range f.links {
		if l.DossierID == dossierID {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeTx) Verdicts(_ context.Context, dossierID domain.ID) ([]domain.Verdict, error) {
	var out []domain.Verdict
	for _, v := range f.verdicts {
		if v.DossierID == dossierID {
			out = append(out, v)
		}
	}
	return out, nil
}

func (f *fakeTx) AuditFindings(_ context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error) {
	return slices.DeleteFunc(slices.Clone(f.findings), func(a domain.AuditFinding) bool { return dossierID != nil && a.DossierID != *dossierID }), nil
}

func (f *fakeTx) Asks(_ context.Context, dossierID *domain.ID) ([]domain.Ask, error) {
	var out []domain.Ask
	for _, a := range f.asks {
		if dossierID != nil && !slices.Contains(a.DossierIDs, *dossierID) {
			continue
		}
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b domain.Ask) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) Repository(_ context.Context, id domain.ID) (domain.Repository, error) {
	r, ok := f.repos[id]
	if !ok {
		return domain.Repository{}, store.ErrNotFound
	}
	return r, nil
}

func (f *fakeTx) Observations(_ context.Context, repo *domain.ID) ([]domain.Observation, error) {
	if repo == nil {
		return slices.Clone(f.observations), nil
	}
	out := make([]domain.Observation, 0, len(f.observations))
	for _, row := range f.observations {
		if row.RepoID == *repo {
			out = append(out, row)
		}
	}
	return out, nil
}
func (f *fakeTx) Audit(_ context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	if len(filter.DossierIDs) > 0 {
		return slices.DeleteFunc(slices.Clone(f.audit), func(row domain.AuditRow) bool {
			return row.DossierID == nil || !slices.Contains(filter.DossierIDs, *row.DossierID) ||
				(len(filter.Kinds) > 0 && !slices.Contains(filter.Kinds, row.Kind))
		}), nil
	}
	if filter.DossierID == nil {
		return slices.DeleteFunc(slices.Clone(f.audit), func(row domain.AuditRow) bool {
			return len(filter.Kinds) > 0 && !slices.Contains(filter.Kinds, row.Kind)
		}), nil
	}
	var out []domain.AuditRow
	for _, row := range f.audit {
		if row.DossierID == nil || *row.DossierID == *filter.DossierID {
			out = append(out, row)
		}
	}
	return out, nil
}

func (f *fakeTx) ProbeResults(_ context.Context, _ domain.ID) ([]domain.ProbeResult, error) {
	return slices.Clone(f.probes), nil
}
func (f *fakeTx) Tokens(context.Context, *domain.ID) ([]domain.PrincipalToken, error) {
	return nil, nil
}
func (f *fakeTx) AllSteers(context.Context) ([]domain.Steer, error) {
	return slices.Clone(f.steers), nil
}
func (f *fakeTx) Alerts(_ context.Context, state *domain.AlertState) ([]domain.Alert, error) {
	var out []domain.Alert
	for _, a := range f.alerts {
		if state == nil || a.State == *state {
			out = append(out, a)
		}
	}
	return out, nil
}
func (f *fakeTx) Steers(_ context.Context, dossierID domain.ID) ([]domain.Steer, error) {
	var out []domain.Steer
	for _, s := range f.steers {
		if s.DossierID == dossierID {
			out = append(out, s)
		}
	}
	return out, nil
}
func (f *fakeTx) PendingLiveMessages(_ context.Context, dossierID domain.ID) ([]domain.Steer, error) {
	var out []domain.Steer
	for _, s := range f.steers {
		if s.DossierID == dossierID && s.Live && s.DeliveredAt == nil {
			out = append(out, s)
		}
	}
	return out, nil
}
func (f *fakeTx) MarkLiveMessagesDelivered(_ context.Context, ids []domain.ID, at time.Time) error {
	for i := range f.steers {
		if slices.Contains(ids, f.steers[i].ID) && f.steers[i].DeliveredAt == nil {
			when := at
			f.steers[i].DeliveredAt = &when
		}
	}
	return nil
}
func (f *fakeTx) Node(_ context.Context, id domain.ID) (domain.Node, error) {
	n, ok := f.nodes[id]
	if !ok {
		return domain.Node{}, store.ErrNotFound
	}
	return n, nil
}

func (f *fakeTx) Pool(_ context.Context, id domain.ID) (domain.PoolSnapshot, error) {
	p, ok := f.pools[id]
	if !ok {
		return domain.PoolSnapshot{}, store.ErrNotFound
	}
	return p, nil
}

func (f *fakeTx) Pools(_ context.Context, nodeID *domain.ID) ([]domain.PoolSnapshot, error) {
	out := make([]domain.PoolSnapshot, 0, len(f.pools))
	for _, p := range f.pools {
		if nodeID != nil && p.NodeID != *nodeID {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b domain.PoolSnapshot) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) PathClaims(_ context.Context, repoID *domain.ID) ([]domain.PathClaim, error) {
	out := make([]domain.PathClaim, 0, len(f.claims))
	for _, c := range f.claims {
		if repoID != nil && c.RepoID != *repoID {
			continue
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b domain.PathClaim) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) ActivePathClaims(ctx context.Context) ([]domain.PathClaim, error) {
	rows, err := f.PathClaims(ctx, nil)
	return slices.DeleteFunc(rows, func(c domain.PathClaim) bool { return c.ReleasedAt != nil }), err
}

func (f *fakeTx) DossierPathClaims(ctx context.Context, id domain.ID) ([]domain.PathClaim, error) {
	rows, err := f.PathClaims(ctx, nil)
	return slices.DeleteFunc(rows, func(c domain.PathClaim) bool { return c.DossierID != id }), err
}

func (f *fakeTx) SideEffects(_ context.Context, _ store.SideEffectFilter) ([]domain.SideEffect, error) {
	return slices.Clone(f.sideEffects), nil
}
func (f *fakeTx) NodeHeartbeats(context.Context) ([]domain.NodeHeartbeat, error) { return f.beats, nil }
func (f *fakeTx) Nodes(_ context.Context) ([]domain.Node, error) {
	out := make([]domain.Node, 0, len(f.nodes))
	for _, n := range f.nodes {
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b domain.Node) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (f *fakeTx) SideEffect(_ context.Context, _ domain.Hash) (domain.SideEffect, error) {
	return domain.SideEffect{}, store.ErrNotFound
}
func (f *fakeTx) BudgetPolicies(_ context.Context) ([]domain.BudgetPolicy, error) {
	out := make([]domain.BudgetPolicy, 0, len(f.policies))
	for _, p := range f.policies {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b domain.BudgetPolicy) int { return strings.Compare(a.Scope, b.Scope) })
	return out, nil
}

// Write methods.
func (f *fakeTx) InsertRun(_ context.Context, r domain.Run, e domain.AuditRow) error {
	if _, exists := f.runs[r.ID]; exists {
		return store.ErrConflict
	}
	if e.EntityKind != domain.EntityRun || e.EntityID != r.ID {
		return store.ErrConflict
	}
	// Mirror 0005_fleet_execution.sql CHECK constraints.
	if (r.Role == domain.RunVerifier || r.Role == domain.RunMerge) && r.Model != nil {
		return fmt.Errorf("verifier/merge run must have nil model: %w", store.ErrConflict)
	}
	if r.LeaseEpoch == 0 && r.NodeID != "" {
		return fmt.Errorf("epoch 0 requires empty node_id: %w", store.ErrConflict)
	}
	if r.LeaseExpiresAt != nil && r.LeaseEpoch == 0 {
		return fmt.Errorf("lease_expires_at requires positive epoch: %w", store.ErrConflict)
	}
	f.runs[r.ID] = r
	return f.recordEvent(e)
}

func (f *fakeTx) UpdateRun(_ context.Context, expectedEpoch int64, r domain.Run, e domain.AuditRow) error {
	cur, ok := f.runs[r.ID]
	if !ok || cur.LeaseEpoch != expectedEpoch || r.LeaseEpoch < expectedEpoch {
		return store.ErrConflict
	}
	if e.EntityKind != domain.EntityRun || e.EntityID != r.ID {
		return store.ErrConflict
	}
	f.runs[r.ID] = r
	return f.recordEvent(e)
}

func (f *fakeTx) AppendEvent(_ context.Context, e domain.AuditRow) error {
	return f.recordEvent(e)
}
func (f *fakeTx) InsertPathClaim(_ context.Context, c domain.PathClaim, e domain.AuditRow) error {
	if _, exists := f.claims[c.ID]; exists {
		return store.ErrConflict
	}
	if e.EntityKind != domain.EntityPathClaim || e.EntityID != c.ID {
		return store.ErrConflict
	}
	f.claims[c.ID] = c
	return f.recordEvent(e)
}
func (f *fakeTx) ReleasePathClaim(_ context.Context, id domain.ID, releasedAt time.Time, e domain.AuditRow) error {
	c, ok := f.claims[id]
	if !ok || c.ReleasedAt != nil {
		return store.ErrConflict
	}
	if e.EntityKind != domain.EntityPathClaim || e.EntityID != id {
		return store.ErrConflict
	}
	c.ReleasedAt = &releasedAt
	f.claims[id] = c
	return f.recordEvent(e)
}
func intReading(v int) domain.Reading[int] {
	return domain.Reading[int]{Value: &v}
}

func unavailIntReading(reason string) domain.Reading[int] {
	return domain.Reading[int]{Unavailable: reason}
}

// addMeasuredRun seeds a completed, measured run so GateCost/BudgetBreaker see it as spend.
func addMeasuredRun(tx *fakeTx, now time.Time, id domain.ID, dossierID *domain.ID, role domain.RunRole, cost float64) {
	basis := domain.BasisMeasured
	ended := now.Add(-time.Minute)
	out := domain.RunSucceeded
	tx.runs[id] = domain.Run{
		ID: id, DossierID: dossierID, Role: role, Runtime: "codex",
		NodeID: "node-1", LeaseEpoch: 1, RouterStateVer: RouterStateVer,
		PolicyPackVer: PolicyPackVer, IntentRev: 1, ReservedCost: cost,
		Cost: &cost, CostBasis: &basis, QueuedAt: now.Add(-2 * time.Minute),
		LeasedAt: new(now.Add(-2 * time.Minute)), EndedAt: &ended, Outcome: &out,
	}
}

func boolPtr(v bool) *bool { return &v }

func tierPtr(t domain.ModelTier) *domain.ModelTier { return &t }

func complexityPtr(c domain.ComplexityTier) *domain.ComplexityTier { return &c }

func hashHex(seed string) domain.Hash {
	// Deterministic valid 64-hex hash for fixtures.
	return domain.SideEffectOpID(domain.ID(seed), 1, domain.ActionPush, seed)
}

// smallDelivery stores d as delivered with a change small enough to need no reviewer, proven by a fail_on_base check.
func (tx *fakeTx) smallDelivery(d domain.Dossier, now time.Time) domain.Dossier {
	tier := domain.ComplexityS
	d.ComplexityTier, d.State = &tier, domain.DossierDelivered
	d.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("delivery"), IntentRev: d.Intent.Rev, DeliveredAt: now}
	var checkID domain.ID
	d.Intent.Acceptance = append([]domain.Check(nil), d.Intent.Acceptance...)
	for i := range d.Intent.Acceptance {
		if d.Intent.Acceptance[i].Required && d.Intent.Acceptance[i].Kind == domain.CheckProbe {
			d.Intent.Acceptance[i].FailOnBase = true
			checkID = d.Intent.Acceptance[i].ID
			break
		}
	}
	if checkID == "" {
		checkID = "chk-fob"
		d.Intent.Acceptance = append(d.Intent.Acceptance, domain.Check{ID: checkID, Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true})
	}
	tx.dossiers[d.ID] = d
	probeID := domain.ID("probe-" + string(d.ID))
	tx.probes = append(tx.probes, domain.ProbeResult{
		ID: probeID, DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: d.Delivery.ArtifactSHA256,
		CheckID: checkID, RunID: "verify-1", Result: domain.VerificationPass, RecordedAt: now,
	})
	tx.audit = append(tx.audit,
		domain.AuditRow{Kind: domain.EventRunCompleted, DossierID: &d.ID, Detail: domain.EventDetail{
			ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256},
			Changes:        []domain.FieldChange{{Field: FileStatsField, After: []byte(`[{"path":"a.go","added":1}]`)}},
		}},
		domain.AuditRow{Kind: domain.EventProbeRecorded, EntityID: probeID, DossierID: &d.ID},
	)
	return d
}

func seedBasicFixture(now time.Time) (*fakeTx, domain.Dossier, domain.Node, domain.PoolSnapshot) {
	tx := newFakeTx()
	human := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	tx.objectives["obj-1"] = domain.Objective{ID: "obj-1", Title: "Ship M1", Priority: 1, CreatedBy: human, CreatedAt: now}
	tx.krs["kr-1"] = domain.KeyResult{ID: "kr-1", ObjectiveID: "obj-1", Title: "Fleet execution", CreatedBy: human, CreatedAt: now}
	tx.policies["team"] = domain.BudgetPolicy{
		Scope:       "team",
		DailyCapUSD: 100.0,
		UpdatedBy:   human,
		UpdatedAt:   now,
	}
	dossier := domain.Dossier{
		ID:    "dos-1",
		KRID:  "kr-1",
		Owner: "alice",
		Rev:   1,
		Intent: domain.Intent{
			IntentDraft: domain.IntentDraft{
				Goal: "Implement fast-path scheduler",
				Acceptance: []domain.Check{
					{ID: "chk-1", Kind: domain.CheckProbe, Spec: "go test ./internal/dispatch", Required: true},
				},
			},
			Rev:    1,
			SHA256: hashHex("intent-1"),
		},
		RepoTargets:   []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/dispatch"}}},
		State:         domain.DossierOpen,
		WaitingOn:     domain.WaitNone,
		PolicyPackVer: PolicyPackVer,
		CreatedBy:     human,
		CreatedAt:     now,
		LastEventAt:   now,
	}
	tx.dossiers[dossier.ID] = dossier

	node := domain.Node{
		ID:           "node-1",
		Rev:          1,
		Owner:        "alice",
		TokenHash:    hashHex("node-1-token"),
		AcceptFrom:   []domain.ID{"alice"},
		Repos:        []domain.ID{"repo-1"},
		Runtimes:     []string{"codex", "claude"},
		Capabilities: []string{"linux", "go"},
		QuotaSharing: domain.QuotaOwnOnly,
		RegisteredAt: now,
	}
	tx.nodes[node.ID] = node

	pool := domain.PoolSnapshot{
		ID:      "pool-a",
		NodeID:  "node-1",
		Runtime: "codex",
		Models:  []string{"codex-low", "codex-mid", "codex-high", "codex-strong"},
		ModelCapabilities: []domain.ModelCapability{
			{Name: "codex-low", Tier: domain.TierLow}, {Name: "codex-mid", Tier: domain.TierMid},
			{Name: "codex-high", Tier: domain.TierHigh}, {Name: "codex-strong", Tier: domain.TierStrong},
		},
		AllowedRepos:   []domain.ID{"repo-1"},
		Circuit:        domain.CircuitClosed,
		RemainingUnits: intReading(10),
		LastProbeAt:    &now,
		ProbeOK:        boolPtr(true),
		UpdatedAt:      now,
	}
	tx.pools[pool.ID] = pool

	return tx, dossier, node, pool
}

func (f *fakeTx) WakeTriggers(_ context.Context, shardKey string, pendingOnly bool) ([]domain.WakeTrigger, error) {
	var out []domain.WakeTrigger
	for _, t := range f.triggers {
		if t.ShardKey == shardKey && (!pendingOnly || t.ConsumedByRunID == nil) {
			out = append(out, t)
		}
	}
	return out, nil
}

// enqueueRouted queues a run and fills in the arm it gets when every node has room.
func enqueueRouted(t *testing.T, s Scheduler, tx *fakeTx, req EnqueueRequest) (EnqueueResult, error) {
	t.Helper()
	res, err := s.Enqueue(t.Context(), tx, req)
	if err != nil || !res.Queued || isDeterministicRole(res.Run.Role) {
		return res, err
	}
	run := *res.Run
	d := tx.dossiers[*run.DossierID]
	runs, _ := tx.Runs(t.Context(), &d.ID)
	tiers, err := readTierFacts(t.Context(), tx, &d, run, runs)
	if err != nil {
		return res, err
	}
	pools := req.Pools
	if pools == nil {
		pools, _ = tx.Pools(t.Context(), nil)
	}
	nodes, _ := tx.Nodes(t.Context())
	active, _ := tx.ActiveRuns(t.Context())
	arms := filterArms(nodes, pools, &d, run.Role, tiers, "", countInFlight(active), run.QueuedAt, nil, nil).survivors
	var author domain.PoolSnapshot
	if run.Role == domain.RunReviewer || run.Role == domain.RunAuditor {
		author, err = genome.AuthorPool(t.Context(), tx, d, run.Role)
		if err != nil {
			return res, err
		}
	}
	ranked, err := s.(*scheduler).routeRun(t.Context(), tx, d, run, author, tx.runs[run.ResumeRunID], arms)
	if err != nil {
		return res, err
	}
	arm := ranked[0]
	run.PoolID, run.Runtime, run.Model, run.Effort = arm.pool.ID, arm.pool.Runtime, arm.model, arm.effort
	run.ModelTier = new(string(arm.tier))
	run.ReviewerIndependence = ""
	if domain.PoolVendor(author) != "" {
		run.ReviewerIndependence = domain.ReviewerSessionOnly
		if arm.otherVendor {
			run.ReviewerIndependence = domain.ReviewerCrossVendor
		}
	}
	res.Run = &run
	return res, nil
}

func (f *fakeTx) RecallContext(ctx context.Context, terms []string, cap int) (int, map[string]int, string, error) {
	rows, err := f.Dossiers(ctx)
	if err != nil {
		return 0, nil, "", err
	}
	known, err := f.LatestL3Journal(ctx, domain.KnownMemberID)
	if errors.Is(err, store.ErrNotFound) {
		err = nil
	}
	total := len(rows)
	if cap > 0 {
		total = min(cap, total)
	}
	return total, reference.RecallFrequencies(rows, terms, cap), known.Content, err
}

func (f *fakeTx) RecallSources(ctx context.Context, terms []string) ([]store.RecallSource, error) {
	rows, err := f.Dossiers(ctx)
	return reference.RecallSources(rows, terms), err
}

func (f *fakeTx) RecallHistory(ctx context.Context, ids []domain.ID) ([]domain.AuditRow, error) {
	return f.Audit(ctx, store.RecallHistoryFilter(ids))
}

func (f *fakeTx) RecallLabel(ctx context.Context, id domain.ID) (domain.DossierState, string, error) {
	d, err := f.Dossier(ctx, id)
	return d.State, d.Intent.Title, err
}

func (f *fakeTx) RecallChanges(ctx context.Context, after time.Time, except domain.ID, files []string, limit int) ([]domain.AuditRow, error) {
	rows, err := f.Dossiers(ctx)
	return reference.RecallChanges(rows, f.audit, after, except, files, limit), err
}

func (f *fakeTx) ReferenceDecisions(_ context.Context, items, upstream, krs []domain.ID, limit int) ([]domain.Steer, error) {
	return reference.ReferenceDecisions(f.dossiers, f.steers, items, upstream, krs, limit), nil
}
