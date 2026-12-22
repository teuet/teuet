package webui_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// These three guard Fleet's existing, already-correct behavior (an L3 review on a live instance
// missed /api/v1/views/team's ~6s load and screenshotted before it resolved): the cost headline
// figure, a run row's stage word with no orphan separator, and the L3 section's member rows. None
// of these are regressions to fix; the guards exist so a future change cannot silently break them.

// TestFleetHeadlineShowsCost: the headline prints "Cost / confirmed item (last <days> days): $<amount>"
// sourced from the Team view payload Fleet already fetches for L3 presence, with no request of
// its own to /views/efficiency (SPEC §5.2 item 6).
func TestFleetHeadlineShowsCost(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := &atomic.Pointer[domain.NowView]{}
	v := fleetFixture(true)
	view.Store(&v)

	var efficiencyRequests atomic.Int64
	srv := fleetShell(t, view, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
			efficiencyRequests.Add(1)
			writeTestJSON(w, http.StatusOK, domain.EfficiencyView{ContractVersion: domain.ReadContractVersion, AsOf: v.AsOf})
		})
		cost := 4.5
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, http.StatusOK, domain.TeamView{
				ContractVersion: domain.ReadContractVersion, AsOf: v.AsOf,
				CostPerConfirmedItem: domain.Reading[float64]{Value: &cost, Freshness: &v.AsOf, Basis: ptrBasis(domain.BasisMeasured)},
				CostWindowDays:       28,
			})
		})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-cost`)
	browser.Wait(t, `document.querySelector('.fleet-cost').textContent.includes('$4.50')`)
	if got := js(`return document.querySelector('.fleet-cost').textContent`); got != "Cost / confirmed item (last 28 days): $4.50" {
		t.Errorf("fleet cost headline = %q", got)
	}
	if got := efficiencyRequests.Load(); got != 0 {
		t.Errorf("fleet requested /views/efficiency %d time(s); it must come from the Team view instead", got)
	}
	browser.AssertClean(t)
}

// TestFleetRunStageNoOrphanSeparator: an active run with a title shows "<handle> · <title> · <stage>";
// one with no title shows "<handle> <stage>" with a plain space, never a lone " · " sitting before
// the stage with nothing of its own before it (SPEC §4.2).
func TestFleetRunStageNoOrphanSeparator(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	titled := fleetFixture(true)
	untitled := fleetFixture(true)
	(*untitled.ActiveRuns.Value)[0].Title = ""

	for _, tc := range []struct {
		name string
		view domain.NowView
		want string
	}{
		{"titled", titled, "O1.KR1.W1 · Fleet fixture item · Build"},
		{"untitled", untitled, "O1.KR1.W1 Build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &atomic.Pointer[domain.NowView]{}
			v := tc.view
			view.Store(&v)
			srv := fleetShell(t, view)

			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			browser := cdp.Start(t, ctx, chromeBin)
			js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

			browser.Navigate(t, srv.URL+"/#/fleet")
			browser.WaitSelector(t, `.fleet-item`)
			full := js(`return document.querySelector('.fleet-item').textContent`)
			if full != tc.want {
				t.Errorf("run row text = %q, want %q", full, tc.want)
			}
			browser.AssertClean(t)
		})
	}
}

// TestFleetL3SectionListsMembers: the L3 section lists one row per team member once /views/team has
// loaded, naming presence and, when hosted, the hosting node and uptime (SPEC §8.3).
func TestFleetL3SectionListsMembers(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := &atomic.Pointer[domain.NowView]{}
	v := fleetFixture(true)
	view.Store(&v)

	seenAt := v.AsOf.Add(-90 * time.Second)
	startedAt := v.AsOf.Add(-3 * time.Hour)
	srv := fleetShell(t, view, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, http.StatusOK, domain.TeamView{
				ContractVersion: domain.ReadContractVersion, AsOf: v.AsOf,
				Members: []domain.TeamMemberStatus{
					{
						Member:     domain.TeamMember{ID: "alice"},
						L3LastSeen: domain.Reading[time.Time]{Value: &seenAt, Freshness: &v.AsOf, Basis: ptrBasis(domain.BasisMeasured)},
						HostedL3:   &domain.HostedL3Status{NodeID: "l3-host-1", StartedAt: startedAt, Restarts: 0},
					},
					{
						Member:      domain.TeamMember{ID: "selftest"},
						OnlineNodes: 1,
						L3LastSeen:  domain.Unavailable[time.Time]("l3_never_seen", v.AsOf),
					},
				},
			})
		})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-section="l3"] .fleet-l3`)
	browser.Wait(t, `[...document.querySelectorAll('[data-section="l3"]')].length === 1 && document.querySelector('[data-section="l3"]').textContent.includes('alice')`)

	text := js(`return document.querySelector('[data-section="l3"]').textContent`)
	for _, want := range []string{"alice", "L3 active", "hosted on", "l3-host-1", "selftest"} {
		if !strings.Contains(text, want) {
			t.Errorf("L3 section text = %q, want it to contain %q", text, want)
		}
	}
	browser.AssertClean(t)
}

func ptrBasis(b domain.Basis) *domain.Basis { return &b }

// TestFleetRunStageNoSeparator: the stage span holds only the stage word and the title span only the
// title; the " · " between them lives in its own separator node, so no run piece ever carries a
// stray "·" of its own (the "· Build" orphan of an L3 screenshot review).
func TestFleetRunStageNoSeparator(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-item .fleet-stage`)
	got := browser.EvalString(t, `(() => {
		const link = document.querySelector('.fleet-item');
		const stage = link.querySelector('.fleet-stage');
		const title = link.querySelector('.fleet-title');
		return [stage.textContent, title.textContent, stage.textContent.includes('·'), title.textContent.includes('·')].join('|');
	})()`)
	if want := "Build|Fleet fixture item|false|false"; got != want {
		t.Errorf("run piece text = %q, want %q", got, want)
	}
	browser.AssertClean(t)
}

// TestFleetHeadlineRendersCost: the headline's "Cost / confirmed item" line renders once the Team view
// read arrives, with the window and amount from that payload.
func TestFleetHeadlineRendersCost(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := &atomic.Pointer[domain.NowView]{}
	v := fleetFixture(true)
	view.Store(&v)
	srv := fleetShell(t, view, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
			cost := 12.25
			writeTestJSON(w, http.StatusOK, domain.TeamView{
				ContractVersion: domain.ReadContractVersion, AsOf: v.AsOf,
				CostPerConfirmedItem: domain.Reading[float64]{Value: &cost, Freshness: &v.AsOf, Basis: ptrBasis(domain.BasisMeasured)},
				CostWindowDays:       28,
			})
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-cost`)
	browser.Wait(t, `document.querySelector('.fleet-cost').textContent.includes('$12.25')`)
	if got := browser.EvalString(t, `document.querySelector('.fleet-cost').textContent`); got != "Cost / confirmed item (last 28 days): $12.25" {
		t.Errorf("fleet cost headline = %q", got)
	}
	browser.AssertClean(t)
}
