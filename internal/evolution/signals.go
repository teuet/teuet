package evolution

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

type clusterKey struct {
	kind       SignalKind
	patternKey string
}

type clusterBuilder struct {
	clusters map[clusterKey]*SignalCluster
	// left out names the items whose signals do not count (see collectSignals).
	leftOut map[domain.ID]bool
}

func newClusterBuilder() *clusterBuilder {
	return &clusterBuilder{clusters: make(map[clusterKey]*SignalCluster), leftOut: make(map[domain.ID]bool)}
}

func (b *clusterBuilder) add(kind SignalKind, patternKey string, weight float64, dossierID domain.ID, refs ...string) {
	if weight <= 0 || patternKey == "" || b.leftOut[dossierID] {
		return
	}
	k := clusterKey{kind: kind, patternKey: patternKey}
	c, ok := b.clusters[k]
	if !ok {
		c = &SignalCluster{Kind: kind, PatternKey: patternKey}
		b.clusters[k] = c
	}
	c.WeightedCount += weight
	if dossierID != "" {
		c.DossierIDs = append(c.DossierIDs, dossierID)
	}
	for _, ref := range refs {
		if r := strings.TrimSpace(ref); r != "" {
			c.EvidenceRefs = append(c.EvidenceRefs, r)
		}
	}
}

func (b *clusterBuilder) build() []SignalCluster {
	out := make([]SignalCluster, 0, len(b.clusters))
	for _, c := range b.clusters {
		c.DossierIDs = domain.OrderedIDs(c.DossierIDs)
		slices.Sort(c.EvidenceRefs)
		c.EvidenceRefs = slices.Compact(c.EvidenceRefs)
		if c.EvidenceRefs == nil {
			c.EvidenceRefs = []string{}
		}
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b SignalCluster) int {
		if c := cmp.Compare(b.WeightedCount, a.WeightedCount); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return cmp.Compare(a.PatternKey, b.PatternKey)
	})
	return out
}

func (e *engine) CollectSignals(ctx context.Context, r store.Reader, window domain.TimeRange, now time.Time) ([]SignalCluster, error) {
	w := domain.TimeRange{From: window.From.UTC(), To: window.To.UTC()}
	if !w.From.IsZero() && !w.To.IsZero() && w.From.After(w.To) {
		return nil, errors.New("signal window starts after it ends")
	}

	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return nil, fmt.Errorf("read dossiers: %w", err)
	}
	return e.collectSignals(ctx, r, dossiers, w, now)
}

