package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) SubmitProposal(ctx context.Context, actor domain.Principal, req SubmitProposalRequest) (domain.Proposal, error) {
	if req.RunID != nil {
		if actor != l0 && !canSubmitRun(actor, *req.RunID) {
			return domain.Proposal{}, ErrForbidden
		}
		if !hasText(string(*req.RunID)) || req.LeaseEpoch <= 0 {
			return domain.Proposal{}, invalid("proposer submission requires run ID and positive lease epoch")
		}
	} else if !canPlan(actor) && actor != l0 {
		return domain.Proposal{}, ErrForbidden
	}
	if s.cfg.Evolution == nil {
		return domain.Proposal{}, invalid("evolution engine is unavailable")
	}
	proposerActor := actor
	proposal, err := plannerWrite(ctx, s, actor, func(c command) (domain.Proposal, error) {
		draft := req.Draft
		if req.RunID != nil {
			run, err := c.submissionRun(*req.RunID)
			if err != nil {
				return domain.Proposal{}, err
			}
			if run.Role != domain.RunProposer {
				return domain.Proposal{}, ErrForbidden
			}
			if err := c.requireLiveSubmission(run, req.LeaseEpoch, "proposer"); err != nil {
				return domain.Proposal{}, err
			}
			if draft.ProposerRunID != nil && *draft.ProposerRunID != run.ID {
				return domain.Proposal{}, invalid("proposal run ID does not match leased run")
			}
			draft.ProposerRunID = &run.ID
			proposerActor = domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
		} else if draft.ProposerRunID != nil {
			return domain.Proposal{}, invalid("proposal run attribution requires a lease")
		}
		if err := c.ensureGenome(); err != nil {
			return domain.Proposal{}, err
		}
		var err error
		if draft.AuthorRuntime, err = c.authorRuntime(proposerActor); err != nil {
			return domain.Proposal{}, err
		}
		return s.cfg.Evolution.CreateProposal(ctx, c.tx, proposerActor, draft, c.at)
	})
	if err != nil {
		if errors.Is(err, genome.ErrForbiddenZone) {
			reason := strings.Join(req.Draft.Diff.TargetFields, ",")
			if !hasText(reason) {
				reason = "forbidden_zone"
			}
			entityID := domain.ID("proposal")
			if req.RunID != nil {
				entityID = proposerActor.ID
			}
			s.recordForbiddenZoneBlocked(ctx, proposerActor, domain.EntityProposal, entityID, nil, reason)
		}
		return domain.Proposal{}, err
	}
	return proposal, nil
}

func (s *service) RunProposalReplay(ctx context.Context, actor domain.Principal, proposalID domain.ID) (domain.Proposal, error) {
	if !canPlan(actor) && actor != l0 {
		return domain.Proposal{}, ErrForbidden
	}
	if !hasText(string(proposalID)) {
		return domain.Proposal{}, invalid("proposal replay requires a proposal ID")
	}
	if s.cfg.Evolution == nil {
		return domain.Proposal{}, invalid("evolution engine is unavailable")
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Proposal, error) {
		if err := c.ensureGenome(); err != nil {
			return domain.Proposal{}, err
		}
		return s.cfg.Evolution.RunOfflineReplay(ctx, c.tx, proposalID, c.at)
	})
}

func (s *service) RecordShadowResult(ctx context.Context, actor domain.Principal, req RecordShadowResultRequest) (domain.ShadowObservation, error) {
	if actor != l0 && !canSubmitRun(actor, req.RunID) {
		return domain.ShadowObservation{}, ErrForbidden
	}
	if !hasText(string(req.RunID)) || req.LeaseEpoch <= 0 {
		return domain.ShadowObservation{}, invalid("shadow result requires run ID and positive lease epoch")
	}
	if s.cfg.Evolution == nil {
		return domain.ShadowObservation{}, invalid("evolution engine is unavailable")
	}
	return write(ctx, s, actor, func(c command) (domain.ShadowObservation, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return domain.ShadowObservation{}, err
		}
		if run.ShadowProposalID == nil {
			return domain.ShadowObservation{}, invalid("run is not a paired shadow run")
		}
		if err := c.requireLiveSubmission(run, req.LeaseEpoch, "shadow"); err != nil {
			return domain.ShadowObservation{}, err
		}
		obs := req.Result
		if obs.ShadowRunID != "" && obs.ShadowRunID != run.ID {
			return domain.ShadowObservation{}, invalid("shadow result run ID does not match leased run")
		}
		if obs.ProposalID != "" && obs.ProposalID != *run.ShadowProposalID {
			return domain.ShadowObservation{}, invalid("shadow result proposal ID does not match leased run")
		}
		if run.ShadowOfRunID == nil || (obs.BaselineRunID != "" && obs.BaselineRunID != *run.ShadowOfRunID) {
			return domain.ShadowObservation{}, invalid("shadow result baseline run ID does not match leased run")
		}
		if run.DossierID == nil || (obs.DossierID != "" && obs.DossierID != *run.DossierID) {
			return domain.ShadowObservation{}, invalid("shadow result dossier ID does not match leased run")
		}
		obs.ShadowRunID, obs.ProposalID = run.ID, *run.ShadowProposalID
		obs.BaselineRunID, obs.DossierID = *run.ShadowOfRunID, *run.DossierID
		baseline, err := c.tx.Run(ctx, obs.BaselineRunID)
		if err != nil {
			return domain.ShadowObservation{}, err
		}
		if baseline.DossierID == nil || *baseline.DossierID != obs.DossierID ||
			baseline.Role != run.Role || baseline.ShadowProposalID != nil ||
			baseline.IntentRev != run.IntentRev || baseline.EndedAt == nil {
			return domain.ShadowObservation{}, invalid("shadow baseline must be a completed run of the same role and intent")
		}
		run.InstructionSurfaceDigest = strings.TrimSpace(obs.InstructionSurfaceDigest)
		obs.InstructionPinDeviation = evolution.ShadowInstructionPinDeviation(baseline, run, c.at)
		obs.BaselineCost = baseline.Cost
		obs.BaselineFirstPass = baseline.Outcome != nil && *baseline.Outcome == domain.RunSucceeded
		if d, err := c.tx.Dossier(ctx, obs.DossierID); err != nil {
			return domain.ShadowObservation{}, err
		} else if d.Intent.Rev != run.IntentRev {
			return domain.ShadowObservation{}, store.ErrConflict
		}
		saved, _, err := s.cfg.Evolution.RecordShadowObservation(ctx, c.tx, obs, c.at)
		return saved, err
	})
}

