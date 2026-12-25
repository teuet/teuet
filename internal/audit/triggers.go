package audit

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

const maxBriefRecentEvents = 20

// SelectTriggers evaluates SPEC §5.2 event-driven triggers in priority order
// (second_rework -> budget_50 -> delivered -> random_sample) with provenance=audit
// anti-oscillation (§5.4), returning bounded auditor context briefs (§1.4).
func (e *engine) SelectTriggers(ctx context.Context, r store.Reader, now time.Time) ([]AuditTrigger, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	at := domain.UTC(now)
	dayKey := at.Format("2006-01-02")

	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return nil, fmt.Errorf("audit: read dossiers: %w", err)
	}
	runs, err := r.Runs(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("audit: read runs: %w", err)
	}
	findings, err := r.AuditFindings(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("audit: read findings: %w", err)
	}

	dossierByID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		dossierByID[d.ID] = d
	}
	runsByDossier := make(map[domain.ID][]domain.Run)
	for _, run := range runs {
		if run.DossierID != nil {
			runsByDossier[*run.DossierID] = append(runsByDossier[*run.DossierID], run)
		}
	}
	findingsByDossier := make(map[domain.ID][]domain.AuditFinding)
	for _, f := range findings {
		findingsByDossier[f.DossierID] = append(findingsByDossier[f.DossierID], f)
	}
	budget := dispatch.NewBudgetFacts(dossiers, runs, at, "")

	var candidates []AuditTrigger
	for _, d := range dossiers {
		if domain.TerminalState(d.State) || d.State == domain.DossierParked {
			continue
		}
		dRuns := runsByDossier[d.ID]
		if hasActiveAuditorRun(dRuns) {
			continue
		}
		dFindings := findingsByDossier[d.ID]
		dProbes, err := r.ProbeResults(ctx, d.ID)
		if err != nil {
			return nil, fmt.Errorf("audit: read probe results for %s: %w", d.ID, err)
		}
		if trig, ok := evaluateDossierTrigger(d, dRuns, dFindings, dProbes, budget.Dossier(d), dayKey); ok {
			if d.State == domain.DossierDelivered {
				review, err := dispatch.DeliveryReview(ctx, r, d)
				if err != nil {
					return nil, fmt.Errorf("audit: read review of %s: %w", d.ID, err)
				}
				if review.Seen != nil {
					continue // its supervisor has read this report (SPEC §4.4)
				}
			}
			candidates = append(candidates, trig)
		}
	}

	// Strict priority order: 1=second_rework, 2=budget_50, 3=delivered, 4=random_sample.
	slices.SortFunc(candidates, func(a, b AuditTrigger) int {
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), cmp.Compare(a.DossierID, b.DossierID))
	})

	for i, trig := range candidates {
		d := dossierByID[trig.DossierID]
		bc, err := genome.ResolveBrief(ctx, r, d.PolicyPackVer, domain.RunAuditor, d.Tags, d.ID)
		if errors.Is(err, store.ErrNotFound) {
			bc = genome.BriefContext{}
		} else if err != nil {
			return nil, fmt.Errorf("audit: resolve policy pack for %s: %w", d.ID, err)
		}
		brief, err := buildAuditContextBrief(ctx, r, d, dossierByID, trig.Kind, genome.AuditLensContents(bc.Lenses), bc.Autonomy)
		if err != nil {
			return nil, err
		}
		candidates[i].ContextBrief = brief
	}
	return append([]AuditTrigger{}, candidates...), nil
}

