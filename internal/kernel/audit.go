package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) SubmitAuditFindings(ctx context.Context, actor domain.Principal, req SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	if actor != l0 && !canSubmitRun(actor, req.RunID) {
		return nil, ErrForbidden
	}
	if !hasText(string(req.RunID)) || req.LeaseEpoch <= 0 {
		return nil, invalid("audit findings submission requires run ID and positive lease epoch")
	}
	if s.cfg.Audit == nil {
		return nil, invalid("audit engine is unavailable")
	}
	return write(ctx, s, actor, func(c command) ([]domain.AuditFinding, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return nil, err
		}
		if run.Role != domain.RunAuditor {
			return nil, ErrForbidden
		}
		if err := c.requireLiveSubmission(run, req.LeaseEpoch, "auditor"); err != nil {
			return nil, err
		}
		findings, err := s.cfg.Audit.SubmitFindings(ctx, c.tx, run, req.Findings, c.at)
		if err != nil {
			return nil, err
		}
		for _, f := range findings {
			if f.Severity == domain.SeverityP0 && !f.HeldFromDigest && c.s.cfg.Notifier != nil {
				msg := fmt.Sprintf("P0 audit finding (%s) on dossier %s: %s", f.Category, f.DossierID, f.RecommendedAction)
				event := c.event(domain.EventInboxPushRequested, domain.EntityFinding, f.ID, &f.DossierID)
				member, err := c.notificationMember(f.Addressee)
				if err != nil {
					return nil, err
				}
				if err := inbox.QueuePush(ctx, c.tx, event, domain.InboxP0, msg, member.ID); err != nil {
					return nil, err
				}
			}
		}
		return domain.NonNilSlice(findings), nil
	})
}

func (s *service) DecideFinding(ctx context.Context, actor domain.Principal, req DecideFindingRequest) (domain.AuditFinding, error) {
	if !canPlan(actor) {
		return domain.AuditFinding{}, ErrForbidden
	}
	if !hasText(string(req.FindingID)) {
		return domain.AuditFinding{}, invalid("finding decision requires a finding ID")
	}
	switch req.Action {
	case domain.FindingAcknowledged, domain.FindingActed, domain.FindingDismissed:
	default:
		return domain.AuditFinding{}, invalid("finding action must be acknowledged, acted, or dismissed")
	}
	if req.ScheduleRework && req.Action != domain.FindingActed {
		return domain.AuditFinding{}, invalid("rework can only be scheduled when acting on a finding")
	}
	if s.cfg.Audit == nil {
		return domain.AuditFinding{}, invalid("audit engine is unavailable")
	}
	token := req.ActionToken
	req.ActionToken = ""
	mark, err := actionMark(token, req)
	if err != nil {
		return domain.AuditFinding{}, err
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.AuditFinding, error) {
		if prior, err := c.priorAction(mark); prior != nil || err != nil {
			if err != nil {
				return domain.AuditFinding{}, err
			}
			return c.tx.AuditFinding(ctx, prior.EntityID)
		}
		finding, err := s.cfg.Audit.DecideFinding(ctx, c.tx, actor, audit.FindingDecision{
			FindingID:   req.FindingID,
			Action:      req.Action,
			SourceMsgID: req.SourceMsgID,
			Quote:       req.Quote,
			Reason:      req.Reason,
			Mark:        mark,
		}, c.at)
		if err != nil {
			return domain.AuditFinding{}, err
		}
		if req.Action == domain.FindingActed && req.ScheduleRework {
			if err := c.scheduleAuditRework(finding); err != nil {
				return domain.AuditFinding{}, err
			}
			return finding, nil
		}
		if d, err := c.tx.Dossier(ctx, finding.DossierID); err == nil {
			if req.Action == domain.FindingDismissed {
				if d, err = c.settle(d, finding.ID); err != nil {
					return domain.AuditFinding{}, err
				}
			}
			if err := c.touch(d); err != nil {
				return domain.AuditFinding{}, err
			}
		}
		return finding, nil
	})
}