func (s *service) ApproveProposal(ctx context.Context, actor domain.Principal, req ApproveProposalRequest) (domain.Proposal, domain.GenomeVersion, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Proposal{}, domain.GenomeVersion{}, ErrForbidden
	}
	if !hasText(string(req.ProposalID)) {
		return domain.Proposal{}, domain.GenomeVersion{}, invalid("proposal approval requires a proposal ID")
	}
	if s.cfg.Evolution == nil {
		return domain.Proposal{}, domain.GenomeVersion{}, invalid("evolution engine is unavailable")
	}
	var (
		proposal domain.Proposal
		version  domain.GenomeVersion
	)
	err := s.update(ctx, actor, func(c command) error {
		// Only a person outside a supervisor session can approve.
		if c.planner != nil {
			return ErrForbidden
		}
		if err := c.ensureGenome(); err != nil {
			return err
		}
		var err error
		proposal, version, err = s.cfg.Evolution.ApproveProposal(ctx, c.tx, actor, req, c.at)
		return err
	})
	if err != nil {
		return domain.Proposal{}, domain.GenomeVersion{}, err
	}
	return proposal, version, nil
}

func (s *service) RejectProposal(ctx context.Context, actor domain.Principal, req RejectProposalRequest) (domain.Proposal, error) {
	if !canPlan(actor) {
		return domain.Proposal{}, ErrForbidden
	}
	if !hasText(string(req.ProposalID)) {
		return domain.Proposal{}, invalid("proposal rejection requires a proposal ID")
	}
	if s.cfg.Evolution == nil {
		return domain.Proposal{}, invalid("evolution engine is unavailable")
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Proposal, error) {
		return s.cfg.Evolution.RejectProposal(ctx, c.tx, actor, req.ProposalID, req.Reason, c.at)
	})
}

func (s *service) RollbackGenome(ctx context.Context, actor domain.Principal, req RollbackGenomeRequest) (domain.GenomeVersion, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.GenomeVersion{}, ErrForbidden
	}
	if req.Track != domain.TrackRouterState && req.Track != domain.TrackPolicyPack {
		return domain.GenomeVersion{}, invalid("unknown genome track")
	}
	if req.ToVersion != nil && *req.ToVersion <= 0 {
		return domain.GenomeVersion{}, invalid("rollback target version must be positive")
	}
	if s.cfg.Genome == nil {
		return domain.GenomeVersion{}, invalid("genome manager is unavailable")
	}
	return write(ctx, s, actor, func(c command) (domain.GenomeVersion, error) {
		if err := c.ensureGenome(); err != nil {
			return domain.GenomeVersion{}, err
		}
		return s.cfg.Genome.Rollback(ctx, c.tx, actor, req, c.at)
	})
}

// SetAutonomy replaces the autonomy slice of the policy_pack with a new human-ratified version (SPEC §6.10, §9.10).
// Envelope and taxonomy are forbidden-zone, so only a human principal may call it.
func (s *service) SetAutonomy(ctx context.Context, actor domain.Principal, policy domain.AutonomyPolicy) (domain.GenomeVersion, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.GenomeVersion{}, ErrForbidden
	}
	if s.cfg.Genome == nil {
		return domain.GenomeVersion{}, invalid("genome manager is unavailable")
	}
	return write(ctx, s, actor, func(c command) (domain.GenomeVersion, error) {
		if err := c.ensureGenome(); err != nil {
			return domain.GenomeVersion{}, err
		}
		return s.cfg.Genome.PromotePolicyPack(ctx, c.tx, actor, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe, Diff: domain.PolicyDiff{Autonomy: &policy},
		}, c.at)
	})
}

// ruleMutation runs a rule command for a person or their supervisor. A person acts directly, also
// while a supervisor is on duty, and is named by c.relay; a supervisor names one only with a
// verified message (SPEC §7.5).
func ruleMutation[T any](ctx context.Context, s *service, actor domain.Principal, relay domain.MessageRelay, texts []string, apply func(command) (T, error)) (T, error) {
	var zero T
	if !canPlan(actor) {
		return zero, ErrForbidden
	}
	if s.cfg.Genome == nil {
		return zero, invalid("genome manager is unavailable")
	}
	if slices.ContainsFunc(append(texts, relay.Quote), func(text string) bool { return len(domain.SecretHits("", []byte(text))) > 0 }) {
		return zero, invalid("secret detected in a rule or its quote; remove it before writing")
	}
	verify := s.messageVerifier(ctx, relay)
	return mutate(ctx, s, actor, actor.Kind == domain.PrincipalL3, func(c command) (T, error) {
		switch {
		case actor.Kind == domain.PrincipalHuman:
			if relay.Any() {
				return zero, invalid("a person writes rules in their own name, without --from, --quote and --source-msg-id")
			}
			if c.planner != nil {
				return zero, fmt.Errorf("%w: a supervisor session writes rules with its L3 credential", ErrForbidden)
			}
			c.relay = &domain.MessageRelay{OnBehalfOf: actor.ID}
		case relay.Any():
			if err := verifyRelayedMessage(actor, relay, c.at, verify); err != nil {
				return zero, err
			}
			c.relay = &relay
		}
		return apply(c)
	})
}

func (s *service) writeRule(ctx context.Context, actor domain.Principal, relay domain.MessageRelay, texts []string, fn func(command, domain.PolicyPackPayload) (genome.PromotePolicyRequest, error)) (domain.GenomeVersion, error) {
	return ruleMutation(ctx, s, actor, relay, texts, func(c command) (domain.GenomeVersion, error) {
		if err := c.ensureGenome(); err != nil {
			return domain.GenomeVersion{}, err
		}
		_, payload, err := genome.ReadPolicyPack(ctx, c.tx, "")
		if err != nil {
			return domain.GenomeVersion{}, err
		}
		req, err := fn(c, payload)
		if err != nil {
			return domain.GenomeVersion{}, err
		}
		if req.Layer == "" {
			req.Layer = domain.LayerPolicy
		}
		if req.LadderRung == 0 {
			req.LadderRung = domain.LadderGlobalRule
		}
		req.Relay = c.relay
		gv, err := s.cfg.Genome.PromotePolicyPack(ctx, c.tx, actor, req, c.at)
		if err != nil {
			return gv, err
		}
		return gv, c.reconcileRuleReviews()
	})
}

