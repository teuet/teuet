package webui_test

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

const (
	repoID  = domain.ID("id-665DMCQE7XAZLFXPJ5QQRFQPVI")
	nodeAID = domain.ID("id-IZVLTFJ5OI7XESZQYCF6BQJ4U2")
	nodeBID = domain.ID("id-TZ6GAAAAAAAAAAAAAAAAAAAAAA")
)

var rawID = regexp.MustCompile(`id-[A-Z2-7]{26}`)

// TestInsightsPhoneCompactAndNoRawIDs: on a phone each metric is two lines with the basis note once per table header,
// and no opaque id shows in the visible text of Activity, Fleet or Insights.
func TestInsightsPhoneCompactAndNoRawIDs(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 900, true)
	text := func() string { return browser.EvalString(t, `document.body.innerText`) }
	noIDs := func(page string) {
		t.Helper()
		if m := rawID.FindString(text()); m != "" {
			t.Errorf("%s shows a raw id %s", page, m)
		}
	}

	// Activity: a merged approve-and-land line and a fleet landing.
	team := feedView(feedLine("a", "approve_landed", time.Minute, "O1.W1", "O1.W2"), feedLine("b", "landed", 5*time.Minute, "O1.W3"))
	team.Decisions.Items[1].Actor = "fleet"
	var served atomic.Pointer[domain.TeamView]
	served.Store(team)
	browser.Navigate(t, activityShell(t, &served).URL+"/#/activity")
	browser.WaitSelector(t, `.feed-entry`)
	noIDs("activity")

	// Fleet: gaps name nodes by their short names.
	now := fleetFixture(true)
	now.Nodes = domain.Measured([]domain.NodeStatus{{ID: nodeAID, Owner: "a", LastHeartbeat: domain.Unavailable[time.Time]("none", now.AsOf)}, {ID: nodeBID, Owner: "b", LastHeartbeat: domain.Unavailable[time.Time]("none", now.AsOf)}}, now.AsOf)
	now.Repositories = domain.Measured([]domain.RepositoryStatus{{RepoID: repoID, Name: "teuet", LastSuccess: domain.Unavailable[time.Time]("no scan", now.AsOf)}}, now.AsOf)
	now.Coverage = []domain.CoverageGap{
		{Area: "nodes", Item: "last_heartbeat", Where: string(nodeAID), Reason: "none"},
		{Area: "nodes", Item: "last_heartbeat", Where: string(nodeBID), Reason: "none"},
		{Area: "repositories", Item: "last_scan", Where: string(repoID), Reason: "no scan"},
	}
	var nowServed atomic.Pointer[domain.NowView]
	nowServed.Store(&now)
	browser.Navigate(t, fleetShell(t, &nowServed).URL+"/#/fleet")
	browser.WaitSelector(t, `.fleet-offline-label`)
	noIDs("fleet")

	// Insights: live-size metrics, all fresh and measured, one repository with an opaque id.
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	fresh := eff.AsOf
	measured := domain.BasisMeasured
	eff.Repositories = []domain.RepositoryStatus{{RepoID: repoID, Name: "teuet", LastSuccess: domain.Reading[time.Time]{Value: &fresh, Basis: &measured, Freshness: &fresh}}}
	srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] .metric-table tbody tr`)
	noIDs("insights")

	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	// There is no Basis column at all now (SPEC §4.3): a non-measured basis is a pill on the value itself.
	if got := js(`return [...document.querySelectorAll('.metric-table')].every((t) => !/\bBasis\b/.test(t.innerText))`); got != "true" {
		t.Error("metric tables must not print a Basis column")
	}
	if got := js(`return [...document.querySelectorAll('.metric-table tbody tr[data-metric]')].every((r) => !/just now/.test(r.innerText))`); got != "true" {
		t.Error("fresh metric rows must not repeat \"just now\"")
	}
	// Two lines: name and value share the first, the delta/target/n/evidence line is the second.
	if got := js(`const bad = [...document.querySelectorAll('.metric-table tbody tr[data-metric]:not([data-tone=unavail])')].filter((r) => {
		const top = (e) => Math.round(e.getBoundingClientRect().top);
		const label = r.querySelector('.metric-label'), value = r.querySelector('.metric-value'), n = r.querySelector('.metric-n');
		return Math.abs(top(label) - top(value)) > 8 || top(n) <= top(label) + 8;
	}).map((r) => r.dataset.metric); return bad.join(',')`); got != "" {
		t.Errorf("metric rows not laid out as two lines: %s", got)
	}
	if h, _ := strconv.Atoi(js(`return document.documentElement.scrollHeight`)); h >= 3500 {
		t.Errorf("efficiency page is %dpx tall at 390px, budget 3500", h)
	}
}

// The tests below check Fleet's node-block layout on top of the TestFleet* regression guards in
// views_fleet_blocks_test.go.

// TestFleetPhoneBlockRowsAreNotClipped: at 390px, nothing inside a node block starts left of block.left+8px
// (a clipped row would read, e.g., "idle" as "dle").
func TestFleetPhoneBlockRowsAreNotClipped(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const blocks = [...page.querySelectorAll('.fleet-online > .blk')];
		let worstOverhang = 0;
		for (const b of blocks) {
			const blockLeft = b.getBoundingClientRect().left;
			const rows = b.querySelector('.blk-rows');
			const walker = document.createTreeWalker(rows, NodeFilter.SHOW_TEXT, {
				acceptNode: (n) => n.textContent.trim() !== "" ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_REJECT,
			});
			let n;
			while ((n = walker.nextNode())) {
				const range = document.createRange();
				range.selectNodeContents(n);
				const r = range.getBoundingClientRect();
				if (r.width === 0) continue;
				worstOverhang = Math.max(worstOverhang, (blockLeft + 8) - r.left);
			}
		}
		return String(worstOverhang <= 0.5);
	})()`)
	if got != "true" {
		t.Errorf("phone block row clipping: worst-case left overhang present, got %q, want every leaf text at or right of block.left+8", got)
	}
}

