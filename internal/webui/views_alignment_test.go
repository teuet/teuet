package webui_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// alignProbe checks a list of {rows, cells} pairs: for each `rows` selector, every matching element's
// descendant `cells[i]` (a :scope-qualified selector) must sit at the same left x, within 1px, across
// every row -- the shared row-list grid's whole point (goal 1-3). It returns one "selector: spread=
// N.Npx" line per column that drifted, or "" when every list checked is aligned.
const alignProbe = `(checks) => {
  const bad = [];
  for (const { rows: rowSel, cells } of checks) {
    const rows = [...document.querySelectorAll(rowSel)];
    if (rows.length < 2) { bad.push(rowSel + ": only " + rows.length + " row(s), cannot check alignment"); continue; }
    for (const cellSel of cells) {
      const lefts = rows.map((r) => r.querySelector(cellSel)).filter(Boolean).map((c) => c.getBoundingClientRect().left);
      if (lefts.length < 2) continue;
      const spread = Math.max(...lefts) - Math.min(...lefts);
      if (spread > 1) bad.push(rowSel + " " + cellSel + ": spread=" + spread.toFixed(1) + "px across " + lefts.length + " rows");
    }
  }
  return bad.join("\n");
}`

// feedMoreUnderHandlesProbe pins the one Activity alignment fact a plain element/class selector
// cannot see: the "+N more" link's own label is a bare text node (not wrapped in a span), so it
// never matches a class-based alignment check; it must still start at the same left x as every
// handle shown above it (L3 screenshot review #2: "+1 more" sat at the row's bare left edge,
// not under the handles column).
const feedMoreUnderHandlesProbe = `() => {
  const handleLefts = [...document.querySelectorAll('.feed-item-line .feed-handle, .feed-entry-line1:not(.stack-xs) .feed-handle')].map((h) => h.getBoundingClientRect().left);
  const more = document.querySelector('.feed-more');
  if (!more || handleLefts.length < 2) return "too few handles/more buttons to check";
  const label = [...more.childNodes].find((n) => n.textContent && n.textContent.trim() && !n.classList?.contains('feed-glyph'));
  if (!label) return "+N more button has no text label";
  let moreLeft;
  if (label.nodeType === 1) {
    moreLeft = label.getBoundingClientRect().left;
  } else {
    const r = document.createRange();
    r.selectNodeContents(label);
    moreLeft = r.getBoundingClientRect().left;
  }
  const spread = Math.max(moreLeft, ...handleLefts) - Math.min(moreLeft, ...handleLefts);
  return spread > 1 ? "+N more left=" + moreLeft.toFixed(1) + " vs handles " + handleLefts.map((n) => n.toFixed(1)).join(",") : "";
}`

func assertColumnsAligned(t *testing.T, b *cdp.Page, label, checksJS string) {
	t.Helper()
	got := b.EvalString(t, "("+alignProbe+")("+checksJS+")")
	if got != "" {
		t.Errorf("%s: columns not aligned across rows:\n%s", label, got)
	}
}

func assertFeedMoreUnderHandles(t *testing.T, b *cdp.Page, label string) {
	t.Helper()
	got := b.EvalString(t, "("+feedMoreUnderHandlesProbe+")()")
	if got != "" {
		t.Errorf("%s: \"+N more\" not aligned under the handles column: %s", label, got)
	}
}