func (s *service) AddRule(ctx context.Context, actor domain.Principal, req AddRuleRequest) (domain.GlobalRule, domain.GenomeVersion, error) {
	text, why := strings.TrimSpace(req.Text), strings.TrimSpace(req.Why)
	role, ok := genome.ParseRuleRole(req.Role)
	ofPerson := actor.Kind == domain.PrincipalHuman || req.MessageRelay.Any()
	if text == "" || !ok || why == "" && !ofPerson {
		return domain.GlobalRule{}, domain.GenomeVersion{}, invalid("rule requires text, --for with worker, reviewer, coordinator or supervisor, and --why or --from")
	}
	var saved domain.GlobalRule
	gv, err := s.writeRule(ctx, actor, req.MessageRelay, []string{text, why}, func(c command, _ domain.PolicyPackPayload) (genome.PromotePolicyRequest, error) {
		runtime, err := c.authorRuntime(actor)
		if err != nil {
			return genome.PromotePolicyRequest{}, err
		}
		saved = domain.GlobalRule{
			ID: s.ids.NewID(), Text: text, Role: role, Author: actor, AuthorRuntime: runtime, Relay: c.relay,
			State: domain.RuleComparing, AddedAt: c.at,
		}
		reviews := saved.ReadBy(domain.RunReviewer) && actor.Kind != domain.PrincipalHuman
		saved.Stricter = reviews && ofPerson && req.Stricter
		state := &saved.State
		switch {
		case reviews && !saved.Stricter:
			*state = domain.RulePendingApproval
		case ofPerson || req.ForAll:
			*state = domain.RuleActive
		}
		if why == "" {
			why = "said by " + string(saved.Person())
		}
		saved.Reason = why
		var replaceNow *domain.ID
		if req.ReplaceRuleID != nil && *req.ReplaceRuleID != "" {
			id := *req.ReplaceRuleID
			if *state == domain.RuleActive {
				replaceNow = &id
			} else {
				saved.ReplacesRuleID = &id
			}
		}
		return genome.PromotePolicyRequest{
			SkipJustification: why, ReasonCode: why, ReplaceRuleID: replaceNow,
			Diff: domain.PolicyDiff{Reason: why, TargetFields: req.TargetFields, AddGlobalRules: []domain.GlobalRule{saved}},
		}, nil
	})
	saved.Version = gv.Version
	return saved, gv, err
}

func antiPatternAsRule(ap domain.AntiPattern) domain.GlobalRule {
	return domain.GlobalRule{
		ID: ap.ID, Text: ap.Text, Author: ap.Author, Reason: ap.Reason,
		Version: ap.Version, State: ap.State, SourceProposalID: ap.SourceProposalID, AddedAt: ap.AddedAt,
	}
}

func lensAsRule(l domain.Lens) domain.GlobalRule {
	role := domain.RunReviewer
	if l.Kind == "audit" {
		role = domain.RunAuditor
	}
	text := l.Prompt
	if l.Name != "" {
		text = l.Name + ": " + l.Prompt
	}
	return domain.GlobalRule{
		ID: l.ID, Text: text, Role: role, Author: l.Author, Reason: l.Reason,
		Version: l.Version, State: l.State, SourceProposalID: l.SourceProposalID, AddedAt: l.AddedAt,
	}
}

func findLens(p domain.PolicyPackPayload, id domain.ID) (domain.Lens, bool) {
	for _, l := range slices.Concat(p.ReviewLenses, p.AuditLenses) {
		if l.ID == id {
			return l, true
		}
	}
	return domain.Lens{}, false
}

func (s *service) DecideRule(ctx context.Context, actor domain.Principal, ruleID domain.ID, keep bool, reason string, relays ...domain.MessageRelay) (domain.GlobalRule, domain.GenomeVersion, error) {
	var decided domain.GlobalRule
	gv, err := s.writeRule(ctx, actor, domain.FirstRelay(relays), []string{reason}, func(c command, payload domain.PolicyPackPayload) (genome.PromotePolicyRequest, error) {
		if err := c.resolveRuleComparisonAlerts(ruleID); err != nil {
			return genome.PromotePolicyRequest{}, err
		}
		reason = strings.TrimSpace(reason)
		dropReasonFor := func(author domain.Principal) string {
			if reason == "" && actor.Kind == domain.PrincipalHuman && author.Kind != domain.PrincipalHuman {
				return "owner_veto"
			}
			return cmp.Or(reason, "drop rule")
		}
		if idx := slices.IndexFunc(payload.GlobalRules, func(r domain.GlobalRule) bool { return r.ID == ruleID }); idx >= 0 {
			rule := payload.GlobalRules[idx]
			if keep {
				if rule.State == domain.RulePendingApproval && (actor.Kind != domain.PrincipalHuman || rule.Person() != "" && rule.Person() != actor.ID) {
					return genome.PromotePolicyRequest{}, ErrForbidden
				}
				var removeIDs []domain.ID
				if rule.ReplacesRuleID != nil && *rule.ReplacesRuleID != "" {
					removeIDs = []domain.ID{*rule.ReplacesRuleID}
					rule.ReplacesRuleID = nil
				}
				rule.State, rule.Reason = domain.RuleActive, cmp.Or(reason, rule.Reason)
				keepReason := cmp.Or(reason, rule.Reason, "keep rule")
				decided = rule
				return genome.PromotePolicyRequest{
					Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
					SkipJustification: keepReason, ReasonCode: keepReason,
					Diff: domain.PolicyDiff{
						Reason:              keepReason,
						AddGlobalRules:      []domain.GlobalRule{rule},
						RemoveGlobalRuleIDs: removeIDs,
					},
				}, nil
			}
			dropReason := dropReasonFor(rule.Author)
			decided = rule
			return genome.PromotePolicyRequest{
				Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
				SkipJustification: dropReason, ReasonCode: dropReason,
				Diff: domain.PolicyDiff{Reason: dropReason, RemoveGlobalRuleIDs: []domain.ID{ruleID}},
			}, nil
		}
		if idx := slices.IndexFunc(payload.AntiPatterns, func(ap domain.AntiPattern) bool { return ap.ID == ruleID }); idx >= 0 {
			ap := payload.AntiPatterns[idx]
			if keep {
				if ap.State == domain.RulePendingApproval && actor.Kind != domain.PrincipalHuman {
					return genome.PromotePolicyRequest{}, ErrForbidden
				}
				ap.State, ap.Reason = domain.RuleActive, cmp.Or(reason, ap.Reason)
				keepReason := cmp.Or(reason, ap.Reason, "keep anti-pattern")
				decided = antiPatternAsRule(ap)
				return genome.PromotePolicyRequest{
					Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
					SkipJustification: keepReason, ReasonCode: keepReason,
					Diff: domain.PolicyDiff{Reason: keepReason, AddAntiPatterns: []domain.AntiPattern{ap}},
				}, nil
			}
			dropReason := dropReasonFor(ap.Author)
			decided = antiPatternAsRule(ap)
			return genome.PromotePolicyRequest{
				Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
				SkipJustification: dropReason, ReasonCode: dropReason,
				Diff: domain.PolicyDiff{Reason: dropReason, RemoveAntiPatternIDs: []domain.ID{ruleID}},
			}, nil
		}
		if lens, ok := findLens(payload, ruleID); ok {
			layer := domain.LayerPolicy
			if lens.Kind == "audit" {
				layer = domain.LayerAudit
			}
			if keep {
				if lens.State == domain.RulePendingApproval && actor.Kind != domain.PrincipalHuman {
					return genome.PromotePolicyRequest{}, ErrForbidden
				}
				lens.State, lens.Reason, lens.Active = domain.RuleActive, cmp.Or(reason, lens.Reason), true
				keepReason := cmp.Or(reason, lens.Reason, "keep lens")
				decided = lensAsRule(lens)
				return genome.PromotePolicyRequest{
					Layer: layer, LadderRung: domain.LadderProbe,
					SkipJustification: keepReason, ReasonCode: keepReason,
					Diff: domain.PolicyDiff{Reason: keepReason, UpsertLenses: []domain.Lens{lens}},
				}, nil
			}
			dropReason := dropReasonFor(lens.Author)
			decided = lensAsRule(lens)
			return genome.PromotePolicyRequest{
				Layer: layer, LadderRung: domain.LadderProbe,
				SkipJustification: dropReason, ReasonCode: dropReason,
				Diff: domain.PolicyDiff{Reason: dropReason, RemoveLensIDs: []domain.ID{ruleID}},
			}, nil
		}
		return genome.PromotePolicyRequest{}, store.ErrNotFound
	})
	decided.Version = gv.Version
	return decided, gv, err
}