func (c command) scheduleAuditRework(finding domain.AuditFinding) error {
	d, err := c.tx.Dossier(c.ctx, finding.DossierID)
	if err != nil {
		return err
	}
	if domain.TerminalState(d.State) {
		if err := c.requireCanReopen(d); err != nil {
			return err
		}
		return c.repairClosed(d, finding.RecommendedAction, finding)
	}
	if d.State == domain.DossierParked {
		d, err = c.reactivate(d, domain.EventDetail{ReasonCode: "audit_rework", RelatedIDs: []domain.ID{finding.ID}})
		if err != nil {
			return err
		}
	}
	if d.State == domain.DossierDelivered {
		d, err = c.setState(d, domain.DossierRunning, "audit_rework")
		if err != nil {
			return err
		}
	}
	if err := c.revokeRuns(d.ID, "audit_rework"); err != nil {
		return err
	}
	reworkEv := c.event(domain.EventReworkDecided, domain.EntityDossier, d.ID, &d.ID)
	reworkEv.Detail.ReasonCode = "audit_finding"
	reworkEv.Detail.RelatedIDs = []domain.ID{finding.ID}
	if err := c.tx.AppendEvent(c.ctx, reworkEv); err != nil {
		return err
	}
	if c.s.cfg.Dispatch != nil {
		pools, err := c.currentPools()
		if err != nil {
			return err
		}
		if _, err := c.tryEnqueue(d, domain.RunWorker, nil, domain.RunFromAudit, pools); err != nil {
			return err
		}
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return err
		}
	}
	return c.touch(d)
}

func (s *service) ReviewBlindSample(ctx context.Context, actor domain.Principal, req ReviewBlindSampleRequest) (domain.BlindSample, error) {
	// The result of a sample is written by its reviewer run (recordSampleReview) or by a person.
	if actor.Kind != domain.PrincipalHuman {
		return domain.BlindSample{}, ErrForbidden
	}
	if !hasText(string(req.SampleID)) {
		return domain.BlindSample{}, invalid("blind sample review requires a sample ID")
	}
	switch req.Result {
	case domain.BlindSampleReviewedClean:
		if req.MissedCategory != nil {
			return domain.BlindSample{}, invalid("reviewed_clean blind sample cannot carry a missed category")
		}
	case domain.BlindSampleMissedDrift:
		if req.MissedCategory == nil || !req.MissedCategory.Valid() {
			return domain.BlindSample{}, invalid("missed_drift blind sample requires a valid audit category")
		}
	default:
		return domain.BlindSample{}, invalid("blind sample review result must be reviewed_clean or missed_drift")
	}
	if s.cfg.Audit == nil {
		return domain.BlindSample{}, invalid("audit engine is unavailable")
	}
	return write(ctx, s, actor, func(c command) (domain.BlindSample, error) {
		sample, err := s.cfg.Audit.ReviewBlindSample(ctx, c.tx, actor, audit.BlindSampleReview{
			SampleID:       req.SampleID,
			Result:         req.Result,
			MissedCategory: req.MissedCategory,
			Notes:          req.Notes,
			EvidenceRefs:   req.EvidenceRefs,
		}, c.at)
		if err != nil {
			return domain.BlindSample{}, err
		}
		if err := c.revokeQueuedSampleReview(sample.DossierID, "sample_reviewed_by_person"); err != nil {
			return domain.BlindSample{}, err
		}
		if sample.State == domain.BlindSampleMissedDrift && req.StillOnTarget {
			d, err := c.tx.Dossier(ctx, sample.DossierID)
			if err != nil {
				return domain.BlindSample{}, err
			}
			if d.State == domain.DossierConfirmed {
				reason := strings.TrimSpace(sample.Notes)
				if reason == "" {
					reason = "Blind sample review judged the item wrong"
				}
				evidence := append([]string{"blind_sample:" + string(sample.ID)}, sample.EvidenceRefs...)
				c.actor = l0
				if _, err := c.reopen(d, reason, evidence, &sample.ID); err != nil {
					return domain.BlindSample{}, err
				}
			}
		}
		return sample, nil
	})
}

func validEvalCaseSource(s domain.EvalCaseSource) bool {
	switch s {
	case domain.EvalSourceCorrection, domain.EvalSourceEscapedDefect, domain.EvalSourceBlindSample:
		return true
	default:
		return false
	}
}

func validEvalCaseCategory(c domain.EvalCaseCategory) bool {
	switch c {
	case domain.EvalCategoryIntentDeviation, domain.EvalCategoryOverBuilding,
		domain.EvalCategoryMisprioritization, domain.EvalCategoryExecutionDefect:
		return true
	default:
		return false
	}
}

