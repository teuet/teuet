package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

const askTarget = "ask-review"
const expiredAskTarget = "ask-expired"
const continueReason = "Keep the check and revise the explanation."

func askDeepLinkBrowsers(t *testing.T, signedOut bool, check func(*testing.T, *cdp.Page, string, *atomic.Int32)) {
	t.Helper()
	chromium := cdp.RequireChromium(t)
	for _, width := range []int{1280, 390} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			var writes atomic.Int32
			var signedIn, answered atomic.Bool
			signedIn.Store(!signedOut)
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet && r.URL.Path != "/api/v1/auth/session" {
					writes.Add(1)
				}
				switch r.URL.Path {
				case "/api/v1/auth/session":
					var input struct{ Token string }
					if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&input) != nil || input.Token != "alice-test-token" {
						http.Error(w, "invalid session request", http.StatusUnauthorized)
						return
					}
					signedIn.Store(true)
					writeTestJSON(w, 200, map[string]bool{"ok": true})
				case "/api/v1/auth/demo/config":
					writeTestJSON(w, 200, map[string]bool{"demo": false})
				default:
					if !signedIn.Load() {
						writeTestJSON(w, 401, map[string]string{"error": "Sign in required"})
						return
					}
					switch r.URL.Path {
					case "/api/v1/auth/me":
						writeTestJSON(w, 200, map[string]any{"auth": domain.AuthenticatedPrincipal{
							Principal: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, Owner: "alice",
						}})
					case "/api/v1/asks/" + askTarget:
						ask := domain.Ask{
							ID: askTarget, Addressee: "alice", State: domain.AskOpen, Kind: domain.AskProductTradeoff,
							RootCauseKey: domain.AboutExternalComments.Key("1:review:run-1:op-1"),
							Question:     "Ship this revision?", Options: []string{"Ship", "Wait", "continue"},
						}
						if answered.Load() {
							ask.State = domain.AskAnswered
						}
						writeTestJSON(w, 200, ask)
					case "/api/v1/asks/" + expiredAskTarget:
						writeTestJSON(w, 200, domain.Ask{ID: expiredAskTarget, Addressee: "alice", State: domain.AskTimedOut,
							Question: "Ship this revision?", Options: []string{"Wait"}, TimeoutDefault: domain.TimeoutKeepWaiting})
					case "/api/v1/views/attention":
						writeTestJSON(w, 200, domain.AttentionView{Owner: []domain.StatusLine{{Ask: &domain.Ask{ID: expiredAskTarget}}}})
					case "/api/v1/asks/ask-closed":
						writeTestJSON(w, 200, domain.Ask{ID: "ask-closed", Addressee: "alice", State: domain.AskAnswered})
					case "/api/v1/asks/ask-bob":
						writeTestJSON(w, 200, domain.Ask{ID: "ask-bob", Addressee: "bob", State: domain.AskOpen, Question: "Bob's question", Options: []string{"Yes"}})
					case "/api/v1/asks/ask-missing":
						writeTestJSON(w, 404, map[string]string{"error": "not found"})
					case "/api/v1/asks/" + askTarget + "/answer":
						var body struct{ Option, Reason string }
						if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil ||
							(body.Option != "Wait" && (body.Option != "continue" || body.Reason != continueReason)) {
							http.Error(w, "expected a confirmed answer and the reason for continue", http.StatusBadRequest)
							return
						}
						answered.Store(true)
						writeTestJSON(w, 200, map[string]string{"state": "answered"})
					default:
						writeTestJSON(w, 200, map[string]any{})
					}
				}
			})
			mux.Handle("/", webui.Handler())
			server := httptest.NewServer(mux)
			defer server.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			page := cdp.Start(t, ctx, chromium)
			setViewport(t, page, width, 800, width == 390)
			check(t, page, server.URL+"/#/now?ask=", &writes)
		})
	}
}

const linkedAsk = `[data-ask-target]`

func waitForLinkedAsk(t *testing.T, page *cdp.Page) {
	t.Helper()
	page.Wait(t, `(() => {
		const ask = document.querySelector('[data-ask-target]');
		if (!ask || ask !== document.activeElement || !ask.textContent.includes('Ship this revision?')) return false;
		const rect = ask.getBoundingClientRect();
		return rect.top >= 0 && rect.bottom <= innerHeight
			&& getComputedStyle(ask).outlineStyle === 'solid';
	})()`)
}

func requireAskWrites(t *testing.T, writes *atomic.Int32, want int32) {
	t.Helper()
	if got := writes.Load(); got != want {
		t.Fatalf("recorded %d application writes, want %d", got, want)
	}
}