// RepeatRule records that a person had to say a rule again and whether the reader's brief carried it:
// by the version pinned to the item, or for a supervisor by the version its last brief carried.
func (s *service) RepeatRule(ctx context.Context, actor domain.Principal, req RepeatRuleRequest) (domain.RuleRepetition, error) {
	return ruleMutation(ctx, s, actor, req.MessageRelay, nil, func(c command) (domain.RuleRepetition, error) {
		var out domain.RuleRepetition
		if c.relay == nil {
			return out, invalid("rule again requires --from, --quote and --source-msg-id")
		}
		_, pack, err := genome.ReadPolicyPack(ctx, c.tx, "")
		if err != nil {
			return out, err
		}
		rules := ruleSummaries(pack)
		i := slices.IndexFunc(rules, func(r domain.RuleSummary) bool { return r.Rule.ID == req.RuleID })
		if i < 0 {
			return out, store.ErrNotFound
		}
		out.Rule = rules[i]
		var version string
		var tags []string
		var item domain.ID
		roles := []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor}
		switch {
		case out.Rule.Rule.Role == domain.ReaderSupervisor || req.DossierID == nil && out.Rule.Kind == "rule" && out.Rule.Rule.ReadBy(domain.ReaderSupervisor):
			roles = []domain.RunRole{domain.ReaderSupervisor}
			member, err := resolveL3Owner(ctx, c.tx, actor, "", c.at)
			if err != nil {
				return out, err
			}
			if version, err = lastRulesRead(ctx, c.tx, member); err != nil {
				return out, err
			}
		case req.DossierID == nil:
			return out, invalid("--item is required: this rule is read by the runs of an item")
		default:
			d, err := c.tx.Dossier(ctx, *req.DossierID)
			if err != nil {
				return out, err
			}
			version, tags, item = d.PolicyPackVer, d.Tags, d.ID
		}
		out.Case = domain.RuleNotReached
		for _, role := range roles {
			if version == "" {
				break
			}
			bc, err := genome.ResolveBrief(ctx, c.tx, version, role, tags, item)
			if err != nil {
				return out, err
			}
			if bc.Carries(req.RuleID) {
				out.Case = domain.RuleNotFollowed
			}
		}
		ev := c.event(domain.EventRuleRepeated, domain.EntityGenome, req.RuleID, req.DossierID)
		ev.Detail.ReasonCode, ev.Detail.Relay = out.Case, c.relay
		if err := c.tx.AppendEvent(ctx, ev); err != nil {
			return out, err
		}
		repeated, err := withRepeats(ctx, c.tx, []domain.RuleSummary{out.Rule})
		if err != nil {
			return out, err
		}
		out.Rule = repeated[0]
		return out, nil
	})
}

// lastRulesRead returns the policy version that the member's supervisor last got in its brief, or "".
func lastRulesRead(ctx context.Context, r store.Reader, member domain.ID) (string, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{EntityID: &member, Kinds: []domain.EventKind{domain.EventL3BriefGenerated}})
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[len(rows)-1].Detail.ReasonCode, nil
}

// withRepeats adds how often each rule was said and puts the most repeated first.
func withRepeats(ctx context.Context, r store.Reader, rules []domain.RuleSummary) ([]domain.RuleSummary, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRuleRepeated}})
	if err != nil {
		return nil, err
	}
	for i := range rules {
		row := &rules[i]
		if row.Rule.Person() != "" {
			row.TimesSaid, row.LastSaidAt = 1, new(row.Rule.AddedAt)
		}
		for _, ev := range rows {
			if ev.EntityID != row.Rule.ID {
				continue
			}
			row.TimesSaid, row.LastSaidAt = row.TimesSaid+1, &ev.At
			if ev.Detail.ReasonCode == domain.RuleNotReached {
				row.NotReached++
			} else {
				row.NotFollowed++
			}
		}
	}
	slices.SortStableFunc(rules, func(a, b domain.RuleSummary) int {
		return cmp.Compare(b.NotReached+b.NotFollowed, a.NotReached+a.NotFollowed)
	})
	return rules, nil
}