// opaqueNodeFixture: an online node and an offline node, both with system-generated ("id-" prefixed) ids.
func opaqueNodeFixture() domain.NowView {
	view := fleetFixture(true)
	at := view.AsOf
	view.Nodes = domain.Measured([]domain.NodeStatus{
		{ID: nodeAID, Owner: "alice", Runtimes: []string{"claude"}, LastHeartbeat: domain.Measured(at.Add(-5*time.Second), at), Healthy: true},
		{ID: nodeBID, Owner: "selftest", Runtimes: []string{"codex"}, LastHeartbeat: domain.Unavailable[time.Time]("no_heartbeat_recorded", at), Healthy: false},
	}, at)
	view.ActiveRuns = domain.Measured([]domain.ActiveRun{}, at)
	view.Pools = domain.Measured([]domain.PoolSnapshot{}, at)
	return view
}

// TestFleetNodeBandNamesOwnerNotRawID: an online node's band and the offline summary line name the owner
// ("alice node", "selftest node"), never the raw opaque id; the id survives only as a title tooltip.
func TestFleetNodeBandNamesOwnerNotRawID(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := opaqueNodeFixture()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-offline-label`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const band = page.querySelector('.fleet-online .blk .fleet-band-name');
		const offline = page.querySelector('.fleet-offline-label');
		const rawID = /id-[A-Z2-7]{10,}/;
		const bandOK = band.textContent === "alice node" && !rawID.test(band.textContent) && rawID.test(band.title);
		const offlineOK = offline.textContent.includes("selftest node") && !rawID.test(offline.textContent) && rawID.test(offline.title);
		return [bandOK, offlineOK].join("|");
	})()`)
	if got != "true|true" {
		t.Errorf("node naming = %q, want the owner's name everywhere visible and the raw id only in a title", got)
	}
}

// TestFleetPoolReasonIsPlainLineAndSeparatorsSpaced: an unmeasured pool states its reason as one plain muted
// line (no dashed "Unavailable" box), and a worker row's handle/title/stage separators stay spaced with the
// stage word never truncated on phone.
func TestFleetPoolReasonIsPlainLineAndSeparatorsSpaced(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-pool`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const gapPool = [...page.querySelectorAll('.fleet-pool')].find((p) => p.textContent.includes("quota unavailable"));
		const plainReason = !!gapPool && !gapPool.querySelector('.reading-unavail') && !gapPool.textContent.includes("Unavailable");
		const link = page.querySelector('.fleet-worker a.fleet-item');
		const sepsSpaced = /\S · \S/.test(link.textContent);
		const stage = link.querySelector('.fleet-stage');
		const stageNotClipped = stage.scrollWidth <= stage.clientWidth + 1;
		const stageHasWord = /Build|Review|Audit/.test(stage.textContent);
		return [plainReason, sepsSpaced, stageNotClipped, stageHasWord].join("|");
	})()`)
	if got != "true|true|true|true" {
		t.Errorf("pool reason / worker row = %q, want a plain reason line and an unclipped, spaced stage word", got)
	}
}

