package evolution

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func (e *engine) CreateProposal(ctx context.Context, tx store.Tx, actor domain.Principal, draft ProposalDraft, now time.Time) (domain.Proposal, error) {
	if err := e.genome.ValidateForbiddenZone(actor, draft.Diff); err != nil {
		return domain.Proposal{}, err
	}
	base, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
	if err != nil {
		return domain.Proposal{}, err
	}
	payload, err := decodePolicy(base)
	if err != nil {
		return domain.Proposal{}, err
	}
	importing := len(draft.PolicyPackArchive) > 0
	if importing {
		changed, err := prepareImportDraft(&draft, payload)
		if err != nil || !changed {
			return domain.Proposal{}, err
		}
	}
	if draft.Track != domain.TrackPolicyPack || !draft.Layer.Valid() || strings.TrimSpace(draft.Title) == "" {
		return domain.Proposal{}, fmt.Errorf("proposal requires a policy pack, layer and title")
	}
	if err := ProposalLayerError(draft.Layer, draft.Diff, payload); err != nil {
		return domain.Proposal{}, err
	}
	if err := genome.ValidateDeclarationProposal(domain.Proposal{Diff: draft.Diff, SourceCitation: draft.SourceCitation, SourceDate: draft.SourceDate}); err != nil {
		return domain.Proposal{}, err
	}
	th := thresholds(payload.Thresholds)
	now = domain.UTC(now)
	p := domain.Proposal{
		ID: e.ids.NewID(), Track: draft.Track, Layer: draft.Layer, LadderRung: draft.LadderRung,
		SkipJustification: draft.SkipJustification, Title: strings.TrimSpace(draft.Title), Diff: draft.Diff,
		SourceCitation: strings.TrimSpace(draft.SourceCitation), SourceDate: draft.SourceDate,
		NamedFailures: domain.OrderedIDs(draft.NamedFailures), ReplaceRuleID: draft.ReplaceRuleID,
		DeletesRuleID: draft.DeletesRuleID, ProposerRunID: draft.ProposerRunID, CreatedBy: actor,
		BaseGenomeVer: base.Version, State: domain.ProposalDraft, CreatedAt: now, UpdatedAt: now,
		ExpiresAt: now.Add(th.proposalExpiry),
	}
	if _, err := e.genome.ValidatePolicyDiff(payload, actor, genome.ProposalPromotion(p)); err != nil {
		return domain.Proposal{}, err
	}
	if draft.ProposerRunID != nil {
		rows, err := tx.Proposals(ctx, nil)
		if err != nil {
			return domain.Proposal{}, err
		}
		for _, old := range rows {
			if old.ProposerRunID != nil && *old.ProposerRunID == *draft.ProposerRunID {
				return old, nil
			}
		}
	}
	if len(p.Diff.DeclarationChanges) > 0 {
		return e.createDeclarationProposal(ctx, tx, p, th)
	}
	triggers, rulesEnabled, err := e.proposerTriggers(ctx, tx, now, th)
	if err != nil {
		return domain.Proposal{}, err
	}
	if importing {
		bindImportEvidence(&p, triggers)
	}
	if (len(p.Diff.AddGlobalRules) > 0 && !rulesEnabled) ||
		(p.DeletesRuleID == nil && len(p.NamedFailures) < th.minDossiers) ||
		!slices.ContainsFunc(triggers, func(t ProposerTrigger) bool { return t.MatchesProposal(p) }) {
		return domain.Proposal{}, ErrProposalThrottled
	}
	ev := e.newEvent(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil, actor, now, domain.EventDetail{RelatedIDs: p.NamedFailures})
	return p, tx.InsertProposal(ctx, p, ev)
}

