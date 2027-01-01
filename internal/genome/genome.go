// Package genome manages the versioned dual-track harness genome (router_state and policy_pack),
// deterministic Thompson-sampling contextual bandit routing and online updates, the minimum-weight
// ladder and <=15 global-rule one-in-one-out cap, 7-day comparisons, automatic and manual
// rollback, the 2-week shadow cold-start guard, and code-enforced forbidden-zone protection
// (SPEC §4.3, §6.1, §6.7–§6.11, §15).
package genome

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// Genome routing, ladder, comparison, rollback, and cold-start defaults (SPEC §4.3, §6.7–§6.11, Appendix A).
const (
	DefaultExplorationShare  = 0.05
	MinExplorationShare      = 0.05
	MaxExplorationShare      = 0.10
	CapabilityHalfLife       = 14 * 24 * time.Hour
	MinRunsForAutoRouting    = 30
	RouterStepCapPerHour     = 0.10
	RouterRollbackMultiplier = 2.0
	RouterRollbackWindow     = 7 * 24 * time.Hour
	RouterRollbackMinSamples = 10
	MaxGlobalRules           = 15
	MaxComparingChanges      = 2
	RuleCompareWindow        = 7 * 24 * time.Hour
	RuleExpiryAfter          = 30 * 24 * time.Hour
	ShadowColdStartWindow    = 14 * 24 * time.Hour
	capabilityHalfLifeDays   = float64(CapabilityHalfLife / (24 * time.Hour))
)

var (
	// ErrForbiddenZone means an automated actor attempted to alter a §6.10 human-only parameter.
	ErrForbiddenZone = errors.New("forbidden zone modification rejected")
	// ErrRuleCapExceeded means adding a global rule would exceed 15 for one reader without one-in-one-out replacement (SPEC §6.9).
	ErrRuleCapExceeded = errors.New("cap of 15 rules for each reader exceeded without replacement")
	// ErrComparingCapExceeded means starting another comparison would exceed 2 concurrent comparisons.
	ErrComparingCapExceeded = errors.New("at most 2 changes may be compared at once")
	// ErrColdStartActive means auto-promotion is blocked during the 2-week shadow cold-start window (SPEC §6.11).
	ErrColdStartActive = errors.New("shadow cold-start window active")
)

// ArmCandidate is one hard-filter-surviving (node, pool, runtime, model, effort, tier) arm
// passed from dispatch (SPEC §4.3, evaluation requirement 3).
type ArmCandidate struct {
	NodeID  domain.ID
	PoolID  domain.ID
	Runtime string
	Vendor  string
	Model   string
	Effort  string
	Tier    domain.ModelTier
}

// ScoreRequest supplies deterministic bandit context for arm ranking (SPEC §1.3 K2, §4.3).
type ScoreRequest struct {
	Dossier       domain.Dossier
	Role          domain.RunRole
	RunID         domain.ID // Seeds the draw, so every node that asks for the run sees the same one.
	WorkerRuntime string    // Non-empty for reviewer/auditor cross-vendor preference.
	WorkerVendor  string    // Optional declared vendor of the author's pool; empty defaults to WorkerRuntime.
	Candidates    []ArmCandidate
	Now           time.Time
}

// ScoredArm pairs a candidate arm with its deterministic bandit score and provenance (SPEC §4.3).
type ScoredArm struct {
	Candidate  ArmCandidate
	Score      float64
	Explored   bool
	StaticUsed bool
	RouterVer  string
}

// BriefContext is the resolved policy_pack content injected into a deterministic run brief (SPEC §4.1, §6.1, §6.9).
type BriefContext struct {
	PolicyPackVer   string
	Role            domain.RunRole
	Omitted         int // rules and anti-patterns that ForItem left out for their size
	Template        string
	AntiPatterns    []domain.AntiPattern
	GlobalRules     []domain.GlobalRule
	Lenses          []domain.Lens
	Autonomy        domain.AutonomyPolicy
	VerifierScripts []domain.VerifierScript
}

