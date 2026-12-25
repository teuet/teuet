package webui_test

import (
	"fmt"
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