func (e *engine) collectSignals(ctx context.Context, r store.Reader, dossiers []domain.Dossier, w domain.TimeRange, now time.Time) ([]SignalCluster, error) {
	runs, err := r.Runs(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read runs: %w", err)
	}
	runAt := make(map[domain.ID]time.Time, len(runs))
	for _, run := range runs {
		at := run.QueuedAt
		if run.EndedAt != nil {
			at = *run.EndedAt
		}
		runAt[run.ID] = at
	}

	// A proposer run belongs to no item, so it cannot honor an item's runtime exclusion:
	// the evidence leaves those items out (SPEC §4.3).
	cb := newClusterBuilder()
	for _, d := range dossiers {
		cb.leftOut[d.ID] = domain.ExcludesRuntime(d.RequiredCapabilities)
	}
	verdictsByID := make(map[domain.ID]domain.Verdict)
	steersByID := make(map[domain.ID]domain.Steer)

	for _, d := range dossiers {
		// 1. Recurring attempt failures (SPEC §4.6, §6.2).
		for _, a := range d.Attempts {
			if a.FailureClass == nil {
				continue
			}
			at := attemptTimestamp(a, d, runAt)
			if !metrics.InWindow(at, w) {
				continue
			}
			refs := append([]string{fmt.Sprintf("attempt:%s:%d", d.ID, a.AttemptNo)}, a.Verification.EvidenceRefs...)
			cb.add(SignalAttemptFailure, fmt.Sprintf("attempt_failure:%s", *a.FailureClass), 1.0, d.ID, refs...)
		}

		// 2. Verdicts and AI verdict overturns (SPEC §6.2, §7.5).
		verdicts, err := r.VerdictsIn(ctx, d.ID, w)
		if err != nil {
			return nil, fmt.Errorf("read verdicts for %s: %w", d.ID, err)
		}
		agentByArtifact := make(map[domain.Hash][]domain.Verdict)
		agents := verdicts
		if !w.From.IsZero() && slices.ContainsFunc(verdicts, humanVerdict) {
			prior, err := r.VerdictsIn(ctx, d.ID, domain.TimeRange{To: w.From})
			if err != nil {
				return nil, err
			}
			agents = append(slices.Clone(verdicts), prior...)
			// Verdicts previously arrived in ID order, including prior evidence.
			slices.SortFunc(agents, func(a, b domain.Verdict) int { return cmp.Compare(a.ID, b.ID) })
		}
		for _, v := range agents {
			verdictsByID[v.ID] = v
			if v.Provenance == domain.VerdictAgent {
				agentByArtifact[v.ArtifactSHA256] = append(agentByArtifact[v.ArtifactSHA256], v)
			}
		}
		for _, v := range verdicts {
			if !metrics.InWindow(v.CreatedAt, w) {
				continue
			}
			weight := verdictWeight(v, now)
			if weight == 0 {
				continue
			}
			if v.Decision == domain.DecisionReject || v.Decision == domain.DecisionModify {
				cb.add(SignalVerdict, verdictPatternKey(v), weight, d.ID, fmt.Sprintf("verdict:%s", v.ID))
			}
			if humanVerdict(v) {
				for _, av := range agentByArtifact[v.ArtifactSHA256] {
					if metrics.HumanVerdictOverrides(av, v, now) {
						key := fmt.Sprintf("ai_overturn:verdict:%s_to_%s", av.Decision, v.Decision)
						cb.add(SignalAIOverturn, key, weight, d.ID, fmt.Sprintf("verdict:%s", v.ID), fmt.Sprintf("verdict:%s", av.ID))
						break
					}
				}
			}
		}

		// 3. Human steer correcting a non-human steer in the same scope (AI decision overturn, SPEC §6.2, §13.2).
		steers, err := r.SteersIn(ctx, d.ID, w)
		if err != nil {
			return nil, fmt.Errorf("read steers for %s: %w", d.ID, err)
		}
		priorSteers := steers
		if slices.ContainsFunc(steers, humanStateSteer) {
			// AppliedRev orders overrides. A prior revision can have a timestamp
			// outside the window.
			priorSteers, err = r.Steers(ctx, d.ID)
			if err != nil {
				return nil, err
			}
		}
		for _, s := range steers {
			steersByID[s.ID] = s
		}
		for _, s := range steers {
			if !metrics.InWindow(s.CreatedAt, w) || !humanStateSteer(s) {
				continue
			}
			for _, prev := range priorSteers {
				if metrics.HumanSteerOverrides(prev, s) {
					cb.add(SignalAIOverturn, fmt.Sprintf("ai_overturn:steer:%s", s.Scope), 1.0, d.ID, fmt.Sprintf("steer:%s", s.ID))
					break
				}
			}
		}
	}

	// 4. Active corrections & escaped defects from audit log (SPEC §6.2, §7.5, §13.1).
	events, err := r.Audit(ctx, store.AuditFilter{Window: w})
	if err != nil {
		return nil, fmt.Errorf("read audit signals: %w", err)
	}
	for _, ev := range events {
		if !metrics.InWindow(ev.At, w) {
			continue
		}
		var dossierID domain.ID
		if ev.DossierID != nil {
			dossierID = *ev.DossierID
		} else if ev.EntityKind == domain.EntityDossier {
			dossierID = ev.EntityID
		}

		v, hasVerdict := verdictsByID[ev.EntityID]
		steer, hasSteer := steersByID[ev.EntityID]
		if ev.Detail.ActiveCorrection && ev.Detail.BlindSampleID == nil {
			var err error
			if ev.EntityKind == domain.EntityVerdict && !hasVerdict {
				v, err = r.Verdict(ctx, ev.EntityID)
			}
			if ev.EntityKind == domain.EntitySteer && !hasSteer {
				steer, err = r.Steer(ctx, ev.EntityID)
			}
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		}
		if correction, ok := metrics.ClassifyCorrection(ev, steer, v, now); ok && ev.EntityKind != domain.EntityGenome { // a repeated rule is a cause of its own
			weight := 1.0
			if ev.EntityKind == domain.EntityVerdict {
				weight = verdictWeight(v, now)
			}
			cb.add(SignalActiveCorrection, correctionPatternKey(ev), weight, correction.DossierID, fmt.Sprintf("event:%s", ev.EventID))
		}
		if ev.Kind == domain.EventDefectReported {
			key := "escaped_defect"
			if rc := normalizeToken(ev.Detail.ReasonCode); rc != "" {
				key = "escaped_defect:" + rc
			}
			cb.add(SignalEscapedDefect, key, 1.0, dossierID, fmt.Sprintf("event:%s", ev.EventID))
		}
		// Fast-track weight updates the step cap clamped (SPEC §6.2, §6.7): recurring
		// overflow on the same arm or reviewer pair is evidence for a routing-layer proposal.
		if overflows, ok := genome.DecodeRouterOverflows(ev); ok {
			for _, ov := range overflows {
				cb.add(SignalRouterOverflow, "router_overflow:"+ov.PatternKey, 1.0, dossierID, fmt.Sprintf("event:%s", ev.EventID))
			}
		}
	}

	// 5. Audit misses from blind-sample reviews (SPEC §5.6, §6.2).
	samples, err := r.BlindSamples(ctx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("read blind samples: %w", err)
	}
	for _, bs := range samples {
		if bs.State != domain.BlindSampleMissedDrift || bs.ReviewedAt == nil || !metrics.InWindow(*bs.ReviewedAt, w) {
			continue
		}
		cat := "unknown"
		if bs.MissedCategory != nil && *bs.MissedCategory != "" {
			cat = string(*bs.MissedCategory)
		}
		refs := append([]string{fmt.Sprintf("blind_sample:%s", bs.ID)}, bs.EvidenceRefs...)
		cb.add(SignalAuditMiss, "audit_miss:"+cat, 1.0, bs.DossierID, refs...)
	}

	// 6. Human-acted audit findings and audit false positives (SPEC §5.3, §6.2).
	findings, err := r.AuditFindings(ctx, nil)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("read audit findings: %w", err)
	}
	for _, f := range findings {
		var at time.Time
		switch f.State {
		case domain.FindingActed:
			// An auditor prediction alone is insufficient evidence of a recurring failure.
			if f.DecisionBy != nil && f.DecisionBy.Kind == domain.PrincipalHuman &&
				f.DecidedAt != nil && metrics.InWindow(*f.DecidedAt, w) {
				pattern := normalizeToken(f.Scope)
				if pattern == "" {
					pattern = normalizeToken(f.RecommendedAction)
				}
				refs := append([]string{fmt.Sprintf("finding:%s", f.ID)}, f.EvidenceRefs...)
				cb.add(SignalAuditFinding, fmt.Sprintf("audit_finding:%s:%s", f.Category, pattern), 1, f.DossierID, refs...)
			}
			continue
		case domain.FindingDismissed:
			if f.DecidedAt == nil {
				continue
			}
			at = *f.DecidedAt
		default:
			continue
		}
		if !metrics.InWindow(at, w) {
			continue
		}
		cb.add(SignalAuditFalsePos, fmt.Sprintf("audit_fp:%s", f.Category), 1.0, f.DossierID, fmt.Sprintf("finding:%s", f.ID))
	}

	return cb.build(), nil
}