// Router is the narrow read-only genome seam consumed by dispatch for bandit scoring and brief rendering (SPEC §4.1, §4.3, §6.1).
type Router interface {
	// ScoreArms scores surviving arms using deterministic hash-seeded Thompson sampling over decayed Beta posteriors,
	// falling back to policy_pack static defaults when bucket runs < min_runs_for_auto_routing (SPEC §4.3).
	ScoreArms(ctx context.Context, r store.Reader, req ScoreRequest) ([]ScoredArm, error)
	// BriefContext resolves templates, tag-matched anti-patterns, active global rules, lenses, and verifier scripts
	// for a pinned policy_pack version (SPEC §4.1, §6.1, §6.9).
	BriefContext(ctx context.Context, r store.Reader, policyPackVer string, role domain.RunRole, tags []string) (BriefContext, error)
}

// RouterUpdateInput feeds one completed run outcome into the fast-track contextual bandit (SPEC §4.3, §6.7).
type RouterUpdateInput struct {
	Run            domain.Run
	Dossier        domain.Dossier
	FirstPassOK    bool
	NormalizedCost float64
	Now            time.Time
}

// PromotePolicyRequest carries a candidate slow-track change and its ladder/human-approval metadata (SPEC §6.7, §6.9–§6.10).
type PromotePolicyRequest struct {
	ProposalID        *domain.ID
	Layer             domain.EvolutionLayer
	LadderRung        domain.LadderRung
	SkipJustification string
	ReasonCode        string
	Diff              domain.PolicyDiff
	ReplaceRuleID     *domain.ID
	DeletesRuleID     *domain.ID
	Relay             *domain.MessageRelay // the person behind the change, verified by the kernel
	Correction        bool                 // a person states a new rule
}

// RollbackRequest rolls back either genome track to ToVersion or to its parent version when ToVersion is nil (SPEC §6.8).
type RollbackRequest struct {
	Track     domain.GenomeTrack
	ToVersion *int64
	Reason    string
}

// Manager owns dual-track genome persistence, validation, bandit updates, comparisons, and rollbacks (SPEC §6.1, §6.7–§6.11).
type Manager interface {
	Router
	// EnsureSeeded initializes v1 router_state and policy_pack versions if the lineage is empty (SPEC §6.1).
	EnsureSeeded(ctx context.Context, tx store.Tx, now time.Time) error
	// Active returns the currently active genome version for track (SPEC §6.1).
	Active(ctx context.Context, r store.Reader, track domain.GenomeTrack) (domain.GenomeVersion, error)
	// ValidateForbiddenZone enforces SPEC §6.10 in code, rejecting automated edits to protected targets.
	ValidateForbiddenZone(actor domain.Principal, diff domain.PolicyDiff) error
	// ValidatePolicyDiff checks forbidden-zone rules, minimum-weight ladder skip justifications, and <=15 global rules one-in-one-out (SPEC §6.9–§6.10).
	ValidatePolicyDiff(current domain.PolicyPackPayload, actor domain.Principal, req PromotePolicyRequest) (domain.PolicyPackPayload, error)
	// UpdateRouterState updates router_state posteriors within authorized bounds (14d decay, <=10%/hr step cap, [5%,10%] exploration);
	// auto-apply is withheld during the 2-week shadow cold start (SPEC §4.3, §6.7, §6.11).
	UpdateRouterState(ctx context.Context, tx store.Tx, in RouterUpdateInput) (domain.GenomeVersion, bool, error)
	// CheckRouterRegression auto-rolls back router_state to its last good version when rolling 7d (n>=10)
	// escaped-defect or first-pass failure rate exceeds >2x baseline (SPEC §6.8).
	CheckRouterRegression(ctx context.Context, tx store.Tx, now time.Time) (*domain.GenomeVersion, error)
	// PromotePolicyPack enforces authority, forbidden zone, and ladder rules, then writes a new active version (SPEC §6.7–§6.10).
	PromotePolicyPack(ctx context.Context, tx store.Tx, actor domain.Principal, req PromotePolicyRequest, now time.Time) (domain.GenomeVersion, error)
	// Rollback executes a human one-click rollback on either track while preserving monotonic lineage (SPEC §6.8).
	Rollback(ctx context.Context, tx store.Tx, actor domain.Principal, req RollbackRequest, now time.Time) (domain.GenomeVersion, error)
	// IsColdStart reports whether the 2-week shadow cold-start window is still in effect (SPEC §6.11).
	IsColdStart(ctx context.Context, r store.Reader, now time.Time) (bool, *time.Time, error)
	// StaleRules returns active global rules unmatched for >=30 days for deletion proposals (SPEC §6.9).
	StaleRules(ctx context.Context, r store.Reader, now time.Time) ([]domain.GlobalRule, error)
}

