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
	"github.com/teuet/teuet/internal/evolution"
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
		return opResult{data: rows, text: formatRules(rows)}, nil
	})
}

func formatRules(rows []domain.RuleSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Rules (%d)\n", len(rows))
	for _, r := range rows {
		items := pick(r.Comparison != nil, fmt.Sprintf("items=%d/%d", r.Items, r.Items+r.ControlItems), fmt.Sprintf("items=%d", r.Items))
		scope := orDash(string(r.Rule.Role))
		if r.Kind != "" && r.Kind != "rule" {
			scope = r.Kind
		}
		said := ""
		if person := r.Rule.Person(); person != "" {
			said = fmt.Sprintf("  from=%s", person)
			if r.Rule.Relay.Quote != "" {
				said += fmt.Sprintf(" quote=%q", r.Rule.Relay.Quote)
			}
		}
		if r.TimesSaid > 0 {
			said += "  " + r.RuleRepeats.String()
		}
		if r.Measure != nil {
			said += "  " + r.Measure.String()
		}
		fmt.Fprintf(&b, "  %s  [%s]  for=%s  v%d  %s  by=%s%s  %s  why=%q  %q\n",
			nodeDisplayID(r.Rule.ID), cmp.Or(string(r.Rule.State), string(domain.RuleActive)), scope, r.Rule.Version,
			r.Rule.AddedAt.UTC().Format(time.DateOnly), orDash(string(r.Rule.Author.ID)), said, items, r.Rule.Reason, r.Rule.Text)
		if r.Comparison != nil {
			fmt.Fprintf(&b, "    %s\n", evolution.FormatComparison(*r.Comparison))
		}
		if r.Wait != "" {
			fmt.Fprintf(&b, "    waits: %s\n", r.Wait)
		}
	}
	return b.String()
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

// ruleRelay registers the flags that name the person whose words a supervisor passes on.
func ruleRelay(p *options) func(context.Context, *operator) (domain.MessageRelay, error) {
	from := p.String("from", "", "member whose words these are (supervisor only)")
	source := p.String("source-msg-id", "", "message ID of those words")
	quote := p.String("quote", "", "the exact words")
	return func(ctx context.Context, s *operator) (domain.MessageRelay, error) {
		relay := domain.MessageRelay{OnBehalfOf: domain.ID(strings.TrimSpace(*from)), SourceMsgID: strings.TrimSpace(*source), Quote: strings.TrimSpace(*quote)}
		var err error
		if relay.OnBehalfOf != "" {
			relay.OnBehalfOf, err = resolveID(ctx, s, domain.EntityMember, relay.OnBehalfOf)
		}
		return relay, err
	}
}

// ruleID resolves a full or short rule ID among rows.
func ruleID(rows []domain.RuleSummary, raw string) (domain.ID, error) {
	return matchID(domain.EntityGenome, domain.ID(strings.TrimSpace(raw)), mapList(rows, func(r domain.RuleSummary) domain.ID { return r.Rule.ID }))
}

// ruleChanged is the result of a rule command. For a supervisor it ends with the line to pass on.
func ruleChanged(s *operator, gv domain.GenomeVersion, rule domain.GlobalRule, relay domain.MessageRelay, existing []domain.RuleSummary, did string) opResult {
	out := struct {
		domain.GenomeVersion
		Rule     domain.GlobalRule    `json:"rule"`
		Existing []domain.RuleSummary `json:"existing_rules,omitempty"`
		Tell     string               `json:"tell,omitempty"`
	}{GenomeVersion: gv, Rule: rule, Existing: existing}
	text := fmt.Sprintf("rule %s %s\n", nodeDisplayID(rule.ID), did)
	if len(existing) > 0 {
		text = formatRules(existing) + "If one of these already says it, drop the new one and use teuet rule again.\n" + text
	}
	if s.actor.Kind == domain.PrincipalL3 {
		out.Tell = fmt.Sprintf("Tell %s: rule %s %s: %q.", cmp.Or(string(relay.OnBehalfOf), "the person you work for"), nodeDisplayID(rule.ID), did, rule.Text)
		if relay.Quote != "" {
			out.Tell += fmt.Sprintf(" Quote: %q.", relay.Quote)
		}
		if rule.Stricter {
			out.Tell += " It only makes reviews stricter."
		}
		switch {
		case strings.HasPrefix(did, "dropped"):
		case rule.State == domain.RulePendingApproval:
			out.Tell += fmt.Sprintf(" It waits for your approval: teuet rule keep %s", nodeDisplayID(rule.ID))
		default:
			out.Tell += fmt.Sprintf(" To veto it: teuet rule drop %s", nodeDisplayID(rule.ID))
		}
		text += out.Tell + "\n"
	}
	return opResult{data: out, text: text}
}

func ruleAddOperation(p *options, args []string) (parsedOp, error) {
	role, why := p.text("for", "readers, comma-separated: worker, reviewer, coordinator, supervisor"), p.String("why", "", "items or reason; a person's rule needs none")
	forAll, replace := p.Bool("all", false, "apply to all new items"), p.String("replace", "", "rule ID to replace")
	stricter := p.Bool("stricter", false, "state that a person's rule for reviewers makes no review looser; without it the rule waits for their approval")
	relayOf := ruleRelay(p)
	checkPos := requireOnePositional(p, "rule add requires rule text")
	return p.build(args, func() error {
		if err := checkPos(); err != nil {
			return err
		}
		if _, ok := genome.ParseRuleRole(domain.RunRole(*role)); !ok {
			return errors.New("--for must be worker, reviewer, coordinator, or supervisor")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		relay, err := relayOf(ctx, s)
		if err != nil {
			return opResult{}, err
		}
		rows, err := s.l0.Rules(ctx)
		if err != nil {
			return opResult{}, err
		}
		req := kernel.AddRuleRequest{
			MessageRelay: relay, Text: strings.TrimSpace(p.positionals[0]), Role: domain.RunRole(*role),
			Why: strings.TrimSpace(*why), ForAll: *forAll, Stricter: *stricter,
		}
		if id := domain.ID(strings.TrimSpace(*replace)); id != "" {
			if resolved, err := ruleID(rows, *replace); err == nil {
				id = resolved
			}
			req.ReplaceRuleID = &id
		}
		rule, gv, err := s.l0.AddRule(ctx, s.actor, req)
		if err != nil {
			return opResult{}, err
		}
		existing := slices.DeleteFunc(rows, func(r domain.RuleSummary) bool {
			return r.Kind != "rule" || r.Rule.State == domain.RuleStopped || !slices.ContainsFunc(genome.RuleReaders, func(reader domain.RunRole) bool {
				return r.Rule.ReadBy(reader) && rule.ReadBy(reader)
			})
		})
		return ruleChanged(s, gv, rule, relay, existing, fmt.Sprintf("added (%s, for=%s, %s)", rule.State, rule.Role, gv.Label)), nil
	})
}

func ruleAgainOperation(p *options, args []string) (parsedOp, error) {
	item := p.String("item", "", "item it was said about (not needed for a rule for supervisors)")
	relayOf := ruleRelay(p)
	return p.build(args, requireOnePositional(p, "rule ID is required"), func(ctx context.Context, s *operator, _ string) (opResult, error) {
		relay, err := relayOf(ctx, s)
		if err != nil {
			return opResult{}, err
		}
		rows, err := s.l0.Rules(ctx)
		if err != nil {
			return opResult{}, err
		}
		req := kernel.RepeatRuleRequest{MessageRelay: relay}
		if req.RuleID, err = ruleID(rows, p.positionals[0]); err != nil {
			return opResult{}, err
		}
		if raw := domain.ID(strings.TrimSpace(*item)); raw != "" {
			id, err := resolveID(ctx, s, domain.EntityDossier, raw)
			if err != nil {
				return opResult{}, err
			}
			req.DossierID = &id
		}
		out, err := s.l0.RepeatRule(ctx, s.actor, req)
		if err != nil {
			return opResult{}, err
		}
		widen := ""
		if out.Widening != nil {
			widen = fmt.Sprintf("\n%s: teuet proposal approve %s", out.Widening.Title, out.Widening.ID)
		}
		return summary(out, "rule %s repeated (%s): %s%s", nodeDisplayID(req.RuleID), strings.ReplaceAll(out.Case, "_", " "), out.Rule.RuleRepeats, widen), nil
	})
}

func ruleDecideOperation(p *options, args []string, keep bool) (parsedOp, error) {
	reason := p.String("reason", "", "optional reason")
	relayOf := ruleRelay(p)
	return p.build(args, requireOnePositional(p, "rule ID is required"), func(ctx context.Context, s *operator, _ string) (opResult, error) {
		relay, err := relayOf(ctx, s)
		if err != nil {
			return opResult{}, err
		}
		rows, err := s.l0.Rules(ctx)
		if err != nil {
			return opResult{}, err
		}
		id, err := ruleID(rows, p.positionals[0])
		if err != nil {
			return opResult{}, err
		}
		rule, gv, err := s.l0.DecideRule(ctx, s.actor, id, keep, strings.TrimSpace(*reason), relay)
		if err != nil {
			return opResult{}, err
		}
		return ruleChanged(s, gv, rule, relay, nil, fmt.Sprintf("%s (%s)", pick(keep, "kept", "dropped"), gv.Label)), nil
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
