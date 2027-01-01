package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) SubmitAuditFindings(ctx context.Context, actor domain.Principal, req SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	if actor != l0 && !canSubmitRun(actor, req.RunID) {
		return nil, ErrForbidden
	}
	if !hasText(string(req.RunID)) || req.LeaseEpoch <= 0 {
		return nil, invalid("audit findings submission requires run ID and positive lease epoch")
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
		if s.cfg.Notifier == nil {
			return domain.NonNilSlice(findings), nil
		}
		presence, err := readSupervisors(ctx, c.tx, c.at)
		if err != nil {
			return nil, err
		}
		for _, f := range findings {
			supervised := f.ForSupervisor() && presence.active(f.Addressee, f.CreatedAt)
			if f.Severity == domain.SeverityP0 && !f.HeldFromDigest && !supervised {
				msg := fmt.Sprintf("P0 audit finding (%s) on dossier %s: %s", f.Category, f.DossierID, f.RecommendedAction)
				if err := c.queueP0Push(domain.EntityFinding, f.ID, &f.DossierID, f.Addressee, domain.InboxP0, msg); err != nil {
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
		current, err := c.tx.AuditFinding(ctx, req.FindingID)
		if err != nil {
			return domain.AuditFinding{}, err
		}
		if d, err := c.tx.Dossier(ctx, current.DossierID); err == nil {
			if err := c.requireMayDecide(d); err != nil {
				return domain.AuditFinding{}, err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return domain.AuditFinding{}, err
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
				if d, err = c.settle(d, finding.ID, nil, false); err != nil {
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
	return write(ctx, s, actor, func(c command) (domain.BlindSample, error) {
		// A recheck that reopens an item decides on it.
		if req.Result == domain.BlindSampleMissedDrift && req.StillOnTarget {
			current, err := c.tx.BlindSample(ctx, req.SampleID)
			if err != nil {
				return domain.BlindSample{}, err
			}
			d, err := c.tx.Dossier(ctx, current.DossierID)
			if err != nil {
				return domain.BlindSample{}, err
			}
			if d.State == domain.DossierConfirmed {
				if err := c.requireMayDecide(d); err != nil {
					return domain.BlindSample{}, err
				}
			}
		}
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
		if err := c.authorizePlan(true); err != nil {
			return domain.EvalCase{}, err
		}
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

func (s *service) Findings(ctx context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error) {
	if dossierID != nil && !hasText(string(*dossierID)) {
		return nil, invalid("findings filter requires a non-empty dossier ID")
	}
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) ([]domain.AuditFinding, error) {
		rows, err := r.AuditFindings(ctx, dossierID)
		return domain.NonNilSlice(rows), err
	})
}

// currentWaits projects the same waits as status, inside the writer transaction.
func (c command) currentWaits() (workFacts, error) {
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return workFacts{}, err
	}
	w, err := readWaitFacts(c.ctx, c.tx, asks, c.at, nil)
	if err != nil {
		return w, err
	}
	if w.runs, err = c.tx.Runs(c.ctx, nil); err != nil {
		return w, err
	}
	if len(w.ids) > 0 {
		if w.rows, err = c.tx.Audit(c.ctx, store.AuditFilter{DossierIDs: w.ids, Kinds: statusAuditKinds}); err != nil {
			return w, err
		}
	}
	err = c.s.loadStatusWaits(c.ctx, c.tx, &w)
	return w, err
}

func (w workFacts) hasOverdueSystemWait(at time.Time) bool {
	return slices.ContainsFunc(w.waits, func(wait domain.DossierWait) bool {
		return wait.WaitingOn != domain.WaitHuman && wait.Overdue(at)
	})
}

func (c command) escalateOverdueWaits(w workFacts) error {
	if !w.hasOverdueSystemWait(c.at) {
		return nil
	}
	openByItem := make(map[domain.ID]bool)
	openByCause := make(map[string]bool)
	lastQuestion := make(map[string]time.Time)
	for _, ask := range w.asks {
		if ask.Is(domain.AboutEscalation) && ask.OpenedAt.After(lastQuestion[ask.RootCauseKey]) {
			lastQuestion[ask.RootCauseKey] = ask.OpenedAt
		}
		if ask.State == domain.AskOpen || ask.KeepsWaiting(w.asks, "") {
			openByCause[ask.RootCauseKey] = true
			for _, id := range ask.DossierIDs {
				openByItem[id] = true
			}
		}
	}
	nodes, err := c.registeredNodes()
	if err != nil {
		return err
	}
	openAlerts := sync.OnceValues(func() ([]domain.Alert, error) {
		return c.tx.Alerts(c.ctx, new(domain.AlertOpen))
	})
	nodeAlerts := sync.OnceValues(func() (map[domain.ID]bool, error) {
		alerts, err := openAlerts()
		if err != nil {
			return nil, err
		}
		lost := make(map[domain.ID]bool)
		for _, alert := range alerts {
			if alert.Kind == domain.AlertNodeLost {
				id, _ := strings.CutPrefix(alert.RootCauseKey, "node_lost:")
				lost[domain.ID(id)] = true
			}
		}
		return lost, nil
	})
	for _, wait := range w.waits {
		d := w.byID[wait.DossierID]
		if wait.WaitingOn == domain.WaitHuman || !wait.Overdue(c.at) {
			continue
		}
		cause := wait.SharedWait(d)
		if node := wait.StoppedNode(d, nodes); node != "" {
			alerts, err := nodeAlerts()
			if err != nil {
				return err
			}
			if alerts[node] {
				continue
			}
			cause = "node:" + string(node)
		}
		if cause == "node:"+domain.NoPoolReason || cause == "node:no machine online" {
			alerts, err := openAlerts()
			if err != nil {
				return err
			}
			if slices.ContainsFunc(alerts, func(a domain.Alert) bool {
				return len(a.DossierIDs) > 1 && a.Kind == domain.AlertReadyUnrunnable && a.RootCauseKey == "ready_unrunnable:declaration_mismatch" && slices.Contains(a.DossierIDs, d.ID)
			}) {
				continue
			}
		}
		key := domain.AboutEscalation.Key(string(d.ID))
		if cause != "" {
			key = domain.AboutEscalation.Key(cause)
		}
		if openByItem[d.ID] || openByCause[key] || cause != "" && !lastQuestion[key].Before(wait.Since) {
			continue
		}
		rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID})
		if err != nil {
			return err
		}
		last := d.LastEventAt
		event := "event unavailable"
		if len(rows) != 0 {
			row := rows[len(rows)-1]
			last = row.At
			event = fmt.Sprintf("%s (%s)", row.Kind, row.EventID)
		}
		headline := fmt.Sprintf("Wait overdue (%s). Last event: %s at %s", wait.Detail.Token, event, last.UTC().Format(time.RFC3339))
		if _, err := c.setWaiting(d, domain.WaitL3, string(domain.AboutEscalation)); err != nil {
			return err
		}
		if err := c.openHoldAsk(d, key, l3HoldAskQuestion(d, headline), "retry"); err != nil {
			return err
		}
		openByItem[d.ID], openByCause[key] = true, true
	}
	return nil
}

func (c command) detectWaitAlerts(w workFacts) error {
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	waits := make(map[domain.ID]domain.DossierWait, len(w.waits))
	for _, wait := range w.waits {
		if wait.WaitingOn != domain.WaitHuman {
			wait.Until = nil // overdue system waits use questions or a shared node alert
		}
		waits[wait.DossierID] = wait
	}
	res, err := c.s.cfg.Audit.RunDetectors(c.ctx, c.tx, waits, w.runWaits, pools, c.at)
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

func (c command) revokeQueuedSampleReview(id domain.ID, reason string) error {
	runs, err := c.tx.Runs(c.ctx, &id)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Kind == domain.KindSample && run.EndedAt == nil && run.LeaseEpoch == 0 {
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
	if _, err := c.s.cfg.Audit.SelectBlindSamples(c.ctx, c.tx, c.at); err != nil {
		return err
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
		if r.Kind == domain.KindSample && r.DossierID != nil {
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
	if req.Outcome != domain.RunSucceeded || r == nil || run.DossierID == nil {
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
