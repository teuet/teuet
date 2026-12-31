package webui_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestFleetNodeBlockContainsItsWorkersAndPools: each online node renders one block (WP-4, SPEC 4.2); the
// worker running on it and the pool bound to it live inside that block and nowhere else, and no table
// element is used anywhere for workers, nodes or pools. It also covers requirement 3: each node's own
// version renders with the upgrade command or pinned policy where relevant.
func TestFleetNodeBlockContainsItsWorkersAndPools(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	(*view.Nodes.Value)[0].UpgradeCommand = "teuet node upgrade --to v0.2.0"
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const blocks = [...page.querySelectorAll('.fleet-online > .blk')];
		const n1 = blocks.find((b) => b.dataset.key === "node-1");
		const n3 = blocks.find((b) => b.dataset.key === "node-3");
		const bandNamesNode = n1.querySelector(".blk-band").textContent.includes("node-1") && n3.querySelector(".blk-band").textContent.includes("node-3");
		const workerInN1 = !!n1.querySelector('a[href="#/work/O1.KR1.W1"]');
		const workerNotInN3 = !n3.querySelector('a[href="#/work/O1.KR1.W1"]');
		const poolCountOK = n1.querySelectorAll(".fleet-pool").length === 1 && n3.querySelectorAll(".fleet-pool").length === 1;
		const tables = page.querySelectorAll("table").length;
		const n1Version = n1.querySelector(".fleet-band-version").textContent;
		const n3Version = n3.querySelector(".fleet-band-version").textContent;
		const versionsOK = n1Version === "v0.1.0 · teuet node upgrade --to v0.2.0" && n3Version.includes("v0.2.0") && n3Version.includes("pinned");
		return [bandNamesNode, workerInN1, workerNotInN3, poolCountOK, tables, versionsOK].join("|");
	})()`)
	if got != "true|true|true|true|0|true" {
		t.Errorf("node block containment = %q, want each node's own worker and pool inside its block, no table anywhere, and version/target rendered", got)
	}
	if got := browser.EvalString(t, `(() => {
		const nodes = document.querySelectorAll(".fleet-online > .blk");
		const probe = document.createElement("span");
		probe.style.boxShadow = "var(--amb-2)";
		document.body.append(probe);
		const ambient = getComputedStyle(probe).boxShadow;
		probe.remove();
		return [...nodes].filter(n => !getComputedStyle(n).boxShadow.includes(ambient)).map(n => n.dataset.key).join();
	})()`); got != "" {
		t.Errorf("missing top-level shadow on %s", got)
	}
}

// fourPoolGapsFixture: one online node with four pools whose quota is unavailable; one of the four has an
// open circuit, the rest are closed (the healthy state, which must never print the word "closed").
func fourPoolGapsFixture() domain.NowView {
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	mkPool := func(id string, open bool) domain.PoolSnapshot {
		circuit := domain.CircuitClosed
		if open {
			circuit = domain.CircuitOpen
		}
		return domain.PoolSnapshot{
			ID: domain.ID(id), NodeID: "node-1", Runtime: "claude", Circuit: circuit,
			RemainingFraction: domain.Unavailable[float64]("quota_unavailable", at),
			RemainingUnits:    domain.Unavailable[int]("units_unavailable", at),
			UpdatedAt:         at,
		}
	}
	return domain.NowView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Inbox:        domain.Measured([]domain.InboxGroup{}, at),
		Waiting:      domain.Measured([]domain.DossierWait{}, at),
		ActiveRuns:   domain.Measured([]domain.ActiveRun{}, at),
		Repositories: domain.Measured([]domain.RepositoryStatus{}, at),
		Nodes: domain.Measured([]domain.NodeStatus{
			{ID: "node-1", Owner: "alice", Runtimes: []string{"claude"}, LastHeartbeat: domain.Measured(at.Add(-5*time.Second), at), Healthy: true},
		}, at),
		Pools: domain.Measured([]domain.PoolSnapshot{
			mkPool("pool-a", false), mkPool("pool-b", false), mkPool("pool-c", true), mkPool("pool-d", false),
		}, at),
		DetectorAlerts: domain.Measured(0, at), NodeHealth: domain.Measured(1, at),
		Quota:  domain.Unavailable[float64]("no_closed_pools", at),
		Budget: domain.Measured(12.5, at), BudgetCapped: true,
	}
}

// TestFleetStatesEachGapOnceAndHidesHealthyCircuit: the four unavailable-quota pools each state their own
// reason once (never grouped into a "Measurement gaps" list), and the healthy (closed) circuit stays silent
// while the open one shows a chip.
func TestFleetStatesEachGapOnceAndHidesHealthyCircuit(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fourPoolGapsFixture()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-pool`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const text = page.textContent;
		const reasonCount = (text.match(/quota unavailable/g) || []).length;
		const unavailableCount = (text.match(/Unavailable/g) || []).length;
		const hasGapsHeading = text.includes("Measurement gaps");
		const hasClosedWord = text.includes("closed");
		const openChip = [...page.querySelectorAll(".pill")].some((p) => p.textContent === "circuit open");
		return [reasonCount, unavailableCount <= 4, hasGapsHeading, hasClosedWord, openChip].join("|");
	})()`)
	if got != "4|true|false|false|true" {
		t.Errorf("gap/circuit rendering = %q, want each of 4 pools to state its reason once, no gaps heading, no %q, and a circuit open chip", got, "closed")
	}
}

// offlineCollapseFixture: no spend cap configured, and three offline nodes (two seen days ago, one never).
func offlineCollapseFixture() domain.NowView {
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	mkOffline := func(id string, hb domain.Reading[time.Time]) domain.NodeStatus {
		return domain.NodeStatus{ID: domain.ID(id), Owner: "alice", Runtimes: []string{"claude"}, LastHeartbeat: hb, Healthy: false}
	}
	return domain.NowView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Inbox:        domain.Measured([]domain.InboxGroup{}, at),
		Waiting:      domain.Measured([]domain.DossierWait{}, at),
		ActiveRuns:   domain.Measured([]domain.ActiveRun{}, at),
		Repositories: domain.Measured([]domain.RepositoryStatus{}, at),
		Nodes: domain.Measured([]domain.NodeStatus{
			mkOffline("node-a", domain.Measured(at.Add(-3*24*time.Hour), at)),
			mkOffline("node-b", domain.Measured(at.Add(-3*24*time.Hour), at)),
			mkOffline("node-c", domain.Unavailable[time.Time]("no_heartbeat_recorded", at)),
		}, at),
		Pools:          domain.Measured([]domain.PoolSnapshot{}, at),
		DetectorAlerts: domain.Measured(0, at), NodeHealth: domain.Measured(0, at),
		Quota:  domain.Unavailable[float64]("no_credential_pools", at),
		Budget: domain.Unavailable[float64]("no cap", at), BudgetCapped: false,
	}
}

// TestFleetUncappedBudgetAndOfflineNodesCollapse: an uncapped budget prints "No spending cap" with no dollar
// amount, and three offline nodes collapse to one short line naming all three that expands to their blocks.
func TestFleetUncappedBudgetAndOfflineNodesCollapse(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := offlineCollapseFixture()
	*view.Nodes.Value = append(*view.Nodes.Value, domain.NodeStatus{ID: "supervisor-node", SupervisorOnly: true})
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-offline-label`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const budget = page.querySelector('.fleet-budget').textContent;
		const noCap = budget.includes("No spending cap") && !budget.includes("$");
		const details = page.querySelector(".fleet-offline");
		const summary = details.querySelector("summary");
		const namesAll = ["node-a", "node-b", "node-c"].every((n) => summary.textContent.includes(n));
		const heightOK = summary.getBoundingClientRect().height <= 44;
		summary.click();
		const expandedBlocks = details.querySelectorAll(".blk").length;
		const supervisor = page.querySelector(".fleet-online .fleet-workers").textContent;
		return [noCap, namesAll, heightOK, expandedBlocks, supervisor].join("|");
	})()`)
	if got != "true|true|true|3|No worker running" {
		t.Errorf("uncapped budget / offline collapse = %q, want no-cap text, all three names, a <=44px closed line, 3 blocks once expanded, and the supervisor-only node online", got)
	}

	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	if wide := browser.EvalString(t, `String(document.documentElement.scrollWidth <= 390)`); wide != "true" {
		t.Errorf("fleet page overflows the 390px viewport")
	}
}

// TestFleetShowsNodeInstanceAndBuild: each node's band shows its latest heartbeated build
// (shortened), so build skew across the fleet is visible without opening a node (SPEC §8.3,
// §9.3); the instance id itself never prints in visible text (Fleet raw-id review) -- it churns
// on every restart and identifies nothing a person acts on, so it stays reachable only as the
// element's title tooltip, in full.
func TestFleetShowsNodeInstanceAndBuild(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	nodes := *view.Nodes.Value
	nodes[0].Instance = "instance-aaaaaaaa11112222"
	nodes[0].Build = "buildsha-abcdef1234567890"
	view.Nodes = domain.Measured(nodes, view.AsOf)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const n1 = [...page.querySelectorAll('.fleet-online > .blk')].find((b) => b.dataset.key === "node-1");
		const instance = n1.querySelector(".fleet-band-instance");
		return JSON.stringify([instance.textContent, instance.title]);
	})()`)
	var parts [2]string
	if err := json.Unmarshal([]byte(got), &parts); err != nil {
		t.Fatalf("could not parse %q: %v", got, err)
	}
	if strings.Contains(parts[0], "11112222") {
		t.Errorf("fleet band instance text = %q, want the instance id never shown in visible text", parts[0])
	}
	if !strings.Contains(parts[0], "34567890") {
		t.Errorf("fleet band instance text = %q, want it to show the node's build", parts[0])
	}
	if parts[1] != "instance-aaaaaaaa11112222" {
		t.Errorf("fleet band instance title = %q, want the full raw instance id reachable as a copyable detail", parts[1])
	}
}

