// Package audit implements fleet self-review: the ten L0 deterministic detectors,
// event-driven cross-vendor auditor trigger selection and context packing, finding lifecycle
// with dedupe/cooldown/quotas/anti-oscillation, weekly blind sampling, and cold-start
// time-split evaluation (SPEC §1.4, §5.1–§5.7, §10.2).
// It never calls a model (SPEC §1.3 K2); auditor runs execute out of process via plugin.Runtime.
package audit

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// Audit detector, trigger, finding, and sampling defaults (SPEC §5.1–§5.6, Appendix A).
// Detector thresholds, audit triggers, finding TTL/cooldown/caps, hit window, precision target,
// and blind-sample rate are human-only forbidden-zone parameters (SPEC §6.10).
const (
	IdleWaitL2 = 2 * time.Hour
	IdleWaitL3 = 8 * time.Hour
	// IdleDeliveredAfter is the idle_wait detector's general stall guard (SPEC §5.1): how long a
	// delivered dossier may sit with waiting_on=none, no active or queued run, and no open ask
	// before it is paged. A delivered dossier is otherwise never the subject of idle_wait, since
	// none of SPEC's three named waits (l2, l3, human) cover it; this closes that gap so a fenced
	// merge whose rejection goes unrequeued (or any other dropped follow-up) never idles forever
	// (dossier goal: a delivered dossier with no queued work and no hold must always be requeued
	// or alerted).
	IdleDeliveredAfter        = 60 * time.Minute
	DeliveredUnconfirmedAfter = 72 * time.Hour
	// LoopRevisionDeliveries and LoopItemDeliveries are the delivery counts at which the loop
	// alert fires: the fourth under one goal revision, the sixth of the item (SPEC §5.1).
	LoopRevisionDeliveries = 4
	LoopItemDeliveries     = 6
	ZombieLeadTime         = 48 * time.Hour // 2 days before auto_park_days (default 7d).
	ReadyUnrunnableAfter   = 15 * time.Minute
	DispatchStallAfter     = 15 * time.Minute
	// L3AbsentAfter is the l3_absent detector threshold and the Team view's L3 presence staleness
	// bound (SPEC §5.1, §7.6, §8.3 K7): how long an L3 (or headless L3) principal may go unseen
	// before its member counts as idle, and (with open P0/P1 work waiting) absent.
	L3AbsentAfter         = 2 * time.Hour
	AuditRandomSampleRate = 0.05
	// NodeLostGrace is the node_lost detector's grace period (SPEC §5.1, §8.3): how long a
	// non-draining node may sit node.lost before its owner is paged. A drained node's own
	// final heartbeat (reason "drained") never reaches this detector at all, so a rolling
	// restart (drain -> exit -> new instance) never pages within or past this grace.
	NodeLostGrace = 10 * time.Minute
	// NodeDuplicateGrace is the node_duplicate detector's overlap grace period (SPEC §5.1,
	// §8.1, §8.3): how long two non-draining instances may alternate after the first instance
	// change before node_duplicate fires, so a rolling restart that starts the new process
	// before draining the old one stays silent.
	NodeDuplicateGrace = 5 * time.Minute
	// NodeFlappingWindow and NodeFlappingThreshold bound the node_flapping detector (SPEC
	// §5.1, §8.3): NodeFlappingThreshold or more node.lost events for one node within
	// NodeFlappingWindow is flapping, not a single grace-period wait.
	NodeFlappingWindow    = time.Hour
	NodeFlappingThreshold = 3
	// BaseBrokenWindow is how long a verifier receipt's report of packages failing on the
	// base keeps the base_broken alert open (SPEC §5.1).
	BaseBrokenWindow = 24 * time.Hour
	// The token_waste rules (SPEC §5.1): the share of a person's tokens in the window, a closed
	// item against the median of its kind, and a worker's tokens before its first write.
	TokenWasteWindow    = 24 * time.Hour
	TokenWastePercent   = 15
	TokenWasteItemRatio = 5
	TokenWasteFirstStep = 30_000
	TokenWasteMinSample = 5
	// RunSilentAfterDefault is the Appendix A default for run_silent (SPEC §5.1, §8.3):
	// unlike the other detector thresholds above (visibility-only, human forbidden
	// zone), it is an operator flag, so it is a var (RunSilentAfter), not a const.
	RunSilentAfterDefault = 20 * time.Minute
	FindingTTL            = 72 * time.Hour
	FindingCooldown       = 4 * time.Hour
	PerL3DailyNonP0Cap    = 10
	PerShardHourlyCap     = 3
	HitWindow             = 24 * time.Hour
	PrecisionTarget       = 0.80
	BlindSampleRate       = 0.05
)

