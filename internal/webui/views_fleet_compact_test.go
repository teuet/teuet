package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
		return domain.Run{ID: domain.ID(id), DossierID: dos, Role: role, Runtime: "claude", Model: &model, NodeID: "node-1", QueuedAt: at.Add(-time.Duration(mins) * time.Minute)}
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
	ctx, cancel := context.WithCancel(t.Context())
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

func TestFleetMachineParts(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	view := fleetFixture(true)
	at := view.AsOf
	nodes := *view.Nodes.Value
	nodes[0].Runtimes = []string{"claude", "codex", "grok"}
	(*view.Pools.Value)[0].Runtime = "claude"
	(*view.ActiveRuns.Value)[0].Runtime = "claude"
	nodes[0].RuntimeRoles = map[domain.RunRole][]string{
		domain.RunWorker: {"codex", "claude"}, domain.RunReviewer: {"codex", "claude"}, domain.RunCoordinator: {"claude"},
	}
	nodes[1].RuntimeRoles = map[domain.RunRole][]string{domain.RunWorker: {"codex"}}
	nodes = append(nodes, domain.NodeStatus{ID: "id-4gae4mnx12", Owner: "dana", SupervisorOnly: true,
		LastHeartbeat: domain.Unavailable[time.Time]("no_heartbeat_recorded", at)})
	view.Nodes = domain.Measured(nodes, at)
	hosted := func(member, node domain.ID, runtime string) domain.TeamMemberStatus {
		return domain.TeamMemberStatus{Member: domain.TeamMember{ID: member}, L3LastSeen: domain.Measured(at, at),
			HostedL3: &domain.HostedL3Status{NodeID: node, Runtime: runtime, StartedAt: at.Add(-3 * time.Hour)}}
	}
	team := domain.TeamView{ContractVersion: domain.ReadContractVersion, AsOf: at, Members: []domain.TeamMemberStatus{
		hosted("alice", "node-1", "claude"), hosted("bob", "node-2", "grok"),
		hosted("carol", "node-3", ""), hosted("dana", "id-4gae4mnx12", "codex"),
	}}
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served, func(mux *http.ServeMux) {
		mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, http.StatusOK, team)
		})
	})
	for _, locale := range []struct {
		lang, combined, writer, supervisor, hostName, absent, uptime string
	}{
		{"en", "Writes and reviews: codex, claude · Coordinates: claude · Supervisor of alice: claude", "Writes: codex", "Supervisor of dana: codex", "dana node", "L3 not connected", "up 3h"},
		{"zh", "编写与评审：codex, claude · 协调：claude · alice 的主管：claude", "编写：codex", "dana 的主管：codex", "dana 的节点", "L3 未连接", "已运行 3 小时"},
	} {
		for _, width := range []int{1280, 390} {
			t.Run(fmt.Sprintf("%s/%d", locale.lang, width), func(t *testing.T) {
				browser := cdp.Start(t, t.Context(), chrome)
				browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
					"width": width, "height": 1230, "deviceScaleFactor": 1, "mobile": width == 390,
				}, nil)
				controlFleetClock(t, browser, locale.lang)
				browser.Navigate(t, srv.URL+"/#/fleet")
				browser.WaitSelector(t, `[data-section="l3"] .fleet-l3`)
				browser.Eval(t, `document.querySelector(".fleet-offline").open = true`)
				for _, check := range []struct{ node, want string }{
					{"node-1", locale.combined}, {"node-2", locale.writer}, {"node-3", ""}, {"id-4gae4mnx12", locale.supervisor},
				} {
					got := browser.EvalString(t, fmt.Sprintf(`document.querySelector('[data-key="%s"] .fleet-band .fleet-band-parts')?.textContent ?? ""`, check.node))
					if got != check.want {
						t.Errorf("%s line = %q, want %q", check.node, got, check.want)
					}
				}
				if got := browser.EvalString(t, `document.querySelector('[data-key="id-4gae4mnx12"] .fleet-band-name').textContent`); got != locale.hostName {
					t.Errorf("host name = %q, want %q", got, locale.hostName)
				}
				if got := browser.EvalString(t, `document.querySelector('[data-section="l3"]').textContent`); strings.Contains(got, "hosted on") || strings.Contains(got, "托管") || strings.Contains(got, "node-2") {
					t.Errorf("L3 section repeats the host placement: %q", got)
				}
				if got := browser.EvalString(t, `[...document.querySelectorAll(".fleet-l3")]
					.find((row) => row.querySelector(".fleet-l3-handle")?.textContent === "bob").textContent`); got != "bob"+locale.absent {
					t.Errorf("offline supervisor row = %q, want %q", got, "bob"+locale.absent)
				}
				if got := browser.EvalString(t, `document.querySelector(".fleet-l3-hosted").textContent`); !strings.Contains(got, locale.uptime) {
					t.Errorf("hosted session details = %q, want %q", got, locale.uptime)
				}
				if !browser.Eval(t, fmt.Sprintf(`innerWidth === %d && document.documentElement.scrollWidth <= innerWidth`, width)).(bool) {
					t.Error("Fleet overflows the viewport")
				}
				browser.AssertClean(t)
				if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && !t.Failed() {
					if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("fleet-%s-%d.png", locale.lang, width)), browser.Screenshot(t), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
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
	ctx, cancel := context.WithCancel(t.Context())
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
