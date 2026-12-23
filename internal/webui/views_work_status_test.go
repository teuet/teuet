package webui_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestWorkStripShowsStatusLines: the Work page shows the lines `teuet status` prints, group by
// group, with the reason of each stop, in both languages and at both widths.
func TestWorkStripShowsStatusLines(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: []wItem{
		{state: domain.DossierDelivered, title: "Import"}, {state: domain.DossierRunning, title: "Search"},
		{state: domain.DossierRunning, title: "Index"}, {state: domain.DossierRunning, title: "Login"}, {state: domain.DossierOpen, title: "Logout"},
	}}}}})
	rows := view.Lanes[0].KeyResults[0].Rows
	line := func(group domain.StatusGroup, i int, why, next string) domain.StatusLine {
		return domain.StatusLine{Group: group, DossierID: rows[i].DossierID, Handle: rows[i].Handle, Title: rows[i].Title, Why: why, Next: next, Since: view.AsOf.Add(-3 * time.Hour)}
	}
	decide := line(domain.StatusNeedsYou, 0, "decision", "approve")
	fleet := domain.StatusLine{Group: domain.StatusNeedsYou, Ref: "ask-1", Title: "Is the fleet ready?", Why: "ask", Next: "answer", OwnerReason: "The supervisor is absent.", Since: view.AsOf.Add(-time.Hour)}
	failed := line(domain.StatusStopped, 1, "failed", "decide")
	failed.Stage, failed.Reason = domain.StageVerify, "suite: TestAlice: "+strings.Repeat("a_test.go:12: got 1, want 2 ", 9)
	missing := line(domain.StatusStopped, 2, "failed", "coordinate")
	missing.Stage, missing.Reason, missing.ReasonUnavailable = domain.StageVerify, "suite", "evidence_unavailable"
	running := line(domain.StatusRunning, 3, "running", "verify")
	running.Stage = domain.StageWork
	waiting := line(domain.StatusWaiting, 4, "waiting", "start")
	waiting.WaitingOn, waiting.WaitsFor = domain.WaitDeps, []domain.StatusBlocker{{Title: "Login", State: domain.DossierRunning}}
	quota := domain.StatusLine{Group: domain.StatusQuota, Ref: "pool-1", Title: "codex", Why: "quota_left", Left: "40%", Since: view.AsOf}
	view.Status = []domain.StatusLine{decide, fleet, failed, missing, running, waiting, quota}

	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".now-row").length === 7`)
	reason := strings.TrimSpace(failed.Reason)
	for lang, want := range map[string]string{
		"en": `Needs you · 2
Import|Decision · 3h ago|Next: approve or reject
Is the fleet ready?|Question · 1h ago|The supervisor is absent. · Next: answer it
Stopped · 2
Search|Failed · Verify · 3h ago|` + reason + ` · Next: decide how it goes on
Index|Failed · Verify · 3h ago|suite · the evidence cannot be read · Next: the coordinator decides
Running · 1
Login|Running · Build · 3h ago|Next: Verify
Waiting · 1
Logout|Waiting · 3h ago|Waits for “Login” (Running) · Next: starts by itself
Quota · 1
codex|40% left · just now|`,
		"zh": `等你 · 2
Import|待决策 · 3h ago|下一步：批准或驳回
Is the fleet ready?|提问 · 1h ago|主管当前不在线。 · 下一步：回答
已停下 · 2
Search|失败 · 验证 · 3h ago|` + reason + ` · 下一步：决定如何继续
Index|失败 · 验证 · 3h ago|suite · 无法读取证据 · 下一步：由协调者决定
进行中 · 1
Login|运行中 · 构建 · 3h ago|下一步：验证
等待中 · 1
Logout|等待中 · 3h ago|等待 “Login”（进行中） · 下一步：自动开始
配额 · 1
codex|剩余 40% · just now|`,
	} {
		for _, width := range []int{1280, 390} {
			name := fmt.Sprintf("%s-%d", lang, width)
			setViewport(t, page, width, 900, width == 390)
			page.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/work")
			page.Wait(t, `document.querySelectorAll(".now-row").length === 7`)
			page.AssertClean(t)
			if got := page.EvalString(t, `[...document.querySelectorAll(".now-group")].flatMap((g) => [g.querySelector("summary").textContent,
				...[...g.querySelectorAll(".now-row")].map((r) => [".now-title", ".now-phrase", ".now-detail"].map((s) => r.querySelector(s).textContent.replace(/\s+/g, " ").trim()).join("|"))]).join("\n")`); got != want {
				t.Errorf("%s: strip =\n%s\nwant\n%s", name, got, want)
			}
			if got := page.EvalString(t, `[...document.querySelectorAll(".now-group[open]")].map((g) => g.dataset.group).join()`); got != "needs_you,stopped,running" {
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

	page.Eval(t, `document.querySelector('.now-group[data-group="stopped"] .now-row').click()`)
	page.Wait(t, `location.hash === "#/work/`+failed.Handle+`?stage=verify"`)
	page.Eval(t, `document.querySelector('.now-row[data-key="now:ask-1"]').click()`)
	page.Wait(t, `location.hash.includes("ask=ask-1")`)
}