// nodeQuotaStaleFixture: node-1 hosts two pools that share the same probe_stale reason (quota out
// of date); node-3 hosts one healthy pool with a measured reading.
func nodeQuotaStaleFixture() domain.NowView {
	at := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	frac := 0.5
	est := domain.BasisEstimated
	mkStale := func(id string) domain.PoolSnapshot {
		return domain.PoolSnapshot{
			ID: domain.ID(id), NodeID: "node-1", Runtime: "claude", Circuit: domain.CircuitClosed,
			RemainingFraction: domain.Unavailable[float64]("probe_stale", at),
			RemainingUnits:    domain.Unavailable[int]("units_unavailable", at),
			UpdatedAt:         at,
		}
	}
	return domain.NowView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Inbox:        domain.Measured([]domain.InboxGroup{}, at),
		Waiting:      domain.Measured([]domain.DossierWait{}, at),
		ActiveRuns:   domain.Measured([]domain.ActiveRun{}, at),
		Repositories: domain.Measured([]domain.RepositoryStatus{}, at),
		Nodes: domain.Measured([]domain.NodeStatus{
			{ID: "node-1", Owner: "alice", Runtimes: []string{"claude"}, LastHeartbeat: domain.Measured(at.Add(-5*time.Second), at), Healthy: true},
			{ID: "node-3", Owner: "carol", Runtimes: []string{"gemini"}, LastHeartbeat: domain.Measured(at.Add(-5*time.Second), at), Healthy: true},
		}, at),
		Pools: domain.Measured([]domain.PoolSnapshot{
			mkStale("pool-a"), mkStale("pool-b"),
			{ID: "pool-c", NodeID: "node-3", Runtime: "gemini", Circuit: domain.CircuitClosed,
				RemainingFraction: domain.Reading[float64]{Value: &frac, Freshness: &at, Basis: &est},
				RemainingUnits:    domain.Unavailable[int]("units_unavailable", at), UpdatedAt: at},
		}, at),
		DetectorAlerts: domain.Measured(0, at), NodeHealth: domain.Measured(2, at),
		Quota:  domain.Reading[float64]{Value: &frac, Freshness: &at, Basis: &est},
		Budget: domain.Measured(12.5, at), BudgetCapped: true,
	}
}