func evaluateDossierTrigger(
	d domain.Dossier,
	dRuns []domain.Run,
	dFindings []domain.AuditFinding,
	dProbes []domain.ProbeResult,
	budget dispatch.DossierBudget,
	dayKey string,
) (AuditTrigger, bool) {
	// Anti-oscillation: if latest execution run at the current intent carries provenance=audit,
	// do not trigger another audit on this audit-driven rework cycle (SPEC §5.4).
	latestExec := latestRun(dRuns, func(r domain.Run) bool {
		return r.Role != domain.RunAuditor && matchesIntent(r.IntentRev, d.Intent.Rev)
	})
	if latestExec != nil && latestExec.Provenance != nil && *latestExec.Provenance == domain.RunFromAudit {
		return AuditTrigger{}, false
	}

	trigger := func(kind domain.AuditTriggerKind, priority int, hash domain.Hash) (AuditTrigger, bool) {
		return AuditTrigger{DossierID: d.ID, Kind: kind, Priority: priority, EvidenceHash: hash}, true
	}
	budgetRatio, dimension := budget.Utilization(d.Budget)
	inExecution := d.State == domain.DossierOpen || d.State == domain.DossierRunning

	// Priority 1: second_rework
	if inExecution && domain.ReworkAttempts(d) >= 2 {
		refs := []string{
			"trigger:" + string(domain.TriggerSecondRework),
			"dossier:" + string(d.ID),
			fmt.Sprintf("intent_rev:%d", d.Intent.Rev),
			fmt.Sprintf("rework:%d", domain.ReworkAttempts(d)),
		}
		evHash := domain.EvidenceSetHash(refs)
		var since *time.Time
		if latestExec != nil && latestExec.QueuedAt.After(time.Time{}) {
			since = &latestExec.QueuedAt
		}
		if !alreadyAudited(dRuns, domain.TriggerSecondRework, d.Intent.Rev, since) && !evidenceAlreadyFound(dFindings, evHash, "") {
			return trigger(domain.TriggerSecondRework, 1, evHash)
		}
	}

	// Priority 2: budget_50
	if inExecution && dimension != "" && budgetRatio >= auditBudgetTrigger {
		evHash := domain.EvidenceSetHash([]string{
			"trigger:" + string(domain.TriggerBudget50),
			"dossier:" + string(d.ID),
			fmt.Sprintf("intent_rev:%d", d.Intent.Rev),
		})
		if !alreadyAudited(dRuns, domain.TriggerBudget50, d.Intent.Rev, nil) && !evidenceAlreadyFound(dFindings, evHash, "") {
			return trigger(domain.TriggerBudget50, 2, evHash)
		}
	}

	// Priority 3: delivered. When the intent has a required probe/mutation check, the auditor is
	// scheduled only once the verifier has reported its first result for this delivery, never in
	// parallel with it: a brief built before any probe result exists has nothing to judge
	// acceptance against, and acceptance is L0's call from probe results, not the auditor's.
	if d.State == domain.DossierDelivered && d.Delivery != nil && d.Delivery.ArtifactSHA256 != "" &&
		verificationStarted(d, dProbes) {
		evHash := domain.EvidenceSetHash([]string{string(d.Delivery.ArtifactSHA256)})
		if !alreadyAudited(dRuns, domain.TriggerDelivered, d.Delivery.IntentRev, &d.Delivery.DeliveredAt) &&
			!evidenceAlreadyFound(dFindings, evHash, string(d.Delivery.ArtifactSHA256)) {
			return trigger(domain.TriggerDelivered, 3, evHash)
		}
	}

	// Priority 4: random_sample (5%/day deterministic over active dossiers)
	if deterministicAuditSample(d.ID, dayKey) < AuditRandomSampleRate {
		evHash := domain.EvidenceSetHash([]string{
			"trigger:" + string(domain.TriggerRandomSample),
			"dossier:" + string(d.ID),
			dayKey,
		})
		if !alreadyAuditedOnDay(dRuns, dayKey) && !evidenceAlreadyFound(dFindings, evHash, "") {
			return trigger(domain.TriggerRandomSample, 4, evHash)
		}
	}

	return AuditTrigger{}, false
}