var kernelPrincipal = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}

type manager struct {
	ids domain.IDGenerator
}

// New constructs the deterministic dual-track genome manager (SPEC §1.3 K2, §6.1).
func New(ids domain.IDGenerator) Manager {
	return &manager{ids: ids}
}

func (m *manager) EnsureSeeded(ctx context.Context, tx store.Tx, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.ids == nil {
		return errors.New("genome ID generator is not configured")
	}
	at := domain.UTC(now)
	if err := m.seedTrack(ctx, tx, domain.TrackRouterState, defaultRouterStatePayload(), domain.EventRouterUpdated, at); err != nil {
		return err
	}
	return m.seedTrack(ctx, tx, domain.TrackPolicyPack, defaultPolicyPackPayload(), domain.EventPolicyPromoted, at)
}

func (m *manager) seedTrack(ctx context.Context, tx store.Tx, track domain.GenomeTrack, payload any, eventKind domain.EventKind, at time.Time) error {
	if _, err := tx.ActiveGenome(ctx, track); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("read active %s: %w", track, err)
	}
	versions, err := tx.GenomeVersions(ctx, track)
	if err != nil {
		return fmt.Errorf("list %s versions: %w", track, err)
	}
	if len(versions) > 0 {
		return nil
	}
	payloadJSON, err := marshalJSON(payload)
	if err != nil {
		return fmt.Errorf("encode seed %s: %w", track, err)
	}
	_, err = m.appendVersion(ctx, tx, versions, domain.GenomeVersion{
		Track:       track,
		CreatedBy:   kernelPrincipal,
		Active:      true,
		DiffJSON:    "{}",
		PayloadJSON: payloadJSON,
		CreatedAt:   at,
	}, domain.AuditRow{Kind: eventKind, Detail: domain.EventDetail{ReasonCode: "seed"}})
	return err
}

// appendVersion uses the track's history from the same transaction, including inactive observations.
func (m *manager) appendVersion(ctx context.Context, tx store.Tx, history []domain.GenomeVersion, v domain.GenomeVersion, event domain.AuditRow) (domain.GenomeVersion, error) {
	for _, prior := range history {
		v.Version = max(v.Version, prior.Version)
	}
	v.Version++
	v.Label = versionLabel(v.Track, v.Version)
	v.SHA256 = domain.SHA256Hex([]byte(v.PayloadJSON))
	event.EventID = m.ids.NewID()
	event.EntityKind = domain.EntityGenome
	event.EntityID = domain.ID(v.Label)
	event.Actor = v.CreatedBy
	event.At = v.CreatedAt
	if err := tx.InsertGenomeVersion(ctx, v, event); err != nil {
		return domain.GenomeVersion{}, err
	}
	return v, nil
}

func (m *manager) Active(ctx context.Context, r store.Reader, track domain.GenomeTrack) (domain.GenomeVersion, error) {
	if err := ctx.Err(); err != nil {
		return domain.GenomeVersion{}, err
	}
	if !validTrack(track) {
		return domain.GenomeVersion{}, fmt.Errorf("unsupported genome track %q", track)
	}
	return r.ActiveGenome(ctx, track)
}

