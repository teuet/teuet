package webui_test

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func startBoard() domain.BoardView {
	running := func(title string) wItem { return wItem{state: domain.DossierRunning, title: title, ago: time.Minute} }
	view := workBoard([]wObj{
		{title: "让顾客更快找到想买的商品", krs: []wKR{
			{title: "搜索结果首页点击率从 31% 提到 45%", items: append(landed(2), running("搜索结果按销量和评分重新排序"))},
			{title: "商品详情页 1.5 秒内打开", items: append(landed(1), running("封面图按屏幕大小裁剪"))},
			{title: "上线“相似商品”推荐"},
			{title: "改进分类浏览"},
		}},
		{title: "下单不丢单", krs: []wKR{
			{title: "结算失败率低于 0.5%", items: append(landed(1), running("支付超时后自动重试一次"), running("记录支付结果"))},
			{title: "支持礼品卡支付"},
			{title: "支持订单查询"},
			{title: "支付回执", closed: true},
		}},
	})
	view.ReaderHasItems = new(false)
	first, second := view.Lanes[0].KeyResults, view.Lanes[1].KeyResults
	cells := []domain.BoardCell{first[0].Rows[2], first[1].Rows[1], second[0].Rows[1], second[0].Rows[2]}
	for i, name := range []domain.ID{"mia", "leo", "nora", "bob"} {
		cell := cells[i]
		stage := []domain.PipelineStage{domain.StageReview, domain.StageWork, domain.StageVerify, domain.StageWork}[i]
		view.People = append(view.People, domain.PersonStatus{Member: name, Running: []domain.PersonItem{
			{DossierID: cell.DossierID, Handle: cell.Handle, Title: cell.Title, Stage: stage},
		}})
	}
	return view
}

func startTeam(at time.Time) domain.TeamView {
	return domain.TeamView{ContractVersion: domain.ReadContractVersion, AsOf: at,
		Members: []domain.TeamMemberStatus{{
			Member:      domain.TeamMember{ID: "alice", JoinedAt: at.Add(-24 * time.Hour)},
			OnlineNodes: 1, L3LastSeen: domain.Measured(at, at),
		}},
		Nodes: []domain.NodeStatus{{Owner: "alice", ID: "machine"}},
	}
}

type startReads struct {
	team  atomic.Pointer[domain.TeamView]
	count atomic.Int32
	hold  atomic.Pointer[chan struct{}]
}

func (s *startReads) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/views/team" {
			next.ServeHTTP(w, r)
			return
		}
		s.count.Add(1)
		if hold := s.hold.Load(); hold != nil {
			select {
			case <-*hold:
			case <-r.Context().Done():
				return
			}
		}
		team := s.team.Load()
		if team == nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Query().Get("all") != "true" {
			visible := *team
			visible.Nodes = nil
			for _, node := range team.Nodes {
				if node.RetiredAt == nil {
					visible.Nodes = append(visible.Nodes, node)
				}
			}
			team = &visible
		}
		writeTestJSON(w, http.StatusOK, team)
	})
}