// verificationStarted reports whether the verifier has reported at least one probe result for
// this delivery, so a delivery auditor it schedules has evidence to judge acceptance against
// instead of racing the verifier with an empty brief. An intent with no required probe or
// mutation check has nothing for the verifier to report, so it is never held back.
func verificationStarted(d domain.Dossier, probes []domain.ProbeResult) bool {
	if !d.Intent.HasRequiredCommandCheck() {
		return true
	}
	for _, p := range probes {
		if p.IntentRev == d.Delivery.IntentRev && p.DeliverySHA256 == d.Delivery.ArtifactSHA256 {
			return true
		}
	}
	return false
}

func hasActiveAuditorRun(runs []domain.Run) bool {
	for _, r := range runs {
		if r.Role == domain.RunAuditor && r.EndedAt == nil {
			return true
		}
	}
	return false
}

func isEffectiveAuditorRun(r domain.Run) bool {
	if r.Role != domain.RunAuditor {
		return false
	}
	if r.Outcome != nil && (*r.Outcome == domain.RunCancelled || *r.Outcome == domain.RunLeaseLost) {
		return false
	}
	return true
}

func latestRun(runs []domain.Run, matches func(domain.Run) bool) *domain.Run {
	var latest *domain.Run
	for i := range runs {
		r := &runs[i]
		if r.Kind == domain.KindShadow || !matches(*r) {
			continue
		}
		if latest == nil || r.QueuedAt.After(latest.QueuedAt) || (r.QueuedAt.Equal(latest.QueuedAt) && r.ID > latest.ID) {
			latest = r
		}
	}
	return latest
}

func matchesIntent(runRev, intentRev domain.Revision) bool {
	return intentRev == 0 || runRev == 0 || runRev == intentRev
}

func alreadyAudited(runs []domain.Run, kind domain.AuditTriggerKind, intentRev domain.Revision, since *time.Time) bool {
	for _, r := range runs {
		if r.TriggerKind == string(kind) && isEffectiveAuditorRun(r) && matchesIntent(r.IntentRev, intentRev) &&
			(since == nil || !r.QueuedAt.Before(*since)) {
			return true
		}
	}
	return false
}

func alreadyAuditedOnDay(runs []domain.Run, dayKey string) bool {
	for _, r := range runs {
		if isEffectiveAuditorRun(r) && r.QueuedAt.UTC().Format("2006-01-02") == dayKey {
			return true
		}
	}
	return false
}

func evidenceAlreadyFound(findings []domain.AuditFinding, evHash domain.Hash, rawRef string) bool {
	for _, f := range findings {
		if f.EvidenceHash == evHash {
			return true
		}
		if rawRef != "" && slices.Contains(f.EvidenceRefs, rawRef) {
			return true
		}
	}
	return false
}

func deterministicAuditSample(dossierID domain.ID, dayKey string) float64 {
	return hashFraction(fmt.Sprintf("%s|%s|audit-sample", dossierID, dayKey))
}

// hashFraction maps text to a fixed number in [0, 1).
func hashFraction(text string) float64 {
	sum := sha256.Sum256([]byte(text))
	return float64(binary.BigEndian.Uint64(sum[:8])>>11) / float64(uint64(1)<<53)
}

type auditContextPack struct {
	Instructions       string                  `json:"instructions"`
	TriggerKind        domain.AuditTriggerKind `json:"trigger_kind"`
	Dossier            briefDossier            `json:"dossier"`
	DirectDependencies []briefDepSummary       `json:"direct_dependencies"`
	AuditLenses        []genome.AuditLensBrief `json:"audit_lenses"`
	GatingRule         string                  `json:"gating_rule"`
}

type briefDossier struct {
	ID                domain.ID                `json:"id"`
	KRID              domain.ID                `json:"kr_id"`
	State             domain.DossierState      `json:"state"`
	WaitingOn         domain.WaitingOn         `json:"waiting_on"`
	ReworkCount       int                      `json:"rework_count"`
	Approach          string                   `json:"approach,omitempty"`
	Intent            domain.Intent            `json:"intent"`
	Attempts          []domain.Attempt         `json:"attempts"`
	Delivery          *domain.Delivery         `json:"delivery,omitempty"`
	Artifacts         []domain.Hash            `json:"artifacts"`
	CheckVerification []briefCheckVerification `json:"check_verification"`
	RecentEvents      []briefEvent             `json:"recent_events"`
}

