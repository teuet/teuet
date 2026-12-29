package webui_test

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func TestInsightsItemElapsedPhone(t *testing.T) {
	browser := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	setViewport(t, browser, 390, 900, true)
	view := newGovMockState().efficiency
	view.ItemElapsed = &domain.ItemElapsed{
		Current: domain.ItemElapsedWindow{Confirmed: 2, Measured: 1,
			MedianSeconds: domain.Measured(120.0, view.AsOf),
			P90Seconds:    domain.Unavailable[float64]("fewer than 5 items with a recorded worker start", view.AsOf),
			Parts:         []domain.ItemElapsedPart{{Name: "checks", MedianSeconds: 60, TotalSeconds: 60}}},
		Prior: &domain.ItemElapsedWindow{
			MedianSeconds: domain.Unavailable[float64]("no first confirmations in the window", view.AsOf),
			P90Seconds:    domain.Unavailable[float64]("fewer than 5 items with a recorded worker start", view.AsOf),
		},
	}
	browser.Navigate(t, insightsServer(t, func(int) domain.EfficiencyView { return view }).URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-section="item-elapsed"]`)
	block := browser.EvalString(t, `document.querySelector('[data-section="item-elapsed"]').innerText`)
	for _, want := range []string{"First worker start to first confirmation", "Selected window", "Prior window", "2m",
		"1 without a recorded worker start", "fewer than 5 items", "no first confirmations", "Checks", "Total"} {
		if !strings.Contains(block, want) {
			t.Errorf("missing %q in %q", want, block)
		}
	}
	browser.Wait(t, `[...document.querySelectorAll('[data-section="item-elapsed"] table')].every((table) =>
		table.scrollWidth <= table.clientWidth && table.getBoundingClientRect().right <= 390)`)
	browser.AssertClean(t)
}