func humanVerdict(v domain.Verdict) bool {
	return v.Provenance == domain.VerdictHuman || v.Provenance == domain.VerdictHumanRelayed
}

func humanStateSteer(s domain.Steer) bool {
	return s.Author.Kind == domain.PrincipalHuman && s.Kind == domain.SteerStateMutating
}

func (e *engine) CheckProposerTriggers(ctx context.Context, r store.Reader, now time.Time) ([]ProposerTrigger, error) {
	version, err := r.ActiveGenome(ctx, domain.TrackPolicyPack)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	payload, err := decodePolicy(version)
	if err != nil {
		return nil, err
	}
	triggers, _, err := e.proposerTriggers(ctx, r, domain.UTC(now), thresholds(payload.Thresholds))
	return triggers, err
}

func recentProposalCount(proposals []domain.Proposal, now time.Time) int {
	cutoff := now.Add(-proposalThrottleWindow)
	count := 0
	for _, p := range proposals {
		if p.Diff.RuleID == nil && p.DecisionReason != domain.ManualVerifierImport && !p.CreatedAt.Before(cutoff) && !p.CreatedAt.After(now) {
			count++
		}
	}
	return count
}

func (e *engine) proposerTriggers(ctx context.Context, r store.Reader, now time.Time, th resolvedThresholds) ([]ProposerTrigger, bool, error) {
	proposals, err := r.Proposals(ctx, nil)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, false, fmt.Errorf("read proposals: %w", err)
	}
	activeDeletes := make(map[domain.ID]bool)
	for _, p := range proposals {
		if !isTerminalProposal(p.State) && p.DeletesRuleID != nil {
			activeDeletes[*p.DeletesRuleID] = true
		}
	}
	remaining := th.weeklyCap - recentProposalCount(proposals, now)
	if remaining <= 0 {
		return []ProposerTrigger{}, false, nil
	}

	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("read dossiers: %w", err)
	}
	confirmedCount := 0
	for _, d := range dossiers {
		if d.State == domain.DossierConfirmed {
			confirmedCount++
		}
	}
	rulesEnabled := confirmedCount >= th.ruleMinConfirmed

	window := domain.TimeRange{From: now.Add(-signalLookbackWindow), To: now.Add(time.Microsecond)}
	clusters, err := e.collectSignals(ctx, r, dossiers, window, now)
	if err != nil {
		return nil, false, err
	}

	evalTagsByDossier, err := evalCaseTagsByDossier(ctx, r)
	if err != nil {
		return nil, false, err
	}

	triggers := make([]ProposerTrigger, 0, remaining)
	for _, c := range clusters {
		if len(triggers) >= remaining {
			break
		}
		if c.WeightedCount+1e-9 < float64(th.minOccurrences) || len(c.DossierIDs) < th.minDossiers {
			continue
		}
		rung := suggestedLadderRung(c)
		evalTags := evalCaseTagsInScope(evalTagsByDossier, c.DossierIDs)
		triggers = append(triggers, ProposerTrigger{
			Cluster:       c,
			SuggestedRung: rung,
			Brief:         formatSignalBrief(c, rung, confirmedCount, th.ruleMinConfirmed, rulesEnabled, evalTags),
		})
	}

	if e.genome != nil {
		stale, err := e.genome.StaleRules(ctx, r, now)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, false, fmt.Errorf("read stale rules: %w", err)
		}
		slices.SortFunc(stale, func(a, b domain.GlobalRule) int { return cmp.Compare(a.ID, b.ID) })
		for _, rule := range stale {
			if len(triggers) >= remaining {
				break
			}
			if activeDeletes[rule.ID] {
				continue
			}
			ruleID := rule.ID
			c := SignalCluster{
				Kind:          SignalKind("stale_rule"),
				PatternKey:    fmt.Sprintf("stale_rule:%s", rule.ID),
				WeightedCount: 1,
				DossierIDs:    []domain.ID{},
				EvidenceRefs:  []string{fmt.Sprintf("global_rule:%s", rule.ID)},
			}
			triggers = append(triggers, ProposerTrigger{
				Cluster:       c,
				SuggestedRung: domain.LadderGlobalRule,
				DeletesRuleID: &ruleID,
				Brief:         formatStaleRuleBrief(rule),
			})
		}
	}

	return triggers, rulesEnabled, nil
}