func (m *manager) Rollback(ctx context.Context, tx store.Tx, actor domain.Principal, req RollbackRequest, now time.Time) (domain.GenomeVersion, error) {
	if err := ctx.Err(); err != nil {
		return domain.GenomeVersion{}, err
	}
	if m.ids == nil {
		return domain.GenomeVersion{}, errors.New("genome ID generator is not configured")
	}
	if actor.Kind != domain.PrincipalHuman || strings.TrimSpace(string(actor.ID)) == "" {
		return domain.GenomeVersion{}, errors.New("manual genome rollback requires human authority")
	}
	if !validTrack(req.Track) {
		return domain.GenomeVersion{}, fmt.Errorf("unsupported genome track %q", req.Track)
	}
	active, err := tx.ActiveGenome(ctx, req.Track)
	if err != nil {
		return domain.GenomeVersion{}, fmt.Errorf("read active %s: %w", req.Track, err)
	}

	var targetVer int64
	if req.ToVersion != nil {
		if *req.ToVersion <= 0 {
			return domain.GenomeVersion{}, fmt.Errorf("invalid rollback target version %d", *req.ToVersion)
		}
		if *req.ToVersion == active.Version {
			return domain.GenomeVersion{}, fmt.Errorf("version %d is already active", active.Version)
		}
		targetVer = *req.ToVersion
	} else {
		if active.ParentVer == nil {
			return domain.GenomeVersion{}, fmt.Errorf("active %s version %d has no parent to roll back to", req.Track, active.Version)
		}
		targetVer = *active.ParentVer
	}

	target, err := tx.GenomeVersion(ctx, req.Track, targetVer)
	if err != nil {
		return domain.GenomeVersion{}, fmt.Errorf("read rollback target %s v%d: %w", req.Track, targetVer, err)
	}
	versions, err := tx.GenomeVersions(ctx, req.Track)
	if err != nil {
		return domain.GenomeVersion{}, fmt.Errorf("list %s versions: %w", req.Track, err)
	}

	payload := target.PayloadJSON
	if req.Track == domain.TrackPolicyPack {
		proposals, err := tx.Proposals(ctx, nil)
		if err != nil {
			return domain.GenomeVersion{}, err
		}
		if payload, err = keepPersonPolicy(active, target, proposals); err != nil {
			return domain.GenomeVersion{}, err
		}
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "manual_rollback"
	}
	diffJSON, err := marshalJSON(map[string]any{
		"from_ver":    active.Version,
		"rollback_to": target.Version,
		"reason":      reason,
	})
	if err != nil {
		return domain.GenomeVersion{}, fmt.Errorf("encode rollback diff: %w", err)
	}

	eventKind := domain.EventPolicyRolledBack
	if req.Track == domain.TrackRouterState {
		eventKind = domain.EventRouterRolledBack
	}
	return m.appendVersion(ctx, tx, versions, domain.GenomeVersion{
		Track:          req.Track,
		ParentVer:      &active.Version,
		CreatedBy:      actor,
		Layer:          active.Layer,
		Active:         true,
		RolledBackFrom: &active.Version,
		DiffJSON:       diffJSON,
		PayloadJSON:    payload,
		CreatedAt:      domain.UTC(now),
	}, domain.AuditRow{Kind: eventKind, Detail: domain.EventDetail{ReasonCode: reason}})
}

func (m *manager) IsColdStart(ctx context.Context, r store.Reader, now time.Time) (bool, *time.Time, error) {
	until, err := coldStartEnd(ctx, r)
	if err != nil {
		return false, nil, err
	}
	if until.IsZero() {
		return true, nil, nil
	}
	if now.Before(until) {
		return true, &until, nil
	}
	return false, nil, nil
}

func coldStartEnd(ctx context.Context, r store.Reader) (time.Time, error) {
	var earliest time.Time
	for _, track := range []domain.GenomeTrack{domain.TrackRouterState, domain.TrackPolicyPack} {
		seed, err := r.GenomeVersion(ctx, track, 1)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("read %s seed: %w", track, err)
		}
		if earliest.IsZero() || seed.CreatedAt.Before(earliest) {
			earliest = seed.CreatedAt
		}
	}
	if earliest.IsZero() {
		return earliest, nil
	}
	return domain.UTC(earliest.Add(ShadowColdStartWindow)), nil
}