// TestFleetHugeReferenceBudgetShowsNoSpendingCap: an uncapped budget prints "No spending cap" and no dollar
// figure, however large the (merely informational, non-gating) remaining-budget reading is. Cost
// never gates execution -- a huge reference value reported as capped would be an L0 data defect, not
// something this view should paper over by printing the number.
func TestFleetHugeReferenceBudgetShowsNoSpendingCap(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	huge := 999706.51
	measured := domain.BasisMeasured
	view.Budget = domain.Reading[float64]{Value: &huge, Freshness: &view.AsOf, Basis: &measured}
	view.BudgetCapped = false
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.AssertClean(t)

	budget := browser.EvalString(t, `document.querySelector('.fleet-budget').textContent`)
	if !strings.Contains(budget, "No spending cap") || strings.Contains(budget, "$") {
		t.Errorf("budget line = %q, want \"No spending cap\" and no dollar figure for an uncapped huge reference", budget)
	}
}

// The team/local cap is a spend reference that never gates execution (cost never gates), so
// "remaining" of it means nothing however large or small the number.

// TestFleetBudgetLineShowsSpendNotRemainingReference: a capped budget reading -- however large the
// reference value -- never prints "remaining" or a dollar figure derived from it; the line is
// omitted entirely for a capped budget (see TestFleetSpendLineOmitsCappedReference).
func TestFleetBudgetLineShowsSpendNotRemainingReference(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	huge := 999642.64
	measured := domain.BasisMeasured
	view.Budget = domain.Reading[float64]{Value: &huge, Freshness: &view.AsOf, Basis: &measured}
	view.BudgetCapped = true
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.Wait(t, `document.querySelector('.fleet-budget').dataset.mode !== 'loading'`)
	browser.AssertClean(t)

	budget := browser.EvalString(t, `document.querySelector('.fleet-budget').textContent`)
	lower := strings.ToLower(budget)
	if strings.Contains(lower, "remaining") || strings.Contains(budget, "$") || strings.Contains(budget, "999642") {
		t.Errorf("budget line = %q, want no \"remaining\" wording and no dollar figure derived from the reference", budget)
	}
	if budget != "" {
		t.Errorf("budget line = %q, want it omitted: the real cost read is unavailable", budget)
	}
}

// TestFleetWorkerRowSeparatorAndSingleLinePhone: at 390px a worker row keeps its handle, title and
// stage on one line with spaced separators, and the started-at time stays right-aligned on that same
// line rather than wrapping to a second one.
func TestFleetWorkerRowSeparatorAndSingleLinePhone(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-worker`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const row = document.querySelector('[data-view="fleet"] .fleet-worker');
		const link = row.querySelector('a.fleet-item');
		const since = row.querySelector('.fleet-worker-since');
		const sepsSpaced = /\S · \S/.test(link.textContent);
		const top = (e) => Math.round(e.getBoundingClientRect().top);
		const sameLine = Math.abs(top(link) - top(since)) <= 2;
		const sinceRightOfLink = since.getBoundingClientRect().left >= link.getBoundingClientRect().right;
		return [sepsSpaced, sameLine, sinceRightOfLink].join("|");
	})()`)
	if got != "true|true|true" {
		t.Errorf("worker row phone layout = %q, want spaced separators, handle/title/stage and time on one line with the time right-aligned", got)
	}
}

// TestFleetPhoneLayoutKeepsTextColumnWidth: at 390px no text cell of a node block's row collapses to a
// sliver. The pool's label, reading and reason, and the run's title each keep at least 80px, so
// "idle" and "the quota check did not report units" never print one letter per line. Started-at
// times are short by design and sit in their own right-aligned tail column, so they are not checked.
func TestFleetPhoneLayoutKeepsTextColumnWidth(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := compactFixture()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-node .fleet-row`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const cells = [...document.querySelectorAll('[data-view="fleet"] .fleet-node .fleet-row > *')]
			.filter((c) => c.textContent.trim() && !c.matches('.fleet-sep, .fleet-worker-since'));
		return [cells.length, ...cells.filter((c) => c.getBoundingClientRect().width < 80).map((c) => c.textContent.trim())].join("|");
	})()`)
	if parts := strings.Split(got, "|"); parts[0] == "0" || len(parts) > 1 {
		t.Errorf("fleet phone text cells narrower than 80px (cells|narrow...) = %q", got)
	}
}
