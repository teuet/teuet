package evolution

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// ErrAntiPatternScope means an added anti-pattern reaches none of the relevant items.
var ErrAntiPatternScope = errors.New("anti-pattern out of scope")

func isComparableProposal(p domain.Proposal) bool {
	if p.State != domain.ProposalDraft || p.CreatedBy.Kind == domain.PrincipalHuman || needsApproval(p.Diff) {
		return false
	}
	d := p.Diff
	hasComparable := len(d.AddGlobalRules) > 0 || len(d.AddAntiPatterns) > 0 || len(d.UpsertLenses) > 0
	hasOther := len(d.BriefTemplates) > 0 || d.Thresholds != nil || d.Autonomy != nil ||
		d.RouterOverrides != nil || len(d.RouterWeightAdjustments) > 0 ||
		len(d.AddVerifierScripts) > 0 || len(d.RemoveVerifierIDs) > 0 ||
		len(d.RemoveAntiPatternIDs) > 0 || len(d.RemoveGlobalRuleIDs) > 0 || len(d.RemoveLensIDs) > 0 ||
		p.DeletesRuleID != nil
	return hasComparable && !hasOther
}

// needsApproval reports a rule for supervisors, which no comparison of items can judge.
func needsApproval(diff domain.PolicyDiff) bool {
	return slices.ContainsFunc(diff.AddGlobalRules, func(r domain.GlobalRule) bool {
		return r.ReadBy(domain.ReaderSupervisor)
	})
}

func comparingChangeIDs(ctx context.Context, r store.Reader, proposalID domain.ID) ([]domain.ID, error) {
	_, payload, err := genome.ReadPolicyPack(ctx, r, "")
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []domain.ID
	matches := func(state domain.RuleState, src *domain.ID) bool {
		return state == domain.RuleComparing && src != nil && *src == proposalID
	}
	for _, g := range payload.GlobalRules {
		if matches(g.State, g.SourceProposalID) {
			ids = append(ids, g.ID)
		}
	}
	for _, ap := range payload.AntiPatterns {
		if matches(ap.State, ap.SourceProposalID) {
			ids = append(ids, ap.ID)
		}
	}
	for _, l := range slices.Concat(payload.ReviewLenses, payload.AuditLenses) {
		if matches(l.State, l.SourceProposalID) {
			ids = append(ids, l.ID)
		}
	}
	return ids, nil
}

// Reviewer rules enter the pack pending approval without using comparison slots.
func comparisonChangeCount(diff domain.PolicyDiff) int {
	adding := len(diff.AddAntiPatterns) + len(diff.UpsertLenses)
	for _, r := range diff.AddGlobalRules {
		if !r.ReadBy(domain.RunReviewer) {
			adding++
		}
	}
	return adding
}

