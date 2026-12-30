package webui_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func TestFleetCostOnFirstRender(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)

	for _, viewport := range []struct {
		name   string
		width  int
		mobile bool
	}{
		{"desktop", 1280, false},
		{"phone", 390, true},
	} {
		for _, fixture := range []struct {
			name string
			cost domain.Reading[float64]
			want string
		}{
			{"measured", domain.Reading[float64]{Value: new(5.07), Basis: new(domain.BasisMeasured), Note: "1/2 items priced"}, "Cost / confirmed item (last 28 days): $5.07 1/2 items priced"},
			{"estimated", domain.Reading[float64]{Value: new(7.132), Basis: new(domain.BasisEstimated)}, "Cost / confirmed item (last 28 days): $7.13 est."},
			{"unavailable", domain.Unavailable[float64]("no_confirmed_dossiers", view.AsOf), "Cost / confirmed item: Unavailable — nothing confirmed yet"},
		} {
			t.Run(viewport.name+"/"+fixture.name, func(t *testing.T) {
				var teamRequests atomic.Int32
				srv := fleetShell(t, &served, func(mux *http.ServeMux) {
					mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
						teamRequests.Add(1)
						writeTestJSON(w, http.StatusOK, domain.TeamView{
							ContractVersion:      domain.ReadContractVersion,
							AsOf:                 view.AsOf,
							CostPerConfirmedItem: fixture.cost,
							CostWindowDays:       28,
						})
					})
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				browser := cdp.Start(t, ctx, chrome)
				browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
					"width": viewport.width, "height": 800, "deviceScaleFactor": 1, "mobile": viewport.mobile,
				}, nil)
				browser.Call(t, "Page.enable", nil, nil)
				browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
					const observer = new MutationObserver(() => {
						const cost = document.querySelector('[data-view="fleet"] .fleet-cost');
						if (!cost) return;
						window.firstFleetCost = cost.getClientRects().length ? cost.textContent : "";
						observer.disconnect();
					});
					observer.observe(document, {childList: true, subtree: true});
				`}, nil)
				browser.Navigate(t, srv.URL+"/#/fleet")
				browser.Wait(t, `window.firstFleetCost !== undefined`)
				if got := browser.EvalString(t, `window.firstFleetCost`); got != fixture.want {
					t.Errorf("first Fleet cost = %q, want %q", got, fixture.want)
				}
				if got := teamRequests.Load(); got != 1 {
					t.Errorf("Team requests on first Fleet render = %d, want 1", got)
				}
				browser.AssertClean(t)
			})
		}
	}
}
