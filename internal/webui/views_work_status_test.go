package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkPhoneShowsRowsBelowRoutingBlocks(t *testing.T) {
	var items []wItem
	for i := range 8 {
		items = append(items, wItem{state: domain.DossierOpen, title: fmt.Sprintf("Prepare release component %d", i+1)})
	}
	view := workBoard([]wObj{{title: "Release", krs: []wKR{{title: "Prepare components", items: items}}}})
	view.Status = nil
	for _, row := range view.Lanes[0].KeyResults[0].Rows {
		reason := "No registered candidate to write because routing rules exclude every runtime. Change it with `teuet steer " +
			string(row.DossierID) + " --scope goal_acceptance --capability none`"
		view.Status = append(view.Status, domain.StatusLine{
			DossierID: row.DossierID, Handle: row.Handle, Title: row.Title, Since: view.AsOf,
			Group: domain.StatusWaiting, Why: "waiting", WaitingOn: domain.WaitNode,
			Reason: reason, Detail: &domain.WaitDetail{Token: reason},
		})
	}
	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 390, 844, true)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".w-row a.w-title")
	page.Click(t, ".now-group[data-group=waiting] summary")
	page.WaitSelector(t, ".now-group[open] .now-detail")
	page.Eval(t, "document.fonts.ready.then(() => true)")
	if got := page.EvalString(t, `document.querySelector(".now-detail").textContent`); got != view.Status[0].Reason {
		t.Errorf("waiting detail = %q, want one copy of the reason", got)
	}
	if top := page.Eval(t, `document.querySelector(".w-row a.w-title").getBoundingClientRect().top`).(float64); top >= 844 {
		t.Errorf("first work row starts at %.0fpx, below the phone viewport", top)
	}
	if got := page.EvalString(t, `(() => {
		const groups = document.querySelector(".now-groups");
		const bottom = groups.getBoundingClientRect().bottom;
		const clipped = [...groups.querySelectorAll(".now-row")].some(row => {
			const box = row.getBoundingClientRect();
			return box.top < bottom && box.bottom > bottom;
		});
		groups.scrollTop = groups.scrollHeight;
		const reason = groups.querySelector(".now-row:last-child .now-detail");
		const last = reason.closest(".now-row").getBoundingClientRect();
		if (clipped) return "initial row clipped";
		if (!groups.scrollTop || last.top < groups.getBoundingClientRect().top || last.bottom > bottom + 1)
			return "last row outside the list";
		return reason.textContent.includes("--capability none") ? "" : "missing end of reason";
	})()`); got != "" {
		t.Errorf("Now: %s", got)
	}
}