func TestAskDeepLinkFocusesWithoutWrite(t *testing.T) {
	t.Parallel()
	askDeepLinkBrowsers(t, false, func(t *testing.T, page *cdp.Page, link string, writes *atomic.Int32) {
		page.Navigate(t, link+askTarget)
		waitForLinkedAsk(t, page)
		page.Wait(t, fmt.Sprintf("location.hash === %q", "#/now?ask="+askTarget))
		requireAskWrites(t, writes, 0)
	})
}

func TestAskDeepLinkShowsExpiredQuestionStillInDecisions(t *testing.T) {
	t.Parallel()
	askDeepLinkBrowsers(t, false, func(t *testing.T, page *cdp.Page, link string, writes *atomic.Int32) {
		page.Navigate(t, link+expiredAskTarget)
		waitForLinkedAsk(t, page)
		page.WaitSelector(t, linkedAsk+` [data-option="Wait"]`)
		requireAskWrites(t, writes, 0)
	})
}

func TestAskDeepLinkRequiresExplicitConfirm(t *testing.T) {
	t.Parallel()
	askDeepLinkBrowsers(t, false, func(t *testing.T, page *cdp.Page, link string, writes *atomic.Int32) {
		page.Navigate(t, link+askTarget+"&option=Ship")
		waitForLinkedAsk(t, page)
		page.Wait(t, `!document.querySelector('.action-sheet, [aria-pressed="true"][data-option], [data-option]:focus')`)
		requireAskWrites(t, writes, 0)
		page.Click(t, linkedAsk+` [data-option="Wait"]`)
		page.WaitSelector(t, `[data-confirm]:not([hidden]):not([disabled])`)
		requireAskWrites(t, writes, 0)
		page.Click(t, `[data-cancel]`)
		page.Wait(t, `!document.querySelector('[data-confirm]')`)
		requireAskWrites(t, writes, 0)
		page.Click(t, linkedAsk+` [data-option="Wait"]`)
		page.Click(t, `[data-confirm]:not([hidden])`)
		page.Wait(t, `document.querySelector('[data-ask-status]')?.textContent === 'This question was already answered'`)
		requireAskWrites(t, writes, 1)
	})
}

func TestAskDeepLinkSendsCommentContinueReason(t *testing.T) {
	t.Parallel()
	askDeepLinkBrowsers(t, false, func(t *testing.T, page *cdp.Page, link string, writes *atomic.Int32) {
		page.Navigate(t, link+askTarget)
		waitForLinkedAsk(t, page)
		page.Click(t, linkedAsk+` [data-option="continue"]`)
		page.SetInput(t, `[data-action-reason]`, continueReason)
		page.Click(t, `[data-confirm]:not([hidden])`)
		page.Wait(t, `document.querySelector('[data-ask-status], [data-sheet-status][data-phase="refused"]')`)
		if failure := page.EvalString(t, `document.querySelector('[data-sheet-status][data-phase="refused"]')?.textContent || ""`); failure != "" {
			t.Fatal(failure)
		}
		page.Wait(t, `document.querySelector('[data-ask-status]')?.textContent === 'This question was already answered'`)
		requireAskWrites(t, writes, 1)
	})
}

func TestAskDeepLinkClosedUnknownWrongUser(t *testing.T) {
	t.Parallel()
	askDeepLinkBrowsers(t, false, func(t *testing.T, page *cdp.Page, link string, writes *atomic.Int32) {
		for _, tc := range []struct{ id, message string }{
			{"ask-closed", "This question was already answered"},
			{"ask-missing", "This question was not found"},
			{"ask-bob", "This question is addressed to someone else"},
		} {
			page.Navigate(t, link+tc.id)
			page.Wait(t, fmt.Sprintf(`document.querySelector('[data-ask-status]')?.textContent === %q`, tc.message))
			page.Wait(t, `!document.querySelector('#view-root button, #view-root [data-ask-target], [data-confirm]')`)
			if got := page.EvalString(t, `document.querySelector('#view-root').textContent`); got != "Now"+tc.message {
				t.Errorf("unexpected content for %s: %q", tc.id, got)
			}
			requireAskWrites(t, writes, 0)
		}
	})
}

func TestAskDeepLinkSurvivesLogin(t *testing.T) {
	t.Parallel()
	askDeepLinkBrowsers(t, true, func(t *testing.T, page *cdp.Page, link string, writes *atomic.Int32) {
		page.Navigate(t, link+askTarget)
		page.WaitSelector(t, "#login-token-input")
		hash := "#/now?ask=" + askTarget
		page.Wait(t, fmt.Sprintf("location.hash === %q", hash))
		page.SetInput(t, "#login-token-input", "alice-test-token")
		page.Eval(t, `document.querySelector('#login-token-input').form.requestSubmit()`)
		waitForLinkedAsk(t, page)
		page.Wait(t, fmt.Sprintf("location.hash === %q", hash))
		requireAskWrites(t, writes, 0)
	})
}
