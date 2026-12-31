package cli

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestTokenReportRunSteps(t *testing.T) {
	var report strings.Builder
	writeTokenReport(&report, domain.TokenReport{Expensive: []domain.ExpensiveRun{
		{ID: "start", TokenTally: domain.TokenTally{Tokens: new(int64(1000)), TokenParts: domain.TokenParts{Turns: new(int64(4))}},
			BeforeFirstWrite: new(int64(600)), AfterFirstWrite: new(int64(400)),
			StepUsage: domain.StepUsage{MedianStepTokens: new(int64(250)), PeakStepTokens: new(int64(400)), WaitingTokens: new(int64(200))}},
		{ID: "older", TokenTally: domain.TokenTally{Tokens: new(int64(500))}},
	}})
	for _, want := range []string{
		"before first write=600  after first write=400",
		"steps=4  median step=250  peak step=400  command wait share=20.0%",
		"steps=unavailable (not reported)",
		"command wait share=unavailable",
	} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("token report missing %q:\n%s", want, report.String())
		}
	}
}

func TestCacheWritesInCLIReadings(t *testing.T) {
	var report strings.Builder
	writeTokenReport(&report, domain.TokenReport{Expensive: []domain.ExpensiveRun{
		{ID: "known", TokenTally: domain.TokenTally{TokenParts: domain.TokenParts{CacheWrite: new(int64(30))}}},
		{ID: "older"},
	}})
	for _, want := range []string{"CACHE WRITE", "cache write=30", "cache write=unavailable (not reported)"} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("token report missing %q:\n%s", want, report.String())
		}
	}
	cost := domain.Reading[float64]{Value: new(1.5), Basis: new(domain.BasisEstimated), Note: domain.NoteCacheWritesAsInput}
	if got := formatReadingFloat(cost, "$%.2f"); got != "$1.50 (estimated, cache writes priced as input)" {
		t.Errorf("cost = %q", got)
	}
	cost.Coverage = &domain.Coverage{Counted: 119, Estimated: 3, Of: 160}
	if got := formatReadingFloat(cost, "$%.2f"); !strings.HasSuffix(got, " [119 of 160 runs, 3 with an estimated breakdown]") {
		t.Errorf("partial cost = %q, want its coverage", got)
	}
}