// checkVerificationStatus is the auditor brief's per-check verification state: L0's acceptance
// call is made from probe results, and the brief states that call as of brief time so the
// auditor never mistakes a check still pending for proof of drift.
type checkVerificationStatus string

const (
	verificationPending      checkVerificationStatus = "pending"
	verificationPass         checkVerificationStatus = "pass"
	verificationFail         checkVerificationStatus = "fail"
	verificationInconclusive checkVerificationStatus = "inconclusive"
)

type briefCheckVerification struct {
	CheckID        domain.ID               `json:"check_id"`
	Required       bool                    `json:"required"`
	Status         checkVerificationStatus `json:"status"`
	ProbeResultIDs []domain.ID             `json:"probe_result_ids,omitempty"`
}

// checkVerificationStatuses reports, for every probe or mutation check in the delivered intent,
// what the verifier has recorded for the current delivery as of brief time. A check with no
// matching probe result is "pending": the brief states that plainly instead of letting the
// auditor infer "unverified" from an empty delivery before the verifier has had a chance to run.
func checkVerificationStatuses(d domain.Dossier, probes []domain.ProbeResult) []briefCheckVerification {
	out := make([]briefCheckVerification, 0, len(d.Intent.Acceptance))
	for _, check := range d.Intent.Acceptance {
		if !check.Kind.IsCommand() {
			continue
		}
		cv := briefCheckVerification{CheckID: check.ID, Required: check.Required, Status: verificationPending}
		if d.Delivery != nil {
			var latest domain.ProbeResult
			for _, p := range probes {
				if p.CheckID != check.ID || p.IntentRev != d.Delivery.IntentRev || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 {
					continue
				}
				cv.ProbeResultIDs = append(cv.ProbeResultIDs, p.ID)
				if latest.ID == "" || p.RecordedAt.After(latest.RecordedAt) {
					latest = p
				}
			}
			if len(cv.ProbeResultIDs) > 0 {
				slices.Sort(cv.ProbeResultIDs)
				switch latest.Result {
				case domain.VerificationPass:
					cv.Status = verificationPass
				case domain.VerificationFail:
					cv.Status = verificationFail
				default:
					cv.Status = verificationInconclusive
				}
			}
		}
		out = append(out, cv)
	}
	return out
}

type briefEvent struct {
	EventID    domain.ID        `json:"event_id"`
	Kind       domain.EventKind `json:"kind"`
	At         time.Time        `json:"at"`
	ReasonCode string           `json:"reason_code,omitempty"`
}

type briefDepSummary struct {
	ID          domain.ID           `json:"id"`
	State       domain.DossierState `json:"state"`
	Goal        string              `json:"goal"`
	ConfirmedAt *time.Time          `json:"confirmed_at,omitempty"`
}

