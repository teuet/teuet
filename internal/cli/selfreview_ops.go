package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func decideFindingOperation(p *options, args []string, action domain.FindingState) (parsedOp, error) {
	findingFlag := p.idArg("finding", "finding")
	reason := p.String("reason", "", "optional decision reason")
	token := p.String("action-token", "", "replay key: the same token and request returns the original result; a different request under it conflicts")
	var scheduleRework *bool
	if action == domain.FindingActed {
		scheduleRework = p.Bool("schedule-rework", false, "schedule rework carrying provenance=audit")
	}
	var sourceMsgID, quote *string
	if action == domain.FindingDismissed {
		sourceMsgID = p.String("source-msg-id", "", "human source message ID for verbatim dismissal")
		quote = p.String("quote", "", "verbatim human quote anchoring the dismissal")
	}
	var rawID domain.ID
	return p.build(args, func() (err error) {
		rawID, err = resolveIDArg("finding", "finding", *findingFlag, p.positionals)
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		findingID, err := resolveID(ctx, s, domain.EntityFinding, rawID)
		if err != nil {
			return opResult{}, err
		}
		req := kernel.DecideFindingRequest{
			FindingID:   findingID,
			Action:      action,
			Reason:      strings.TrimSpace(*reason),
			ActionToken: strings.TrimSpace(*token),
		}
		if scheduleRework != nil {
			req.ScheduleRework = *scheduleRework
		}
		if sourceMsgID != nil {
			req.SourceMsgID = strings.TrimSpace(*sourceMsgID)
		}
		if quote != nil {
			req.Quote = strings.TrimSpace(*quote)
		}
		f, err := s.l0.DecideFinding(ctx, s.actor, req)
		if err != nil {
			return opResult{}, err
		}
		f = normalizeFinding(f)
		var extra []string
		if req.ScheduleRework {
			extra = append(extra, "rework scheduled")
		}
		if f.DismissalSource != "" {
			extra = append(extra, string(f.DismissalSource))
		}
		suffix := ""
		if len(extra) > 0 {
			suffix = " (" + strings.Join(extra, ", ") + ")"
		}
		if req.Reason != "" {
			suffix += fmt.Sprintf(": %q", req.Reason)
		}
		return summary(f, "finding %s %s on dossier %s%s", shortID(f.ID), f.State, shortID(f.DossierID), suffix), nil
	})
}