// alignmentFleetFixture: two online nodes carrying heterogeneous run and pool rows -- short and long
// handles/titles, a measured pool, an open-circuit pool with a retry pill, and a pool with no quota
// reading but a long model list -- so a row-list grid that only happened to work for one uniform
// shape would still be caught.
func alignmentFleetFixture() domain.NowView {
	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	frac := 0.42
	est := domain.BasisEstimated
	model := "opus"
	dosA, dosB, dosC := domain.ID("d-align-a"), domain.ID("d-align-b"), domain.ID("d-align-c")
	return domain.NowView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Inbox: domain.Measured([]domain.InboxGroup{}, at), Waiting: domain.Measured([]domain.DossierWait{}, at),
		Unclaimed:    domain.Measured([]domain.UnclaimedItem{}, at),
		Repositories: domain.Measured([]domain.RepositoryStatus{}, at),
		ActiveRuns: domain.Measured([]domain.ActiveRun{
			{Run: domain.Run{ID: "run-1", DossierID: &dosA, Role: domain.RunWorker, Runtime: "claude-code", Model: &model, NodeID: "node-1", StartedAt: at.Add(-8 * time.Minute)}, Handle: "O1.KR1.W1", Title: "short", Stage: domain.StageWork},
			{Run: domain.Run{ID: "run-2", DossierID: &dosB, Role: domain.RunReviewer, Runtime: "claude-code", Model: &model, NodeID: "node-1", StartedAt: at.Add(-3 * time.Minute)}, Handle: "O12.KR34.W567", Title: "A considerably longer delivery title that forces ellipsis", Stage: domain.StageReview},
			{Run: domain.Run{ID: "run-3", DossierID: &dosC, Role: domain.RunWorker, Runtime: "gemini", Model: &model, NodeID: "node-3", StartedAt: at.Add(-50 * time.Second)}, Handle: "O2.KR1.W9", Title: "another item", Stage: domain.StageAudit},
		}, at),
		Nodes: domain.Measured([]domain.NodeStatus{
			{ID: "node-1", Owner: "alice", Runtimes: []string{"claude-code"}, LastHeartbeat: domain.Measured(at.Add(-5*time.Second), at), Healthy: true},
			{ID: "node-3", Owner: "carol", Runtimes: []string{"gemini"}, LastHeartbeat: domain.Measured(at.Add(-26*time.Second), at), Healthy: true},
		}, at),
		Pools: domain.Measured([]domain.PoolSnapshot{
			{ID: "pool-1", NodeID: "node-1", Runtime: "claude-code", Circuit: domain.CircuitClosed,
				RemainingFraction: domain.Reading[float64]{Value: &frac, Freshness: &at, Basis: &est},
				RemainingUnits:    domain.Unavailable[int]("units unavailable", at), UpdatedAt: at},
			{ID: "pool-2", NodeID: "node-1", Runtime: "claude-code", Circuit: domain.CircuitOpen,
				RemainingFraction: domain.Unavailable[float64]("quota unavailable", at),
				RemainingUnits:    domain.Unavailable[int]("units unavailable", at), RetryAt: &at, UpdatedAt: at},
			{ID: "pool-selftest-agy", NodeID: "node-3", Runtime: "agy", Circuit: domain.CircuitClosed,
				RemainingFraction: domain.Unavailable[float64]("probe_omitted_units", at),
				RemainingUnits:    domain.Unavailable[int]("units unavailable", at),
				Models:            []string{"opus", "sonnet", "a-model-with-a-conspicuously-long-name"}, UpdatedAt: at},
		}, at),
		DetectorAlerts: domain.Measured(0, at), NodeHealth: domain.Measured(2, at),
		Quota:  domain.Reading[float64]{Value: &frac, Freshness: &at, Basis: &est},
		Budget: domain.Measured(12.5, at), Coverage: []domain.CoverageGap{},
	}
}

