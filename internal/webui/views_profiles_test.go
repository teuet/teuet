package webui_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func TestInsightsRendersModelProfiles(t *testing.T) {
	chrome := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		at := view.AsOf
		sourceDate := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
		all := domain.ProfileWorkType{
			WorkType: "all", Runs: 50, SuccessRate: domain.Measured(.5, at), ReworkRate: domain.Measured(.5, at),
			MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: domain.Measured(1.5, at),
		}
		work := domain.ProfileWorkType{
			WorkType: "build", Runs: 25, SuccessRate: domain.Measured(.92, at), ReworkRate: domain.Measured(.08, at),
			MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: domain.Measured(1.5, at),
		}
		review := work
		review.WorkType = "review"
		review.Cost = domain.Unavailable[float64]("no_cost_in_sample", at)
		view.Profiles = []domain.ModelProfile{{
			Runtime: "claude", Model: "sonnet", Effort: "medium", ByWorkType: []domain.ProfileWorkType{all, work, review},
			PendingProposals: []domain.ProfileProposal{{ID: "proposal", SourceCitation: "Public benchmark", SourceDate: &sourceDate}},
		}}
		view.ProfilesTotal = domain.ListCount{Total: 21, HasMore: true}
		return view
	})
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chrome)
	for _, tc := range []struct {
		width  int
		mobile bool
	}{{1280, false}, {390, true}} {
		setViewport(t, browser, tc.width, 900, tc.mobile)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.WaitSelector(t, `[data-view="efficiency"]`)
		// One row per (profile, task type): the all-types summary, build, and review.
		if got := browser.EvalInt(t, `document.querySelectorAll('.profile-table tbody tr').length`); got != 3 {
			t.Fatalf("at %d px, profile rows = %d, want 3 (all, build, review)", tc.width, got)
		}
		// The task type prints once per row, in its own cell, never repeated under every metric.
		if got := browser.EvalString(t, `document.querySelector('.profile-table tbody tr:nth-child(2) .profile-type').textContent`); got != "build" {
			t.Errorf("at %d px, second row's task type = %q, want build", tc.width, got)
		}
		if got := browser.EvalInt(t, `[...document.querySelectorAll('.profile-table tbody tr')].filter((tr) => tr.textContent.includes('build')).length`); got != 1 {
			t.Errorf("at %d px, \"build\" appears in %d rows, want exactly 1 (no longer repeated per metric cell)", tc.width, got)
		}
		got := browser.EvalString(t, `document.querySelector('[data-section="model-profiles"]').textContent`)
		for _, want := range []string{"Model profiles", "claude", "sonnet@medium", "All types", "92", "8", "14m", "$1.50", "build", "review", "no measured cost", "Pending proposal", "Public benchmark", "2026-12-15", "21"} {
			if !strings.Contains(got, want) {
				t.Errorf("at %d px, missing %q in %q", tc.width, want, got)
			}
		}
		if tc.mobile {
			if width := browser.EvalInt(t, `document.documentElement.scrollWidth`); width > tc.width {
				t.Errorf("page overflows at %d px: width %d", tc.width, width)
			}
			browser.Wait(t, `getComputedStyle(document.querySelector('.profile-table tbody td[data-label="Success"]'), '::before').content.includes('Success')`)
		} else {
			browser.Wait(t, `[...document.querySelectorAll('.profile-table th')].every((th, i) => Math.abs(th.getBoundingClientRect().left - document.querySelectorAll('.profile-table tbody tr')[0].children[i].getBoundingClientRect().left) < 1)`)
		}
		browser.AssertClean(t)
	}
}

func TestFleetPoolRowShowsProfileHeadline(t *testing.T) {
	chrome := cdp.RequireChromium(t)
	view := fleetFixture(true)
	view.PoolProfiles = map[domain.ID]domain.PoolProfileHeadline{"pool-1": {
		Model: "sonnet", Effort: "medium", SuccessRate: domain.Measured(.92, view.AsOf),
		MedianDispatchToConfirmed: domain.Measured(840.0, view.AsOf),
	}}
	var live atomic.Pointer[domain.NowView]
	live.Store(&view)
	srv := fleetShell(t, &live)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chrome)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-pool[data-key="pool-1"]`)
	if got := browser.EvalString(t, `document.querySelector('.fleet-pool[data-key="pool-1"] .fleet-pool-profile')?.textContent || ""`); got != "sonnet@medium · 92% ok · 14m median" {
		t.Errorf("measured headline = %q", got)
	}
	if got := browser.EvalInt(t, `document.querySelectorAll('.fleet-pool[data-key="pool-2"] .fleet-pool-profile').length`); got != 0 {
		t.Errorf("unmeasured pool rendered %d headlines", got)
	}
	browser.AssertClean(t)
}