func (e *engine) tryStartComparison(ctx context.Context, tx store.Tx, p domain.Proposal, now time.Time) (*domain.Proposal, error) {
	if !isComparableProposal(p) || !now.Before(p.ExpiresAt) {
		return nil, nil
	}
	_, payload, err := genome.ReadPolicyPack(ctx, tx, "")
	if err != nil {
		return nil, err
	}
	if genome.ComparingCount(payload)+comparisonChangeCount(p.Diff) > genome.MaxComparingChanges {
		return nil, nil
	}
	reason := cmp.Or(p.Title, p.SkipJustification)
	diff := p.Diff
	diff.Reason = reason
	diff.AddGlobalRules = slices.Clone(diff.AddGlobalRules)
	for i := range diff.AddGlobalRules {
		r := &diff.AddGlobalRules[i]
		r.State, r.Author, r.Reason, r.AddedAt = domain.RuleComparing, p.CreatedBy, reason, now
		if r.ReadBy(domain.RunReviewer) {
			r.State = domain.RulePendingApproval
		}
		if p.ReplaceRuleID != nil && *p.ReplaceRuleID != "" && r.ReplacesRuleID == nil {
			id := *p.ReplaceRuleID
			r.ReplacesRuleID = &id
		}
	}
	diff.AddAntiPatterns = slices.Clone(diff.AddAntiPatterns)
	for i := range diff.AddAntiPatterns {
		ap := &diff.AddAntiPatterns[i]
		ap.State, ap.Author, ap.Reason, ap.AddedAt = domain.RuleComparing, p.CreatedBy, reason, now
	}
	diff.UpsertLenses = slices.Clone(diff.UpsertLenses)
	for i := range diff.UpsertLenses {
		l := &diff.UpsertLenses[i]
		l.State, l.Author, l.Reason, l.AddedAt, l.Active = domain.RuleComparing, p.CreatedBy, reason, now, true
	}
	req := genome.ProposalPromotion(p)
	req.Diff = diff
	req.ReplaceRuleID = nil
	req.ReasonCode = reason
	v, err := e.genome.PromotePolicyPack(ctx, tx, l0Actor, req, now)
	if errors.Is(err, genome.ErrRuleCapExceeded) || errors.Is(err, genome.ErrComparingCapExceeded) || errors.Is(err, store.ErrConflict) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.PromotedGenomeVer = &v.Version
	updated, err := e.updateProposal(ctx, tx, p, domain.ProposalPromoted, "comparing_in_policy_pack", l0Actor, now)
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// Check the same tag scope as a brief, before the comparison splits items in half.
func antiPatternRefusal(ctx context.Context, r store.Reader, p domain.Proposal) (string, error) {
	if len(p.Diff.AddAntiPatterns) == 0 {
		return "", nil
	}
	var items [][]string
	if len(p.NamedFailures) == 0 {
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return "", err
		}
		for _, d := range dossiers {
			items = append(items, d.Tags)
		}
	} else {
		for _, id := range p.NamedFailures {
			d, err := r.Dossier(ctx, id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", err
			}
			items = append(items, d.Tags)
		}
	}
	tags := genome.TagSet(slices.Concat(items...))
	for i, ap := range p.Diff.AddAntiPatterns {
		if !genome.TagsOverlap(tags, ap.Tags) {
			return fmt.Sprintf("anti-pattern %d (%q) with tags %q matches none of %d items checked; %s",
				i+1, ap.ID, ap.Tags, len(items), itemTagSummary(items)), nil
		}
	}
	return "", nil
}

func (e *engine) TryStartWaiting(ctx context.Context, tx store.Tx, now time.Time) error {
	draft := domain.ProposalDraft
	proposals, err := tx.Proposals(ctx, &draft)
	if err != nil {
		return err
	}
	slices.SortFunc(proposals, func(a, b domain.Proposal) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	for _, p := range proposals {
		reason, err := antiPatternRefusal(ctx, tx, p)
		if err != nil {
			return err
		}
		if reason != "" {
			continue
		}
		if _, err := e.tryStartComparison(ctx, tx, p, now); err != nil {
			return err
		}
	}
	return nil
}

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
	if draft.Diff.RuleID != nil {
		if err := prepareAnswer(&draft, payload); err != nil {
			return domain.Proposal{}, err
		}
	}
	draft.Diff.AddGlobalRules = slices.Clone(draft.Diff.AddGlobalRules)
	for i := range draft.Diff.AddGlobalRules {
		draft.Diff.AddGlobalRules[i].AuthorRuntime = draft.AuthorRuntime
	}
	th := thresholds(payload.Thresholds)
	now = domain.UTC(now)
	p := domain.Proposal{
		ID: e.ids.NewID(), Track: draft.Track, Layer: draft.Layer, LadderRung: draft.LadderRung,
		SkipJustification: draft.SkipJustification, Title: strings.TrimSpace(draft.Title), Diff: draft.Diff,
		NamedFailures: domain.OrderedIDs(draft.NamedFailures), ReplaceRuleID: draft.ReplaceRuleID,
		DeletesRuleID: draft.DeletesRuleID, ProposerRunID: draft.ProposerRunID, CreatedBy: actor,
		BaseGenomeVer: base.Version, State: domain.ProposalDraft, CreatedAt: now, UpdatedAt: now,
		ExpiresAt: now.Add(th.proposalExpiry),
	}
	if _, err := e.genome.ValidatePolicyDiff(payload, actor, genome.ProposalPromotion(p)); err != nil {
		return domain.Proposal{}, err
	}
	if waitsForApproval(payload, p) {
		p.State = domain.ProposalAwaitingApproval
	}
	if count := comparisonChangeCount(p.Diff); count > genome.MaxComparingChanges && isComparableProposal(p) {
		return domain.Proposal{}, fmt.Errorf("%w: %d changes to compare, limit %d, propose the one smallest change",
			genome.ErrComparingCapExceeded, count, genome.MaxComparingChanges)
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
	manual := importing && p.ProposerRunID == nil && p.Diff.VerifierOnly() &&
		(actor.Kind == domain.PrincipalHuman || actor.Kind == domain.PrincipalL3)
	if manual {
		p.NamedFailures = nil
		p.Diff.Reason = cmp.Or(strings.TrimSpace(p.Diff.Reason), p.Title)
	} else if p.Diff.RuleID == nil {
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
			return domain.Proposal{}, proposalEvidenceError(ctx, tx, p, triggers, rulesEnabled, now, th)
		}
	}
	if reason, err := antiPatternRefusal(ctx, tx, p); err != nil {
		return domain.Proposal{}, err
	} else if reason != "" {
		return domain.Proposal{}, fmt.Errorf("%w: %s", ErrAntiPatternScope, reason)
	}
	ev := e.newEvent(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil, actor, now, domain.EventDetail{RelatedIDs: p.NamedFailures})
	if err := tx.InsertProposal(ctx, p, ev); err != nil {
		return domain.Proposal{}, err
	}
	if manual {
		promo := genome.ProposalPromotion(p)
		promo.ReasonCode = domain.ManualVerifierImport
		v, err := e.genome.PromotePolicyPack(ctx, tx, actor, promo, now)
		if err != nil {
			return domain.Proposal{}, err
		}
		p.PromotedGenomeVer = &v.Version
		p.ExpiresAt = time.Time{}
		return e.updateProposal(ctx, tx, p, domain.ProposalPromoted, domain.ManualVerifierImport, actor, now)
	}
	if started, err := e.tryStartComparison(ctx, tx, p, now); err != nil {
		return domain.Proposal{}, err
	} else if started != nil {
		return *started, nil
	}
	return p, nil
}

