package kernel

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func (c command) digestTokenLine() string {
	week := 7 * 24 * time.Hour
	reports := [2]domain.TokenReport{}
	for i := range reports {
		to := c.at.Add(-time.Duration(i) * week)
		report, err := c.tx.TokenReport(c.ctx, domain.TimeRange{From: to.Add(-week), To: to}, true)
		if err != nil {
			return "Tokens per confirmed item unavailable"
		}
		reports[i] = report
	}
	return weeklyTokenLine(reports[0], reports[1])
}

func weeklyTokenLine(current, prior domain.TokenReport) string {
	a, b := current.Confirmed, prior.Confirmed
	if a.Count < 5 || b.Count < 5 || a.Mean == nil || b.Mean == nil {
		return fmt.Sprintf("Tokens per confirmed item unavailable (fewer than five measured items in a week: %d vs %d)", a.Count, b.Count)
	}
	stages := map[string]float64{}
	for i, report := range []domain.TokenReport{current, prior} {
		for _, group := range report.Stages {
			if group.Tokens != nil {
				stages[group.Name] += float64(*group.Tokens) / float64(report.Confirmed.Count) * float64(1-2*i)
			}
		}
	}
	names := make([]string, 0, len(stages))
	for name := range stages {
		names = append(names, name)
	}
	slices.Sort(names)
	biggest := "no stage change"
	var shift float64
	for _, name := range names {
		if n := math.Abs(stages[name]); n > shift {
			biggest, shift = strings.ReplaceAll(name, "_", " "), n
		}
	}
	change := "percent unavailable (prior mean zero)"
	if *b.Mean > 0 {
		change = fmt.Sprintf("%+.1f%%", 100*(*a.Mean / *b.Mean - 1))
	}
	return fmt.Sprintf("Tokens per confirmed item, last 7 days vs prior 7: %.0f vs %.0f (%s), largest change: %s", *a.Mean, *b.Mean, change, biggest)
}
