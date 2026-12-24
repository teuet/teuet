package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func inboxBrowser(t *testing.T, width int, lang string, check func(*cdp.Page, string)) {
	t.Helper()
	chromium := cdp.RequireChromium(t)
	fixture := detailFixture{kind: "human"}
	since := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	held := domain.Ask{ID: "alice-held", Addressee: "alice", State: domain.AskOpen,
		Question: "Review the retry logs?", Options: []string{"Retry"}, SupervisorSince: &since}
	ui := webui.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			writeTestJSON(w, 200, map[string]any{"auth": domain.AuthenticatedPrincipal{
				Principal: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, Owner: "alice",
			}})
		case r.URL.Path == "/api/v1/views/now":
			asks := []domain.Ask{
				{ID: "ask-first", Addressee: "alice", Question: "Resume work?", Options: []string{"Yes"}, OwnerReason: "The retry logs were checked."},
				{ID: "ask-second", Addressee: "alice", Question: "Ready to resume?", Options: []string{"Go"}},
			}
			groups := []any{
				domain.InboxGroup{Addressee: "alice", RootCauseKey: "quota", Asks: asks, Alerts: []domain.Alert{{Message: "Quota exhausted"}}},
				domain.InboxGroup{Addressee: "alice", RootCauseKey: "ready_unrunnable:model_tier", Alerts: []domain.Alert{{
					RootCauseKey: "ready_unrunnable:model_tier", Message: "No offered model meets the required tier (1 affected)", DossierIDs: []domain.ID{"d-w8"},
				}, {Message: "Related notice"}}},
			}
			writeTestJSON(w, 200, map[string]any{"inbox": domain.Measured(groups, time.Time{}), "supervisor_asks": []domain.Ask{held}})
		case r.URL.Path == "/api/v1/views/board":
			writeTestJSON(w, 200, fixture.board())
		case strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/"):
			view := fixture.view("d-w8")
			view["asks"] = []domain.Ask{held}
			writeTestJSON(w, 200, view)
		case strings.HasPrefix(r.URL.Path, "/api/v1/"):
			writeTestJSON(w, 200, map[string]any{})
		case r.URL.Path == "/language":
			fmt.Fprintf(w, `<script>localStorage.setItem("teuet.lang", %q)</script>`, lang)
		default:
			ui.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	page := cdp.Start(t, ctx, chromium)
	setViewport(t, page, width, 800, width == 390)
	page.Navigate(t, server.URL+"/language")
	page.Wait(t, fmt.Sprintf(`localStorage.getItem("teuet.lang") === %q`, lang))
	check(page, server.URL)
}

func TestInboxOneEntryPerCause(t *testing.T) {
	t.Parallel()
	inboxBrowser(t, 1280, "en", func(page *cdp.Page, base string) {
		page.Navigate(t, base+"/#/now?inbox")
		page.Wait(t, `document.querySelectorAll('[data-inbox-entry]').length === 2 &&
			document.querySelector('[data-inbox-entry="quota"] [data-inbox-count]')?.textContent === '3 related notices' &&
			document.querySelector('[data-inbox-entry="quota"]').querySelectorAll('[data-option]').length === 1 &&
			document.querySelector('[data-inbox-entry="ready_unrunnable:model_tier"] [data-inbox-count]')?.textContent === '2 related notices' &&
			document.querySelector('[data-inbox-entry="ready_unrunnable:model_tier"] h2')?.textContent === 'No offered model meets the required tier (1 affected)'`)
		page.Navigate(t, base+"/#/now?ask=ask-second")
		page.Wait(t, `document.activeElement.matches('[data-ask-target]') &&
			document.querySelector('[data-ask-target] [data-option="Go"]') &&
			document.querySelectorAll('[data-inbox-entry="quota"]').length === 1`)
	})
}

func TestInboxZhAndPhone(t *testing.T) {
	t.Parallel()
	for _, lang := range []string{"en", "zh"} {
		for _, width := range []int{1280, 390} {
			t.Run(fmt.Sprintf("%s/%d", lang, width), func(t *testing.T) {
				inboxBrowser(t, width, lang, func(page *cdp.Page, base string) {
					count := "3 related notices"
					if lang == "zh" {
						count = "3 条相关通知"
					}
					page.Navigate(t, base+"/#/now?inbox")
					page.Wait(t, fmt.Sprintf(`document.querySelector('[data-inbox-entry="quota"] [data-inbox-count]')?.textContent === %q &&
						document.querySelectorAll('[data-inbox-entry]').length === 2`, count))
					page.Wait(t, `document.documentElement.scrollWidth <= innerWidth`)
				})
			})
		}
	}
}

func TestInboxModelTierInChinese(t *testing.T) {
	t.Parallel()
	inboxBrowser(t, 1280, "zh", func(page *cdp.Page, base string) {
		page.Navigate(t, base+"/#/now?inbox")
		page.Wait(t, `document.querySelector('[data-inbox-entry="ready_unrunnable:model_tier"] h2')?.textContent === '没有可用模型达到所需等级（影响 1 个工作项）'`)
	})
}

func TestSupervisorAskInBothViews(t *testing.T) {
	t.Parallel()
	for _, lang := range []string{"en", "zh"} {
		for _, width := range []int{1280, 390} {
			t.Run(fmt.Sprintf("%s/%d", lang, width), func(t *testing.T) {
				inboxBrowser(t, width, lang, func(page *cdp.Page, base string) {
					label := "With the supervisor since"
					if lang == "zh" {
						label = "起由主管处理"
					}
					page.Navigate(t, base+"/#/now?inbox")
					page.Wait(t, fmt.Sprintf(`document.querySelectorAll('[data-inbox-entry]').length === 2 &&
						document.querySelector('[data-supervisor-ask]')?.textContent.includes(%q) &&
						document.querySelector('[data-supervisor-ask] [data-option="Retry"]') &&
						document.querySelector('[data-inbox-entry="quota"]')?.textContent.includes("The retry logs were checked.") &&
						document.documentElement.scrollWidth <= innerWidth`, label))
					page.Navigate(t, base+"/#/work/O4.KR2.W8")
					page.Wait(t, fmt.Sprintf(`document.querySelector('[data-item-panel]')?.textContent.includes(%q) &&
						document.documentElement.scrollWidth <= innerWidth`, label))
				})
			})
		}
	}
}