func (e *engine) updateProposal(ctx context.Context, tx store.Tx, p domain.Proposal, state domain.ProposalState, reason string, actor domain.Principal, now time.Time) (domain.Proposal, error) {
	before := p.State
	p.State, p.DecisionReason, p.UpdatedAt = state, reason, now
	kind := domain.EventProposalStageChanged
	if state == domain.ProposalExpired {
		kind = domain.EventProposalExpired
	}
	ev := e.newEvent(kind, domain.EntityProposal, p.ID, nil, actor, now, domain.EventDetail{
		Changes: stateChange(before, state), ReasonCode: reason,
	})
	return p, tx.UpdateProposal(ctx, before, p, ev)
}

func (e *engine) ExpireProposals(ctx context.Context, tx store.Tx, now time.Time) ([]domain.Proposal, error) {
	rows, err := tx.Proposals(ctx, nil)
	if err != nil {
		return nil, err
	}
	var expired []domain.Proposal
	for _, p := range rows {
		if isTerminalProposal(p.State) || now.Before(p.ExpiresAt) {
			continue
		}
		p, err := e.closeProposal(ctx, tx, p, domain.ProposalExpired, "expired", l0Actor, now)
		if err != nil {
			return nil, err
		}
		expired = append(expired, p)
	}
	return expired, nil
}

func (e *engine) RunOfflineReplay(ctx context.Context, tx store.Tx, proposalID domain.ID, now time.Time) (domain.Proposal, error) {
	p, err := tx.Proposal(ctx, proposalID)
	if err != nil {
		return p, err
	}
	if p.ReplayReport != nil {
		return p, nil
	}
	if p.State != domain.ProposalDraft || !now.Before(p.ExpiresAt) {
		return p, ErrEvidenceGateUnmet
	}
	base, err := tx.GenomeVersion(ctx, domain.TrackPolicyPack, p.BaseGenomeVer)
	if err != nil {
		return p, err
	}
	basePayload, err := decodePolicy(base)
	if err != nil {
		return p, err
	}
	nextPayload, err := genome.ProposalPolicy(ctx, tx, p)
	if err != nil {
		return p, err
	}
	cases, err := tx.EvalCases(ctx)
	if err != nil {
		return p, err
	}
	report := domain.ReplayReport{EvaluatedAt: now}
	// Replay observes whether a curated case actually receives each policy's
	// guardrails. The live shadow stage measures what those guardrails do.
	// Audit proposals are judged on the auditor brief; other layers use the worker brief.
	role := domain.RunWorker
	if p.Layer == domain.LayerAudit {
		role = domain.RunAuditor
	}
	// A threshold or router-weight diff never adds a brief guardrail (BriefContext does
	// not render either), so replay cannot observe it directly. When the guardrails are
	// unchanged, such a structural change covers the named historical cases the proposal
	// claims it would have blocked (SPEC §6.3, §6.7).
	structuralChange := basePayload.Thresholds != nextPayload.Thresholds || len(p.Diff.RouterWeightAdjustments) > 0
	for _, c := range cases {
		if c.CuratedBy.Kind != domain.PrincipalHuman || c.CreatedAt.After(now) {
			continue
		}
		old, err := e.genome.BriefContext(ctx, tx, base.Label, role, c.PatternTags)
		if err != nil {
			return p, err
		}
		next, err := e.genome.BriefContext(ctx, tx, "proposal:"+string(p.ID), role, c.PatternTags)
		if err != nil {
			return p, err
		}
		before, _, _ := guardrailCoverage(old, c.PatternTags)
		after, guardrailID, tag := guardrailCoverage(next, c.PatternTags)
		if before == after && structuralChange && c.ExpectedFinding && slices.Contains(p.NamedFailures, c.DossierID) {
			before, after = false, true
		}
		report.TotalCases++
		if before {
			report.BaselineBlocked++
		}
		if after {
			report.CandidateBlocked++
		}
		switch {
		case c.ExpectedFinding && after && !before && slices.Contains(p.NamedFailures, c.DossierID):
			report.NamedCasesImproved = append(report.NamedCasesImproved, c.ID)
			if guardrailID != "" {
				report.CoverageEvidence = append(report.CoverageEvidence, domain.ReplayCoverageEvidence{
					CaseID: c.ID, GuardrailID: guardrailID, Tag: tag,
				})
			}
		case c.ExpectedFinding && before && !after:
			report.NamedCasesRegress = append(report.NamedCasesRegress, c.ID)
		case !c.ExpectedFinding && after && !before:
			report.FalsePositives++
		}
	}
	report.Passed = len(report.NamedCasesImproved) > 0 && len(report.NamedCasesRegress) == 0 && report.FalsePositives == 0
	if p.DeletesRuleID != nil {
		report.Passed = report.TotalCases > 0 && len(report.NamedCasesRegress) == 0
	}
	state := domain.ProposalRejected
	report.Summary = "offline_replay_failed"
	if report.Passed {
		state = domain.ProposalShadowing
		report.Summary = "offline_replay_passed"
	}
	p.ReplayReport = &report
	return e.updateProposal(ctx, tx, p, state, report.Summary, l0Actor, now)
}