// TestListColumnsAlignAcrossRows is the dossier's required guard (goal, requirement 3): for every
// row-list the shared CSS Grid/subgrid pattern applies to, each column's left edge stays within 1px
// across every row, at desktop (1280px) and phone (390px) alike, with rows whose own content differs
// widely in width -- a long handle, a wide quota reading, a heterogeneous pool shape. On the
// unmodified flex/table layouts this fails; the row-list grid above (styles.css .rowgrid-*, and the
// per-list grid-template-columns in fleet.css/activity.css/detail.css/insights.css/tree.css) is what
// makes it pass.
func TestListColumnsAlignAcrossRows(t *testing.T) {
	t.Parallel()
	t.Run("fleet_run_and_pool_rows", func(t *testing.T) {
		chromeBin := cdp.RequireChromium(t)
		view := alignmentFleetFixture()
		var served atomic.Pointer[domain.NowView]
		served.Store(&view)
		srv := fleetShell(t, &served)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		for _, width := range []int{1280, 390} {
			setViewport(t, browser, width, 900, width < 600)
			browser.Navigate(t, srv.URL+"/#/fleet")
			browser.WaitSelector(t, `[data-view="fleet"] .fleet-pool`)
			browser.AssertClean(t)
			assertColumnsAligned(t, browser, fmt.Sprintf("fleet at %dpx", width), `[
				{ rows: ".fleet-node .fleet-row", cells: [":scope > :last-child"] },
				{ rows: ".fleet-node .fleet-worker", cells: [".fleet-worker-link", ".fleet-worker-since"] },
				{ rows: ".fleet-node .fleet-pool", cells: [".fleet-pool-main", ".fleet-pool-tail"] }
			]`)
		}
	})

	t.Run("activity_feed_rows_mixed_handle_lengths", func(t *testing.T) {
		chromeBin := cdp.RequireChromium(t)
		longHandle := "O999.KR123.A-Conspicuously-Long-Handle-Over-130px-W1"
		bulk := feedLine("bulk", "landed", time.Minute, "O1.W1", longHandle, "O2.W2", "O3.W3")
		solo1 := feedLine("solo-short", "landed", 5*time.Minute, "O1.W1")
		solo2 := feedLine("solo-long", "approve", 10*time.Minute, longHandle)
		var served atomic.Pointer[domain.TeamView]
		served.Store(feedView(bulk, solo1, solo2))
		srv := activityShell(t, &served)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		for _, width := range []int{1280, 390} {
			setViewport(t, browser, width, 900, width < 600)
			browser.Navigate(t, srv.URL+"/#/activity")
			browser.WaitSelector(t, `[data-key="decision:bulk"] .feed-more`)
			browser.AssertClean(t)
			assertColumnsAligned(t, browser, fmt.Sprintf("activity at %dpx", width), `[
				{ rows: ".feed-item-line, .feed-entry-line1:not(.stack-xs)", cells: [".feed-handle"] }
			]`)
			assertFeedMoreUnderHandles(t, browser, fmt.Sprintf("activity at %dpx", width))
		}
	})

	t.Run("detail_diffstat_and_probe_rows", func(t *testing.T) {
		f := newChangeDetailFixture()
		f.checksByID["d-w8"] = []any{
			map[string]any{"id": "t1", "kind": "probe", "spec": `go test ./internal/dispatch -run "^TestA$"`, "required": true},
			map[string]any{"id": "t2", "kind": "probe", "spec": `go test ./internal/webui -run "^TestAVeryMuchLongerNameThatPushesTheRestOfTheRowRight$"`, "required": true},
			map[string]any{"id": "t3", "kind": "probe", "spec": `go vet`, "required": true},
		}
		f.probeByID["d-w8"] = []any{
			map[string]any{"id": "p1", "check_id": "t1", "result": "pass", "delivery_sha256": hashA, "intent_rev": 1, "recorded_at": "2026-12-17T08:00:00Z"},
			map[string]any{"id": "p2", "check_id": "t2", "result": "fail", "delivery_sha256": hashA, "intent_rev": 1, "recorded_at": "2026-12-17T08:00:00Z"},
			map[string]any{"id": "p3", "check_id": "t3", "result": "pass", "delivery_sha256": hashA, "intent_rev": 1, "recorded_at": "2026-12-17T08:00:00Z"},
		}
		f.changeByID["d-w8"] = map[string]any{
			"closeout": map[string]any{"changed": "Aligns row-list columns across the app."},
			"areas": []any{
				map[string]any{"component": "internal/webui/static/css", "files": 7, "added": 5, "deleted": 2},
				map[string]any{"component": "internal/dispatch", "files": 1, "added": 234, "deleted": 118},
				map[string]any{"component": "x", "files": 1, "added": 1, "deleted": 0},
			},
		}

		for _, tc := range []struct {
			width, height int
			mobile        bool
		}{{1280, 900, false}, {390, 844, true}} {
			p := openChangePage(t, f, tc.width, tc.height, tc.mobile)
			p.open("O4.KR2.W8", "verify")
			p.WaitSelector(t, `.ip-row.ip-probe`)
			p.AssertClean(t)
			assertColumnsAligned(t, p.Page, fmt.Sprintf("detail diffstat/probe at %dpx", tc.width), `[
				{ rows: ".ip-area-row", cells: [":scope > :nth-child(2)", ":scope > :nth-child(3)"] },
				{ rows: ".ip-row.ip-probe", cells: [":scope > :nth-child(2)"] }
			]`)
		}
	})

	t.Run("insights_metric_tables", func(t *testing.T) {
		chromeBin := cdp.RequireChromium(t)
		srv := insightsServer(t, func(int) domain.EfficiencyView { return liveShapedEfficiency(newGovMockState().efficiency) })
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		setViewport(t, browser, 1280, 900, false)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.WaitSelector(t, `[data-view="efficiency"] .metric-table tbody tr[data-metric]`)
		browser.AssertClean(t)
		// Insights' column grid is a desktop-only layout (phone stacks each metric into a block with
		// no column concept, insights.css's own comment and media query); checked at 1280 only.
		// Metric and Value are the two columns every table shares, so they align across every
		// table on the page; Delta/Target/N are dropped per table when that table's own rows have
		// nothing to show for them (requirement: empty metric columns are hidden), so those three
		// shift width from one table to the next and are not checked across tables here.
		assertColumnsAligned(t, browser, "insights at 1280px", `[
			{ rows: '.metric-table tbody tr[data-metric]', cells: [".metric-value"] }
		]`)
	})

	t.Run("work_tree_rows_and_now_strip", func(t *testing.T) {
		view := portalFixture()
		h := newWorkShell(t, view)
		browser, cancel := workBrowser(t)
		defer cancel()
		for _, width := range []int{1280, 390} {
			setViewport(t, browser, width, 900, width < 600)
			browser.Navigate(t, h.srv.URL+"/#/work")
			browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
			browser.AssertClean(t)
			// The desktop 4-column grid only applies above the 640px breakpoint (tree.css); below it
			// the track turns into a wrapped strip of its own, by design, so only check it at 1280.
			// Each group of the strip sizes its own phrase column, so only the first two line up across all.
			checks := `[{ rows: ".now-row", cells: [".now-handle", ".now-title"] }]`
			if width >= 641 {
				checks = `[
					{ rows: '.w-row[data-landed="true"]', cells: [":scope > :nth-child(2)", ":scope > :nth-child(3)", ":scope > :nth-child(4)"] },
					{ rows: ".now-row", cells: [".now-handle", ".now-title"] }
				]`
			}
			assertColumnsAligned(t, browser, fmt.Sprintf("work tree/now strip at %dpx", width), checks)
		}
	})
}