// ruleSummaries lists the rules, anti-patterns and changed lenses of a policy pack.
func ruleSummaries(pack domain.PolicyPackPayload) []domain.RuleSummary {
	out := make([]domain.RuleSummary, 0, len(pack.GlobalRules)+len(pack.AntiPatterns))
	for _, rule := range pack.GlobalRules {
		out = append(out, domain.RuleSummary{Kind: "rule", Rule: rule})
	}
	for _, ap := range pack.AntiPatterns {
		out = append(out, domain.RuleSummary{Kind: "anti_pattern", Rule: antiPatternAsRule(ap)})
	}
	for _, l := range slices.Concat(pack.ReviewLenses, pack.AuditLenses) {
		if l.State != domain.RuleComparing && l.State != domain.RulePendingApproval && l.Version == 0 && l.SourceProposalID == nil {
			continue
		}
		kind := "review_lens"
		if l.Kind == "audit" {
			kind = "audit_lens"
		}
		out = append(out, domain.RuleSummary{Kind: kind, Rule: lensAsRule(l)})
	}
	return out
}

func (s *service) Rules(ctx context.Context) ([]domain.RuleSummary, error) {
	return read(ctx, s.viewDB(), func(r store.Reader) ([]domain.RuleSummary, error) {
		_, active, err := genome.ReadPolicyPack(ctx, r, "")
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return []domain.RuleSummary{}, nil
			}
			return nil, err
		}
		if err := s.markStaleRules(ctx, r, active.GlobalRules, utc(s.clock.Now())); err != nil {
			return nil, err
		}
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return nil, err
		}
		roles := []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor}
		gm := genome.New(nil)
		cache := map[string]genome.BriefContext{}
		brief := func(ver string, role domain.RunRole, tags []string) genome.BriefContext {
			sortedTags := slices.Clone(tags)
			slices.Sort(sortedTags)
			key := ver + "|" + string(role) + "|" + strings.Join(sortedTags, ",")
			if bc, ok := cache[key]; ok {
				return bc
			}
			bc, _ := gm.BriefContext(ctx, r, ver, role, sortedTags)
			cache[key] = bc
			return bc
		}
		items, controls := map[domain.ID]int{}, map[domain.ID]int{}
		tally := func(seen, applied map[domain.ID]bool, id domain.ID, state domain.RuleState) {
			if seen[id] {
				return
			}
			seen[id] = true
			if applied[id] {
				items[id]++
			} else if state == domain.RuleComparing {
				controls[id]++
			}
		}
		for _, d := range dossiers {
			if d.PolicyPackVer == "" {
				continue
			}
			seen := map[domain.ID]bool{}
			for _, role := range roles {
				base := brief(d.PolicyPackVer, role, d.Tags)
				applied := base.ForItem(d.ID)
				appliedIDs := map[domain.ID]bool{}
				for _, rule := range applied.GlobalRules {
					appliedIDs[rule.ID] = true
				}
				for _, ap := range applied.AntiPatterns {
					appliedIDs[ap.ID] = true
				}
				for _, l := range applied.Lenses {
					appliedIDs[l.ID] = true
				}
				for _, rule := range base.GlobalRules {
					tally(seen, appliedIDs, rule.ID, rule.State)
				}
				for _, ap := range base.AntiPatterns {
					tally(seen, appliedIDs, ap.ID, ap.State)
				}
				for _, l := range base.Lenses {
					tally(seen, appliedIDs, l.ID, l.State)
				}
			}
		}
		comparisons, err := evolution.EvaluateComparisons(ctx, r, utc(s.clock.Now()))
		if err != nil {
			return nil, err
		}
		pools, err := r.Pools(ctx, nil)
		if err != nil {
			return nil, err
		}
		runs, err := r.ActiveRuns(ctx)
		if err != nil {
			return nil, err
		}
		out := ruleSummaries(active)
		for i := range out {
			out[i].Items, out[i].ControlItems = items[out[i].Rule.ID], controls[out[i].Rule.ID]
			if out[i].Kind == "rule" {
				out[i].Wait = ruleWait(active, out[i].Rule, pools, runs)
			}
		}
		for i := range comparisons {
			comp := &comparisons[i]
			if at := slices.IndexFunc(out, func(row domain.RuleSummary) bool { return row.Rule.ID == comp.ChangeID }); at >= 0 {
				out[at].Comparison = comp
			} else if comp.StoppedAt != nil {
				out = append(out, domain.RuleSummary{
					Kind: comp.Kind, Rule: domain.GlobalRule{ID: comp.ChangeID, Text: comp.Text, State: domain.RuleStopped, AddedAt: comp.WindowEndsAt.Add(-genome.RuleCompareWindow)},
					Items: comp.With.Items, ControlItems: comp.Without.Items, Comparison: comp,
				})
			}
		}
		return withRepeats(ctx, r, out)
	})
}

func (c command) sweepComparingChanges() error {
	if c.s.cfg.Genome == nil {
		return nil
	}
	comparisons, err := evolution.EvaluateComparisons(c.ctx, c.tx, c.at)
	if err != nil {
		return err
	}
	var diff domain.PolicyDiff
	var reasons []string
	var stopped []domain.RuleComparison
	for _, comp := range comparisons {
		if comp.StoppedAt != nil {
			continue
		}
		switch comp.Verdict {
		case evolution.ComparisonVerdictStopWorse:
			switch comp.Kind {
			case "rule":
				diff.RemoveGlobalRuleIDs = append(diff.RemoveGlobalRuleIDs, comp.ChangeID)
			case "anti_pattern":
				diff.RemoveAntiPatternIDs = append(diff.RemoveAntiPatternIDs, comp.ChangeID)
			default:
				diff.RemoveLensIDs = append(diff.RemoveLensIDs, comp.ChangeID)
			}
			reasons = append(reasons, comp.Summary)
			stopped = append(stopped, comp)
		case evolution.ComparisonVerdictProposeKeep, evolution.ComparisonVerdictProposeRemove:
			if err := c.notifyRuleComparison(comp); err != nil {
				return err
			}
		}
	}
	if len(stopped) == 0 {
		return nil
	}
	reason := evolution.ComparisonStoppedPrefix + strings.Join(reasons, "; ")
	diff.Reason = reason
	if _, err := c.s.cfg.Genome.PromotePolicyPack(c.ctx, c.tx, l0, genome.PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
		SkipJustification: reason, ReasonCode: reason, Diff: diff,
	}, c.at); err != nil {
		return err
	}
	for _, comp := range stopped {
		if err := c.notifyRuleComparison(comp); err != nil {
			return err
		}
	}
	return nil
}