func (e *engine) RecordShadowObservation(ctx context.Context, tx store.Tx, draft ShadowObservationDraft, now time.Time) (domain.ShadowObservation, domain.Proposal, error) {
	p, err := tx.Proposal(ctx, draft.ProposalID)
	if err != nil {
		return domain.ShadowObservation{}, p, err
	}
	rows, err := tx.ShadowObservations(ctx, p.ID)
	if err != nil {
		return domain.ShadowObservation{}, p, err
	}
	for _, old := range rows {
		if old.ShadowRunID == draft.ShadowRunID {
			return old, p, nil
		}
	}
	if p.State != domain.ProposalShadowing || !now.Before(p.ExpiresAt) ||
		draft.BaselineRunID == "" || draft.ShadowRunID == "" || draft.DossierID == "" ||
		!validCost(draft.BaselineCost) || !validCost(draft.ShadowCost) ||
		draft.BaselineBlockingP0P1 < 0 || draft.ShadowBlockingP0P1 < 0 {
		return domain.ShadowObservation{}, p, ErrEvidenceGateUnmet
	}
	obs := domain.ShadowObservation{
		ID: e.ids.NewID(), ProposalID: p.ID, DossierID: draft.DossierID,
		BaselineRunID: draft.BaselineRunID, ShadowRunID: draft.ShadowRunID,
		BaselineFirstPass: draft.BaselineFirstPass, ShadowFirstPass: draft.ShadowFirstPass,
		BaselineCost: draft.BaselineCost, ShadowCost: draft.ShadowCost,
		BaselineBlockingP0P1: draft.BaselineBlockingP0P1, ShadowBlockingP0P1: draft.ShadowBlockingP0P1,
		RecordedAt: now, InstructionPinDeviation: draft.InstructionPinDeviation,
	}
	ev := e.newEvent(domain.EventShadowRecorded, domain.EntityShadow, obs.ID, &obs.DossierID, l0Actor, now,
		domain.EventDetail{RelatedIDs: []domain.ID{obs.BaselineRunID, obs.ShadowRunID, p.ID}})
	if err := tx.InsertShadowObservation(ctx, obs, ev); err != nil {
		return domain.ShadowObservation{}, p, err
	}
	report := shadowReport(append(rows, obs), now)
	p.ShadowReport = &report
	p, err = e.updateProposal(ctx, tx, p, p.State, report.Summary, l0Actor, now)
	return obs, p, err
}

