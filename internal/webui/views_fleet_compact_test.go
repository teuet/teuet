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

// Two runs on one item (reviewer and auditor), one run on another, and two quota gaps for one pool.
func compactFixture() domain.NowView {
	view := fleetFixture(true)
	at := view.AsOf
	a, b := domain.ID("d-a"), domain.ID("d-b")
	model := "sonnet"
	run := func(id string, dos *domain.ID, role domain.RunRole, mins int) domain.Run {
		return domain.Run{ID: domain.ID(id), DossierID: dos, Role: role, Runtime: "claude", Model: &model, NodeID: "node-1", StartedAt: at.Add(-time.Duration(mins) * time.Minute)}
	}
	view.ActiveRuns = domain.Measured([]domain.ActiveRun{
		{Run: run("r1", &a, domain.RunReviewer, 10), Handle: "O4.KR2.W11", Title: "Board: everything expanded by default", Stage: domain.StageReview},
		{Run: run("r2", &a, domain.RunAuditor, 5), Handle: "O4.KR2.W11", Title: "Board: everything expanded by default", Stage: domain.StageAudit},
		{Run: run("r3", &b, domain.RunWorker, 3), Handle: "O4.KR2.W12", Title: "Fleet follow-up", Stage: domain.StageWork},
	}, at)
	view.Coverage = []domain.CoverageGap{
		{Area: "quota", Item: "pool-node1", Where: "remaining_units", Reason: "quota_unavailable"},
		{Area: "quota", Item: "pool-node1", Where: "remaining_fraction", Reason: "quota_unavailable"},
	}
	return view
}

func TestFleetRunningWorkersByHandleCompactOnPhone(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := compactFixture()
	(*view.Nodes.Value)[0].RunLimit = "memory (3 runs at once)"
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-worker`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const page = document.querySelector('.page[data-view="fleet"]');
		const workers = [...page.querySelectorAll('.fleet-worker')];
		const first = workers[0];
		const rows = [...page.querySelectorAll('.fleet-worker, .fleet-pool')];
		return [
			workers.length,
			page.querySelector(".fleet-band-limit").textContent,
			first.querySelector("a").getAttribute("href"),
			first.querySelector("a").textContent,
			Math.max(...rows.map((r) => r.getBoundingClientRect().height)) < 80,
			document.documentElement.scrollWidth <= 390,
		].join("|");
	})()`)
	want := "2|memory (3 runs at once)|#/work/O4.KR2.W11|O4.KR2.W11 · Board: everything expanded by default · Review|true|true"
	if got != want {
		t.Errorf("fleet phone layout = %q, want %q", got, want)
	}
}

// hostedL3Fixture: one online node with an opaque, system-generated id and an owner, and one
// team member whose L3 is teuet-hosted on that same node.
func hostedL3Fixture() (domain.NowView, domain.TeamView) {
	view := fleetFixture(true)
	at := view.AsOf
	nodeID := domain.ID("id-4gae4mnx12")
	nodes := *view.Nodes.Value
	nodes = append(nodes, domain.NodeStatus{
		ID: nodeID, Owner: "dana", Runtimes: []string{"claude-code"},
		LastHeartbeat: domain.Measured(at.Add(-5*time.Second), at), Healthy: true,
	})
	view.Nodes = domain.Measured(nodes, at)

	team := domain.TeamView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Members: []domain.TeamMemberStatus{{
			Member:     domain.TeamMember{ID: "dana"},
			L3LastSeen: domain.Measured(at.Add(-30*time.Second), at),
			HostedL3:   &domain.HostedL3Status{NodeID: nodeID, StartedAt: at.Add(-3 * time.Hour)},
		}},
	}
	return view, team
}

// TestFleetUsesNodeNamesNotIDs pins the Fleet screenshot review (dossier goal 1): every node the
// page names -- including a teuet-hosted L3's host, which patchL3 learns about from the Team feed
// rather than Fleet's own node blocks -- is named the way nodeLabel names every other node on the
// page ("<owner> node" for a system-generated id), never the raw opaque id.
func TestFleetUsesNodeNamesNotIDs(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view, team := hostedL3Fixture()
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, http.StatusOK, team)
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-l3-hosted`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `document.querySelector('[data-view="fleet"] .fleet-l3-hosted').textContent`)
	if !strings.Contains(got, "dana node") {
		t.Errorf("hosted-L3 line = %q, want it to name the host the way every other Fleet node is named (\"dana node\")", got)
	}
	if strings.Contains(got, "4gae4mnx12") || strings.Contains(got, "id-4gae4mnx12") {
		t.Errorf("hosted-L3 line = %q, still shows the node's raw opaque id", got)
	}
}

// TestChineseModeHasNoEnglishFallbacks pins the zh screenshot review (dossier goal 3): with the
// active language switched to zh, the Fleet page's relative clocks (heartbeats, run start,
// repository scan -- all routed through lib/time.js now) and the node band's "build" label stop
// reading in fixed English next to text the catalog does translate.
func TestChineseModeHasNoEnglishFallbacks(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	// English first, as a control: the page does say "ago" and "build" there.
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.AssertClean(t)
	enBody := browser.EvalString(t, `document.querySelector('.page[data-view="fleet"]').textContent`)
	if !strings.Contains(enBody, "ago") {
		t.Fatalf("en fleet page has no relative time at all; fixture needs a non-zero heartbeat age:\n%s", enBody)
	}
	if !strings.Contains(enBody, "build ") {
		t.Fatalf("en fleet page dropped the node band's build label:\n%s", enBody)
	}

	browser.Eval(t, `(() => { localStorage.setItem("teuet.lang", "zh"); })()`)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	zhBody := browser.EvalString(t, `document.querySelector('.page[data-view="fleet"]').textContent`)
	for _, leak := range []string{" ago", "build "} {
		if strings.Contains(zhBody, leak) {
			t.Errorf("zh fleet page still shows the English fallback %q:\n%s", leak, zhBody)
		}
	}
	if !strings.Contains(zhBody, "构建") {
		t.Errorf("zh fleet page dropped the translated build label:\n%s", zhBody)
	}
}
