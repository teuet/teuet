package kernel

import (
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

func (s *service) StartExperiment(ctx context.Context, actor domain.Principal, req StartExperimentRequest) (domain.Experiment, error) {
	if !canPlan(actor) && actor != l0 {
		return domain.Experiment{}, ErrForbidden
	}
	if !hasText(string(req.ProposalID)) {
		return domain.Experiment{}, invalid("experiment requires a proposal ID")
	}
	if s.cfg.Evolution == nil {
		return domain.Experiment{}, invalid("evolution engine is unavailable")
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Experiment, error) {
		if err := c.ensureGenome(); err != nil {
			return domain.Experiment{}, err
		}
		return s.cfg.Evolution.StartExperiment(ctx, c.tx, actor, req, c.at)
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
		restored, err := s.cfg.Genome.Rollback(ctx, c.tx, actor, req, c.at)
		if err != nil {
			return domain.GenomeVersion{}, err
		}
		if req.Track == domain.TrackPolicyPack && restored.RolledBackFrom != nil {
			if err := c.overrideRolledBackPolicyPins(fmt.Sprintf("policy-v%d", *restored.RolledBackFrom), restored.Label); err != nil {
				return domain.GenomeVersion{}, err
			}
		}
		return restored, nil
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

func (c command) overrideRolledBackPolicyPins(rolledBackLabel, restoredLabel string) error {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	for _, d := range dossiers {
		if domain.TerminalState(d.State) || d.PolicyPackVer != rolledBackLabel {
			continue
		}
		next := d
		next.PolicyPackVer = restoredLabel
		if _, err := c.save(d, next, domain.EventPolicyRolledBack, domain.EventDetail{ReasonCode: "emergency_pin_override"}); err != nil {
			return err
		}
		assignments, err := c.tx.DossierAssignments(c.ctx, d.ID)
		if err != nil {
			return err
		}
		for _, a := range assignments {
			if a.AssignedPolicyVer != rolledBackLabel {
				continue
			}
			devEv := c.event(domain.EventPolicyRolledBack, domain.EntityExperiment, a.ExperimentID, &d.ID)
			devEv.Detail.ReasonCode = "pin_deviation"
			if err := c.tx.IncrementAssignmentDeviation(c.ctx, a.ExperimentID, d.ID, devEv); err != nil {
				return err
			}
		}
	}
	return nil
}

func validProposalState(state domain.ProposalState) bool {
	switch state {
	case domain.ProposalDraft, domain.ProposalReplaying, domain.ProposalShadowing,
		domain.ProposalCanary, domain.ProposalAwaitingApproval, domain.ProposalPromoted,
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
		cooldowns := []domain.LayerCooldown{}
		if s.cfg.Genome != nil {
			coldStartActive, coldStartUntil, err = s.cfg.Genome.IsColdStart(ctx, r, asOf)
			if err != nil {
				return domain.EvolutionView{}, err
			}
			for _, layer := range []domain.EvolutionLayer{domain.LayerRouting, domain.LayerPolicy, domain.LayerAudit} {
				cd, err := s.cfg.Genome.LayerCooldown(ctx, r, layer, asOf)
				if err != nil {
					return domain.EvolutionView{}, err
				}
				if cd != nil {
					cooldowns = append(cooldowns, *cd)
				}
			}
			stale, err := s.cfg.Genome.StaleRules(ctx, r, asOf)
			if err != nil {
				return domain.EvolutionView{}, err
			}
			if len(stale) > 0 {
				staleIDs := make(map[domain.ID]bool, len(stale))
				for _, rule := range stale {
					staleIDs[rule.ID] = true
				}
				for i := range policy.GlobalRules {
					if staleIDs[policy.GlobalRules[i].ID] {
						policy.GlobalRules[i].DeletionCandidate = true
					}
				}
			}
		}

		experiments, err := r.Experiments(ctx, true)
		if err != nil {
			return domain.EvolutionView{}, err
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
			domain.EventExperimentStarted, domain.EventExperimentStopped,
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
			reason := proposalBlocker(p, coldStartActive, coldStartUntil, cooldowns, experiments, asOf)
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

		return evolution.WithTrackStatus(ctx, r, domain.EvolutionView{
			ContractVersion:   domain.ReadContractVersion,
			AsOf:              asOf,
			ColdStartActive:   coldStartActive,
			ColdStartUntil:    coldStartUntil,
			LearnedRouting:    policy.Autonomy.LearnedRoutingEnabled(),
			ActiveRouter:      activeRouter,
			ActivePolicy:      activePolicy,
			RouterTrajectory:  domain.NonNilSlice(routerVersions),
			PolicyVersions:    domain.NonNilSlice(policyVersions),
			ActiveExperiments: domain.NonNilSlice(experiments),
			LayerCooldowns:    cooldowns,
			Proposals:         domain.NonNilSlice(proposals),
			GlobalRules:       domain.NonNilSlice(policy.GlobalRules),
			AntiPatterns:      domain.NonNilSlice(policy.AntiPatterns),
			VerifierScripts:   domain.NonNilSlice(policy.VerifierScripts),
			AuditLenses:       domain.NonNilSlice(policy.AuditLenses),
			ForbiddenZone:     slices.Clone(domain.ForbiddenZoneTargets),
			Evidence:          evidence,
			ProposalBlockers:  blockers,
			TopBlockers:       top,
		})
	})
}

// proposalBlocker returns one plain-language reason an in-flight proposal is not promoting
// right now, derived from its state, the funnel locks (cold start, layer cooldown), and its
// active experiment. It returns "" for terminal proposals. It invents no vocabulary: the
// reasons mirror the funnel stages and reuse the canary report the Evolution view already shows.
func proposalBlocker(p domain.Proposal, coldStartActive bool, coldStartUntil *time.Time, cooldowns []domain.LayerCooldown, experiments []domain.Experiment, asOf time.Time) string {
	switch p.State {
	case domain.ProposalDraft:
		return "awaiting replay"
	case domain.ProposalReplaying:
		return "replay in progress"
	case domain.ProposalShadowing:
		return "awaiting shadow evidence"
	case domain.ProposalAwaitingApproval:
		return "awaiting human approval"
	case domain.ProposalCanary:
		// fall through to the canary-specific reasons below.
	default:
		return "" // terminal: promoted, rejected, expired, rolled back.
	}
	if coldStartActive {
		return "router cold start in progress"
	}
	for _, cd := range cooldowns {
		if cd.Layer == p.Layer && asOf.Before(cd.Until) {
			return "layer cooldown"
		}
	}
	var exp *domain.Experiment
	for i := range experiments {
		if experiments[i].ProposalID == p.ID {
			exp = &experiments[i]
			break
		}
	}
	if exp == nil {
		return "awaiting canary start"
	}
	switch {
	case p.CanaryReport == nil:
		return "canary gathering evidence"
	case p.CanaryReport.InsufficientSample:
		return "canary gathering samples"
	case p.CanaryReport.Treatment.ActivatedCount == 0:
		return "candidate not yet activated"
	case asOf.Before(exp.WindowEndsAt):
		return "canary window not elapsed"
	}
	return "canary evaluating"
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
// shadow report scores whatever observations land inside the cap; it does not wait for more.
const (
	maxConcurrentShadowPairs = 3
	maxTotalShadowPairs      = 10
)

// sweepShadowRuns enqueues paired shadow runs for proposals in ProposalShadowing. The shadow role
// follows the proposal's layer (SPEC §6.4-§6.5): an audit-layer proposal shadows the dossier's
// latest auditor run with another auditor run, a policy-layer proposal shadows the latest worker
// run with another worker run, and a routing-layer proposal gets no shadow run at all because the
// router already learns from every live dossier it routes, in shadow, without a dedicated pair.
// Only dossiers still open, running, or delivered are eligible: a confirmed, cancelled, or parked
// dossier is settled history that offline replay already covers, not a live pair to re-run.
func (c command) sweepShadowRuns() error {
	if c.s.cfg.Evolution == nil || c.s.cfg.Dispatch == nil {
		return nil
	}
	shadowing := domain.ProposalShadowing
	proposals, err := c.tx.Proposals(c.ctx, &shadowing)
	if err != nil || len(proposals) == 0 {
		return err
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	allRuns, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	runsByDossier := make(map[domain.ID][]domain.Run, len(dossiers))
	totalPairs := make(map[domain.ID]int, len(proposals))
	concurrentPairs := make(map[domain.ID]int, len(proposals))
	for _, r := range allRuns {
		if r.DossierID != nil {
			runsByDossier[*r.DossierID] = append(runsByDossier[*r.DossierID], r)
		}
		if r.ShadowProposalID == nil {
			continue
		}
		totalPairs[*r.ShadowProposalID]++
		if r.EndedAt == nil {
			concurrentPairs[*r.ShadowProposalID]++
		}
	}
	for _, d := range dossiers {
		if d.State != domain.DossierOpen && d.State != domain.DossierRunning && d.State != domain.DossierDelivered {
			continue
		}
		runs := runsByDossier[d.ID]
		var workerBaseline, auditorBaseline *domain.Run
		for i := range runs {
			r := &runs[i]
			if r.ShadowProposalID != nil || r.IntentRev != d.Intent.Rev || r.EndedAt == nil ||
				r.Outcome == nil || (*r.Outcome != domain.RunSucceeded && *r.Outcome != domain.RunFailed) {
				continue
			}
			switch r.Role {
			case domain.RunWorker:
				if workerBaseline == nil || r.EndedAt.After(*workerBaseline.EndedAt) {
					workerBaseline = r
				}
			case domain.RunAuditor:
				if auditorBaseline == nil || r.EndedAt.After(*auditorBaseline.EndedAt) {
					auditorBaseline = r
				}
			}
		}
		for _, p := range proposals {
			var (
				baseline *domain.Run
				role     domain.RunRole
			)
			switch p.Layer {
			case domain.LayerRouting:
				continue // the router already learns in shadow; it gets no shadow run pair.
			case domain.LayerAudit:
				baseline, role = auditorBaseline, domain.RunAuditor
			default:
				baseline, role = workerBaseline, domain.RunWorker
			}
			if baseline == nil {
				continue
			}
			if p.ShadowReport != nil && p.ShadowReport.Passed {
				continue
			}
			if !slices.Contains(p.NamedFailures, d.ID) && (p.ReplayReport == nil || baseline.EndedAt.Before(p.ReplayReport.EvaluatedAt)) {
				continue
			}
			if slices.ContainsFunc(runs, func(r domain.Run) bool {
				return r.ShadowProposalID != nil && *r.ShadowProposalID == p.ID &&
					r.ShadowOfRunID != nil && *r.ShadowOfRunID == baseline.ID &&
					(r.Outcome == nil || *r.Outcome != domain.RunLeaseLost)
			}) {
				continue
			}
			if totalPairs[p.ID] >= maxTotalShadowPairs || concurrentPairs[p.ID] >= maxConcurrentShadowPairs {
				continue
			}
			if _, err := c.enqueueRun(&d, dispatch.EnqueueRequest{
				DossierID: d.ID, Role: role, Provenance: domain.RunFromScheduled,
				Pools: pools, Now: c.at, ShadowProposalID: &p.ID, ShadowOfRunID: &baseline.ID, TriggerKind: "shadow",
			}); err != nil {
				return err
			}
			totalPairs[p.ID]++
			concurrentPairs[p.ID]++
		}
	}
	return nil
}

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

func (c command) sweepCanaryEvaluation() error {
	if c.s.cfg.Evolution == nil {
		return nil
	}
	_, err := c.s.cfg.Evolution.EvaluateExperiments(c.ctx, c.tx, c.at)
	return err
}

func (c command) sweepRouterRegression() error {
	if c.s.cfg.Genome == nil {
		return nil
	}
	_, err := c.s.cfg.Genome.CheckRouterRegression(c.ctx, c.tx, c.at)
	return err
}