// guardrailCoverage reports whether a brief covers the case: an anti-pattern, verifier script,
// or lens in it declares pattern tags and at least one intersects the case's pattern tags. A
// guardrail with no tags still renders in the live brief (it is unscoped, not absent) but never
// counts as covering a case here, so an unscoped lens cannot "improve" every eval case in replay
// (SPEC §6.3, §6.4). Global rules are not tag-scoped and never count toward coverage.
func guardrailCoverage(bc genome.BriefContext, caseTags []string) (covered bool, guardrailID domain.ID, tag string) {
	tagSet := make(map[string]bool, len(caseTags))
	for _, t := range caseTags {
		if norm := strings.ToLower(strings.TrimSpace(t)); norm != "" {
			tagSet[norm] = true
		}
	}
	match := func(tags []string) (string, bool) {
		for _, t := range tags {
			if tagSet[strings.ToLower(strings.TrimSpace(t))] {
				return t, true
			}
		}
		return "", false
	}
	for _, ap := range bc.AntiPatterns {
		if m, ok := match(ap.Tags); ok {
			return true, ap.ID, m
		}
	}
	for _, vs := range bc.VerifierScripts {
		if m, ok := match(vs.Tags); ok {
			return true, vs.ID, m
		}
	}
	for _, l := range bc.Lenses {
		if m, ok := match(l.Tags); ok {
			return true, l.ID, m
		}
	}
	return false, "", ""
}

func validCost(cost *float64) bool {
	return cost == nil || (*cost >= 0 && !math.IsInf(*cost, 0))
}

func shadowReport(rows []domain.ShadowObservation, now time.Time) domain.ShadowReport {
	r := domain.ShadowReport{EvaluatedAt: now}
	var baseline, candidate float64
	costPairs := 0
	for _, row := range rows {
		if row.InstructionPinDeviation.Value == nil {
			r.UnavailablePairs++
			continue
		}
		if *row.InstructionPinDeviation.Value {
			r.DeviatedPairs++
			continue
		}
		r.PairedCount++
		if row.BaselineFirstPass {
			r.BaselineFirstPass++
		}
		if row.ShadowFirstPass {
			r.CandidateFirstPass++
		}
		r.BaselineBlockingP01 += row.BaselineBlockingP0P1
		r.CandidateBlocking01 += row.ShadowBlockingP0P1
		if row.BaselineCost != nil && row.ShadowCost != nil {
			baseline += *row.BaselineCost
			candidate += *row.ShadowCost
			costPairs++
		}
	}
	r.BaselineMeanCost = mean(baseline, costPairs, "no_paired_costs", now)
	r.CandidateMeanCost = mean(candidate, costPairs, "no_paired_costs", now)
	r.Passed = r.CandidateFirstPass >= r.BaselineFirstPass && r.CandidateBlocking01 <= r.BaselineBlockingP01 &&
		(r.CandidateFirstPass > r.BaselineFirstPass || r.CandidateBlocking01 < r.BaselineBlockingP01 || candidate < baseline)
	r.Summary = "shadow_improvement_unproven"
	if r.Passed {
		r.Summary = "paired_shadow_passed"
	}
	return r
}

func mean(sum float64, n int, reason string, now time.Time) domain.Reading[float64] {
	if n == 0 {
		return domain.Unavailable[float64](reason, now)
	}
	return domain.Measured(sum/float64(n), now)
}