func TestWorkGettingStarted(t *testing.T) {
	view := startBoard()
	reads := &startReads{}
	team := startTeam(view.AsOf)
	reads.team.Store(&team)
	h := newWorkShellWith(t, view, true, reads.wrap)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Call(t, "Page.enable", nil, nil)
	page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `if (location.protocol === "http:") localStorage.setItem("teuet.lang", "zh")`}, nil)
	setViewport(t, page, 1440, 1000, false)
	open := func(query, ready string) {
		t.Helper()
		page.Navigate(t, h.srv.URL+"/?"+query+"#/work")
		page.Wait(t, ready+` && !document.querySelector(".work[data-updating]")`)
	}
	shot := func(name string) {
		t.Helper()
		page.Eval(t, `document.fonts.ready.then(() => true)`)
		page.Wait(t, `document.getAnimations().every(a => a.playState !== "running" || a.effect.getTiming().iterations === Infinity)`)
		if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
			if err := os.WriteFile(filepath.Join(dir, name+".png"), page.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	const project = `document.querySelector(".start-say") && document.querySelector(".map-block")`
	open("project", project)
	page.Wait(t, `[...document.querySelectorAll(".start-list")].map(l => l.children.length).join() === "3,3"
		&& document.querySelector(".start-list a").hash === "#/work/O1.KR1.W3"
		&& document.querySelector(".start-quote span").textContent === "给我讲讲这个项目做到哪了、谁在做什么，再建议一件我能接手的事。"
		&& !document.querySelector(".start").textContent.includes("teuet say")`)
	shot("desktop")
	page.Eval(t, `document.documentElement.dataset.theme = "dark"`)
	page.Wait(t, `getComputedStyle(document.querySelector(".start")).color === getComputedStyle(document.body).color
		&& document.documentElement.dataset.theme === "dark"`)
	shot("dark")
	page.Eval(t, `document.documentElement.dataset.theme = "light"`)
	setViewport(t, page, 390, 1000, true)
	page.Wait(t, `document.documentElement.clientWidth === 390 && !document.querySelector(".start-side").offsetWidth && document.documentElement.scrollWidth === 390`)
	shot("phone")
	setViewport(t, page, 1440, 700, false)
	empty := domain.BoardView{ContractVersion: domain.ReadContractVersion, AsOf: view.AsOf, ReaderHasItems: new(false)}
	h.serve(empty)
	open("empty", `document.querySelectorAll(".start-steps [data-step=done]").length === 2 && document.querySelector(".start-steps [data-step=now] .start-quote span")?.textContent === "我想让首页打开更快。帮我定成目标和可衡量的结果，然后开始做。" && document.querySelector(".work-empty").hidden`)
	shot("empty")
	empty.ReaderHasItems = nil
	h.serve(empty)
	page.Eval(t, `sessionStorage.clear()`)
	open("guest", `document.querySelector(".work-empty:not([hidden])") && !document.querySelector(".start")`)
	if reads.count.Load() != 2 {
		t.Fatalf("team reads including guest = %d, want 2", reads.count.Load())
	}

	missing := startTeam(view.AsOf)
	missing.Members[0].L3LastSeen = domain.Reading[time.Time]{Unavailable: "never"}
	reads.team.Store(&missing)
	h.serve(view)
	open("missing", `document.querySelector(".start-steps [data-step=now] pre")?.textContent === "teuet join" && document.querySelector(".start-steps [data-step=done]")`)

	noMachine := startTeam(view.AsOf)
	noMachine.Nodes = []domain.NodeStatus{{Owner: "bob", ID: "other"}}
	noMachine.Members[0].OnlineNodes = 0
	noMachine.Members[0].L3LastSeen = domain.Reading[time.Time]{Unavailable: "never"}
	reads.team.Store(&noMachine)
	h.push()
	page.Wait(t, `document.querySelector(".start-steps li:first-child[data-step=now] pre") && !document.querySelector(".start-steps [data-step=done]")`)

	offline := startTeam(view.AsOf)
	offline.Nodes[0].RetiredAt = &offline.AsOf
	offline.Members[0].OnlineNodes = 0
	offline.Members[0].L3LastSeen.Stale = true
	reads.team.Store(&offline)
	h.push()
	page.Wait(t, project+` && document.querySelectorAll(".start-off").length === 2`)
	quiet := workBoard([]wObj{{title: "商店", krs: []wKR{{title: "支付", items: landed(1)}, {title: "收据", closed: true}}}})
	quiet.ReaderHasItems = new(false)
	h.serve(quiet)
	h.push()
	page.Wait(t, `document.querySelector(".start-say") && !document.querySelector(".start-side")`)
	if reads.count.Load() != 5 {
		t.Fatal("only a missing step should trigger another team read")
	}
	quiet.ReaderHasItems = new(true)
	h.serve(quiet)
	h.push()
	page.Wait(t, `!document.querySelector(".start")`)
	page.Click(t, ".account-summary")
	page.Click(t, "#btn-start")
	page.Wait(t, project)
	h.push()
	page.Wait(t, `!document.querySelector(".work[data-updating]") && document.querySelector(".start-say")`)
	if reads.count.Load() != 6 {
		t.Fatal("the menu should read the team once")
	}

	old := startTeam(view.AsOf)
	old.Members[0].Member.JoinedAt = old.AsOf.Add(-14 * 24 * time.Hour)
	reads.team.Store(&old)
	h.serve(view)
	open("old", `document.querySelector(".map-block") && !document.querySelector(".start")`)
	page.Click(t, ".account-summary")
	page.Click(t, "#btn-start")
	page.Wait(t, project)
}

func TestWorkGettingStartedNoChange(t *testing.T) {
	view := workBoard([]wObj{{title: "Products", krs: []wKR{{title: "Search", items: landed(1)}}}})
	reads := &startReads{}
	team := startTeam(view.AsOf)
	reads.team.Store(&team)
	h := newWorkShellWith(t, view, true, reads.wrap)
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1440, 900, false)
	page.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
	shot := func(query string) ([]byte, string) {
		t.Helper()
		page.Navigate(t, h.srv.URL+"/?"+query+"#/work")
		page.Wait(t, `document.querySelector(".work-tree[data-settled]") && document.documentElement.hasAttribute("data-portal-ready")
			&& !document.querySelector(".work[data-updating]") && !document.querySelector(".start")`)
		page.Eval(t, `document.fonts.ready.then(() => true)`)
		page.Wait(t, `!document.getAnimations().length`)
		requests := page.EvalString(t, `performance.getEntriesByType("resource").map(r => new URL(r.name).pathname).sort().join()`)
		// A fixed clip makes Chromium repaint the whole viewport instead of reusing compositor tiles.
		var result struct{ Data string }
		page.Call(t, "Page.captureScreenshot", map[string]any{
			"format": "png", "captureBeyondViewport": true,
			"clip": map[string]any{"x": 0, "y": 0, "width": 1440, "height": 900, "scale": 1},
		}, &result)
		data, err := base64.StdEncoding.DecodeString(result.Data)
		if err != nil {
			t.Fatal(err)
		}
		return data, requests
	}
	before, requests := shot("before")
	page.Eval(t, `sessionStorage.clear()`)
	view.ReaderHasItems = new(true)
	h.serve(view)
	after, got := shot("after")
	if reads.count.Load() != 0 || requests != got || strings.Contains(got, "work-start") {
		t.Fatalf("requests changed from %s to %s", requests, got)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the reader's page changed with reader_has_items")
	}
	page.Click(t, ".account-summary")
	page.Click(t, "#btn-start")
	page.Wait(t, `document.querySelector(".start-title")?.textContent === "This page only shows progress. To get something done, tell your supervisor."
		&& document.querySelector(".start-quote span").textContent === "Tell me how far this project is and who is working on what, then suggest one thing I could take on."`)
	if reads.count.Load() != 1 {
		t.Fatal("the menu should load the team once")
	}
	page.Eval(t, `navigator.clipboard.writeText = () => Promise.reject(new Error("denied"))`)
	page.Click(t, ".start-quote button")
	page.Wait(t, `(() => {
		const btn = document.querySelector(".start-quote .copy-failed");
		return btn && btn.getBoundingClientRect().top >= btn.previousElementSibling.getBoundingClientRect().bottom;
	})()`)
}