func (s *service) AddEvalCase(ctx context.Context, actor domain.Principal, req AddEvalCaseRequest) (domain.EvalCase, error) {
	if !authenticated(actor) {
		return domain.EvalCase{}, ErrForbidden
	}
	if actor.Kind != domain.PrincipalHuman {
		var dossierPtr *domain.ID
		entityID := domain.ID("eval_cases")
		if hasText(string(req.DossierID)) {
			id := req.DossierID
			dossierPtr = &id
			entityID = id
		}
		s.recordForbiddenZoneBlocked(ctx, actor, domain.EntityEvalCase, entityID, dossierPtr, "eval_cases")
		return domain.EvalCase{}, fmt.Errorf("%w: %w", ErrForbidden, genome.ErrForbiddenZone)
	}
	if !hasText(string(req.DossierID)) || !hasText(req.Description) {
		return domain.EvalCase{}, invalid("eval case requires a dossier ID and description")
	}
	if !validEvalCaseSource(req.Source) {
		return domain.EvalCase{}, invalid("unknown eval case source")
	}
	if !validEvalCaseCategory(req.Category) {
		return domain.EvalCase{}, invalid("unknown eval case category")
	}
	evidenceRefs := []string{}
	if len(req.EvidenceRefs) > 0 {
		var err error
		evidenceRefs, err = orderedStrings(req.EvidenceRefs)
		if err != nil {
			return domain.EvalCase{}, err
		}
	}
	patternTags := []string{}
	if len(req.PatternTags) > 0 {
		var err error
		patternTags, err = orderedStrings(req.PatternTags)
		if err != nil {
			return domain.EvalCase{}, err
		}
	}
	return write(ctx, s, actor, func(c command) (domain.EvalCase, error) {
		if _, err := c.tx.Dossier(ctx, req.DossierID); err != nil {
			return domain.EvalCase{}, err
		}
		recordedAt := c.at
		if !req.RecordedAt.IsZero() {
			recordedAt = utc(req.RecordedAt)
		}
		ec := domain.EvalCase{
			ID:              s.ids.NewID(),
			DossierID:       req.DossierID,
			Source:          req.Source,
			Category:        req.Category,
			ExpectedFinding: req.ExpectedFinding,
			EvidenceRefs:    evidenceRefs,
			Description:     strings.TrimSpace(req.Description),
			PatternTags:     patternTags,
			RecordedAt:      recordedAt,
			CuratedBy:       actor,
			CreatedAt:       c.at,
		}
		ev := c.event(domain.EventEvalCaseRecorded, domain.EntityEvalCase, ec.ID, &ec.DossierID)
		ev.Detail.ReasonCode = string(ec.Source)
		if err := c.tx.InsertEvalCase(ctx, ec, ev); err != nil {
			return domain.EvalCase{}, err
		}
		return ec, nil
	})
}