func (m *manager) StaleRules(ctx context.Context, r store.Reader, now time.Time) ([]domain.GlobalRule, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, payload, err := ReadPolicyPack(ctx, r, "")
	if errors.Is(err, store.ErrNotFound) {
		return []domain.GlobalRule{}, nil
	}
	if err != nil {
		return nil, err
	}
	expiry := RuleExpiryAfter
	if payload.Thresholds.RuleExpiryDays > 0 {
		expiry = time.Duration(payload.Thresholds.RuleExpiryDays) * 24 * time.Hour
	}
	at := domain.UTC(now)
	stale := []domain.GlobalRule{}
	for _, rule := range payload.GlobalRules {
		if rule.Person() != "" {
			continue
		}
		lastActivity := rule.AddedAt
		if rule.LastMatchedAt != nil && !rule.LastMatchedAt.IsZero() {
			lastActivity = *rule.LastMatchedAt
		}
		if at.Sub(lastActivity) >= expiry {
			candidate := rule
			candidate.DeletionCandidate = true
			stale = append(stale, candidate)
		}
	}
	slices.SortFunc(stale, func(a, b domain.GlobalRule) int {
		return strings.Compare(string(a.ID), string(b.ID))
	})
	return stale, nil
}

func validTrack(track domain.GenomeTrack) bool {
	return track == domain.TrackRouterState || track == domain.TrackPolicyPack
}

func versionLabel(track domain.GenomeTrack, ver int64) string {
	switch track {
	case domain.TrackRouterState:
		return fmt.Sprintf("router-v%d", ver)
	case domain.TrackPolicyPack:
		return fmt.Sprintf("policy-v%d", ver)
	default:
		return fmt.Sprintf("%s-v%d", track, ver)
	}
}

func parseVersionLabel(track domain.GenomeTrack, label string) (int64, bool) {
	prefix := "policy-v"
	if track == domain.TrackRouterState {
		prefix = "router-v"
	}
	if !strings.HasPrefix(label, prefix) {
		return 0, false
	}
	ver, err := strconv.ParseInt(strings.TrimPrefix(label, prefix), 10, 64)
	if err != nil || ver <= 0 {
		return 0, false
	}
	return ver, true
}

func marshalJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func defaultRouterStatePayload() domain.RouterStatePayload {
	return domain.RouterStatePayload{
		ExplorationShare:      DefaultExplorationShare,
		HalfLifeDays:          capabilityHalfLifeDays,
		MinRunsForAutoRouting: MinRunsForAutoRouting,
		StepCapPerHour:        RouterStepCapPerHour,
		Arms:                  []domain.RouterArmState{},
		ReviewerWeights:       []domain.ReviewerWeight{},
	}
}

// WorkerFinalChecks is shared by the default worker directive and mechanical rebase steps.
const WorkerFinalChecks = "Before delivery, run the tests you wrote or changed and the tests of each package you changed, then deliver. " +
	"After delivery, the node runs the tests of dependent packages and every other listed check command once. " +
	"Repair in this session what your change broke, with a focused regression test where possible. Leave failures already on the base alone. " +
	"Do not repeat a passing check on the same content. The node's checks after delivery alone count."

const workerMethod = "Deliver the dossier goal and satisfy every required acceptance check. " +
	"While working, run by name only the tests you wrote or changed and those that directly cover the lines you changed. "

const defaultWorkerMethodDirective = workerMethod + WorkerFinalChecks + " " + previousWorkerRunLimits + formerWorkerTooling

const previousWorkerRunLimits = "Pin and report the exact commit SHA your evidence is bound to. " +
	"Your run environment caps Go parallelism (GOMAXPROCS and GOFLAGS=-p) so concurrent runs share the node; " +
	"do not override these caps. " +
	"Do the work in this session: do not hand it to background sub-agents, since the run ends when this " +
	"session ends and a waiting session makes no progress. "

// defaultReviewerDirective bounds what a reviewer reports. The brief asks for the facts of each
// finding, and L0 decides from them what blocks (SPEC §4.4).
const defaultReviewerDirective = "Report only problems that this change introduces or parts of the goal that it leaves undone. " +
	"Do not demand more rigour than the rest of the repository shows. When nothing is worth fixing, approve without findings. " +
	"A finding is about the delivered content; a file or result that the goal asks for as its outcome is content. " +
	"What concerns only the worker's report, or a wish about how the work is done or how long it is, has the effect other, " +
	"even when the goal states it: it is recorded and never blocks. " +
	"Run no tests that a check has already run on this commit, only a single one to prove a finding."