func (e *engine) ApproveProposal(ctx context.Context, tx store.Tx, actor domain.Principal, req ApproveRequest, now time.Time) (domain.Proposal, domain.GenomeVersion, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Proposal{}, domain.GenomeVersion{}, fmt.Errorf("proposal approval requires a human")
	}
	p, err := tx.Proposal(ctx, req.ProposalID)
	if err != nil {
		return p, domain.GenomeVersion{}, err
	}
	if len(p.Diff.DeclarationChanges) > 0 {
		p, err = e.approveDeclarationProposal(ctx, tx, actor, p, now)
		return p, domain.GenomeVersion{}, err
	}
	if p.State == domain.ProposalPromoted && p.PromotedGenomeVer != nil {
		v, err := tx.GenomeVersion(ctx, p.Track, *p.PromotedGenomeVer)
		return p, v, err
	}
	if p.State != domain.ProposalAwaitingApproval || !now.Before(p.ExpiresAt) ||
		p.ReplayReport == nil || !p.ReplayReport.Passed || p.ShadowReport == nil || !p.ShadowReport.Passed ||
		p.CanaryReport == nil || !p.CanaryReport.Passed {
		return p, domain.GenomeVersion{}, ErrEvidenceGateUnmet
	}
	active, err := tx.ActiveGenome(ctx, p.Track)
	if err != nil {
		return p, domain.GenomeVersion{}, err
	}
	if active.Version != p.BaseGenomeVer {
		return p, domain.GenomeVersion{}, store.ErrConflict
	}
	versions, err := tx.Experiments(ctx, true)
	if err != nil {
		return p, domain.GenomeVersion{}, err
	}
	if len(versions) > 0 {
		return p, domain.GenomeVersion{}, ErrExperimentConflict
	}
	v, err := e.genome.PromotePolicyPack(ctx, tx, actor, genome.ProposalPromotion(p), now)
	if err != nil {
		return p, v, err
	}
	p.PromotedGenomeVer = &v.Version
	// Approval is one of the ways a proposal leaves shadowing (SPEC §6.4): the normal path (via
	// StartExperiment) already revoked every shadow pair when the proposal entered canary, so this
	// is a defensive no-op in the common case. It guards against any shadow run that is somehow
	// still tagged to the proposal from being left to run, and burn money, past approval.
	if err := e.cancelShadowRuns(ctx, tx, p.ID, "proposal_approved", actor, now); err != nil {
		return p, domain.GenomeVersion{}, err
	}
	p, err = e.updateProposal(ctx, tx, p, domain.ProposalPromoted, "human_approved", actor, now)
	return p, v, err
}

func (e *engine) RejectProposal(ctx context.Context, tx store.Tx, actor domain.Principal, proposalID domain.ID, reason string, now time.Time) (domain.Proposal, error) {
	p, err := tx.Proposal(ctx, proposalID)
	if err != nil || p.State == domain.ProposalRejected {
		return p, err
	}
	if isTerminalProposal(p.State) || !now.Before(p.ExpiresAt) {
		return p, ErrEvidenceGateUnmet
	}
	return e.closeProposal(ctx, tx, p, domain.ProposalRejected, reason, actor, now)
}

func (e *engine) closeProposal(ctx context.Context, tx store.Tx, p domain.Proposal, state domain.ProposalState, reason string, actor domain.Principal, now time.Time) (domain.Proposal, error) {
	cancelReason := reason
	if state == domain.ProposalExpired {
		cancelReason = "proposal_expired"
	}
	if err := e.cancelExperiment(ctx, tx, p.ID, cancelReason, actor, now); err != nil {
		return p, err
	}
	if err := e.cancelShadowRuns(ctx, tx, p.ID, cancelReason, actor, now); err != nil {
		return p, err
	}
	return e.updateProposal(ctx, tx, p, state, reason, actor, now)
}

func (e *engine) cancelShadowRuns(ctx context.Context, tx store.Tx, proposalID domain.ID, reason string, actor domain.Principal, now time.Time) error {
	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.EndedAt != nil || r.ShadowProposalID == nil || *r.ShadowProposalID != proposalID {
			continue
		}
		epoch := r.LeaseEpoch
		r.LeaseEpoch++
		ended := now
		if ended.Before(r.StartedAt) {
			ended = r.StartedAt
		}
		outcome := domain.RunCancelled
		r.EndedAt, r.Outcome = &ended, &outcome
		if r.Cost == nil && epoch == 0 && r.NodeID == "" {
			r.ReservedCost = 0
			r.Cost = new(0.0)
			r.CostBasis = new(domain.BasisMeasured)
		}
		ev := e.newEvent(domain.EventRunRevoked, domain.EntityRun, r.ID, r.DossierID, actor, now, domain.EventDetail{
			RelatedIDs: []domain.ID{proposalID}, ReasonCode: reason,
		})
		if err := tx.UpdateRun(ctx, epoch, r, ev); err != nil {
			return err
		}
	}
	return nil
}
