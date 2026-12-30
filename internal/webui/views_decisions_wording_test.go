package webui_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestDecisionsUseTheWordsOfTheStatus: a line that waits for a member has the same name and next step on
// Activity > Decisions as on Work, also the question that their supervisor has and what has no item.
func TestDecisionsUseTheWordsOfTheStatus(t *testing.T) {
	t.Parallel()
	since := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	line := func(ref domain.ID, why, next, question string) domain.StatusLine {
		return domain.StatusLine{Group: domain.StatusNeedsYou, Ref: ref, Title: "About " + string(ref), Why: why, Next: next, Question: question, Since: since}
	}
	held := line("ask-held", "ask", "answer", "Review the retry logs?")
	held.SupervisorSince, held.Ask = &since, &domain.Ask{ID: "ask-held", Options: []string{"Retry"}, SupervisorSince: &since}
	person := line("ask-person", "ask", "answer", "Delete it?")
	person.Ask = &domain.Ask{ID: "ask-person", Kind: domain.AskIrreversibleRisk, Options: []string{"Delete"}}
	l3 := []domain.StatusLine{held, line("alert-1", "alert", "look", "Overdue"), line("finding-1", "finding", "acknowledge", "Trim it."), line("id-kr-000000kr000001", "kr_landed", "close", "")}
	view := workBoard(nil)
	view.Status = append([]domain.StatusLine{person}, l3...)
	h := newWorkShell(t, view)
	h.attention = domain.AttentionView{Owner: []domain.StatusLine{person}, L3: l3}
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			setViewport(t, page, width, 800, width == 390)
			page.Navigate(t, h.srv.URL+"/#/work")
			page.Wait(t, `document.querySelectorAll(".now-row").length === 5`)
			detail := page.EvalString(t, `[...document.querySelectorAll(".now-detail")].map((n) => n.textContent).join("\n")`)
			if !strings.Contains(detail, "close it or add work · teuet kr close kr000001") {
				t.Errorf("Board missing the Key Result close command: %s", detail)
			}
			page.Eval(t, `window.__work = [...document.querySelectorAll(".now-row")].map((n) => [n.querySelector(".now-title").textContent,
				n.querySelector(".now-phrase").textContent.split(" · ")[0], n.querySelector(".now-detail").textContent])`)
			page.Eval(t, `location.hash = "#/activity/decisions"`)
			page.Wait(t, `document.querySelectorAll('.decisions-l3-row').length === 4 && document.querySelector('[data-attention-item] [data-option="Delete"]')`)
			missing := page.EvalString(t, `window.__work.flat().filter((text) => !document.querySelector('[data-view="decisions"]').textContent.includes(text)).join("|")`)
			if missing != "" {
				t.Errorf("words of the status missing on Decisions: %s", missing)
			}
			page.Wait(t, `document.querySelector('.decisions-l3-row[href="#/now?ask=ask-held"]')?.textContent.includes("With the supervisor since") &&
				document.documentElement.scrollWidth <= innerWidth`)
		})
	}
}

// TestDecisionsAndWorkNameOwnerVsSupervisorSplit pins that Work's status group names owner-or-supervisor
// decisions ("Needs you or L3"), Activity > Decisions and the badge name owner-only decisions ("Only you"),
// and the empty state never claims "Nothing needs you" while L3 is handling items.
func TestDecisionsAndWorkNameOwnerVsSupervisorSplit(t *testing.T) {
	t.Parallel()
	since := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	l3 := []domain.StatusLine{
		{Group: domain.StatusNeedsYou, Ref: "finding-1", Title: "Trim helper", Why: "finding", Next: "acknowledge", Question: "Trim it.", Since: since},
		{Group: domain.StatusNeedsYou, Ref: "alert-1", Title: "Check overdue", Why: "alert", Next: "look", Question: "Overdue", Since: since},
	}
	view := workBoard(nil)
	view.Status = l3
	h := newWorkShell(t, view)
	h.attention = domain.AttentionView{Owner: nil, L3: l3}
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			setViewport(t, page, width, 800, width == 390)
			page.Navigate(t, h.srv.URL+"/#/work")
			page.Wait(t, `document.querySelectorAll(".now-row").length === 2`)
			heading := page.EvalString(t, `document.querySelector('.now-group[data-group="needs_you"] summary').textContent`)
			if !strings.Contains(heading, "Needs you or L3") {
				t.Errorf("Work needs_you heading = %q, want it to contain %q", heading, "Needs you or L3")
			}
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("work-needs-%d.png", width)), page.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			page.Eval(t, `location.hash = "#/activity/decisions"`)
			page.Wait(t, `document.querySelectorAll('.decisions-l3-row').length === 2 && document.querySelector('.queue-idle')`)
			secHead := page.EvalString(t, `document.querySelector('[data-section="needs-you"] .section-title').textContent`)
			if secHead != "Only you" {
				t.Errorf("Decisions top section title = %q, want %q", secHead, "Only you")
			}
			idle := page.EvalString(t, `document.querySelector('.queue-idle').textContent`)
			if strings.Contains(idle, "Nothing needs you") {
				t.Errorf("Decisions idle line still has absolute sentence: %q", idle)
			}
			if !strings.Contains(idle, "None waiting on you alone") {
				t.Errorf("Decisions idle line = %q, want %q", idle, "None waiting on you alone")
			}
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("decisions-l3-%d.png", width)), page.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := page.EvalString(t, `String(document.documentElement.scrollWidth <= innerWidth)`); got != "true" {
				t.Errorf("horizontal overflow at %dpx", width)
			}
			page.AssertClean(t)
		})
	}

	// When an owner-only item exists, the topbar badge names owner-only scope too.
	ownerOnly := domain.StatusLine{
		Group: domain.StatusNeedsYou, Ref: "ask-owner", Title: "Delete bucket?", Why: "ask", Next: "answer",
		Question: "Delete it?", Since: since, Ask: &domain.Ask{ID: "ask-owner", Kind: domain.AskIrreversibleRisk, Options: []string{"Delete"}},
	}
	h.attention = domain.AttentionView{Owner: []domain.StatusLine{ownerOnly}, L3: l3}
	view.Status = append([]domain.StatusLine{ownerOnly}, l3...)
	h.board.Store(&view)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, "#needs-badge")
	badgeLabel := page.EvalString(t, `document.getElementById("needs-badge").getAttribute("aria-label") + "|" + document.getElementById("needs-badge").getAttribute("title")`)
	if !strings.Contains(badgeLabel, "only you can decide") {
		t.Errorf("needs-badge label/title = %q, want it to name owner-only decisions", badgeLabel)
	}
}