func (c command) digestComparisonLine() string {
	comparisons, err := evolution.EvaluateComparisons(c.ctx, c.tx, c.at)
	if err != nil || len(comparisons) == 0 {
		return ""
	}
	parts := make([]string, len(comparisons))
	for i, comp := range comparisons {
		parts[i] = fmt.Sprintf("%s: %s", comp.ChangeID, evolution.FormatComparison(comp))
	}
	return "Rule comparisons: " + strings.Join(parts, "; ")
}

func (c command) notifyRuleComparison(comp domain.RuleComparison) error {
	owners, err := c.digestAddressees()
	if err != nil || len(owners) == 0 {
		return err
	}
	rootKey := "rule_comparison:" + string(comp.ChangeID) + ":" + comp.Verdict
	msg := "Rule " + string(comp.ChangeID) + ": " + evolution.FormatComparison(comp)
	for _, owner := range owners {
		if _, err := c.upsertOperationalAlert(domain.AlertRuleComparison, rootKey, owner, domain.InboxP1, msg, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func (c command) resolveRuleComparisonAlerts(ruleID domain.ID) error {
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	prefix := "rule_comparison:" + string(ruleID) + ":"
	for _, alert := range alerts {
		if alert.Kind != domain.AlertRuleComparison || !strings.HasPrefix(alert.RootCauseKey, prefix) {
			continue
		}
		resolvedAt := c.at
		alert.State, alert.ResolvedAt = domain.AlertResolved, &resolvedAt
		ev := c.event(domain.EventAlertResolved, domain.EntityAlert, alert.ID, nil)
		ev.Detail.ReasonCode = "rule_decided"
		if err := c.tx.UpdateAlert(c.ctx, domain.AlertOpen, alert, ev); err != nil {
			return err
		}
	}
	return nil
}

func validProposalState(state domain.ProposalState) bool {
	switch state {
	case domain.ProposalDraft, domain.ProposalAwaitingApproval, domain.ProposalPromoted,
		domain.ProposalRejected, domain.ProposalExpired, domain.ProposalRolledBack:
		return true
	default:
		return false
	}
}

func (s *service) Proposals(ctx context.Context, state *domain.ProposalState) ([]domain.Proposal, error) {
	if state != nil && !validProposalState(*state) {
		return nil, invalid("unknown proposal state")
	}
	return read(ctx, s.viewDB(), func(r store.Reader) ([]domain.Proposal, error) {
		rows, err := r.Proposals(ctx, state)
		return domain.NonNilSlice(rows), err
	})
}

func (s *service) EvolutionView(ctx context.Context) (domain.EvolutionView, error) {
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.EvolutionView, error) {
		asOf := utc(s.clock.Now())
		routerVersions, err := r.GenomeVersions(ctx, domain.TrackRouterState)
		if err != nil {
			return domain.EvolutionView{}, err
		}
		policyVersions, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
		if err != nil {
			return domain.EvolutionView{}, err
		}
		activeRouter, activePolicy, err := activeGenomes(ctx, r)
		if err != nil {
			return domain.EvolutionView{}, err
		}
		policy, err := activePolicyPayload(activePolicy)
		if err != nil {
			return domain.EvolutionView{}, err
		}

		var coldStartActive bool
		var coldStartUntil *time.Time
		if s.cfg.Genome != nil {
			coldStartActive, coldStartUntil, err = s.cfg.Genome.IsColdStart(ctx, r, asOf)
			if err != nil {
				return domain.EvolutionView{}, err
			}
			if err := s.markStaleRules(ctx, r, policy.GlobalRules, asOf); err != nil {
				return domain.EvolutionView{}, err
			}
		}

		proposals, err := r.Proposals(ctx, nil)
		if err != nil {
			return domain.EvolutionView{}, err
		}
		proposals = slices.Clone(proposals)
		for i := range proposals {
			p := &proposals[i]
			p.NamedFailures = domain.NonNilSlice(p.NamedFailures)
			if p.ReplayReport != nil {
				report := *p.ReplayReport
				report.NamedCasesImproved = domain.NonNilSlice(report.NamedCasesImproved)
				report.NamedCasesRegress = domain.NonNilSlice(report.NamedCasesRegress)
				p.ReplayReport = &report
			}
		}
		for i := range policy.AntiPatterns {
			policy.AntiPatterns[i].Tags = domain.NonNilSlice(policy.AntiPatterns[i].Tags)
		}
		for i := range policy.VerifierScripts {
			policy.VerifierScripts[i].Tags = domain.NonNilSlice(policy.VerifierScripts[i].Tags)
		}
		rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
			domain.EventRouterUpdated, domain.EventRouterRolledBack,
			domain.EventProposalCreated, domain.EventProposalStageChanged, domain.EventProposalExpired,
			domain.EventPolicyPromoted, domain.EventPolicyRolledBack,
			domain.EventShadowRecorded, domain.EventForbiddenZoneBlocked,
		}})
		if err != nil {
			return domain.EvolutionView{}, err
		}
		evidence := domain.EmptyEvidence()
		for _, row := range rows {
			evidence.EventIDs = append(evidence.EventIDs, row.EventID)
		}

		blockers := map[domain.ID]string{}
		tally := map[string]int{}
		for _, p := range proposals {
			reason := proposalBlocker(p)
			if reason == "" {
				continue
			}
			blockers[p.ID] = reason
			tally[reason]++
		}
		top := make([]domain.BlockerTally, 0, len(tally))
		for reason, count := range tally {
			top = append(top, domain.BlockerTally{Reason: reason, Count: count})
		}
		slices.SortFunc(top, func(a, b domain.BlockerTally) int {
			if a.Count != b.Count {
				return b.Count - a.Count
			}
			return strings.Compare(a.Reason, b.Reason)
		})
		if len(blockers) == 0 {
			blockers = nil
		}

		comparisons, err := evolution.EvaluateComparisons(ctx, r, asOf)
		if err != nil {
			return domain.EvolutionView{}, err
		}

		return evolution.WithTrackStatus(ctx, r, domain.EvolutionView{
			ContractVersion:  domain.ReadContractVersion,
			AsOf:             asOf,
			ColdStartActive:  coldStartActive,
			ColdStartUntil:   coldStartUntil,
			LearnedRouting:   policy.Autonomy.LearnedRoutingEnabled(),
			ActiveRouter:     activeRouter,
			ActivePolicy:     activePolicy,
			RouterTrajectory: domain.NonNilSlice(routerVersions),
			PolicyVersions:   domain.NonNilSlice(policyVersions),
			Proposals:        domain.NonNilSlice(proposals),
			Comparisons:      comparisons,
			GlobalRules:      domain.NonNilSlice(policy.GlobalRules),
			AntiPatterns:     domain.NonNilSlice(policy.AntiPatterns),
			VerifierScripts:  domain.NonNilSlice(policy.VerifierScripts),
			AuditLenses:      domain.NonNilSlice(policy.AuditLenses),
			ForbiddenZone:    slices.Clone(domain.ForbiddenZoneTargets),
			Evidence:         evidence,
			ProposalBlockers: blockers,
			TopBlockers:      top,
		})
	})
}