func proposalEvidenceError(ctx context.Context, tx store.Reader, p domain.Proposal, triggers []ProposerTrigger, rulesEnabled bool, now time.Time, th resolvedThresholds) error {
	if len(triggers) == 0 {
		rows, err := tx.Proposals(ctx, nil)
		if err != nil {
			return err
		}
		if recentProposalCount(rows, now) >= th.weeklyCap {
			return fmt.Errorf("%w: the limit of %d proposals in seven days is reached; wait until an earlier proposal is more than seven days old", ErrProposalThrottled, th.weeklyCap)
		}
	}
	if len(p.Diff.AddGlobalRules) > 0 && !rulesEnabled {
		return fmt.Errorf("%w: proposing a rule requires %d confirmed items; wait until the project reaches that count", ErrProposalThrottled, th.ruleMinConfirmed)
	}
	if p.DeletesRuleID != nil {
		return fmt.Errorf("%w: rule %s is not eligible for a stale-rule proposal; wait for a deletion trigger for that rule", ErrProposalThrottled, *p.DeletesRuleID)
	}
	for _, trigger := range triggers {
		if trigger.DeletesRuleID == nil {
			return fmt.Errorf("%w: name at least %d failed items from one eligible recurrence, such as %v", ErrProposalThrottled, th.minDossiers, trigger.Cluster.DossierIDs)
		}
	}
	return fmt.Errorf("%w: wait for at least %d occurrences of the same failure across at least %d items, then name those items", ErrProposalThrottled, th.minOccurrences, th.minDossiers)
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
	if (p.State != domain.ProposalDraft && p.State != domain.ProposalAwaitingApproval && p.State != domain.ProposalPromoted) || !now.Before(p.ExpiresAt) {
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
	report := domain.ReplayReport{
		NamedCasesImproved: []domain.ID{},
		NamedCasesRegress:  []domain.ID{},
		EvaluatedAt:        now,
	}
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
	report.Summary = "offline_replay_failed"
	if report.Passed {
		report.Summary = "offline_replay_passed"
	}
	p.ReplayReport = &report
	return e.updateProposal(ctx, tx, p, p.State, report.Summary, l0Actor, now)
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
	if (p.State != domain.ProposalDraft && p.State != domain.ProposalAwaitingApproval && p.State != domain.ProposalPromoted) || !now.Before(p.ExpiresAt) ||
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
		} else if *row.InstructionPinDeviation.Value {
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
	r.Passed = r.DeviatedPairs == 0 && r.CandidateFirstPass >= r.BaselineFirstPass && r.CandidateBlocking01 <= r.BaselineBlockingP01 &&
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
	p, err := tx.Proposal(ctx, req.ProposalID)
	if err != nil {
		return p, domain.GenomeVersion{}, err
	}
	if ids, err := comparingChangeIDs(ctx, tx, p.ID); err != nil {
		return p, domain.GenomeVersion{}, err
	} else if len(ids) > 0 {
		return p, domain.GenomeVersion{}, fmt.Errorf("%w: proposal %s is under comparison; use 'teuet rule keep %s'", ErrEvidenceGateUnmet, p.ID, ids[0])
	}
	if p.State == domain.ProposalPromoted && p.PromotedGenomeVer != nil {
		if p.DecisionReason == "comparing_in_policy_pack" {
			return p, domain.GenomeVersion{}, fmt.Errorf("%w: proposal %s entered policy comparison; use 'teuet rule keep|drop <id>'", ErrEvidenceGateUnmet, p.ID)
		}
		v, err := tx.GenomeVersion(ctx, p.Track, *p.PromotedGenomeVer)
		return p, v, err
	}
	if (p.State != domain.ProposalDraft && p.State != domain.ProposalAwaitingApproval) || !now.Before(p.ExpiresAt) {
		return p, domain.GenomeVersion{}, ErrEvidenceGateUnmet
	}
	_, pack, err := genome.ReadPolicyPack(ctx, tx, "")
	if err != nil {
		return p, domain.GenomeVersion{}, err
	}
	person, supervisor := Approver(pack, p)
	if actor.Kind != domain.PrincipalHuman && !supervisor || person != "" && person != actor.ID {
		return p, domain.GenomeVersion{}, fmt.Errorf("%w: %s", ErrNotApprover, cmp.Or(string(person), "a person"))
	}
	promo := genome.ProposalPromotion(p)
	promo.Diff.AddGlobalRules = slices.Clone(promo.Diff.AddGlobalRules)
	for i := range promo.Diff.AddGlobalRules {
		promo.Diff.AddGlobalRules[i].State = domain.RuleActive
		promo.Diff.AddGlobalRules[i].ReplacesRuleID = nil
	}
	promo.Diff.AddAntiPatterns = slices.Clone(promo.Diff.AddAntiPatterns)
	for i := range promo.Diff.AddAntiPatterns {
		promo.Diff.AddAntiPatterns[i].State = domain.RuleActive
	}
	promo.Diff.UpsertLenses = slices.Clone(promo.Diff.UpsertLenses)
	for i := range promo.Diff.UpsertLenses {
		promo.Diff.UpsertLenses[i].State = domain.RuleActive
	}
	reason := "human_approved"
	if actor.Kind != domain.PrincipalHuman {
		reason = "supervisor_approved"
	}
	if e.secondWording(pack, &promo) {
		reason = "comparing_in_policy_pack"
	}
	v, err := e.genome.PromotePolicyPack(ctx, tx, actor, promo, now)
	if err != nil {
		return p, v, err
	}
	p.PromotedGenomeVer = &v.Version
	p, err = e.updateProposal(ctx, tx, p, domain.ProposalPromoted, reason, actor, now)
	return p, v, err
}

func (e *engine) RejectProposal(ctx context.Context, tx store.Tx, actor domain.Principal, proposalID domain.ID, reason string, now time.Time) (domain.Proposal, error) {
	p, err := tx.Proposal(ctx, proposalID)
	if err != nil || p.State == domain.ProposalRejected {
		return p, err
	}
	if ids, err := comparingChangeIDs(ctx, tx, p.ID); err != nil {
		return p, err
	} else if len(ids) > 0 {
		return p, fmt.Errorf("%w: proposal %s is under comparison; use 'teuet rule drop %s'", ErrEvidenceGateUnmet, p.ID, ids[0])
	}
	if p.State == domain.ProposalPromoted && p.DecisionReason == "comparing_in_policy_pack" {
		return p, fmt.Errorf("%w: proposal %s entered policy comparison; use 'teuet rule drop <id>'", ErrEvidenceGateUnmet, p.ID)
	}
	if isTerminalProposal(p.State) || !now.Before(p.ExpiresAt) {
		return p, ErrEvidenceGateUnmet
	}
	_, pack, err := genome.ReadPolicyPack(ctx, tx, "")
	if err != nil {
		return p, err
	}
	if person, _ := Approver(pack, p); person != "" && actor != (domain.Principal{ID: person, Kind: domain.PrincipalHuman}) && p.State == domain.ProposalAwaitingApproval {
		return p, fmt.Errorf("%w: %s", ErrNotApprover, person)
	}
	return e.closeProposal(ctx, tx, p, domain.ProposalRejected, reason, actor, now)
}

func (e *engine) closeProposal(ctx context.Context, tx store.Tx, p domain.Proposal, state domain.ProposalState, reason string, actor domain.Principal, now time.Time) (domain.Proposal, error) {
	return e.updateProposal(ctx, tx, p, state, reason, actor, now)
}
