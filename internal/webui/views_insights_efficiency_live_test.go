package webui_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

// Ten live ticks at three-second intervals must leave the cold load as the only
// Efficiency request, even though every tick refreshes health.
func TestInsightsEfficiencyRefreshAtMostPerMinuteLive(t *testing.T) {
	t.Parallel()
	browser, events, efficiencyRequests := loadInsightsEfficiency(t)
	if os.Getenv("TEUET_PERF") == "1" {
		checkLiveEfficiencyWindow(t, browser, events)
	} else {
		waitSettled := holdInsightsClock(t, browser)
		for range 10 {
			before := browser.EvalInt(t, `window.__healthReads`)
			events <- struct{}{}
			browser.Wait(t, `window.__clock.timers.size > 0`)
			browser.Eval(t, `window.__insightsNow += 3000; window.__clock.advance(3000)`)
			waitSettled(before)
		}
		if got := efficiencyRequests.Load(); got != 1 {
			t.Fatalf("efficiency requests after ten live ticks = %d, want 1 (cold load only)", got)
		}
	}
	browser.AssertClean(t)
}

func checkLiveEfficiencyWindow(t *testing.T, browser *cdp.Page, events chan<- struct{}) {
	t.Helper()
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
}