// evalCaseTagsByDossier maps each dossier named by a human-curated eval case to that case's
// pattern tags, so a proposer brief can list the tags its guardrails must target to cover the
// cluster's evidence in offline replay (SPEC §6.3, §6.4).
func evalCaseTagsByDossier(ctx context.Context, r store.Reader) (map[domain.ID][]string, error) {
	cases, err := r.EvalCases(ctx)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("read eval cases: %w", err)
	}
	byDossier := make(map[domain.ID][]string)
	for _, ec := range cases {
		if ec.CuratedBy.Kind != domain.PrincipalHuman {
			continue
		}
		byDossier[ec.DossierID] = append(byDossier[ec.DossierID], ec.PatternTags...)
	}
	return byDossier, nil
}

// evalCaseTagsInScope returns the deduplicated, sorted union of eval-case pattern tags recorded
// against dossierIDs: the tags a new guardrail for this cluster must declare to be scoped to the
// cases it claims to improve.
func evalCaseTagsInScope(byDossier map[domain.ID][]string, dossierIDs []domain.ID) []string {
	set := make(map[string]bool)
	for _, id := range dossierIDs {
		for _, t := range byDossier[id] {
			if norm := strings.ToLower(strings.TrimSpace(t)); norm != "" {
				set[norm] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

func attemptTimestamp(a domain.Attempt, d domain.Dossier, runAt map[domain.ID]time.Time) time.Time {
	var latest time.Time
	for _, rid := range a.RunIDs {
		if t, ok := runAt[rid]; ok && t.After(latest) {
			latest = t
		}
	}
	if !latest.IsZero() {
		return latest
	}
	return d.LastEventAt
}

func verdictPatternKey(v domain.Verdict) string {
	if reason := normalizeToken(v.Reason); reason != "" {
		return fmt.Sprintf("verdict:%s:%s", v.Decision, reason)
	}
	return fmt.Sprintf("verdict:%s", v.Decision)
}

// Keep the recorded category or reason as the cluster key. Audit matching
// also uses inferred categories for older evidence.
func correctionPatternKey(ev domain.AuditRow) string {
	if ev.Detail.AuditCategory != "" {
		return fmt.Sprintf("correction:%s", ev.Detail.AuditCategory)
	}
	if rc := normalizeToken(ev.Detail.ReasonCode); rc != "" {
		return fmt.Sprintf("correction:%s", rc)
	}
	return fmt.Sprintf("correction:%s", ev.Kind)
}

func suggestedLadderRung(c SignalCluster) domain.LadderRung {
	switch c.Kind {
	case SignalAttemptFailure:
		switch c.PatternKey {
		case "attempt_failure:" + string(domain.FailureVerificationDefect),
			"attempt_failure:" + string(domain.FailureEnvironment):
			return domain.LadderProbe
		case "attempt_failure:" + string(domain.FailureCapability),
			"attempt_failure:" + string(domain.FailureQuota):
			return domain.LadderRouting
		default:
			return domain.LadderAntiPattern
		}
	case SignalEscapedDefect:
		return domain.LadderProbe
	case SignalRouterOverflow:
		return domain.LadderRouting
	default:
		return domain.LadderAntiPattern
	}
}

func formatSignalBrief(c SignalCluster, rung domain.LadderRung, confirmed, minConfirmed int, rulesEnabled bool, evalTags []string) string {
	dossiers := make([]string, len(c.DossierIDs))
	for i, id := range c.DossierIDs {
		dossiers[i] = string(id)
	}
	ruleNote := fmt.Sprintf("global_rule_proposals=disabled (%d/%d confirmed)", confirmed, minConfirmed)
	if rulesEnabled {
		ruleNote = fmt.Sprintf("global_rule_proposals=enabled (%d/%d confirmed; <=15 one-in-one-out)", confirmed, minConfirmed)
	}
	tagsNote := "eval_case_tags_in_scope=[] (no curated case names these dossiers; a new lens or " +
		"anti-pattern cannot be credited with improving a case in offline replay yet)"
	if len(evalTags) > 0 {
		tagsNote = fmt.Sprintf(
			"eval_case_tags_in_scope=[%s] (set a lens or anti-pattern's tags to (a subset of) these so "+
				"offline replay can credit it with covering the matching case)",
			strings.Join(evalTags, ","))
	}
	return fmt.Sprintf(
		"Signal cluster trigger (%s): pattern=%s weighted_count=%.2f dossiers=[%s] evidence=[%s]. "+
			"Start at ladder rung %d (1:probe -> 2:routing -> 3:tag_anti_pattern -> 4:global_rule); "+
			"skip_justification required for rung > 1. %s. %s. Forbidden zone edits are rejected. "+proposalOutputInstructions,
		c.Kind, c.PatternKey, c.WeightedCount,
		strings.Join(dossiers, ","), strings.Join(c.EvidenceRefs, ","),
		rung, ruleNote, tagsNote,
	)
}

// FormatRuleBrief is the brief of a proposer run for a rule that was not followed again.
func FormatRuleBrief(facts string) string {
	return facts + "\nThe words were not enough, so go along the ladder from its deterministic end and stop at the first rung that helps: " +
		"1 a script or check that finds the violation (add_verifier_scripts: name, tags, and spec, a shell command that fails on it), " +
		"2 routing (router_weight_adjustments), 3 a hint for matching items (add_anti_patterns), 4 other words (one entry in add_global_rules, which replaces the rule). " +
		"skip_reasons gives one reason for each lower rung you leave out, for example {\"1\": \"no command can see this\", \"2\": \"every model does it\"}. " +
		"A text that only repeats or stresses the same words is refused. " + proposalOutputInstructions
}

// proposalOutputInstructions tells the proposer model exactly what shape to return. diff is a
// PolicyDiff struct, never prose or a unified-diff string, so the two worked examples below are
// produced by json.Marshal of real ProposalDraft values (not hand-typed) and cannot drift from
// the struct the kernel decodes (SPEC §6.1, §6.9–§6.10).
var proposalOutputInstructions = buildProposalOutputInstructions()

func buildProposalOutputInstructions() string {
	lensExample := exampleProposalDraft(domain.LayerAudit, domain.LadderAntiPattern,
		"Add an audit lens for undocumented rollback paths",
		domain.PolicyDiff{
			UpsertLenses: []domain.Lens{{
				ID: "lens-example-1", Kind: "audit", Name: "Flag missing rollback note",
				Prompt: "Flag findings whose fix lacks a documented rollback path.",
				Tags:   []string{"missing_rollback"},
			}},
		})
	antiPatternExample := exampleProposalDraft(domain.LayerPolicy, domain.LadderAntiPattern,
		"Add an anti-pattern for mocking the only integration under test",
		domain.PolicyDiff{
			AddAntiPatterns: []domain.AntiPattern{{
				ID: "ap-example-1", Tags: []string{"go"},
				Text: "Mocking the only dependency a test is meant to exercise leaves the integration unverified.",
			}},
		})
	lensJSON, _ := json.MarshalIndent(lensExample, "", "  ")
	antiPatternJSON, _ := json.MarshalIndent(antiPatternExample, "", "  ")

	return "This brief is your complete input; do not explore the repository or any other source. " +
		"Return one JSON object with proposal set to a draft or null when no change is justified. " +
		"Reply with only that JSON object: no markdown fences, no prose before or after it. " +
		fmt.Sprintf("Propose the one smallest change, as a proposal with more than %d changes to compare is refused. ", genome.MaxComparingChanges) +
		"diff is always a JSON object shaped like domain.PolicyDiff below, never a unified-diff string " +
		"or any other text. Allowed layers: policy, routing, audit. Allowed diff ops: add/remove verifier " +
		"scripts, anti-patterns, global rules; upsert/remove review or audit lenses; brief templates; " +
		"thresholds; router overrides or weight adjustments. The draft must include track (policy_pack), " +
		"layer, ladder_rung, title, diff, and named_failures (dossier IDs from the evidence). " +
		"Every lens and anti-pattern must set tags naming the failure pattern it targets: offline replay " +
		"only credits a named case as improved when the guardrail's tags intersect that case's pattern " +
		"tags, so a lens or anti-pattern with no tags still goes live but never counts as covering any " +
		"case. Set tags to (a subset of) the eval_case_tags_in_scope listed in this brief, or to the " +
		"failure's own pattern if narrower. " +
		"Example draft, audit layer, upsert_lenses:\n" + string(lensJSON) +
		"\nExample draft, policy layer, add_anti_patterns:\n" + string(antiPatternJSON)
}

// exampleProposalDraft builds a complete, realistic ProposalDraft so proposalOutputInstructions
// can show the proposer model json.Marshal output instead of a hand-written (and driftable) sample.
func exampleProposalDraft(layer domain.EvolutionLayer, rung domain.LadderRung, title string, diff domain.PolicyDiff) ProposalDraft {
	return ProposalDraft{
		Track: domain.TrackPolicyPack, Layer: layer, LadderRung: rung, Title: title, Diff: diff,
		NamedFailures: []domain.ID{"dossier-example-1", "dossier-example-2"},
	}
}

func formatStaleRuleBrief(rule domain.GlobalRule) string {
	return fmt.Sprintf(
		"Stale global rule deletion trigger: rule_id=%s hit_count=%d text=%q has been unmatched for >=30 days. "+
			"Submit a rung-4 deletion proposal setting deletes_rule_id=%s and non-empty skip_justification. "+proposalOutputInstructions,
		rule.ID, rule.HitCount, rule.Text, rule.ID,
	)
}