// RunSilentAfter is the run_silent detector threshold (SPEC §5.1, Appendix A, operator flag):
// an operator may lower or raise it from RunSilentAfterDefault before serving; L0 never changes
// it itself (SPEC K2).
var RunSilentAfter = RunSilentAfterDefault

// HostedL3Present reports whether a member's hosted_l3_heartbeats row counts as that member's
// L3 being present, for both the l3_absent detector and the Team view's L3 presence (SPEC
// §5.1, §7.6, §8.3): seen within L3AbsentAfter, with no unavailable reason recorded (a crashed
// or not-yet-resumed session reports one), and the session actually started. A human L3 and
// its hosted L3 both authenticate with the same human token, so only this heartbeat — not
// l3_heartbeats, which l3.go only ever writes for a PrincipalL3 token — carries a hosted
// session's liveness.
func HostedL3Present(hb domain.HostedL3Heartbeat, at time.Time) bool {
	return hb.Unavailable == "" && !hb.StartedAt.IsZero() && at.Sub(hb.LastSeenAt) < L3AbsentAfter
}

// L3Presence combines interactive and hosted sessions by member.
type L3Presence struct {
	LastSeen     time.Time
	HostedBefore bool
}

func (p L3Presence) Absent(at, waitingSince time.Time) bool {
	seen := p.LastSeen
	if seen.IsZero() && !p.HostedBefore {
		seen = waitingSince
	}
	return at.Sub(seen) >= L3AbsentAfter
}

func MemberL3Presence(interactive []domain.L3Heartbeat, hosted []domain.HostedL3Heartbeat, at time.Time) map[domain.ID]L3Presence {
	presence := make(map[domain.ID]L3Presence)
	for _, hb := range interactive {
		p := presence[hb.Owner]
		if hb.LastSeenAt.After(p.LastSeen) {
			p.LastSeen = hb.LastSeenAt
			presence[hb.Owner] = p
		}
	}
	for _, hb := range hosted {
		p := presence[hb.MemberID]
		p.HostedBefore = p.HostedBefore || !hb.StartedAt.IsZero()
		if HostedL3Present(hb, at) && hb.LastSeenAt.After(p.LastSeen) {
			p.LastSeen = hb.LastSeenAt
		}
		presence[hb.MemberID] = p
	}
	return presence
}

var (
	// ErrInvalidInput means a finding draft, decision, blind-sample review, or evaluation request failed validation.
	ErrInvalidInput = errors.New("invalid audit input")
	// ErrForbidden means the actor is not authorized to perform the requested audit mutation.
	ErrForbidden = errors.New("forbidden audit action")
	// ErrInvalidTransition means a finding or blind sample cannot move from its current state to the requested state.
	ErrInvalidTransition = errors.New("invalid audit state transition")
)

const (
	defaultAutoParkDays = 7
	auditBudgetTrigger  = 0.50
	fallbackAddressee   = domain.ID("operator")
)

var kernelActor = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}

// DetectorResult lists deterministic detector alerts opened or auto-resolved during a sweep (SPEC §5.1).
type DetectorResult struct {
	Opened   []domain.Alert
	Resolved []domain.Alert
}

// AuditTrigger describes one deterministic event-driven auditor run to enqueue (SPEC §1.4, §5.2, §5.4).
// Priority follows SPEC §5.2: 1=second_rework, 2=budget_50, 3=delivered, 4=random_sample.
// ContextBrief is bounded strictly to the triggering dossier, its direct dependencies, and active audit lenses.
type AuditTrigger struct {
	DossierID    domain.ID
	Kind         domain.AuditTriggerKind
	Priority     int
	EvidenceHash domain.Hash
	ContextBrief string
}