func (s *service) EvaluateAuditColdStart(ctx context.Context, actor domain.Principal, req EvaluateColdStartRequest) (domain.ColdStartEvalReport, error) {
	if !canPlan(actor) && actor != l0 {
		return domain.ColdStartEvalReport{}, ErrForbidden
	}
	if req.SplitAt.IsZero() {
		return domain.ColdStartEvalReport{}, invalid("cold-start evaluation requires a split timestamp")
	}
	if s.cfg.Audit == nil {
		return domain.ColdStartEvalReport{}, invalid("audit engine is unavailable")
	}
	req.PolicyPackVer = strings.TrimSpace(req.PolicyPackVer)
	if req.LensID == "" {
		return read(ctx, s.db, func(r store.Reader) (domain.ColdStartEvalReport, error) {
			if req.PolicyPackVer == "" && s.cfg.Genome != nil {
				if active, err := s.cfg.Genome.Active(ctx, r, domain.TrackPolicyPack); err == nil {
					req.PolicyPackVer = active.Label
				} else if !errors.Is(err, store.ErrNotFound) {
					return domain.ColdStartEvalReport{}, err
				}
			}
			if req.PolicyPackVer == "" {
				req.PolicyPackVer = s.cfg.PolicyPackVer
			}
			return s.scoreAuditColdStart(ctx, r, req, "", utc(s.clock.Now()))
		})
	}
	if actor.Kind != domain.PrincipalHuman && actor != l0 {
		return domain.ColdStartEvalReport{}, ErrForbidden
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.ColdStartEvalReport, error) {
		label, payload, err := genome.ReadPolicyCandidate(ctx, c.tx, req.PolicyPackVer)
		if err != nil {
			return domain.ColdStartEvalReport{}, err
		}
		idx := slices.IndexFunc(payload.AuditLenses, func(l domain.Lens) bool { return l.ID == req.LensID && l.Kind == "audit" })
		if idx < 0 {
			return domain.ColdStartEvalReport{}, invalid(fmt.Sprintf("audit lens %s is absent from %s", req.LensID, label))
		}
		lens := genome.AuditLensContent(payload.AuditLenses[idx])
		req.PolicyPackVer = label
		report, err := s.scoreAuditColdStart(ctx, c.tx, req, lens.Category, c.at)
		if err != nil {
			return report, err
		}
		report.LensID = lens.ID
		ev := c.event(domain.EventAuditLensEvaluated, domain.EntityGenome, lens.EvidenceID(), nil)
		ev.Detail.ReasonCode = report.Reason
		if report.Passed {
			ev.Detail.ReasonCode = "passed"
		}
		ev.Detail.Changes, err = fieldChange[any](nil, "cold_start_eval", nil, report)
		if err != nil {
			return report, err
		}
		return report, c.tx.AppendEvent(ctx, ev)
	})
}

func (s *service) scoreAuditColdStart(ctx context.Context, r store.Reader, req EvaluateColdStartRequest, category domain.AuditCategory, at time.Time) (domain.ColdStartEvalReport, error) {
	return s.cfg.Audit.EvaluateColdStart(ctx, r, audit.ColdStartEvalRequest{
		PolicyPackVer: req.PolicyPackVer, SplitAt: utc(req.SplitAt), Category: category,
		PredictedFindings: req.PredictedFindings,
	}, at)
}

func (s *service) Findings(ctx context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error) {
	if dossierID != nil && !hasText(string(*dossierID)) {
		return nil, invalid("findings filter requires a non-empty dossier ID")
	}
	return read(ctx, s.viewDB(), func(r store.Reader) ([]domain.AuditFinding, error) {
		rows, err := r.AuditFindings(ctx, dossierID)
		return domain.NonNilSlice(rows), err
	})
}

func (c command) sweepDetectors() error {
	if c.s.cfg.Audit == nil {
		return nil
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	res, err := c.s.cfg.Audit.RunDetectors(c.ctx, c.tx, pools, c.at, c.awaitingApproval)
	if err != nil {
		return err
	}
	for _, alert := range res.Opened {
		if err := c.queueAlertPush(alert); err != nil {
			return err
		}
	}
	return nil
}

func (c command) awaitingApproval(d domain.Dossier, asks []domain.Ask) (bool, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || blockingAsk(asks, d.ID) != nil {
		return false, nil
	}
	acc, err := c.acceptance(d)
	return acc.missing == missingApproval || acc.missing != missingCommandCheck && acc.pendingHumanCheck(d), err
}

func (c command) revokeQueuedSampleReview(id domain.ID, reason string) error {
	runs, err := c.tx.Runs(c.ctx, &id)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.SampleReview() && run.EndedAt == nil && run.LeaseEpoch == 0 {
			if err := c.revokeRun(run, reason); err != nil {
				return err
			}
		}
	}
	return nil
}