func TestWorkGettingStartedLateTeam(t *testing.T) {
	view := startBoard()
	reads := &startReads{}
	team := startTeam(view.AsOf)
	reads.team.Store(&team)
	h := newWorkShellWith(t, view, true, reads.wrap)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelector(".start-say") && document.querySelector(".work-tree[data-settled]")`)
	hold := make(chan struct{})
	reads.hold.Store(&hold)
	page.Call(t, "Page.enable", nil, nil)
	page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
		window.positions = [];
		const watch = () => {
			const map = document.querySelector(".goal-map:not([hidden]) .map-block");
			if (map) positions.push(map.closest(".goal-map").getBoundingClientRect().top);
			requestAnimationFrame(watch);
		};
		requestAnimationFrame(watch);
	`}, nil)
	page.Navigate(t, h.srv.URL+"/?reload#/work")
	page.Wait(t, `window.positions?.length && !document.querySelector(".work[data-updating]")`)
	close(hold)
	page.Eval(t, `document.fonts.ready.then(() => true)`)
	updated := startBoard()
	updated.Lanes[0].Objective.Title = "Products"
	h.serve(updated)
	h.push()
	page.Wait(t, `window.positions?.length > 4 && document.querySelector(".goal-map").textContent.includes("Products") && !document.querySelector(".work[data-updating]")`)
	if got := page.EvalString(t, `JSON.stringify([new Set(positions).size, !!document.querySelector(".start")])`); got != "[1,false]" || reads.count.Load() != 2 {
		t.Fatalf("map moved or the guide appeared after the deadline: %s", got)
	}
}

