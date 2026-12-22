package webui_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// A pool row with an open circuit carries a reason, a circuit chip and a model list at once; on a
// 390px phone its main cell (label + reason) must not run under its tail cell (chip + models).
func TestFleetPoolRowWithOpenCircuitDoesNotOverlapOnPhone(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	retry := view.AsOf.Add(9 * time.Hour)
	pools := *view.Pools.Value
	pools[1].ID = "pool-selftest-agy"
	pools[1].Circuit = domain.CircuitOpen
	pools[1].RetryAt = &retry
	pools[1].Models = []string{"gemini-4-neon-high", "gemini-4-neon-medium"}
	view.Pools = domain.Measured(pools, view.AsOf)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-pool-tail`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const bad = [];
		for (const row of document.querySelectorAll('[data-view="fleet"] .fleet-pool')) {
			const main = row.querySelector('.fleet-pool-main'), tail = row.querySelector('.fleet-pool-tail');
			if (!main || !tail) continue;
			const m = main.getBoundingClientRect(), t = tail.getBoundingClientRect();
			for (const el of main.querySelectorAll('*')) {
				const r = el.getBoundingClientRect();
				if (r.width === 0 || r.height === 0) continue;
				const overlaps = r.right > t.left + 1 && r.left < t.right - 1 && r.bottom > t.top + 1 && r.top < t.bottom - 1;
				if (overlaps) bad.push(el.className + " " + Math.round(r.left) + "-" + Math.round(r.right) + " vs tail " + Math.round(t.left) + "-" + Math.round(t.right) + " main " + Math.round(m.left) + "-" + Math.round(m.right));
			}
			if (m.right > t.left + 1 && m.bottom > t.top + 1 && m.top < t.bottom - 1 && m.left < t.left) bad.push("main cell runs under tail: " + row.textContent.trim().slice(0, 40));
		}
		return [document.documentElement.scrollWidth <= 390, [...new Set(bad)].join(" ; ")].join("|");
	})()`)
	if got != "true|" {
		t.Errorf("pool rows at 390px overlap or overflow: %q", got)
	}
}