// sweepBlindSamples draws the samples of the last complete week and queues one reviewer run for
// every open sample that has none live. Dispatch applies the retry delay and leaves quota waits
// queued (SPEC §5.6).
func (c command) sweepBlindSamples() error {
	if c.s.cfg.Audit == nil {
		return nil
	}
	if _, err := c.s.cfg.Audit.SelectBlindSamples(c.ctx, c.tx, c.at); err != nil {
		return err
	}
	if c.s.cfg.Dispatch == nil {
		return nil
	}
	samples, err := c.tx.BlindSamples(c.ctx, "")
	if err != nil {
		return err
	}
	active, err := c.tx.ActiveRuns(c.ctx)
	if err != nil {
		return err
	}
	live := make(map[domain.ID]bool)
	for _, r := range active {
		if r.SampleReview() && r.DossierID != nil {
			live[*r.DossierID] = true
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	for _, s := range samples {
		if s.State != domain.BlindSampleOpen || live[s.DossierID] {
			continue
		}
		// Enqueued directly: the item is confirmed and keeps its wait state.
		if _, err := c.s.cfg.Dispatch.Enqueue(c.ctx, c.tx, dispatch.EnqueueRequest{
			DossierID: s.DossierID, Role: domain.RunReviewer, Provenance: domain.RunFromScheduled,
			Pools: pools, Now: c.at, TriggerKind: string(domain.TriggerRandomSample),
		}); err != nil {
			return err
		}
	}
	return nil
}

// recordSampleReview turns the receipt of a sample review run into the result of its sample:
// approve is reviewed_clean, request_changes is missed_drift with one finding for the L3, and
// reopens the item when the target still has the error. An item drawn at its close and judged
// wrong before stays closed: the L3 decides on the finding instead of a further round (SPEC §5.6).
// A sample a person has already reviewed stays as it is.
func (c command) recordSampleReview(run domain.Run, req RunReceipt) error {
	r := req.Review
	if c.s.cfg.Audit == nil || req.Outcome != domain.RunSucceeded || r == nil || run.DossierID == nil {
		return nil
	}
	d, err := c.tx.Dossier(c.ctx, *run.DossierID)
	if err != nil || d.Delivery == nil || r.ArtifactSHA256 != d.Delivery.ArtifactSHA256 {
		return err
	}
	samples, err := c.tx.BlindSamples(c.ctx, "")
	if err != nil {
		return err
	}
	i := slices.IndexFunc(samples, func(s domain.BlindSample) bool {
		return s.DossierID == d.ID && s.State == domain.BlindSampleOpen
	})
	if i < 0 {
		return nil
	}
	review := audit.BlindSampleReview{SampleID: samples[i].ID, Result: domain.BlindSampleReviewedClean}
	switch r.Decision {
	case domain.DecisionApprove:
	case domain.DecisionReject:
		review.Notes = strings.TrimSpace(redact(r.Reason))
		if review.Notes == "" {
			return nil
		}
		category := domain.AuditIntentDeviation
		review.Result, review.MissedCategory, review.OpenFinding = domain.BlindSampleMissedDrift, &category, true
	default:
		return nil
	}
	sample, err := c.s.cfg.Audit.ReviewBlindSample(c.ctx, c.tx, domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}, review, c.at)
	if err != nil || sample.State != domain.BlindSampleMissedDrift || d.State != domain.DossierConfirmed || !sampleStillOnTarget(r) {
		return err
	}
	if sample.AtClose() && slices.ContainsFunc(samples, func(s domain.BlindSample) bool {
		return s.DossierID == d.ID && s.State == domain.BlindSampleMissedDrift
	}) {
		return nil
	}
	prev := c.actor
	c.actor = l0
	defer func() { c.actor = prev }()
	_, err = c.reopen(d, review.Notes, []string{"blind_sample:" + string(sample.ID), "run:" + string(run.ID)}, &sample.ID)
	return err
}

func (c command) sweepAuditorTriggers() error {
	if c.s.cfg.Audit == nil || c.s.cfg.Dispatch == nil {
		return nil
	}
	triggers, err := c.s.cfg.Audit.SelectTriggers(c.ctx, c.tx, c.at)
	if err != nil {
		return err
	}
	if len(triggers) == 0 {
		return nil
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	activeAuditor := make(map[domain.ID]bool)
	for _, r := range runs {
		if r.EndedAt == nil && r.Role == domain.RunAuditor && r.DossierID != nil {
			activeAuditor[*r.DossierID] = true
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	for _, tr := range triggers {
		if activeAuditor[tr.DossierID] {
			continue
		}
		d, err := c.tx.Dossier(c.ctx, tr.DossierID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		res, err := c.enqueueRun(&d, dispatch.EnqueueRequest{
			DossierID:     d.ID,
			Role:          domain.RunAuditor,
			Provenance:    domain.RunFromScheduled,
			Pools:         pools,
			Now:           c.at,
			TriggerKind:   string(tr.Kind),
			BriefOverride: tr.ContextBrief,
		})
		if err != nil {
			return err
		}
		if res.Queued {
			activeAuditor[tr.DossierID] = true
		}
	}
	return nil
}
