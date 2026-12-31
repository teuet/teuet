package cli

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/metrics"
)

func metText(op domain.ObjectiveProgress) string {
	if plan := op.Objective.Plan; plan != nil && plan.Reached.Value != nil && plan.Target.Value != nil {
		return fmt.Sprintf("  key results met=%.0f of %.0f", *plan.Reached.Value, *plan.Target.Value)
	}
	return ""
}

func formatGoalsView(view domain.GoalsView, now time.Time) string {
	var b strings.Builder
	asOf := view.AsOf
	if asOf.IsZero() {
		asOf = now
	}
	if asOf.IsZero() {
		b.WriteString("Goals\n")
	} else {
		fmt.Fprintf(&b, "Goals (as of %s)\n", asOf.UTC().Format("2006-01-02 15:04 UTC"))
	}

	if len(view.Objectives) == 0 {
		b.WriteString("\nObjectives (0)\n  none\n")
	} else {
		fmt.Fprintf(&b, "\nObjectives (%d)\n", len(view.Objectives))
		for _, op := range view.Objectives {
			fmt.Fprintf(&b, "  [%d] %s  %s  (%s)%s%s\n", op.Objective.Priority, shortID(op.Objective.ID), op.Objective.Title, op.Status,
				goalValue("owner", string(op.Objective.Owner)), deadlineText(op.Objective.Deadline)+metText(op)+planText(op.Objective.StartsOn, op.Objective.Expected, op.Objective.Plan))
			for _, kr := range op.KeyResults {
				paused := pick(kr.KeyResult.Paused, " (paused)", "")
				ratio := formatReadingFloat(kr.ConfirmedRatio, "%.2f")
				reopened := ""
				if kr.ReopenedCount > 0 {
					reopened = fmt.Sprintf("  reopened=%d", kr.ReopenedCount)
				}
				checks := ""
				if n := kr.Checks; n != (domain.ClosedChecks{}) {
					checks = fmt.Sprintf("  closed=%d (checked right=%d judged wrong=%d not checked yet=%d cannot be checked=%d)",
						kr.ConfirmedCount, n.Right, n.Wrong, n.NotYet, n.Impossible)
				}
				fmt.Fprintf(&b, "    KR %s  %s%s  total=%d (open=%d running=%d delivered=%d confirmed=%d parked=%d cancelled=%d)  confirmed=%s%s%s%s%s%s%s%s\n",
					shortID(kr.KeyResult.ID), kr.KeyResult.Title, paused, kr.TotalDossiers,
					kr.OpenCount, kr.RunningCount, kr.DeliveredCount, kr.ConfirmedCount, kr.ParkedCount, kr.CancelledCount, ratio, reopened, checks,
					goalValue("owner", string(kr.KeyResult.Owner)), goalValue("target", kr.KeyResult.TargetValue),
					goalValue("current", kr.KeyResult.CurrentValue)+goalValue("value status", kr.KeyResult.CurrentValueStatus), goalValue("recheck", kr.KeyResult.Recheck), deadlineText(kr.KeyResult.Deadline)+planText(kr.KeyResult.StartsOn, kr.KeyResult.Expected, kr.KeyResult.Plan))
			}
		}
	}

	if len(view.Unfiled) > 0 {
		fmt.Fprintf(&b, "\nUnfiled (%d)\n", len(view.Unfiled))
		for _, n := range view.DAG {
			if n.KRID == domain.UnfiledKR {
				fmt.Fprintf(&b, "  %s  %s  (%s)\n", n.Handle, n.Goal, n.State)
			}
		}
	}
	if len(view.Closed) > 0 {
		fmt.Fprintf(&b, "\nClosed (%d)\n", len(view.Closed))
		for _, op := range view.Closed {
			fmt.Fprintf(&b, "  %s  %s%s  (%d closed KR)\n", op.Objective.Handle.Handle, op.Objective.Title, pick(op.Objective.Closed, " (closed)", ""), len(op.KeyResults))
		}
	}

	if len(view.CriticalPath) > 0 {
		fmt.Fprintf(&b, "\nCritical path (%d)\n  %s\n", len(view.CriticalPath), strings.Join(mapList(view.CriticalPath, shortID), " -> "))
	}

	if len(view.WaitChains) > 0 {
		fmt.Fprintf(&b, "\nWait chains (%d)\n", len(view.WaitChains))
		for _, wc := range view.WaitChains {
			chain := strings.Join(mapList(wc.Chain, shortID), " -> ")
			if chain == "" {
				chain = shortID(wc.DossierID)
			}
			fmt.Fprintf(&b, "  %s  root=%s (%s, waiting_on=%s)\n", chain, shortID(wc.RootBlocker), wc.RootState, wc.RootWait)
		}
	}

	if len(view.DAG) > 0 {
		fmt.Fprintf(&b, "\nDAG (%d)\n", len(view.DAG))
		for _, n := range view.DAG {
			fmt.Fprintf(&b, "  %s  %s  waiting_on=%s  kr=%s", shortID(n.DossierID), n.State, n.WaitingOn, shortID(n.KRID))
			b.WriteString(deadlineText(n.Deadline))
			if n.ComplexityTier != nil {
				fmt.Fprintf(&b, "  tier=%s", *n.ComplexityTier)
			}
			if len(n.DependsOn) > 0 {
				fmt.Fprintf(&b, "  deps=%s", formatShortIDs(n.DependsOn))
			}
			if len(n.BlockedBy) > 0 {
				fmt.Fprintf(&b, "  blocked_by=%s", formatShortIDs(n.BlockedBy))
			}
			if n.OnCriticalPath {
				b.WriteString("  [critical]")
			}
			if n.Goal != "" {
				fmt.Fprintf(&b, "  %q", n.Goal)
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func coverageLabel(name metrics.Name) string {
	switch name {
	case metrics.CostPerConfirmed:
		return "items priced"
	case metrics.MetaOverheadShare:
		return "runs priced"
	default:
		return ""
	}
}

func formatMetricReadingStatus(m domain.MetricReading) string {
	fraction := ""
	if m.Ratio != nil && m.Ratio.Denominator > 0 {
		fraction = fmt.Sprintf("%d/%d", m.Ratio.Numerator, m.Ratio.Denominator)
	}
	return metricStatus(metrics.Name(m.Name), m.Reading, fraction, m.NamedDossiers)
}

func metricStatus(name metrics.Name, reading domain.Reading[float64], fraction string, named []domain.ID) string {
	label := coverageLabel(name)
	if fraction != "" && label != "" {
		fraction += " " + label
	}
	switch {
	case reading.Unavailable != "":
		if fraction != "" && label != "" {
			return fmt.Sprintf("unavailable (%s, %s)", reading.Unavailable, fraction)
		}
		return fmt.Sprintf("unavailable (%s)", reading.Unavailable)
	case reading.Value != nil:
		v := *reading.Value
		if fraction != "" {
			return fmt.Sprintf("%.2f (%s)", v, fraction)
		}
		if math.Trunc(v) == v {
			return fmt.Sprintf("%.0f", v)
		}
		return fmt.Sprintf("%.2f", v)
	case fraction != "":
		status := fraction + " (small sample)"
		if len(named) > 0 {
			status += " [" + formatShortIDs(named) + "]"
		}
		return status
	default:
		return "unavailable"
	}
}

func formatBasis(r domain.Reading[float64]) string {
	if r.Basis == nil {
		return "-"
	}
	if r.Note != "" {
		return string(*r.Basis) + ", " + strings.ReplaceAll(r.Note, "_", " ")
	}
	return string(*r.Basis)
}

func formatReadingFloat(r domain.Reading[float64], verb string) string {
	if r.Value == nil {
		if r.Unavailable != "" {
			return fmt.Sprintf("unavailable (%s)", r.Unavailable)
		}
		return "unavailable"
	}
	out := fmt.Sprintf(verb, *r.Value)
	if r.Basis != nil {
		out += fmt.Sprintf(" (%s)", formatBasis(r))
	}
	out += coverageText(r.Coverage)
	if r.Stale {
		out += " [stale]"
	}
	return out
}

// coverageText says how complete a partial figure is; a complete one adds nothing.
func coverageText(c *domain.Coverage) string {
	if c == nil {
		return ""
	}
	out := fmt.Sprintf(" [%d of %d runs", c.Counted, c.Of)
	if c.Estimated > 0 {
		out += fmt.Sprintf(", %d with an estimated breakdown", c.Estimated)
	}
	return out + "]"
}

func formatReadingPercent(r domain.Reading[float64]) string {
	if r.Value == nil {
		if r.Unavailable != "" {
			return fmt.Sprintf("unavailable (%s)", r.Unavailable)
		}
		return "unavailable"
	}
	out := fmt.Sprintf("%.1f%%", *r.Value*100)
	if r.Basis != nil {
		out += fmt.Sprintf(" (%s)", formatBasis(r))
	}
	out += coverageText(r.Coverage)
	if r.Stale {
		out += " [stale]"
	}
	return out
}

func writeSharedSupervisorCost(b *strings.Builder, cost *domain.Reading[float64]) {
	if cost != nil {
		fmt.Fprintf(b, "\nShared supervisor cost: %s\n", formatReadingFloat(*cost, "$%.2f"))
	}
}

func formatEfficiencyWindow(w domain.TimeRange) string {
	from, to := w.From.UTC(), w.To.UTC()
	layout := "2006-01-02"
	if !wholeDayUTC(from) || !wholeDayUTC(to) {
		layout = "2006-01-02 15:04:05"
	}
	return fmt.Sprintf("%s to %s UTC", from.Format(layout), to.Format(layout))
}

func wholeDayUTC(t time.Time) bool {
	return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

func formatEfficiencyView(view domain.EfficiencyView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Efficiency (def v%d, %s)\n\n", view.MetricDefVer, formatEfficiencyWindow(view.Window))

	if landing := view.LandingToConfirmation; landing != nil {
		fmt.Fprintf(&b, "Landing to confirmation\n  Median %s, %d landings confirmed, %d awaiting confirmation\n\n",
			formatReadingFloat(landing.MedianSeconds, "%.1fs"), landing.Confirmed, landing.Pending)
	}
	if view.ItemElapsed != nil {
		writeItemElapsed(&b, *view.ItemElapsed)
	}

	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CATEGORY\tMETRIC\tVALUE / STATUS\tSAMPLES\tBASIS")
	for _, group := range []struct {
		label string
		rows  []domain.MetricReading
	}{
		{"primary", view.Primary},
		{"diagnostic", view.Diagnostic},
		{"weight", view.Weight},
	} {
		for _, m := range group.rows {
			cat := group.label
			if m.Category != "" {
				cat = m.Category
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", cat, m.Name, formatMetricReadingStatus(m), m.SampleSize, formatBasis(m.Reading))
		}
	}
	_ = tw.Flush()

	writeSharedSupervisorCost(&b, view.SharedSupervisorCost)
	if len(view.ConfirmedByBasis) > 0 {
		parts := mapList(slices.Sorted(maps.Keys(view.ConfirmedByBasis)), func(k domain.ConfirmBasis) string {
			return fmt.Sprintf("%s=%d", k, view.ConfirmedByBasis[k])
		})
		fmt.Fprintf(&b, "\nConfirmed by basis: %s\n", strings.Join(parts, ", "))
	}
	if view.ReopenedCount > 0 {
		fmt.Fprintf(&b, "Reopened: %d\n", view.ReopenedCount)
	}

	ah := view.AuditHealth
	b.WriteString("\nAudit health (paired)\n")
	fmt.Fprintf(&b, "  precision:               %s (n=%d, basis=%s)\n", formatMetricReadingStatus(ah.Precision), ah.Precision.SampleSize, formatBasis(ah.Precision.Reading))
	fmt.Fprintf(&b, "  catch_rate:              %s (n=%d, basis=%s)\n", formatMetricReadingStatus(ah.CatchRate), ah.CatchRate.SampleSize, formatBasis(ah.CatchRate.Reading))
	fmt.Fprintf(&b, "  findings_per_100:        %s\n", formatReadingFloat(ah.FindingsPer100Dossiers, "%.2f"))
	fmt.Fprintf(&b, "  wrong_share:             %s\n", formatWrongShare(ah.WrongShare))
	fmt.Fprintf(&b, "  dismissals:              l3_provisional=%d, human_verbatim=%d; undecided findings=%d\n",
		ah.L3ProvisionalDismissals, ah.HumanVerbatimDismissals, ah.UndecidedFindings)

	if view.TokenReport != nil {
		writeTokenReport(&b, *view.TokenReport)
	}
	for _, share := range view.TokenWaste {
		fmt.Fprintf(&b, "\n%s — %s\n", share.Owner, share)
		fmt.Fprintf(&b, "  %d finished rounds, %d runs without token numbers\n",
			share.FinishedRounds, share.Unmeasured)
		for _, part := range share.Parts {
			fmt.Fprintf(&b, "  %s: %s\n", part.Cause, part.Summary())
			for _, run := range part.Runs {
				fmt.Fprintf(&b, "    %s\n", run)
			}
		}
	}

	writeTokenWasteChanges(&b, view.TokenWasteChanges)

	if view.CheckTimings != nil {
		writeCheckTimings(&b, *view.CheckTimings)
	}

	if len(view.Actions) > 0 {
		b.WriteString("\nActions\n")
		atw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(atw, "  KIND\tSUPERVISOR\tL2\tRULES")
		for _, row := range view.Actions {
			fmt.Fprintf(atw, "  %s\t%d\t%d\t%d\n", row.Kind, row.Supervisor, row.L2, row.Rules)
		}
		_ = atw.Flush()
	}

	if len(view.ModelUse) > 0 {
		fmt.Fprintf(&b, "\nModel use (%d)\n", len(view.ModelUse))
		mtw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(mtw, "  RUNTIME\tMODEL\tROLE\tRUNS\tTOKENS\tRUNTIME TOKEN SHARE\tFIRST PASS\tTOKENS/ITEM\tCOST/ITEM")
		for _, row := range view.ModelUse {
			model := row.Model
			if row.Effort != "" {
				model += "@" + row.Effort
			}
			fmt.Fprintf(mtw, "  %s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
				row.Runtime, model, row.Role, row.Runs,
				formatReadingFloat(row.Tokens, "%.0f"),
				formatReadingPercent(row.RuntimeTokenShare),
				formatReadingPercent(row.FirstPassRate),
				formatReadingFloat(row.TokensPerConfirmed, "%.0f"),
				formatReadingFloat(row.CostPerConfirmed, "$%.2f"))
		}
		_ = mtw.Flush()
	}

	if len(view.Predictability) > 0 {
		fmt.Fprintf(&b, "\nPredictability (%d)\n", len(view.Predictability))
		for _, tp := range view.Predictability {
			fmt.Fprintf(&b, "  tier=%s  n=%d  working_med=%s  working_p95=%s  tokens_med=%s  tokens_p95=%s\n",
				tp.Tier, tp.SampleSize,
				formatReadingFloat(tp.MedianWorkingRatio, "%.2f"), formatReadingFloat(tp.P95WorkingRatio, "%.2f"),
				formatReadingFloat(tp.MedianTokensRatio, "%.2f"), formatReadingFloat(tp.P95TokensRatio, "%.2f"))
		}
	}

	if len(view.DossierCosts) > 0 {
		fmt.Fprintf(&b, "\nDossier costs (%d)\n", len(view.DossierCosts))
		for _, row := range view.DossierCosts {
			fmt.Fprintf(&b, "  %s  %s  cost=%s  meta=%s  runs=%d\n",
				shortID(row.DossierID), row.State, formatReadingFloat(row.CostUSD, "$%.2f"), formatReadingFloat(row.MetaUSD, "$%.2f"), row.RunCount)
		}
	}

	if len(view.Repositories) == 0 {
		b.WriteString("\nRepositories: none\n")
	} else {
		parts := mapList(view.Repositories, func(r domain.RepositoryStatus) string {
			if r.LastSuccess.Value != nil {
				return fmt.Sprintf("%s (scanned %s)", shortID(r.RepoID), relativeTime(*r.LastSuccess.Value, view.AsOf))
			}
			return fmt.Sprintf("%s (unavailable: %s)", shortID(r.RepoID), r.LastSuccess.Unavailable)
		})
		fmt.Fprintf(&b, "\nRepositories: %s\n", strings.Join(parts, ", "))
	}
	return b.String()
}

func writeItemElapsed(b *strings.Builder, elapsed domain.ItemElapsed) {
	fmt.Fprintln(b, "First worker start to first confirmation")
	for _, period := range []struct {
		name string
		data *domain.ItemElapsedWindow
	}{{"Selected window", &elapsed.Current}, {"Prior window", elapsed.Prior}} {
		w := period.data
		if w == nil {
			fmt.Fprintf(b, "  %s: unavailable (%s)\n", period.name, elapsed.PriorUnavailable)
			continue
		}
		fmt.Fprintf(b, "  %s: %d first confirmations\n", period.name, w.Confirmed)
		if missing := w.Confirmed - w.Measured; missing > 0 {
			fmt.Fprintf(b, "    %d without a recorded worker start\n", missing)
		}
		fmt.Fprintf(b, "    Median %s, P90 %s\n", formatReadingFloat(w.MedianSeconds, "%.1fs"), formatReadingFloat(w.P90Seconds, "%.1fs"))
		if len(w.Parts) > 0 {
			tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "    PART\tMEDIAN\tTOTAL")
			for _, part := range w.Parts {
				name, median := part.Name, fmt.Sprintf("%.1fs", part.MedianSeconds)
				if name == "merge" {
					name, median = "merge execution", "—"
				}
				fmt.Fprintf(tw, "    %s\t%s\t%.1fs\n", name, median, part.TotalSeconds)
			}
			_ = tw.Flush()
		}
	}
	fmt.Fprintln(b)
}

const learnedRoutingRecordingOnly = "recording only (switch on with `teuet autonomy set --learned-routing on`)"

func learnedRoutingDetail(view domain.EvolutionView) string {
	if !view.LearnedRouting {
		return learnedRoutingRecordingOnly
	}
	if view.ColdStartActive && view.ColdStartUntil != nil {
		return "on (cold start until " + view.ColdStartUntil.UTC().Format("2006-01-02 15:04 UTC") + ")"
	}
	return "on"
}

func formatEvolutionView(view domain.EvolutionView, now time.Time) string {
	var b strings.Builder
	asOf := view.AsOf
	if asOf.IsZero() {
		asOf = now
	}
	if asOf.IsZero() {
		b.WriteString("Evolution\n")
	} else {
		fmt.Fprintf(&b, "Evolution (as of %s)\n", asOf.UTC().Format("2006-01-02 15:04 UTC"))
	}

	if !view.LearnedRouting {
		fmt.Fprintf(&b, "  Learned routing: %s\n", learnedRoutingRecordingOnly)
	} else if view.ColdStartActive {
		until := ""
		if view.ColdStartUntil != nil {
			until = " (until " + view.ColdStartUntil.UTC().Format("2006-01-02 15:04 UTC") + ")"
		}
		fmt.Fprintf(&b, "  Cold start:    active%s\n", until)
	} else {
		b.WriteString("  Cold start:    inactive\n")
	}
	writeActiveGenome := func(label string, gv *domain.GenomeVersion) {
		if gv == nil {
			fmt.Fprintf(&b, "  %-14s none\n", label+":")
			return
		}
		rb := ""
		if gv.RolledBackFrom != nil {
			rb = fmt.Sprintf(", rolled_back_from=v%d", *gv.RolledBackFrom)
		}
		fmt.Fprintf(&b, "  %-14s v%d (%s, sha=%s%s, %s)\n", label+":", gv.Version, gv.Label, shortHash(gv.SHA256), rb, relativeTime(gv.CreatedAt, asOf))
	}
	for _, track := range []domain.GenomeTrack{domain.TrackRouterState, domain.TrackPolicyPack} {
		if status := view.TrackStatus[track]; status != "" {
			fmt.Fprintf(&b, "  %-14s %s\n", string(track)+":", status)
		}
	}
	writeActiveGenome("Active router", view.ActiveRouter)
	writeActiveGenome("Active policy", view.ActivePolicy)

	if len(view.Comparisons) > 0 {
		fmt.Fprintf(&b, "\nComparisons (%d)\n", len(view.Comparisons))
		for _, comp := range view.Comparisons {
			fmt.Fprintf(&b, "  %s  %q  %s\n", shortID(comp.ChangeID), comp.Text, evolution.FormatComparison(comp))
		}
	}

	if len(view.Proposals) > 0 {
		fmt.Fprintf(&b, "\nProposals (%d)\n", len(view.Proposals))
		for _, p := range view.Proposals {
			fmt.Fprintf(&b, "  %s  [%s]  %s/%s  rung=%d  %q  failures=%d",
				shortID(p.ID), p.State, p.Track, p.Layer, p.LadderRung, p.Title, len(p.NamedFailures))
			if !p.ExpiresAt.IsZero() {
				fmt.Fprintf(&b, "  expires %s", relativeTime(p.ExpiresAt, asOf))
			}
			fmt.Fprintln(&b)
		}
	}

	fmt.Fprintf(&b, "\nGlobal rules (%d, at most %d for each reader)\n", len(view.GlobalRules), genome.MaxGlobalRules)
	if len(view.GlobalRules) == 0 {
		b.WriteString("  none\n")
	}
	for _, r := range view.GlobalRules {
		src := "-"
		if r.SourceProposalID != nil {
			src = shortID(*r.SourceProposalID)
		}
		del := pick(r.DeletionCandidate, "  [deletion_candidate]", "")
		fmt.Fprintf(&b, "  %s  hits=%d  source=%s%s  %q\n", shortID(r.ID), r.HitCount, src, del, r.Text)
	}

	if len(view.AntiPatterns) > 0 {
		fmt.Fprintf(&b, "\nAnti-patterns (%d)\n", len(view.AntiPatterns))
		for _, ap := range view.AntiPatterns {
			fmt.Fprintf(&b, "  %s  tags=[%s]  matches=%d  %q\n", shortID(ap.ID), strings.Join(ap.Tags, ","), ap.MatchCount, ap.Text)
		}
	}
	if len(view.VerifierScripts) > 0 {
		fmt.Fprintf(&b, "\nVerifier scripts (%d)\n", len(view.VerifierScripts))
		for _, vs := range view.VerifierScripts {
			fmt.Fprintf(&b, "  %s  %s  tags=[%s]\n", shortID(vs.ID), vs.Name, strings.Join(vs.Tags, ","))
		}
	}
	if len(view.AuditLenses) > 0 {
		fmt.Fprintf(&b, "\nAudit lenses (%d)\n", len(view.AuditLenses))
		for _, l := range view.AuditLenses {
			fmt.Fprintf(&b, "  %s  %s  category=%s  active=%t\n", shortID(l.ID), l.Name, orDash(string(l.Category)), l.Active)
		}
	}
	if len(view.RouterTrajectory) > 0 {
		fmt.Fprintf(&b, "\nRouter trajectory (%d)\n", len(view.RouterTrajectory))
		for _, gv := range view.RouterTrajectory {
			writeGenomeHistoryLine(&b, gv, asOf)
		}
	}
	if len(view.PolicyVersions) > 0 {
		fmt.Fprintf(&b, "\nPolicy versions (%d)\n", len(view.PolicyVersions))
		for _, gv := range view.PolicyVersions {
			writeGenomeHistoryLine(&b, gv, asOf)
		}
	}
	if len(view.ForbiddenZone) > 0 {
		fmt.Fprintf(&b, "\nForbidden zone (%d): %s\n", len(view.ForbiddenZone), strings.Join(view.ForbiddenZone, ", "))
	}
	return b.String()
}

func writeGenomeHistoryLine(b *strings.Builder, gv domain.GenomeVersion, asOf time.Time) {
	active := pick(gv.Active, " [active]", "")
	rb := ""
	if gv.RolledBackFrom != nil {
		rb = fmt.Sprintf("  rolled_back_from=v%d", *gv.RolledBackFrom)
	}
	fmt.Fprintf(b, "  v%d  %s  sha=%s  by=%s%s%s  %s\n",
		gv.Version, gv.Label, shortHash(gv.SHA256), gv.CreatedBy, active, rb, relativeTime(gv.CreatedAt, asOf))
}

func formatProposal(p domain.Proposal, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Proposal %s (%s)\n", shortID(p.ID), p.State)
	fmt.Fprintf(&b, "  Title:      %s\n", p.Title)
	fmt.Fprintf(&b, "  Scope:      track=%s  layer=%s  rung=%d  base_ver=v%d", p.Track, p.Layer, p.LadderRung, p.BaseGenomeVer)
	if p.PromotedGenomeVer != nil {
		fmt.Fprintf(&b, "  promoted=v%d", *p.PromotedGenomeVer)
	}
	b.WriteByte('\n')
	if p.SkipJustification != "" {
		fmt.Fprintf(&b, "  Skip why:   %s\n", p.SkipJustification)
	}
	if len(p.NamedFailures) > 0 {
		fmt.Fprintf(&b, "  Failures:   %s\n", formatShortIDs(p.NamedFailures))
	}
	if p.ReplaceRuleID != nil {
		fmt.Fprintf(&b, "  Replaces:   %s\n", shortID(*p.ReplaceRuleID))
	}
	if p.DeletesRuleID != nil {
		fmt.Fprintf(&b, "  Deletes:    %s\n", shortID(*p.DeletesRuleID))
	}
	if p.DecisionReason == domain.ManualVerifierImport {
		fmt.Fprintf(&b, "  Applied:    %s by %s\n", p.CreatedAt.Format(time.RFC3339), p.CreatedBy)
		fmt.Fprintf(&b, "  Reason:     %s\n", p.Diff.Reason)
	} else if p.DecisionReason != "" {
		fmt.Fprintf(&b, "  Reason:     %s\n", p.DecisionReason)
	}
	if !p.ExpiresAt.IsZero() {
		fmt.Fprintf(&b, "  Expires:    %s\n", relativeTime(p.ExpiresAt, now))
	}
	if rr := p.ReplayReport; rr != nil {
		fmt.Fprintf(&b, "  Replay:     %s (cases=%d, baseline_blocked=%d, candidate_blocked=%d, fp=%d)\n",
			pick(rr.Passed, "passed", "failed"), rr.TotalCases, rr.BaselineBlocked, rr.CandidateBlocked, rr.FalsePositives)
	}
	if sr := p.ShadowReport; sr != nil {
		fmt.Fprintf(&b, "  Shadow:     %s (paired=%d, first_pass=%d->%d, blocking=%d->%d)\n",
			pick(sr.Passed, "passed", "failed"), sr.PairedCount, sr.BaselineFirstPass, sr.CandidateFirstPass, sr.BaselineBlockingP01, sr.CandidateBlocking01)
	}
	return b.String()
}

// formatWrongShare is the one line of the blind-sample number (SPEC §5.6): reviewed n, judged
// wrong k, of these m dismissed by the L3, the share k/n and its 95 percent Wilson interval.
func formatWrongShare(w domain.WrongShare) string {
	share := "unavailable (" + w.Share.Unavailable + ")"
	if w.Share.Value != nil && w.Low != nil && w.High != nil {
		share = fmt.Sprintf("%.0f%% (95%% interval %.0f%%-%.0f%%)", 100**w.Share.Value, 100**w.Low, 100**w.High)
	}
	line := fmt.Sprintf("reviewed=%d, wrong=%d, dismissed_by_l3=%d, share=%s", w.Reviewed, w.Wrong, w.Dismissed, share)
	if len(w.NamedDossiers) > 0 {
		line += " [" + strings.Join(mapList(w.NamedDossiers, func(id domain.ID) string { return shortID(id) }), ",") + "]"
	}
	return line
}

func writeTokenWasteChanges(b *strings.Builder, changes []domain.TokenWasteChange) {
	if len(changes) == 0 {
		return
	}
	b.WriteString("\nToken-waste changes\n")
	for _, change := range changes {
		fmt.Fprintf(b, "  Alert %s answered by %s: %q", change.AlertID, change.By, change.Reason)
		if change.ChangeItem != "" {
			fmt.Fprintf(b, " (item %s)", change.ChangeItem)
		}
		if change.LandedAt != nil {
			fmt.Fprintf(b, ", confirmed %s", change.LandedAt.Format(time.RFC3339))
		}
		if change.Result != "" {
			fmt.Fprintf(b, ", %s", change.ResultText())
		}
		b.WriteByte('\n')
		switch {
		case change.Before != nil && change.After != nil:
			fmt.Fprintf(b, "    %s\n", change.Before.Compare(*change.After))
		case change.Before != nil:
			fmt.Fprintf(b, "    Before: waste %s, repeated rounds %s, and post-confirmation problems %s\n",
				change.Before.WasteText(), change.Before.Repeated, change.Before.Problems)
		}
	}
}
