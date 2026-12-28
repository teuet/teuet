package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func resourceStatus(shortages *domain.CapacityShortages, at time.Time) string {
	if shortages == nil || len(shortages.Waiting) == 0 && len(shortages.NamedResources) == 0 {
		return ""
	}
	var parts []string
	for _, wait := range shortages.Waiting {
		parts = append(parts, fmt.Sprintf("%s (%d waiting, longest %s since %s)", wait.Cause, wait.Items, wait.Longest, relativeTime(wait.Since, at)))
	}
	short := len(shortages.Waiting) > 0
	for _, node := range slices.Sorted(maps.Keys(shortages.NamedResources)) {
		resources := shortages.NamedResources[node]
		for _, name := range slices.Sorted(maps.Keys(resources)) {
			status := resources[name]
			part := fmt.Sprintf("%s on %s (%d/%d held", name, node, status.Held, status.Total)
			if len(status.Holders) > 0 {
				var holders []string
				for _, run := range slices.Sorted(maps.Keys(status.Holders)) {
					holders = append(holders, fmt.Sprintf("%s (%d)", run, status.Holders[run]))
				}
				part += " by " + strings.Join(holders, ", ")
			}
			if len(status.Waiting) > 0 {
				part += ", waiting " + strings.Join(mapList(status.Waiting, func(id domain.ID) string { return string(id) }), ", ")
			}
			short = short || len(status.Waiting) > 0 || status.Held >= status.Total
			parts = append(parts, part+")")
		}
	}
	if len(shortages.Waiting) > 0 {
		roles := strings.Join(mapList(shortages.Fits, func(role domain.RunRole) string { return string(role) }), ", ")
		if roles == "" {
			roles = "none reported"
		}
		parts = append(parts, "room for "+roles)
	}
	title := "Resources"
	if short {
		title = "Resources short now"
	}
	return title + " · " + strings.Join(parts, " · ")
}

func formatPoolRunway(runway domain.PoolRunway) string {
	estimate := "unavailable (" + runway.Writers.Unavailable + ")"
	if runway.Writers.Value != nil {
		estimate = fmt.Sprint(*runway.Writers.Value)
	}
	return fmt.Sprintf(" · writers until reset %s · %d running", estimate, runway.Running)
}

func writeRunResources(b *strings.Builder, usage *domain.RunResources) {
	if p := usage.Process; p != nil {
		cpu, memory := "unavailable ("+p.CPUUnavailable+")", "unavailable ("+p.PeakUnavailable+")"
		if p.CPUSeconds != nil {
			cpu = fmt.Sprintf("%.3fs", *p.CPUSeconds)
		}
		if p.PeakBytes != nil {
			memory = fmt.Sprintf("%.1f MiB", float64(*p.PeakBytes)/(1<<20))
		}
		fmt.Fprintf(b, "  CPU=%s  peak memory=%s", cpu, memory)
	}
	for _, name := range slices.Sorted(maps.Keys(usage.Named)) {
		resource := usage.Named[name]
		fmt.Fprintf(b, "  %s waited=%.3fs held=%.3fs", name, resource.WaitSeconds, resource.HeldSeconds)
	}
	if w := usage.Wait; w != nil {
		if w.Minutes == nil {
			fmt.Fprintf(b, "  lease wait=unavailable (%s)", w.Unavailable)
			return
		}
		fmt.Fprintf(b, "  lease wait=%.2f min", *w.Minutes)
		if len(w.ByCause) > 0 {
			fmt.Fprintf(b, " (%s)", waitMinutes(w.ByCause))
		}
		if w.Unavailable != "" {
			fmt.Fprintf(b, " (%s)", w.Unavailable)
		}
	}
}

func waitMinutes(wait map[string]float64) string {
	var parts []string
	for _, cause := range slices.Sorted(maps.Keys(wait)) {
		parts = append(parts, fmt.Sprintf("%s %.2f min", cause, wait[cause]))
	}
	return strings.Join(parts, ", ")
}

func writeResourceReport(b *strings.Builder, report domain.ResourceReport) {
	fmt.Fprintf(b, "\nRun resources and lease waits (%s to %s)\n", formatRunTime(report.Window.From), formatRunTime(report.Window.To))
	if report.WaitUnavailable != "" {
		fmt.Fprintf(b, "Wait minutes unavailable (%s)\n", report.WaitUnavailable)
	} else {
		fmt.Fprintln(b, "Wait minutes · "+waitMinutes(report.WaitMinutes))
	}
	if len(report.Groups) == 0 {
		return
	}
	table := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "ROLE\tTASK TYPE\tFINISHED\tCPU SECONDS MEDIAN / HIGH\tPEAK MIB MEDIAN / HIGH\tWAIT MINUTES")
	for _, g := range report.Groups {
		fmt.Fprintf(table, "%s\t%s\t%d\t%s\t%s\t%s\n", g.Role, g.TaskType, g.Runs,
			resourceRange(g.CPUSeconds, 1), resourceRange(g.PeakBytes, 1<<20), waitMinutes(g.WaitMinutes))
	}
	_ = table.Flush()
	if report.Omitted > 0 {
		fmt.Fprintf(b, "%d more role and task type groups\n", report.Omitted)
	}
}

func resourceRange(r domain.ResourceRange, unit float64) string {
	if r.Median == nil || r.High == nil {
		return "unavailable (" + r.Unavailable + ")"
	}
	return fmt.Sprintf("%.2f / %.2f (%d measured)", *r.Median/unit, *r.High/unit, r.Samples)
}