// FindingDraft is one structured finding emitted by a leased cross-vendor auditor run (SPEC §5.3).
type FindingDraft struct {
	DossierID         domain.ID            `json:"dossier_id"`
	Category          domain.AuditCategory `json:"category"`
	Severity          domain.Severity      `json:"severity"`
	EvidenceRefs      []string             `json:"evidence_refs"`
	RecommendedAction string               `json:"recommended_action"`
	Scope             string               `json:"scope"`
}

// ReportFormatReasonCode is the FindingNoted event's reason_code for a draft kept out of the
// finding lifecycle because its only claim is about the delivery's own approach-report format
// or requirement traceability, not a behavior or requirement gap (SPEC §5.3, §5.5).
const ReportFormatReasonCode = "approach_report_format"

// approachReportFormatPattern matches a draft's scope or recommended action naming the
// delivery's own "Approach:" close-out presentation (format, missing Changed/Decision/
// Evidence/Risk lines) or its requirement-to-test traceability, rather than a behavior or
// requirement gap in the work itself. This is the single largest source of false-positive P2
// intent_deviation findings: an L3 script auto-acknowledges every one of them on sight, so they
// carry no owner decision and only erode precision (SPEC §5.5).
var approachReportFormatPattern = regexp.MustCompile(
	`(?i)approach[- ]report|approach:? section|close-?out (?:format|line|section)|` +
		`requirement[- ]traceab|traceability|numbered requirement|requirement[- ]mapping`)

// IsApproachReportFormatDraft reports whether draft is report-format/traceability noise about
// the delivery's own "Approach:" close-out rather than a behavior or requirement gap in the
// work (SPEC §5.3, §5.5): a P2 intent_deviation draft whose scope or recommended action names
// the approach-report format or requirement traceability, and nothing else. SubmitFindings
// routes these to an audit note instead of a finding. This is a plain deterministic text match
// over the auditor's own draft text, never a model call (K2).
func IsApproachReportFormatDraft(d FindingDraft) bool {
	if d.Category != domain.AuditIntentDeviation || d.Severity != domain.SeverityP2 {
		return false
	}
	return approachReportFormatPattern.MatchString(d.Scope) || approachReportFormatPattern.MatchString(d.RecommendedAction)
}

// FindingDecision updates a finding through acknowledged, acted, or dismissed (SPEC §5.3).
type FindingDecision struct {
	FindingID   domain.ID
	Action      domain.FindingState
	SourceMsgID string
	Quote       string
	Reason      string
	Mark        *domain.ActionMark
}

// BlindSampleReview records a human or cross-vendor review of a blind-sampled confirmed dossier (SPEC §5.6).
type BlindSampleReview struct {
	SampleID       domain.ID
	Result         domain.BlindSampleState
	MissedCategory *domain.AuditCategory
	Notes          string
	EvidenceRefs   []string
	// OpenFinding also opens one P1 finding with Notes for the L3 (a missed_drift of a sample review run).
	OpenFinding bool
}

// ColdStartEvalRequest supplies out-of-process auditor predictions over human-curated eval_cases
// for deterministic time-split scoring before live auditor activation (SPEC §1.3 K2, §5.7).
type ColdStartEvalRequest struct {
	PolicyPackVer     string
	Category          domain.AuditCategory
	SplitAt           time.Time
	PredictedFindings map[domain.ID]domain.AuditCategory
}