// markStaleRules flags the deletion candidates among rules.
func (s *service) markStaleRules(ctx context.Context, r store.Reader, rules []domain.GlobalRule, at time.Time) error {
	if s.cfg.Genome == nil {
		return nil
	}
	stale, err := s.cfg.Genome.StaleRules(ctx, r, at)
	for i := range rules {
		rules[i].DeletionCandidate = slices.ContainsFunc(stale, func(c domain.GlobalRule) bool { return c.ID == rules[i].ID })
	}
	return err
}

func proposalBlocker(p domain.Proposal) string {
	switch p.State {
	case domain.ProposalDraft:
		return "awaiting comparison slot"
	case domain.ProposalAwaitingApproval:
		return "awaiting human approval"
	default:
		return ""
	}
}

func (c command) ensureGenome() error {
	if c.s.cfg.Genome == nil {
		return nil
	}
	return c.s.cfg.Genome.EnsureSeeded(c.ctx, c.tx, c.at)
}

func (s *service) recordForbiddenZoneBlocked(ctx context.Context, actor domain.Principal, entity domain.EntityKind, id domain.ID, dossier *domain.ID, reason string) {
	if !authenticated(actor) {
		return
	}
	_ = s.update(ctx, l0, func(c command) error {
		ev := domain.AuditRow{
			EventID:    s.ids.NewID(),
			Kind:       domain.EventForbiddenZoneBlocked,
			EntityKind: entity,
			EntityID:   id,
			DossierID:  dossier,
			Actor:      actor,
			At:         c.at,
			Detail:     domain.EventDetail{ReasonCode: reason},
		}
		return c.tx.AppendEvent(ctx, ev)
	})
}

func (c command) normalizedRunCost(d domain.Dossier, run domain.Run) float64 {
	cost := run.ReservedCost
	if run.Cost != nil {
		cost = *run.Cost
	}
	if cost <= 0 {
		return 0
	}
	scale := 10.0
	if d.Budget.CostCap != nil && *d.Budget.CostCap > 0 {
		scale = *d.Budget.CostCap
	} else if policy, err := c.tx.BudgetPolicy(c.ctx, "team"); err == nil && policy.DefaultRunCap != nil && *policy.DefaultRunCap > 0 {
		scale = *policy.DefaultRunCap
	}
	return max(0.0, min(1.0, cost/scale))
}

func (c command) observeReceipt(d domain.Dossier, run domain.Run, errClass string) error {
	if c.s.cfg.Genome == nil || run.ShadowProposalID != nil || run.SampleReview() || run.DossierID == nil {
		return nil
	}
	if run.Role == domain.RunMerge || run.Role == domain.RunProposer {
		return nil
	}
	if !qualityReceipt(errClass) || (*run.Outcome != domain.RunSucceeded && *run.Outcome != domain.RunFailed) {
		return nil
	}
	return c.observeRouter(d, run, *run.Outcome == domain.RunSucceeded && (run.Role != domain.RunWorker || d.ReworkCount == 0))
}

func qualityReceipt(errClass string) bool {
	return errClass == "" || errClass == "failure"
}

func (c command) observeAcceptance(d domain.Dossier, passed bool) error {
	if c.s.cfg.Genome == nil {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{
		domain.EventRunCompleted, domain.EventRouterUpdated, domain.EventIntentRevised, domain.EventDossierStateChanged,
	}})
	if err != nil {
		return err
	}
	matches := make(map[domain.ID]bool)
	observed := make(map[domain.ID]bool)
	var deliveredBy domain.ID
	firstAttempt := d.ReworkCount == 0
	hash := d.Delivery.ArtifactSHA256
	for _, row := range rows {
		switch row.Kind {
		case domain.EventRunCompleted:
			if qualityReceipt(row.Detail.ReasonCode) && slices.Contains(row.Detail.ArtifactHashes, hash) {
				matches[row.EntityID] = true
			}
		case domain.EventRouterUpdated:
			for _, id := range row.Detail.RelatedIDs {
				observed[id] = true
			}
		case domain.EventIntentRevised:
			firstAttempt = d.ReworkCount == 0
			deliveredBy = ""
		case domain.EventDossierStateChanged:
			if row.Detail.ReasonCode == "acceptance_failed" {
				firstAttempt = false
			}
			if slices.Contains(row.Detail.ArtifactHashes, hash) {
				switch row.Detail.ReasonCode {
				case "run_receipt":
					if len(row.Detail.RelatedIDs) == 1 {
						deliveredBy = row.Detail.RelatedIDs[0]
					}
				case "observed_commit":
					deliveredBy = ""
				}
			}
		}
	}
	if len(matches) == 0 {
		return nil
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	var worker domain.Run
	for _, run := range runs {
		if !matches[run.ID] || (deliveredBy != "" && run.ID != deliveredBy) ||
			run.Role != domain.RunWorker || run.ShadowProposalID != nil || run.IntentRev != d.Intent.Rev ||
			run.EndedAt == nil || run.Outcome == nil || *run.Outcome != domain.RunSucceeded {
			continue
		}
		// Observed deliveries can be attributed only if a single receipt proves the match.
		if worker.ID != "" {
			return nil
		}
		worker = run
	}
	if worker.ID == "" || observed[worker.ID] {
		return nil
	}
	return c.observeRouter(d, worker, passed && firstAttempt)
}

func (c command) observeRouter(d domain.Dossier, run domain.Run, firstPass bool) error {
	if err := c.ensureGenome(); err != nil {
		return err
	}
	_, _, err := c.s.cfg.Genome.UpdateRouterState(c.ctx, c.tx, genome.RouterUpdateInput{
		Run:            run,
		Dossier:        d,
		FirstPassOK:    firstPass,
		NormalizedCost: c.normalizedRunCost(d, run),
		Now:            c.at,
	})
	return err
}

