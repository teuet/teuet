package webui_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/broker"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func TestFleetPoolShowsQuotaOrReason(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	decider := broker.New(nil)
	success := decider.ClassifyProbe(domain.PoolSnapshot{ID: "pool-codex", NodeID: "node-1", Runtime: "codex"}, broker.ProbeInput{
		OK: true, RemainingUnits: new(1), CapacityUnits: new(1), At: view.AsOf,
	}).Snapshot
	failure := decider.ClassifyProbe(success, broker.ProbeInput{
		ErrorClass: "environment", At: view.AsOf.Add(time.Second),
	}).Snapshot
	if failure.RemainingFraction.Value != nil || failure.RemainingFraction.Unavailable != "quota_probe_failed" {
		t.Errorf("failed probe quota = %+v", failure.RemainingFraction)
	}
	var failed atomic.Bool
	srv := fleetShell(t, &served, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) {
			var codex any = map[string]any{
				"id": success.ID, "node_id": success.NodeID, "runtime": success.Runtime,
				"probe_ok": success.ProbeOK, "remaining_fraction": success.RemainingFraction,
				"window": "90m", "resets_at": view.AsOf.Add(90 * time.Minute),
				"windows": []map[string]any{
					{"name": "90m", "remaining_percent": 40, "resets_at": view.AsOf.Add(90 * time.Minute), "governing": true},
					{"name": "weekly gpt-5.3-codex-extra-long-model-name", "remaining_percent": 60, "resets_at": view.AsOf.Add(7 * 24 * time.Hour)},
				},
			}
			if failed.Load() {
				codex = failure
			}
			writeTestJSON(w, http.StatusOK, map[string]any{
				"contract_version": view.ContractVersion, "as_of": view.AsOf, "nodes": view.Nodes,
				"pools": map[string]any{"value": []any{
					codex,
					map[string]any{"id": "pool-claude", "node_id": "node-1", "runtime": "claude",
						"remaining_fraction": domain.Unavailable[float64]("quota_source_unavailable", view.AsOf)},
					map[string]any{"id": "pool-agy", "node_id": "node-1", "runtime": "agy",
						"remaining_fraction": domain.Unavailable[float64]("quota_unexpected_shape", view.AsOf)},
					map[string]any{"id": "pool-grok", "node_id": "node-1", "runtime": "grok",
						"remaining_fraction": domain.Unavailable[float64]("probe_omitted_units", view.AsOf)},
				}},
			})
		})
	})
	browser := cdp.Start(t, t.Context(), chrome)
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, ".fleet-pool")
	for selector, checks := range map[string][]string{
		"pool-codex":  {"100.0%", "90m", "40%", "governing", "weekly gpt-5.3-codex-extra-long-model-name", "60%", "resets"},
		"pool-claude": {"quota source could not be read"},
		"pool-agy":    {"quota source returned unrecognized data"},
		"pool-grok":   {"this runtime has no read-only quota source"},
	} {
		row := browser.EvalString(t, `document.querySelector('[data-key="`+selector+`"]').textContent`)
		for _, want := range checks {
			if !strings.Contains(row, want) {
				t.Errorf("%s row %q lacks %q", selector, row, want)
			}
		}
	}
	if got := browser.EvalInt(t, `document.documentElement.scrollWidth`); got > 390 {
		t.Errorf("Fleet scroll width = %d at a 390px viewport", got)
	}
	failed.Store(true)
	browser.Eval(t, fmt.Sprintf(`(async () => {
		await (await import(%q)).update(document.querySelector('.page[data-view="fleet"]'));
	})()`, bundledModuleURL(t, browser, "/views/fleet.js")))
	row := browser.EvalString(t, `document.querySelector('[data-key="pool-codex"]').textContent`)
	if !strings.Contains(row, "the quota check failed") || strings.Contains(row, "100") || strings.Contains(row, "resets") || strings.Contains(row, "90m") {
		t.Errorf("failed probe row retained quota or omitted the failure reason: %q", row)
	}
	browser.AssertClean(t)
}

func TestFleetShowsReserve(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	view := fleetFixture(true)
	pools := *view.Pools.Value
	pools[0].QuotaWindow = domain.QuotaWindow{ActualRemainingPercent: new(8.0), ReservePercent: new(10.0), Window: "90m"}
	pools[0].RemainingFraction = domain.Measured(0.0, view.AsOf)
	pools[1].RemainingFraction = domain.Measured(0.08, view.AsOf)
	retry := view.AsOf.Add(time.Hour)
	pools = append(pools, domain.PoolSnapshot{ID: "pool-alice", NodeID: pools[0].NodeID, Runtime: "claude",
		Circuit: domain.CircuitOpen, RetryAt: &retry, RemainingFraction: domain.Measured(0.0, view.AsOf),
		QuotaWindow: domain.QuotaWindow{ReservePercent: new(100.0)}})
	view.Pools.Value = &pools
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	browser := cdp.Start(t, t.Context(), chrome)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, ".fleet-pool")

	text := func(pool string) string {
		return browser.EvalString(t, fmt.Sprintf(`document.querySelector('[data-key="%s"]').textContent`, pool))
	}
	if row := text("pool-1"); !strings.Contains(row, "8% left, 10% reserved") || !strings.Contains(row, "90m window") {
		t.Errorf("pool with reserve = %q", row)
	}
	if row := text("pool-2"); !strings.Contains(row, "8.0%") || strings.Contains(row, "reserved") {
		t.Errorf("pool without reserve = %q", row)
	}
	// Exact text: no quota bar, window, reset time or circuit pill suggests that the pool comes back.
	if row := text("pool-alice"); row != "claude alicereserved completely" {
		t.Errorf("completely reserved pool = %q", row)
	}
	browser.Eval(t, `document.getElementById('btn-lang').click()`)
	browser.Wait(t, `document.querySelector('[data-key="pool-alice"]')?.textContent === 'claude alice完全预留'`)
	browser.Wait(t, `document.querySelector('[data-key="pool-1"]')?.textContent.includes('剩余 8%，预留 10%')`)
	if row := text("pool-2"); strings.Contains(row, "预留") {
		t.Errorf("localized pool without reserve = %q", row)
	}
	browser.AssertClean(t)
}