// Engine executes all deterministic L0 audit operations within kernel-owned transactions (SPEC §1.3 K1–K3, §5).
type Engine interface {
	// RunDetectors evaluates all ten SPEC §5.1 detectors (idle_wait, loop, budget, delivered_unconfirmed,
	// zombie, credential_invalid, ready_unrunnable, dispatch_stall, run_silent, l3_absent), opening
	// root-cause-keyed alerts and auto-resolving cleared alerts.
	RunDetectors(ctx context.Context, tx store.Tx, pools []domain.PoolSnapshot, now time.Time, awaitingApproval func(domain.Dossier, []domain.Ask) (bool, error)) (DetectorResult, error)
	// SelectTriggers evaluates SPEC §5.2 triggers in priority order under the 8% audit cap (§10.2)
	// and anti-oscillation provenance=audit suppression (§5.4), returning bounded auditor briefs (§1.4).
	SelectTriggers(ctx context.Context, r store.Reader, now time.Time) ([]AuditTrigger, error)
	// SubmitFindings validates, deduplicates, and enforces the 4h cooldown, per-shard 3/hr cap, and
	// per-L3 daily cap of 10 non-P0 findings (holding excess in dossier view; P0 uncapped) (SPEC §5.3–§5.4).
	SubmitFindings(ctx context.Context, tx store.Tx, run domain.Run, drafts []FindingDraft, now time.Time) ([]domain.AuditFinding, error)
	// DecideFinding applies open -> acknowledged -> acted|dismissed and tracks L3-provisional vs human-verbatim dismissals (SPEC §5.3).
	DecideFinding(ctx context.Context, tx store.Tx, actor domain.Principal, dec FindingDecision, now time.Time) (domain.AuditFinding, error)
	// ExpireFindings expires open/acknowledged findings past finding_ttl (72h); expired findings count as false positives (SPEC §5.3).
	ExpireFindings(ctx context.Context, tx store.Tx, now time.Time) ([]domain.AuditFinding, error)
	// SelectBlindSamples deterministically selects 5% (min 1) of the dossiers confirmed in the last complete ISO week (SPEC §5.6).
	SelectBlindSamples(ctx context.Context, tx store.Tx, now time.Time) ([]domain.BlindSample, error)
	// SampleAtClose draws the item d, which has just closed, at the rate of its key result (SPEC §5.6).
	SampleAtClose(ctx context.Context, tx store.Tx, d domain.Dossier, now time.Time) error
	// ReviewBlindSample records human or cross-vendor review of a blind sample (SPEC §5.6).
	ReviewBlindSample(ctx context.Context, tx store.Tx, actor domain.Principal, rev BlindSampleReview, now time.Time) (domain.BlindSample, error)
	// EvaluateColdStart scores auditor predictions against held-out eval_cases on/after SplitAt (SPEC §5.7).
	EvaluateColdStart(ctx context.Context, r store.Reader, req ColdStartEvalRequest, now time.Time) (domain.ColdStartEvalReport, error)
}

type engine struct {
	ids domain.IDGenerator
}

// New constructs the deterministic L0 audit engine (SPEC §1.3 K2, §5).
func New(ids domain.IDGenerator) Engine {
	return &engine{ids: ids}
}

func (e *engine) requireIDs() error {
	if e.ids == nil {
		return errors.New("audit ID generator is not configured")
	}
	return nil
}

func (e *engine) event(kind domain.EventKind, entity domain.EntityKind, id domain.ID, dossierID *domain.ID, actor domain.Principal, at time.Time) domain.AuditRow {
	return domain.AuditRow{
		EventID:    e.ids.NewID(),
		Kind:       kind,
		EntityKind: entity,
		EntityID:   id,
		DossierID:  dossierID,
		Actor:      actor,
		At:         domain.UTC(at),
	}
}

func normalizeAddressee(id domain.ID) domain.ID {
	if id == "" || id == domain.L0ActorID {
		return fallbackAddressee
	}
	return id
}

func laterTime(a, b time.Time) time.Time {
	a = domain.UTC(a)
	b = domain.UTC(b)
	if a.Before(b) {
		return b
	}
	return a
}

func cleanStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func activeAuditorPolicy(ctx context.Context, r store.Reader) (genome.BriefContext, error) {
	policy, err := genome.ResolveBrief(ctx, r, "", domain.RunAuditor, nil, "")
	if errors.Is(err, store.ErrNotFound) {
		return genome.BriefContext{}, nil
	}
	return policy, err
}
