package webui_test

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestInsightsEfficiencyRefreshAtMostPerMinuteLive pins live-budget requirement 4 in real time: on
// a busy ledger, live SSE events arrive every few seconds for 30s after Insights loads, and the
// page must not refetch Efficiency for any of them. The cold load is the only efficiency request
// in the window, since the attention/health refresh that follows each event shares the one-minute
// Efficiency throttle. Unlike the fake-clock test, the page clock is never touched.
func TestInsightsEfficiencyRefreshAtMostPerMinuteLive(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv, events, efficiencyRequests := insightsEfficiencyServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	if got := efficiencyRequests.Load(); got != 1 {
		t.Fatalf("cold load issued %d efficiency requests, want 1", got)
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		events <- struct{}{}
		time.Sleep(3 * time.Second)
	}
	time.Sleep(2500 * time.Millisecond) // let the last debounced refresh settle
	if got := efficiencyRequests.Load(); got != 1 {
		t.Fatalf("live events over 30s issued %d efficiency requests in total, want 1 (cold load only)", got)
	}
	browser.AssertClean(t)
}