func TestWorkGettingStartedRefresh(t *testing.T) {
	view := startBoard()
	reads := &startReads{}
	team := startTeam(view.AsOf)
	team.Members[0].L3LastSeen = domain.Reading[time.Time]{Unavailable: "never"}
	reads.team.Store(&team)
	h := newWorkShellWith(t, view, true, reads.wrap)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".start-steps [data-step=now] pre")
	reads.team.Store(nil)
	page.Eval(t, `(() => {
		window.guide = document.querySelector(".start");
		const button = guide.querySelector("button");
		navigator.clipboard.writeText = async () => {};
		button.focus();
		button.click();
		getSelection().selectAllChildren(guide.querySelector(".start-title"));
		document.getElementById("btn-refresh").click();
	})()`)
	page.Wait(t, `performance.getEntriesByType("resource").filter(r => r.name.includes("/views/team?")).length === 2
		&& !document.querySelector(".work[data-updating]")`)
	if page.Eval(t, `guide.isConnected && guide.contains(document.activeElement) && document.activeElement.textContent === "Copied"
		&& getSelection().toString() === guide.querySelector(".start-title").textContent`) != true {
		t.Fatal("a failed refresh lost the guide, focus, selection or copied label")
	}
	ready := startTeam(view.AsOf)
	reads.team.Store(&ready)
	page.Click(t, ".account-summary")
	page.Click(t, "#btn-start")
	page.WaitSelector(t, ".start-say")
	if reads.count.Load() != 3 {
		t.Fatal("the menu should retry the team read")
	}
}

func TestWorkGettingStartedOwnItemWithoutGoals(t *testing.T) {
	view := domain.BoardView{ContractVersion: domain.ReadContractVersion, AsOf: time.Now(), ReaderHasItems: new(true)}
	reads := &startReads{}
	team := startTeam(view.AsOf)
	reads.team.Store(&team)
	h := newWorkShellWith(t, view, true, reads.wrap)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".work-empty:not([hidden])")
	if reads.count.Load() != 0 || page.Eval(t, `!!document.querySelector(".start")`) == true {
		t.Fatal("an owner should see the empty message until asking for guidance")
	}
	page.Click(t, ".account-summary")
	page.Click(t, "#btn-start")
	page.Wait(t, `document.querySelector(".start-steps [data-step=now] .start-quote span")?.textContent === "I want the home page to open faster. Help me set an objective and measurable results, then get started."`)
	if reads.count.Load() != 1 {
		t.Fatal("the menu should read the team once")
	}
}

func TestWorkGettingStartedNewerBoardWins(t *testing.T) {
	view := startBoard()
	reads := &startReads{}
	team := startTeam(view.AsOf)
	reads.team.Store(&team)
	hold := make(chan struct{})
	reads.hold.Store(&hold)
	h := newWorkShellWith(t, view, true, reads.wrap)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelector("link[href*='work-start.css']")`)
	updated := startBoard()
	updated.ReaderHasItems = new(true)
	updated.Lanes[0].Objective.Title = "Newer board"
	h.serve(updated)
	page.Eval(t, `document.getElementById("btn-refresh").click()`)
	page.Wait(t, `document.querySelector(".goal-map")?.textContent.includes("Newer board")`)
	close(hold)
	page.Wait(t, `performance.getEntriesByType("resource").some(r => r.name.includes("/views/team?"))`)
	page.Eval(t, `new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))))`)
	if page.Eval(t, `document.querySelector(".goal-map").textContent.includes("Newer board") && !document.querySelector(".start")`) != true {
		t.Fatal("the older board painted after the team answer")
	}
}