// TestWorkStripShowsStatusLines: the Work page shows the lines `teuet status` prints, group by
// group, with the reason of each stop, in both languages and at both widths.
func TestWorkStripShowsStatusLines(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: []wItem{
		{state: domain.DossierDelivered, title: "Import"}, {state: domain.DossierRunning, title: "Search"},
		{state: domain.DossierRunning, title: "Index"}, {state: domain.DossierRunning, title: "Login"}, {state: domain.DossierOpen, title: "Logout"},
		{state: domain.DossierDelivered, title: "Export"},
	}}}}})
	rows := view.Lanes[0].KeyResults[0].Rows
	line := func(group domain.StatusGroup, i int, why, next string) domain.StatusLine {
		return domain.StatusLine{Group: group, DossierID: rows[i].DossierID, Handle: rows[i].Handle, Title: rows[i].Title, Why: why, Next: next, Since: view.AsOf.Add(-3 * time.Hour)}
	}
	decide := line(domain.StatusNeedsYou, 0, "decision", "approve")
	fleet := domain.StatusLine{Group: domain.StatusNeedsYou, Ref: "ask-1", Title: "Is the fleet ready?", Why: "ask", Next: "answer", OwnerReason: "The supervisor is absent.", Since: view.AsOf.Add(-time.Hour)}
	failed := line(domain.StatusSupervisor, 1, "failed", "decide")
	failed.Stage, failed.Reason = domain.StageMerge, "git could not update the target: "+strings.Repeat("a_test.go:12: got 1, want 2 ", 9)
	missing := line(domain.StatusSupervisor, 2, "failed", "coordinate")
	missing.Stage, missing.Reason, missing.ReasonUnavailable = domain.StageVerify, "suite", "evidence_unavailable"
	running := line(domain.StatusRunning, 3, "running", "verify")
	running.Stage = domain.StageWork
	waiting := line(domain.StatusWaiting, 4, "waiting", "start")
	waiting.WaitingOn, waiting.WaitsFor = domain.WaitDeps, []domain.StatusBlocker{{Title: "Login", State: domain.DossierRunning}}
	mergeWait := line(domain.StatusWaiting, 5, "waiting", "merge")
	mergeWait.Detail = &domain.WaitDetail{Ref: rows[3].DossierID, Token: "merge_busy:" + string(rows[3].DossierID) + ":repo-1"}
	mergeWait.WaitsFor = waiting.WaitsFor
	mergeWait.Until = new(view.AsOf.Add(time.Hour))
	rows[5].Headline = domain.CellHeadline{Stage: domain.StageMerge, Status: domain.PipelinePending, MergeWait: new("Login")}
	quota := domain.StatusLine{Group: domain.StatusQuota, Ref: "pool-1", Title: "codex", Why: "quota_left", Left: "40%", Since: view.AsOf}
	view.Status = []domain.StatusLine{decide, fleet, failed, missing, running, waiting, mergeWait, quota}

	detailGate, releaseDetail := context.WithCancel(t.Context())
	defer releaseDetail()
	h := newWorkShellWith(t, view, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/lib/item-detail.js":
				select {
				case <-detailGate.Done():
				case <-r.Context().Done():
					return
				}
			case "/api/v1/asks/" + string(fleet.Ref):
				writeTestJSON(w, http.StatusOK, domain.Ask{ID: fleet.Ref, Addressee: "alice", State: domain.AskOpen, Question: fleet.Title})
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	page.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "UTC"}, nil)
	page.Call(t, "Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".now-row").length === 8`)
	// Leave the item module loading while the desktop status rows are still clickable.
	clickRow := func(selector string) {
		point := page.Eval(t, fmt.Sprintf(`(() => {
			const row = document.querySelector(%q);
			row.scrollIntoView({ block: "center", behavior: "instant" });
			const rect = row.getBoundingClientRect();
			return { x: rect.x + rect.width / 2, y: rect.y + rect.height / 2 };
		})()`, selector)).(map[string]any)
		for _, event := range []string{"mousePressed", "mouseReleased"} {
			page.Call(t, "Input.dispatchMouseEvent", map[string]any{
				"type": event, "button": "left", "clickCount": 1, "x": point["x"], "y": point["y"],
			}, nil)
		}
	}
	page.Click(t, `.now-group[data-group="supervisor"] summary`) // the quiet line opens its list
	clickRow(`.now-group[data-group="supervisor"] .now-row`)
	page.Wait(t, `location.hash === "#/work/`+failed.Handle+`?stage=merge"`)
	clickRow(`.now-row[data-key="now:ask-1"]`)
	page.Wait(t, `location.hash === "#/now?ask=ask-1"`)
	releaseDetail()
	// Let the first click's module and its waiting callbacks run before checking the route again.
	if got := page.EvalString(t, fmt.Sprintf(`import(%q).then(() => new Promise(resolve =>
		requestAnimationFrame(() => resolve(location.hash))))`, bundledModuleURL(t, page, "/lib/item-detail.js"))); got != "#/now?ask=ask-1" {
		t.Fatalf("after item detail loads, address = %q, want the question route", got)
	}
	page.WaitSelector(t, "[data-ask-target]")

	reason := strings.TrimSpace(failed.Reason)
	mergePhrase := fmt.Sprintf(`[data-key="w:%s"] .w-phrase`, mergeWait.DossierID)
	for lang, want := range map[string]string{
		"en": `Needs you · 2
Import|Decision · 3h ago|Next: approve or reject
Is the fleet ready?|Question · 1h ago|The supervisor is absent. · Next: answer it
With the supervisor · 2
Search|Failed · Merge · 3h ago|` + reason + ` · Next: decide how it goes on
Index|Failed · Verify · 3h ago|suite · the evidence cannot be read · Next: the coordinator decides
Running · 1
Login|Running · Build · 3h ago|Next: Verify
Waiting · 2
Logout|Waiting · 3h ago|Waits for “Login” (Running) · Next: starts by itself
Export|Waiting · 3h ago|Waits for “Login” to finish merging · Next: Merge · Until 2026-12-15 10:00:00 UTC
Quota · 1
codex|40% left · just now|`,
		"zh": `等你 · 2
Import|待决策 · 3 小时前|下一步：批准或驳回
Is the fleet ready?|提问 · 1 小时前|主管当前不在线。 · 下一步：回答
由主管处理 · 2
Search|失败 · 合并 · 3 小时前|` + reason + ` · 下一步：决定如何继续
Index|失败 · 验证 · 3 小时前|suite · 无法读取证据 · 下一步：由协调者决定
进行中 · 1
Login|运行中 · 构建 · 3 小时前|下一步：验证
等待中 · 2
Logout|等待中 · 3 小时前|等待 “Login”（进行中） · 下一步：自动开始
Export|等待中 · 3 小时前|等待 “Login” 完成合并 · 下一步：合并 · 截至2026-12-15 10:00:00 UTC
配额 · 1
codex|剩余 40% · 刚刚|`,
	} {
		for _, width := range []int{1280, 390} {
			name := fmt.Sprintf("%s-%d", lang, width)
			setViewport(t, page, width, 900, width == 390)
			page.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/work")
			page.Wait(t, `document.querySelectorAll(".now-row").length === 8`)
			page.AssertClean(t)
			if got := page.EvalString(t, `[...document.querySelectorAll(".now-group")].flatMap((g) => [g.querySelector("summary").textContent,
				...[...g.querySelectorAll(".now-row")].map((r) => [".now-title", ".now-phrase", ".now-detail"].map((s) => r.querySelector(s).textContent.replace(/\s+/g, " ").trim()).join("|"))]).join("\n")`); got != want {
				t.Errorf("%s: strip =\n%s\nwant\n%s", name, got, want)
			}
			wantWait := map[string]string{"en": "Waits for “Login” to finish merging", "zh": "等待 “Login” 完成合并"}[lang]
			page.WaitSelector(t, mergePhrase)
			if got := page.EvalString(t, fmt.Sprintf(`document.querySelector(%q).textContent`, mergePhrase)); got != wantWait {
				t.Errorf("%s: merge row phrase = %q, want %q", name, got, wantWait)
			}
			page.Eval(t, fmt.Sprintf(`import(%q).then(({stageSummary}) => {
				const cell = { pipeline: [{ stage: "merge", status: "failed", run_id: "merge-run" }] };
				const view = { dossier: {}, runs: [{ id: "merge-run", error_message: "target update refused" }] };
				window.mergeFailure = stageSummary(view, "merge", cell).textContent;
				cell.headline = { merge_wait: "Login" };
				window.mergeWait = stageSummary(view, "merge", cell).textContent;
			})`, bundledModuleURL(t, page, "/lib/item-detail.js")))
			page.Wait(t, `typeof window.mergeFailure === "string"`)
			if got := page.EvalString(t, `window.mergeWait`); got != wantWait {
				t.Errorf("%s: waiting merge detail = %q, want %q", name, got, wantWait)
			}
			wantFailure := map[string]string{"en": "Failed: target update refused", "zh": "失败：target update refused"}[lang]
			if got := page.EvalString(t, `window.mergeFailure`); got != wantFailure {
				t.Errorf("%s: merge detail = %q, want %q", name, got, wantFailure)
			}

			if got := page.EvalString(t, `[...document.querySelectorAll(".now-group[open]")].map((g) => g.dataset.group).join()`); got != "needs_you,running" {
				t.Errorf("%s: open groups = %s", name, got)
			}
			page.Eval(t, `document.querySelectorAll(".now-group").forEach((g) => { g.open = true; })`)
			if got := page.EvalString(t, `document.documentElement.scrollWidth > innerWidth ? "page" :
				[...document.querySelectorAll(".now-phrase, .now-detail")].filter((n) => n.scrollWidth > n.clientWidth + 1 || n.getBoundingClientRect().right > innerWidth).map((n) => n.textContent).join()`); got != "" {
				t.Errorf("%s: overflows: %s", name, got)
			}
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				var shot struct{ Data []byte }
				page.Call(t, "Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
				if err := os.WriteFile(dir+"/status-"+name+".png", shot.Data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	// Follow the Ask before the deferred item panel can open.
	itemHash := page.EvalString(t, `(() => {
		document.querySelector('.now-group[data-group="supervisor"] .now-row').click();
		const hash = location.hash;
		document.querySelector('.now-row[data-key="now:ask-1"]').click();
		return hash;
	})()`)
	if want := "#/work/" + failed.Handle + "?stage=merge"; itemHash != want {
		t.Fatalf("stopped item hash = %q, want %q", itemHash, want)
	}
	page.Wait(t, `location.hash === "#/now?ask=ask-1" && document.querySelector("[data-ask-target]") !== null`)
}

// TestWorkStageClickKeepsPendingOpen: choosing a stage while the item module loads keeps the first open.
func TestWorkStageClickKeepsPendingOpen(t *testing.T) {
	t.Parallel()
	detailGate, releaseDetail := context.WithCancel(t.Context())
	defer releaseDetail()
	h := newWorkShellWith(t, portalFixture(), true, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/lib/item-detail.js" {
				select {
				case <-detailGate.Done():
				case <-r.Context().Done():
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, `.w-row[data-needs="true"] .cell[data-stage="verify"]`)
	page.Eval(t, `document.querySelector('.w-row[data-needs="true"] .w-title').click()`)
	page.Wait(t, `location.hash === "#/work/O1.KR2.W8"`)
	page.Eval(t, `document.querySelector('.w-row[data-needs="true"] .cell[data-stage="verify"]').click()`)
	page.Wait(t, `location.hash === "#/work/O1.KR2.W8?stage=verify"`)
	releaseDetail()
	page.Wait(t, `JSON.stringify(window.__opened) === '[["O1.KR2.W8",""],["O1.KR2.W8","verify"]]'`)
	page.AssertClean(t)
}

// TestWorkPeopleView: the Work page's People view sits beside the default order by goal, shows the
// same per-member lines as `teuet status --people` (mutual waits, all three risk kinds, critical
// path, and no dates), and renders cleanly in both languages at 1280 and 390 pixels.
func TestWorkPeopleView(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: []wItem{
		{state: domain.DossierRunning, title: "Login"},
		{state: domain.DossierRunning, title: "Index"},
	}}}}})
	rows := view.Lanes[0].KeyResults[0].Rows
	view.People = []domain.PersonStatus{
		{
			Member:         "alice",
			Running:        []domain.PersonItem{{DossierID: rows[0].DossierID, Handle: rows[0].Handle, Title: rows[0].Title, Stage: domain.StageWork, OnCriticalPath: true}},
			WaitsFor:       []domain.ID{"bob"},
			WaitedBy:       []domain.ID{"bob"},
			NextDue:        "2026-01-05",
			OnCriticalPath: true,
			AtRisk:         true,
			RiskReasons:    []string{"dep_later", "dep_overdue"},
		},
		{
			Member:      "bob",
			Running:     []domain.PersonItem{{DossierID: rows[1].DossierID, Handle: rows[1].Handle, Title: rows[1].Title, Stage: domain.StageVerify}},
			WaitsFor:    []domain.ID{"alice"},
			WaitedBy:    []domain.ID{"alice"},
			NextDue:     "2026-01-01",
			AtRisk:      true,
			RiskReasons: []string{"overdue"},
		},
		{
			Member: "carol",
		},
	}

	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelector('[data-view-mode="goal"]') !== null`)

	for lang, want := range map[string]string{
		"en": `alice|Login (Build)|Waits for bob Waited by bob|Due 2026-01-05 Critical path At risk: dependency due later, dependency past due
bob|Index (Verify)|Waits for alice Waited by alice|Due 2026-01-01 At risk: past due
carol|Idle||`,
		"zh": `alice|Login (构建)|等待 bob 被 bob 等待|截止 2026-01-05 关键路径 有风险：依赖截止更晚、依赖已逾期
bob|Index (验证)|等待 alice 被 alice 等待|截止 2026-01-01 有风险：已逾期
carol|空闲||`,
	} {
		for _, width := range []int{1280, 390} {
			name := fmt.Sprintf("%s-%d", lang, width)
			setViewport(t, page, width, 900, width == 390)
			page.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/work")
			page.Wait(t, `document.querySelector('[data-view-mode="goal"][aria-pressed="true"]') !== null`)
			// Default is order by goal; People view is hidden until chosen.
			if hidden := page.EvalString(t, `String(document.querySelector(".work-people").hidden)`); hidden != "true" {
				t.Errorf("%s: default people hidden = %s, want true", name, hidden)
			}
			page.Eval(t, `document.querySelector('[data-view-mode="people"]').click()`)
			page.Wait(t, `!document.querySelector(".work-people").hidden && document.querySelectorAll(".people-row").length === 3`)
			page.AssertClean(t)
			got := page.EvalString(t, `[...document.querySelectorAll(".people-row")].map((r) =>
				[".people-member", ".people-running", ".people-waits", ".people-meta"].map((s) =>
					[...r.querySelector(s).childNodes].map((n) => n.textContent.trim()).filter(Boolean).join(" ").replace(/\s+/g, " ").trim()
				).join("|")).join("\n")`)
			if got != want {
				t.Errorf("%s: people =\n%s\nwant\n%s", name, got, want)
			}
			if overflow := page.EvalString(t, `document.documentElement.scrollWidth > innerWidth ? "page" :
				[...document.querySelectorAll(".people-row *")].filter((n) => n.getBoundingClientRect().right > innerWidth + 1).map((n) => n.textContent).join()`); overflow != "" {
				t.Errorf("%s: overflows: %s", name, overflow)
			}
		}
	}

	page.Eval(t, `document.querySelector('.people-row[data-member="alice"] .people-item').click()`)
	page.Wait(t, `location.hash === "#/work/`+rows[0].Handle+`"`)

	// Clicking an objective in the visible Work rail while in By person mode switches back to goal view.
	setViewport(t, page, 1280, 900, false)
	page.Eval(t, `document.querySelector('[data-view-mode="people"]').click()`)
	page.Wait(t, `!document.querySelector(".work-people").hidden && document.querySelector(".work-tree").hidden`)
	page.Eval(t, `document.querySelector('.work-rail [data-target]').click()`)
	page.Wait(t, `!document.querySelector(".work-tree").hidden && document.querySelector(".work-people").hidden && document.querySelector('[data-view-mode="goal"][aria-pressed="true"]') !== null`)
	page.AssertClean(t)
}

func TestWorkEmptyKRShowsIdleDate(t *testing.T) {
	view := workBoard([]wObj{{title: "Release", krs: []wKR{{title: "Ship"}}}})
	view.Lanes[0].KeyResults[0].Progress.KeyResult.Deadline = &domain.Deadline{DueOn: "2030-01-20"}
	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	for lang, want := range map[string]string{"en": "No work until 2030-01-20", "zh": "2030-01-20 前没有工作"} {
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
		page.Navigate(t, "about:blank")
		page.Navigate(t, h.srv.URL+"/#/work")
		page.WaitSelector(t, ".kr-chips")
		for _, width := range []int{1280, 390} {
			setViewport(t, page, width, 900, width == 390)
			if got := page.EvalString(t, `document.querySelector(".kr-chips").innerText`); got != want {
				t.Errorf("%s %d: %q, want %q", lang, width, got, want)
			}
		}
	}
}