// TestFleetNodeQuotaStalenessShownOnce: when every pool on a node shares the probe_stale reason, the
// node header states it once; the pool rows underneath drop their own copy of the same sentence (L3
// screenshot review #2). A node whose pool has a measured reading carries no such note.
func TestFleetNodeQuotaStalenessShownOnce(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := nodeQuotaStaleFixture()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-pool`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const n1 = [...page.querySelectorAll('.fleet-online > .blk')].find((b) => b.dataset.key === "node-1");
		const n3 = [...page.querySelectorAll('.fleet-online > .blk')].find((b) => b.dataset.key === "node-3");
		const sentence = "last quota check is out of date";
		const headerCount = (page.textContent.match(new RegExp(sentence, "g")) || []).length;
		const n1HeaderHas = n1.querySelector(".fleet-band").textContent.includes(sentence);
		const n1PoolReasons = [...n1.querySelectorAll(".fleet-pool")].filter((p) => p.textContent.includes(sentence)).length;
		const n3HeaderHas = n3.querySelector(".fleet-band").textContent.includes(sentence);
		return [headerCount, n1HeaderHas, n1PoolReasons, n3HeaderHas].join("|");
	})()`)
	if got != "1|true|0|false" {
		t.Errorf("node quota staleness = %q, want the sentence once, on node-1's header, none of its pool rows, and none on node-3", got)
	}
}