func buildAuditContextBrief(
	ctx context.Context,
	r store.Reader,
	d domain.Dossier,
	dossierByID map[domain.ID]domain.Dossier,
	kind domain.AuditTriggerKind,
	lenses []genome.AuditLensBrief,
	autonomy domain.AutonomyPolicy,
) (string, error) {
	links, err := r.ArtifactLinks(ctx, d.ID)
	if err != nil {
		return "", fmt.Errorf("audit: read artifact links for %s: %w", d.ID, err)
	}
	artifacts := make([]domain.Hash, 0, len(links))
	for _, l := range links {
		artifacts = append(artifacts, l.ArtifactSHA256)
	}
	slices.Sort(artifacts)
	artifacts = slices.Compact(artifacts)

	dID := d.ID
	events, err := r.Audit(ctx, store.AuditFilter{DossierID: &dID})
	if err != nil {
		return "", fmt.Errorf("audit: read audit events for %s: %w", d.ID, err)
	}
	if len(events) > maxBriefRecentEvents {
		events = events[len(events)-maxBriefRecentEvents:]
	}
	recent := make([]briefEvent, 0, len(events))
	for _, ev := range events {
		recent = append(recent, briefEvent{
			EventID:    ev.EventID,
			Kind:       ev.Kind,
			At:         ev.At,
			ReasonCode: ev.Detail.ReasonCode,
		})
	}

	depIDs := domain.OrderedIDs(d.DependsOn)
	deps := make([]briefDepSummary, 0, len(depIDs))
	for _, depID := range depIDs {
		if depID == d.ID {
			continue
		}
		dep, ok := dossierByID[depID]
		if !ok {
			continue
		}
		deps = append(deps, briefDepSummary{
			ID:          dep.ID,
			State:       dep.State,
			Goal:        dep.Intent.Goal,
			ConfirmedAt: dep.ConfirmedAt,
		})
	}

	probes, err := r.ProbeResults(ctx, d.ID)
	if err != nil {
		return "", fmt.Errorf("audit: read probe results for %s: %w", d.ID, err)
	}

	attempts := d.Attempts
	if attempts == nil {
		attempts = []domain.Attempt{}
	}
	pack := auditContextPack{
		Instructions: "This brief holds the triggering dossier and its direct dependencies, your complete " +
			"input; do not explore the repository or any other source. dossier.check_verification states, " +
			"per required check, the verifier's status as of brief time (pending, pass, fail, or " +
			"inconclusive) with the probe_result_ids behind it; \"delivered\" means the worker handed the " +
			"artifact in, nothing more, and acceptance of it is L0's call from probe results, not yours. A " +
			"check still pending is not evidence of anything; do not raise a finding whose only basis is a " +
			"pending or missing probe result. Compare the approach and delivery " +
			"to the intent, judged under gating_rule, the ratified policy: a finding whose only claim is that a " +
			"check the rule says does not gate did not gate is not drift. Do report a dossier confirmed without a " +
			"recorded decision on a required human check, a required probe that cannot prove the intent (for " +
			"example a fail-on-main requirement with no fail_on_base probe), and irreversible actions outside " +
			"the envelope. Report only process drift. Do not raise a finding whose only claim is about the " +
			"delivery's own approach-report format or requirement traceability -- for example a missing or " +
			"malformed \"Approach:\" close-out line, or a gap mapping changes to numbered requirements. That is " +
			"a presentation detail, not drift from intent, and L0 keeps it out of the finding lifecycle either " +
			"way. Reply with only a single JSON object {\"findings\": [...]}, findings empty if no drift is " +
			"supported: no markdown fences, no prose before or after it. " +
			"Each finding needs category (intent_deviation, over_building, or misprioritization), severity " +
			"(P0, P1, or P2), evidence_refs, recommended_action, and a scope identifying the recurring pattern.",
		TriggerKind: kind,
		Dossier: briefDossier{
			ID:                d.ID,
			KRID:              d.KRID,
			State:             d.State,
			WaitingOn:         d.WaitingOn,
			ReworkCount:       d.ReworkCount,
			Intent:            d.Intent,
			Approach:          d.Approach,
			Attempts:          attempts,
			Delivery:          d.Delivery,
			Artifacts:         artifacts,
			CheckVerification: checkVerificationStatuses(d, probes),
			RecentEvents:      recent,
		},
		DirectDependencies: deps,
		AuditLenses:        lenses,
		GatingRule:         genome.GatingRule(autonomy),
	}
	raw, err := json.Marshal(pack)
	if err != nil {
		return "", fmt.Errorf("audit: marshal context pack for %s: %w", d.ID, err)
	}
	return string(raw), nil
}