// formerDirectives are the defaults that ledgers were created with. A pack that still holds one
// was never changed by a person and reads as the present default of that role.
var formerDirectives = map[domain.RunRole][]string{
	domain.RunWorker: {
		workerMethod +
			"When the change is finished, run the listed commands once, including the scoped Go tests when listed. " +
			"Repair in this session what your change broke, with a focused regression test where possible. Leave failures already on the base alone. " +
			"In your answer, name any check left to the node because a prerequisite is unavailable or it would exceed your remaining time. " +
			"Do not repeat a passing check on the same content. The node's checks after delivery alone count. " +
			previousWorkerRunLimits + formerWorkerTooling,
		"Deliver the dossier goal and satisfy every required acceptance check. " +
			"Method: self-verify by reading and narrow tests that the goal is met. " +
			"Run by name only the tests you wrote or changed and those that directly cover the lines you changed. " +
			"Leave whole packages and their dependents, even as a check's command, to the required checks after the delivery. " +
			"When one fails, repair it in this session with the smallest root-cause fix and a focused " +
			"regression test; never bypass a required check. " +
			previousWorkerRunLimits + formerWorkerTooling,
		"Deliver the dossier goal and satisfy every required acceptance check.",
		formerWorkerMethod + formerWorkerTooling,
		formerWorkerMethod +
			"Test narrowly: run only the tests of the packages you changed plus their direct dependents (reverse deps " +
			"from go list -deps); leave the full suite to the verifier, which runs it once. " +
			"Your run environment caps Go parallelism (GOMAXPROCS and GOFLAGS=-p) so concurrent runs share the node; " +
			"do not override these caps. " +
			"Do the work in this session: do not hand it to background sub-agents, since the run ends when this " +
			"session ends and a waiting session makes no progress. " +
			formerWorkerTooling,
	},
	domain.RunReviewer: {
		"Review the latest delivery for P0/P1 defects with concrete production failure scenarios.",
		"Reject only when the goal or a required check is not met, or when ordinary use of this " +
			"change fails, loses data or weakens security. A failure that needs a chain of unusual steps, or a state that no " +
			"release ever had, is a note and does not block. If an earlier review of this goal revision exists: say for each of " +
			"its findings whether it is settled, then review only what changed since; anything else is a note. Do not run " +
			"the whole test suite: the required checks run it. Run only a test that proves a specific finding.",
		"Report only problems that this change introduces or parts of the goal that it leaves undone. " +
			"Do not demand more rigour than the rest of the repository shows. When nothing is worth fixing, approve without findings. " +
			"Do not run the whole test suite: the required checks run it. Run only a test that proves a specific finding.",
		"Report only problems that this change introduces or parts of the goal that it leaves undone. " +
			"Do not demand more rigour than the rest of the repository shows. When nothing is worth fixing, approve without findings. " +
			"Run no tests that a check has already run on this commit, only a single one to prove a finding.",
	},
}

const (
	formerWorkerMethod = "Deliver the dossier goal and satisfy every required acceptance check. " +
		"Method: self-verify against every dossier acceptance check before claiming delivery. " +
		"Pin and report the exact commit SHA your evidence is bound to. " +
		"Drive every required check and probe green for that SHA: prefer the smallest root-cause fix, add a focused " +
		"regression test, and never bypass a required check. "
	formerWorkerTooling = "Your node environment provides symbol-navigation and code-graph tooling for exploring the codebase; use it " +
		"to find definitions, call sites, and usages before editing."
)

// checkKindRule says which kind of check a requirement gets. Ledgers created earlier hold
// formerCheckKindRule in their coordinator template, which reads as the present rule.
const (
	checkKindRule       = "a probe for all that a command can check, and kind human only when the owner asked to judge the item"
	formerCheckKindRule = "a probe, or kind human for docs or visuals"
)

