package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/teuet/teuet/internal/domain"
)

func writeTokenReport(b *strings.Builder, report domain.TokenReport) {
	if report.Resources != nil {
		writeResourceReport(b, *report.Resources)
	}
	number := func(v *float64) string {
		if v == nil {
			return "—"
		}
		return fmt.Sprintf("%.1f", *v)
	}
	tokens := func(v *int64) string {
		if v == nil {
			return "unavailable (not reported)"
		}
		return fmt.Sprint(*v)
	}
	name := func(s string) string { return strings.ReplaceAll(s, "_", " ") }
	fmt.Fprintf(b, "\nTokens by stage (recorded total %s)\nSupervisor usage covers sessions hosted by teuet.\n", tokens(report.Total))
	table := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "STAGE\tRUNS / SESSIONS\tTOTAL\tINPUT\tCACHE WRITE\tCACHE READ\tOUTPUT\tPARTS FROM\tSHARE OF WINDOW TOKENS")
	for _, g := range report.Stages {
		total := tokens(g.Tokens)
		if g.Tokens == nil && g.Name == "supervisor" && g.Unavailable != "" {
			total = fmt.Sprintf("unavailable (%s)", name(g.Unavailable))
		}
		from := "all"
		if g.Coverage != nil {
			from = strings.Trim(coverageText(g.Coverage), " []")
		}
		fmt.Fprintf(table, "%s\t%d\t%s\t%s\t%s%s\t%s\t%s\t%s\t%s\n", name(g.Name), g.Runs, total, tokens(g.Input), tokens(g.CacheWrite), coverageText(g.CacheWriteCoverage), tokens(g.CacheRead), tokens(g.Output), from, formatReadingPercent(domain.Reading[float64]{Value: g.Share}))
	}
	_ = table.Flush()
	if n := report.SupervisorNotAssigned; n != nil {
		fmt.Fprintf(b, "Supervisor tokens not assigned to an item: %d\n", *n)
	}
	c := report.Confirmed
	fmt.Fprintf(b, "\nTokens per confirmed item (n=%d)%s  Mean %s  Median %s  Top tenth mean %s\n", c.Count, coverageText(c.Coverage), number(c.Mean), number(c.Median), number(c.TopTenthMean))
	if len(c.ByTaskType) > 0 {
		byType := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(byType, "TASK TYPE\tITEMS\tMEAN\tMEDIAN")
		for _, row := range c.ByTaskType {
			label := row.TaskType
			if label == "" || label == domain.NoTaskType {
				label = "no task type"
			}
			fmt.Fprintf(byType, "%s\t%d\t%s\t%s\n", label, row.Count, number(row.Mean), number(row.Median))
		}
		_ = byType.Flush()
	}
	if len(report.FurtherRounds) > 0 {
		fmt.Fprintln(b, "\nFurther rounds by cause")
		causes := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(causes, "CAUSE\tRUNS\tTOTAL\tSHARE OF WINDOW TOKENS")
		for _, g := range report.FurtherRounds {
			fmt.Fprintf(causes, "%s\t%d\t%s\t%s\n", name(g.Name), g.Runs, tokens(g.Tokens), formatReadingPercent(domain.Reading[float64]{Value: g.Share}))
		}
		_ = causes.Flush()
	}
	fmt.Fprintln(b, "\nSpent for nothing")
	for _, g := range report.Waste {
		fmt.Fprintf(b, "  %s  %s\n", name(g.Name), tokens(g.Tokens))
	}
	fmt.Fprintln(b, "\nMost expensive runs")
	for _, run := range report.Expensive {
		fmt.Fprintf(b, "  %s  %s  %s  %s  total=%s  input=%s  cache write=%s  cache read=%s  output=%s",
			run.ID, run.Item, name(run.Stage), run.Model, tokens(run.Tokens), tokens(run.Input), tokens(run.CacheWrite), tokens(run.CacheRead), tokens(run.Output))
		if run.Coverage != nil {
			fmt.Fprint(b, " (parts estimated)")
		}
		if run.BeforeFirstWrite != nil && run.AfterFirstWrite != nil {
			fmt.Fprintf(b, "  before first write=%d  after first write=%d", *run.BeforeFirstWrite, *run.AfterFirstWrite)
		} else {
			fmt.Fprint(b, "  before/after first write=no data")
		}
		fmt.Fprintf(b, "  steps=%s  median step=%s  peak step=%s",
			tokens(run.Turns), tokens(run.MedianStepTokens), tokens(run.PeakStepTokens))
		var waitingShare *float64
		if run.WaitingTokens != nil && run.Tokens != nil && *run.Tokens > 0 {
			waitingShare = new(float64(*run.WaitingTokens) / float64(*run.Tokens))
		}
		fmt.Fprintf(b, "  command wait share=%s", formatReadingPercent(domain.Reading[float64]{Value: waitingShare}))
		if run.WorkingSeconds != nil {
			fmt.Fprintf(b, "  working=%ss", number(run.WorkingSeconds))
		}
		if run.WaitingSeconds != nil {
			fmt.Fprintf(b, "  waiting=%ss", number(run.WaitingSeconds))
		}
		if run.InputPerTurn != nil {
			fmt.Fprintf(b, "  input/turn=%s", number(run.InputPerTurn))
		}
		fmt.Fprintln(b)
	}
}

func writeCheckTimings(b *strings.Builder, ct domain.CheckTimings) {
	writeTable := func(title, col string, total float64, rows []domain.DurationShare) {
		if len(rows) == 0 {
			return
		}
		fmt.Fprintf(b, "\n%s (recorded total %.1fs)\n", title, total)
		tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
		fmt.Fprintf(tw, "%s\tRUNS\tWORKING\tSHARE\n", col)
		for _, r := range rows {
			fmt.Fprintf(tw, "%s\t%d\t%.1fs\t%.1f%%\n", r.Name, r.Runs, r.WorkingSeconds, r.Share*100)
		}
		_ = tw.Flush()
	}
	writeTable("Slowest checks", "CHECK", ct.TotalCheckSeconds, ct.SlowestChecks)
	writeTable("Slowest packages", "PACKAGE", ct.TotalPackageSeconds, ct.SlowestPackages)
}
