package webui_test

import (
	"context"
	"fmt"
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

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	if got := efficiencyRequests.Load(); got != 1 {
		t.Fatalf("cold load issued %d efficiency requests, want 1", got)
	}

	const liveWindow = 30 * time.Second
	const settle = 2500 * time.Millisecond
	deadline := time.Now().Add(liveWindow)
	for time.Now().Before(deadline) {
		events <- struct{}{}
		time.Sleep(3 * time.Second)
	}
	time.Sleep(settle)
	// Use the browser's request start times so a pause on a loaded runner
	// cannot count a refresh started after the observation window.
	got := browser.EvalInt(t, fmt.Sprintf(`(() => {
		const requests = performance.getEntriesByType("resource")
			.filter(entry => new URL(entry.name).pathname === "/api/v1/views/efficiency");
		const end = requests[0]?.startTime + %d;
		return requests.filter(entry => entry.startTime <= end).length;
	})()`, (liveWindow+settle).Milliseconds()))
	if got != 1 {
		t.Fatalf("efficiency requests started in the live window = %d, want 1 (cold load only)", got)
	}
	browser.AssertClean(t)
}