// defaultReviewFindingQualityLens is the one seeded review lens encoding the finding-quality
// standard for the independent reviewer: every finding names a trigger, a mechanism, and an
// observable effect; the risky behavior is reproduced with the smallest test before it is
// asserted; and the verdict is bound to the exact candidate SHA under review.
func defaultReviewFindingQualityLens() domain.Lens {
	return domain.Lens{
		ID:   "lens-review-finding-quality",
		Name: "Finding quality standard",
		Kind: "review",
		Prompt: "Every finding must name a trigger, a mechanism, and an observable effect. " +
			"Reproduce the risky behavior with the smallest test before asserting a finding. " +
			"Bind your verdict to the exact candidate commit SHA under review.",
		Active: true,
	}
}

// defaultAutonomy is the governed seed: detail classes proceed, direction classes may hold, and the
// fleet may take a generous but finite number of irreversible actions per day. A human changes it
// with `teuet autonomy set`.
func defaultAutonomy() domain.AutonomyPolicy {
	return domain.AutonomyPolicy{
		Envelope: domain.DelegatedEnvelope{
			AcceptableUncertainties:  []domain.UncertaintyClass{domain.UncertaintyDetailNaming, domain.UncertaintyDetailParameter},
			IrreversibleActionBudget: domain.IrreversibleBudget{MaxActions: 50, WindowSeconds: 86400},
			IrreversibilityTolerance: domain.Irreversible,
		},
		Taxonomy: map[domain.UncertaintyClass]bool{
			domain.UncertaintyDetailNaming:    true,
			domain.UncertaintyDetailParameter: true,
			domain.UncertaintyDirectionScope:  false,
			domain.UncertaintyDirectionIntent: false,
		},
		Params: domain.AutonomyParams{MaxRecoveryAttempts: 2, BreakerClearSeconds: 86400},
	}
}

func defaultPolicyPackPayload() domain.PolicyPackPayload {
	return domain.PolicyPackPayload{
		Autonomy: defaultAutonomy(),
		BriefTemplates: map[domain.RunRole]string{
			domain.RunWorker:   defaultWorkerMethodDirective,
			domain.RunReviewer: defaultReviewerDirective,
			domain.RunCoordinator: "Decide from scoped dossier evidence, and escalate_intent when unsure. " +
				"When a worker stopped because the goal contradicts itself, the repository rules, or the existing schema, use escalate_intent to escalate to the supervisor with the worker's reason instead of ordering the same work again. " +
				"Every numbered requirement in an intent needs its own required check: " + checkKindRule + "; a check already passing on main is a guard, not fail-on-base. " +
				"For external CLI or API requirements, include a real captured output sample in the intent; workers must not invent interfaces. " +
				"Batch related fixes in the same files into one item. " +
				"Choose tiers honestly: mid by default, low for S or mechanical rebase, high or strong only for genuinely hard design. " +
				"Send clarifications through `say`; steer the goal right after dispatch only when checks change, because it starts a new worker.",
			domain.RunAuditor:  "Audit the dossier for intent_deviation, over_building, or misprioritization using cited evidence.",
			domain.RunProposer: "Propose the lowest-weight harness change addressing the recurring failure cluster.",
		},
		ReviewLenses:    []domain.Lens{defaultReviewFindingQualityLens()},
		AuditLenses:     []domain.Lens{},
		AntiPatterns:    []domain.AntiPattern{},
		GlobalRules:     []domain.GlobalRule{},
		VerifierScripts: []domain.VerifierScript{},
		Thresholds: domain.PolicyThresholds{
			AutoParkDays:              7,
			L2WakesPerDossierRev:      2,
			L2ContextCapTokens:        64000,
			CapabilityHalfLifeDays:    capabilityHalfLifeDays,
			MinRunsForAutoRouting:     MinRunsForAutoRouting,
			RouterStepCap:             RouterStepCapPerHour,
			RouterRollbackMultiplier:  RouterRollbackMultiplier,
			ReviewRoundsMax:           1,
			ReworkEscalationThreshold: domain.WakeRules[domain.WakeAcceptanceFailure].Times,
			ProposalMinOccurrences:    3,
			ProposalMinDossiers:       2,
			RuleProposalMinConfirmed:  50,
			ProposalWeeklyCap:         3,
			ProposalExpiryDays:        14,
			RuleExpiryDays:            30,
		},
	}
}