// Shadow pairing caps bound how much a single proposal can spend sweeping shadow runs: at most
// maxConcurrentShadowPairs in flight at once, and maxTotalShadowPairs ever enqueued for it. The
// proposerDecodeFailureLimit is the number of failed-decode proposer runs a signal fingerprint
// tolerates before it is treated as declined (no immediate re-queue) until its signal set
// changes. A proposer run whose output could not be parsed into a ProposalDraft is otherwise
// indistinguishable from one that never ran, so without this the same unparsable brief keeps
// going back to a strong model every sweep.
const proposerDecodeFailureLimit = 2

// proposerDecodeFailurePrefix matches the failReceipt message nodeagent records when a
// proposer's output fails to decode (internal/nodeagent/audit_evolution.go finishProposerRun).
const proposerDecodeFailurePrefix = "decode proposer output:"

// proposerFailureWait is how long no proposer run is queued after a failed one.
const proposerFailureWait = time.Hour

func (c command) sweepProposerTriggers() error {
	if c.s.cfg.Evolution == nil || c.s.cfg.Dispatch == nil {
		return nil
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	succeeded := make(map[domain.ID]bool)
	failed := make(map[domain.ID]bool)
	for _, r := range runs {
		if r.Role != domain.RunProposer {
			continue
		}
		if r.EndedAt == nil {
			return nil
		}
		if r.Outcome == nil {
			continue
		}
		switch *r.Outcome {
		case domain.RunSucceeded:
			succeeded[r.ID] = true
		case domain.RunFailed:
			if c.at.Sub(*r.EndedAt) < proposerFailureWait {
				return nil
			}
			failed[r.ID] = true
		}
	}
	if last := c.s.proposerCheck.Load(); last != 0 && c.at.Sub(time.Unix(0, last)) < c.s.cfg.ProposerCheckInterval && !c.at.Before(time.Unix(0, last)) {
		return nil
	}
	c.s.proposerCheck.Store(c.at.UnixNano())
	triggers, err := c.s.cfg.Evolution.CheckProposerTriggers(c.ctx, c.tx, c.at)
	if err != nil {
		return err
	}
	if len(triggers) == 0 {
		return nil
	}
	proposals, err := c.tx.Proposals(c.ctx, nil)
	if err != nil {
		return err
	}
	declined, err := c.declinedFingerprints(succeeded, failed, proposals)
	if err != nil {
		return err
	}
	for _, tr := range triggers {
		fingerprint := tr.Fingerprint()
		// A successful null stays ineligible until the evidence changes.
		// Rejected proposals and lost leases keep the existing retry path.
		if declined[fingerprint] || proposalCoversTrigger(proposals, tr) {
			continue
		}
		pools, err := c.currentPools()
		if err != nil {
			return err
		}
		_, err = c.enqueueRun(nil, dispatch.EnqueueRequest{
			Role:               domain.RunProposer,
			Provenance:         domain.RunFromScheduled,
			Pools:              pools,
			Now:                c.at,
			TriggerKind:        "signal_cluster",
			TriggerFingerprint: fingerprint,
			BriefOverride:      tr.Brief,
		})
		return err
	}
	return nil
}

func (c command) declinedFingerprints(succeeded, failed map[domain.ID]bool, proposals []domain.Proposal) (map[string]bool, error) {
	submitted := make(map[domain.ID]bool, len(proposals))
	for _, p := range proposals {
		if p.ProposerRunID != nil {
			submitted[*p.ProposerRunID] = true
		}
	}
	declined := make(map[string]bool, len(succeeded))
	if len(succeeded) == 0 && len(failed) == 0 {
		return declined, nil
	}

	// A failed run only counts toward the decode-failure limit when it failed to decode: other
	// failures (quota, auth, environment, a rejected proposal) are retried after
	// proposerFailureWait.
	decodeFailed := make(map[domain.ID]bool, len(failed))
	if len(failed) > 0 {
		completions, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunCompleted}})
		if err != nil {
			return nil, err
		}
		for _, row := range completions {
			if !failed[row.EntityID] || row.Detail.ReasonCode != "failure" {
				continue
			}
			for _, change := range row.Detail.Changes {
				if change.Field != domain.ReceiptErrorMessageField {
					continue
				}
				var message string
				if err := json.Unmarshal(change.After, &message); err != nil {
					return nil, err
				}
				if strings.HasPrefix(message, proposerDecodeFailurePrefix) {
					decodeFailed[row.EntityID] = true
				}
			}
		}
	}

	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunQueued}})
	if err != nil {
		return nil, err
	}
	decodeFailureCounts := make(map[string]int)
	for _, row := range rows {
		// A successful null stays ineligible until the evidence changes. A decode failure
		// instead counts as an attempt and only declines its fingerprint after the limit.
		nullDecline := succeeded[row.EntityID] && !submitted[row.EntityID]
		decodeFailure := decodeFailed[row.EntityID]
		if !nullDecline && !decodeFailure {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field != "trigger_fingerprint" {
				continue
			}
			var fingerprint string
			if err := json.Unmarshal(change.After, &fingerprint); err != nil {
				return nil, err
			}
			if nullDecline {
				declined[fingerprint] = true
			}
			if decodeFailure {
				decodeFailureCounts[fingerprint]++
				if decodeFailureCounts[fingerprint] >= proposerDecodeFailureLimit {
					declined[fingerprint] = true
				}
			}
		}
	}
	return declined, nil
}

func proposalCoversTrigger(proposals []domain.Proposal, tr evolution.ProposerTrigger) bool {
	for _, p := range proposals {
		if p.State == domain.ProposalRejected || p.State == domain.ProposalExpired || p.State == domain.ProposalRolledBack {
			continue
		}
		if tr.MatchesProposal(p) {
			return true
		}
	}
	return false
}

func (c command) sweepWaitingProposals() error {
	if c.s.cfg.Evolution == nil {
		return nil
	}
	return c.s.cfg.Evolution.TryStartWaiting(c.ctx, c.tx, c.at)
}

func (c command) sweepRouterRegression() error {
	if c.s.cfg.Genome == nil {
		return nil
	}
	_, err := c.s.cfg.Genome.CheckRouterRegression(c.ctx, c.tx, c.at)
	return err
}