func reviewBlindSampleOperation(p *options, args []string) (parsedOp, error) {
	sampleFlag := p.idArg("sample", "blind sample")
	result := p.text("result", "review outcome (reviewed_clean or missed_drift)")
	missedCat := optional(p, "missed-category", "audit category for missed_drift (intent_deviation, over_building, or misprioritization)", func(raw string) (domain.AuditCategory, error) {
		cat := domain.AuditCategory(strings.TrimSpace(raw))
		if !cat.Valid() {
			return "", errors.New("--missed-category must be intent_deviation, over_building, or misprioritization")
		}
		return cat, nil
	})
	notes := p.String("notes", "", "optional review notes")
	evidence := repeated(p, "evidence", "supporting evidence reference (repeatable)", nonempty[string])
	var rawID domain.ID
	var resState domain.BlindSampleState
	return p.build(args, func() (err error) {
		if rawID, err = resolveIDArg("sample", "blind sample", *sampleFlag, p.positionals); err != nil {
			return err
		}
		resState = domain.BlindSampleState(strings.TrimSpace(*result))
		switch resState {
		case domain.BlindSampleReviewedClean:
			if *missedCat != nil {
				return errors.New("--missed-category applies only when --result is missed_drift")
			}
		case domain.BlindSampleMissedDrift:
			if *missedCat == nil {
				return errors.New("--missed-category is required when --result is missed_drift")
			}
		default:
			return errors.New("--result must be reviewed_clean or missed_drift")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		sampleID, err := resolveID(ctx, s, domain.EntityBlindSample, rawID)
		if err != nil {
			return opResult{}, err
		}
		sample, err := s.local().ReviewBlindSample(ctx, s.actor, kernel.ReviewBlindSampleRequest{
			SampleID:       sampleID,
			Result:         resState,
			MissedCategory: *missedCat,
			Notes:          strings.TrimSpace(*notes),
			EvidenceRefs:   *evidence,
		})
		if err != nil {
			return opResult{}, err
		}
		sample.EvidenceRefs = domain.NonNilSlice(sample.EvidenceRefs)
		catSuffix := ""
		if sample.MissedCategory != nil {
			catSuffix = fmt.Sprintf(" (%s)", *sample.MissedCategory)
		}
		return summary(sample, "blind sample %s reviewed on dossier %s: %s%s", shortID(sample.ID), shortID(sample.DossierID), sample.State, catSuffix), nil
	})
}

func addEvalCaseOperation(p *options, args []string) (parsedOp, error) {
	dossierFlag := p.dossierArg()
	source := p.text("source", "ground-truth origin (correction, escaped_defect, or blind_sample)")
	category := p.text("category", "evaluation category (intent_deviation, over_building, misprioritization, or execution_defect)")
	expected := p.Bool("expected-finding", false, "whether an auditor or rule should flag this case")
	description := p.text("description", "concise description of the ground-truth case")
	evidence := repeated(p, "evidence", "supporting evidence reference (repeatable)", nonempty[string])
	tags := repeated(p, "tag", "pattern tag for offline replay matching (repeatable)", nonempty[string])
	recordedAt := optional(p, "recorded-at", "RFC3339 timestamp when the case occurred (defaults to now)", date)
	var rawDossier domain.ID
	var src domain.EvalCaseSource
	var cat domain.EvalCaseCategory
	return p.build(args, func() (err error) {
		if rawDossier, err = resolveDossierArg(*dossierFlag, p.positionals); err != nil {
			return err
		}
		src = domain.EvalCaseSource(strings.TrimSpace(*source))
		if !slices.Contains([]domain.EvalCaseSource{domain.EvalSourceCorrection, domain.EvalSourceEscapedDefect, domain.EvalSourceBlindSample}, src) {
			return errors.New("--source must be correction, escaped_defect, or blind_sample")
		}
		cat = domain.EvalCaseCategory(strings.TrimSpace(*category))
		if !slices.Contains([]domain.EvalCaseCategory{domain.EvalCategoryIntentDeviation, domain.EvalCategoryOverBuilding, domain.EvalCategoryMisprioritization, domain.EvalCategoryExecutionDefect}, cat) {
			return errors.New("--category must be intent_deviation, over_building, misprioritization, or execution_defect")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		dossierID, err := resolveID(ctx, s, domain.EntityDossier, rawDossier)
		if err != nil {
			return opResult{}, err
		}
		at := s.now()
		if *recordedAt != nil {
			at = **recordedAt
		}
		ec, err := s.l0.AddEvalCase(ctx, s.actor, kernel.AddEvalCaseRequest{
			DossierID:       dossierID,
			Source:          src,
			Category:        cat,
			ExpectedFinding: *expected,
			EvidenceRefs:    *evidence,
			Description:     strings.TrimSpace(*description),
			PatternTags:     *tags,
			RecordedAt:      at,
		})
		if err != nil {
			return opResult{}, err
		}
		ec.EvidenceRefs, ec.PatternTags = domain.NonNilSlice(ec.EvidenceRefs), domain.NonNilSlice(ec.PatternTags)
		return summary(ec, "eval case %s added for dossier %s (%s, %s, expected_finding=%t)",
			shortID(ec.ID), shortID(ec.DossierID), ec.Source, ec.Category, ec.ExpectedFinding), nil
	})
}

// evalColdStartOperation submits out-of-process auditor predictions for a candidate lens
// and records the pass/fail held-out evaluation that gates it onto the live brief (SPEC §5.7).
func evalColdStartOperation(p *options, args []string) (parsedOp, error) {
	lens := p.text("lens", "candidate audit lens ID to evaluate")
	policyPack := p.String("policy-pack", "", "policy_pack version or proposal:<id> holding the lens (defaults to the active policy_pack)")
	splitRaw := p.text("split-at", "RFC3339 UTC time splitting train history from the held-out set")
	predictionsFile := p.text("predictions", `JSON file of {"eval_case_id": "category"} predictions, or - for stdin`)
	var splitAt time.Time
	var predictions map[domain.ID]domain.AuditCategory
	return p.build(args, func() (err error) {
		if splitAt, err = date(*splitRaw); err != nil {
			return fmt.Errorf("--split-at: %w", err)
		}
		predictions, err = readColdStartPredictions(*predictionsFile)
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		report, err := s.l0.EvaluateAuditColdStart(ctx, s.actor, kernel.EvaluateColdStartRequest{
			PolicyPackVer:     strings.TrimSpace(*policyPack),
			LensID:            domain.ID(strings.TrimSpace(*lens)),
			SplitAt:           splitAt,
			PredictedFindings: predictions,
		})
		if err != nil {
			return opResult{}, err
		}
		return summary(report, "cold-start eval for lens %s on %s: %s (held_out=%d, precision=%s, catch_rate=%s)",
			shortID(report.LensID), report.PolicyPackVer, pick(report.Passed, "passed", "failed"),
			report.HeldOutCount, formatReadingFloat(report.Precision, "%.2f"), formatReadingFloat(report.CatchRate, "%.2f")), nil
	})
}

// readColdStartPredictions decodes a {eval_case_id: category} map from a file, or from stdin when path is "-".
func readColdStartPredictions(path string) (map[domain.ID]domain.AuditCategory, error) {
	path = strings.TrimSpace(path)
	var r io.Reader
	if path == "-" {
		r = os.Stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	predictions, err := strictJSON[map[domain.ID]domain.AuditCategory](r)
	if err != nil {
		return nil, fmt.Errorf("decode predictions from %s: %w", path, err)
	}
	for id, cat := range predictions {
		if !cat.Valid() {
			return nil, fmt.Errorf("predictions: eval case %s has invalid category %q", id, cat)
		}
	}
	return predictions, nil
}

func buildProposalOperation(p *options, args []string, validate func() error, run func(context.Context, *operator, domain.ID) (opResult, error)) (parsedOp, error) {
	propFlag := p.idArg("proposal", "proposal")
	var rawID domain.ID
	return p.build(args, func() error {
		var err error
		if rawID, err = resolveIDArg("proposal", "proposal", *propFlag, p.positionals); err != nil {
			return err
		}
		if validate != nil {
			return validate()
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		return run(ctx, s, rawID)
	})
}

func buildProposalMutation(p *options, args []string, validate func() error, run func(context.Context, *operator, domain.ID) (opResult, error)) (parsedOp, error) {
	return buildProposalOperation(p, args, validate, func(ctx context.Context, s *operator, rawID domain.ID) (opResult, error) {
		id, err := resolveID(ctx, s, domain.EntityProposal, rawID)
		if err != nil {
			return opResult{}, err
		}
		return run(ctx, s, id)
	})
}

func showProposalOperation(p *options, args []string) (parsedOp, error) {
	return buildProposalOperation(p, args, nil, func(ctx context.Context, s *operator, rawID domain.ID) (opResult, error) {
		proposals, err := s.l0.Proposals(ctx, nil)
		if err != nil {
			return opResult{}, err
		}
		ids := domain.OrderedIDs(mapList(proposals, func(pr domain.Proposal) domain.ID { return pr.ID }))
		resolved, err := matchID(domain.EntityProposal, rawID, ids)
		if err != nil {
			return opResult{}, err
		}
		idx := slices.IndexFunc(proposals, func(pr domain.Proposal) bool { return pr.ID == resolved })
		if idx < 0 {
			return opResult{}, fmt.Errorf("proposal: %w", store.ErrNotFound)
		}
		return proposalResult(proposals[idx], s.now()), nil
	})
}

func proposalReplayOperation(p *options, args []string) (parsedOp, error) {
	return buildProposalMutation(p, args, nil, func(ctx context.Context, s *operator, id domain.ID) (opResult, error) {
		prop, err := s.local().RunProposalReplay(ctx, s.actor, id)
		if err != nil {
			return opResult{}, err
		}
		return proposalResult(prop, s.now()), nil
	})
}

func proposalResult(p domain.Proposal, now time.Time) opResult {
	return opResult{data: p, text: formatProposal(p, now)}
}

type proposalApprovalResult struct {
	Proposal      domain.Proposal      `json:"proposal"`
	GenomeVersion domain.GenomeVersion `json:"genome_version"`
}

func approveProposalOperation(p *options, args []string) (parsedOp, error) {
	sourceMsgID := p.String("source-msg-id", "", "optional human source message ID for relayed approval")
	quote := p.String("quote", "", "optional verbatim human quote for relayed approval")
	return buildProposalMutation(p, args, nil, func(ctx context.Context, s *operator, propID domain.ID) (opResult, error) {
		prop, gv, err := s.l0.ApproveProposal(ctx, s.actor, kernel.ApproveProposalRequest{
			ProposalID:  propID,
			SourceMsgID: strings.TrimSpace(*sourceMsgID),
			Quote:       strings.TrimSpace(*quote),
		})
		if err != nil {
			return opResult{}, err
		}
		res := proposalApprovalResult{Proposal: prop, GenomeVersion: gv}
		return summary(res, "proposal %s approved; promoted %s v%d (%s)", shortID(prop.ID), gv.Track, gv.Version, gv.Label), nil
	})
}

func rejectProposalOperation(p *options, args []string) (parsedOp, error) {
	reason := p.String("reason", "", "optional rejection reason")
	return buildProposalMutation(p, args, nil, func(ctx context.Context, s *operator, propID domain.ID) (opResult, error) {
		prop, err := s.l0.RejectProposal(ctx, s.actor, kernel.RejectProposalRequest{
			ProposalID: propID,
			Reason:     strings.TrimSpace(*reason),
		})
		if err != nil {
			return opResult{}, err
		}
		reasonSuffix := ""
		if prop.DecisionReason != "" {
			reasonSuffix = fmt.Sprintf(": %q", prop.DecisionReason)
		}
		return summary(prop, "proposal %s rejected%s", shortID(prop.ID), reasonSuffix), nil
	})
}

func rollbackGenomeOperation(p *options, args []string) (parsedOp, error) {
	track := p.text("track", "genome track (router_state or policy_pack)")
	toVersion := optional(p, "to-version", "target monotonic version number (defaults to parent version)", positiveInt64)
	reason := p.String("reason", "", "optional rollback reason")
	var gt domain.GenomeTrack
	return p.build(args, func() error {
		gt = domain.GenomeTrack(strings.TrimSpace(*track))
		if gt != domain.TrackRouterState && gt != domain.TrackPolicyPack {
			return errors.New("--track must be router_state or policy_pack")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		gv, err := s.l0.RollbackGenome(ctx, s.actor, kernel.RollbackGenomeRequest{
			Track:     gt,
			ToVersion: *toVersion,
			Reason:    strings.TrimSpace(*reason),
		})
		if err != nil {
			return opResult{}, err
		}
		fromSuffix := ""
		if gv.RolledBackFrom != nil {
			fromSuffix = fmt.Sprintf(" from v%d", *gv.RolledBackFrom)
		}
		if r := strings.TrimSpace(*reason); r != "" {
			fromSuffix += fmt.Sprintf(": %q", r)
		}
		return summary(gv, "genome %s rolled back to v%d (%s)%s", gv.Track, gv.Version, gv.Label, fromSuffix), nil
	})
}

func rulesListOperation(p *options, args []string) (parsedOp, error) {
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		rows, err := s.l0.Rules(ctx)
		if err != nil {
			return opResult{}, err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Rules (%d)\n", len(rows))
		for _, r := range rows {
			items := pick(r.Rule.State == domain.RuleComparing, fmt.Sprintf("items=%d/%d", r.Items, r.Items+r.ControlItems), fmt.Sprintf("items=%d", r.Items))
			scope := orDash(string(r.Rule.Role))
			if r.Kind != "" && r.Kind != "rule" {
				scope = r.Kind
			}
			fmt.Fprintf(&b, "  %s  [%s]  for=%s  v%d  by=%s  %s  why=%q  %q\n",
				nodeDisplayID(r.Rule.ID), cmp.Or(string(r.Rule.State), string(domain.RuleActive)), scope,
				r.Rule.Version, orDash(string(r.Rule.Author.ID)), items, r.Rule.Reason, r.Rule.Text)
		}
		return opResult{data: rows, text: b.String()}, nil
	})
}

func requireOnePositional(p *options, msg string) func() error {
	p.maxPositional = 1
	return func() error {
		if len(p.positionals) != 1 || strings.TrimSpace(p.positionals[0]) == "" {
			return errors.New(msg)
		}
		return nil
	}
}

func ruleAddOperation(p *options, args []string) (parsedOp, error) {
	role, why := p.text("for", "worker, reviewer, or coordinator"), p.text("why", "items or reason")
	forAll, replace := p.Bool("all", false, "apply to all new items"), p.String("replace", "", "rule ID to replace")
	checkPos := requireOnePositional(p, "rule add requires rule text")
	return p.build(args, func() error {
		if err := checkPos(); err != nil {
			return err
		}
		if !genome.ValidRuleRole(domain.RunRole(strings.TrimSpace(*role))) {
			return errors.New("--for must be worker, reviewer, or coordinator")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		req := kernel.AddRuleRequest{Text: strings.TrimSpace(p.positionals[0]), Role: domain.RunRole(strings.TrimSpace(*role)), Why: strings.TrimSpace(*why), ForAll: *forAll}
		if id := domain.ID(strings.TrimSpace(*replace)); id != "" {
			if rows, err := s.l0.Rules(ctx); err == nil {
				if resolved, err := matchID(domain.EntityGenome, id, mapList(rows, func(r domain.RuleSummary) domain.ID { return r.Rule.ID })); err == nil {
					id = resolved
				}
			}
			req.ReplaceRuleID = &id
		}
		rule, gv, err := s.l0.AddRule(ctx, s.actor, req)
		if err != nil {
			return opResult{}, err
		}
		return summary(gv, "rule %s added (%s, for=%s, %s)", nodeDisplayID(rule.ID), rule.State, rule.Role, gv.Label), nil
	})
}

func ruleDecideOperation(p *options, args []string, keep bool) (parsedOp, error) {
	reason := p.String("reason", "", "optional reason")
	return p.build(args, requireOnePositional(p, "rule ID is required"), func(ctx context.Context, s *operator, _ string) (opResult, error) {
		rows, err := s.l0.Rules(ctx)
		if err != nil {
			return opResult{}, err
		}
		id, err := matchID(domain.EntityGenome, domain.ID(strings.TrimSpace(p.positionals[0])), mapList(rows, func(r domain.RuleSummary) domain.ID { return r.Rule.ID }))
		if err != nil {
			return opResult{}, err
		}
		_, gv, err := s.l0.DecideRule(ctx, s.actor, id, keep, strings.TrimSpace(*reason))
		if err != nil {
			return opResult{}, err
		}
		return summary(gv, "rule %s %s (%s)", nodeDisplayID(id), pick(keep, "kept", "dropped"), gv.Label), nil
	})
}

func efficiencyOperation(p *options, args []string) (parsedOp, error) {
	validate, window := windowFlags(p)
	return p.build(args, validate, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		view, err := s.l0.EfficiencyView(ctx, *window)
		if err != nil {
			return opResult{}, err
		}
		return opResult{data: view, text: formatEfficiencyView(view)}, nil
	})
}
