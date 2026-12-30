package webui_test

import (
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/webui"
)

// TestWorkHasNoQueueAndBadgeCountsOwnerOnly pins the owner/L3 split on the UI side (SPEC §2.5, K4): the Work page
// carries no Needs-you queue at all — that is L3's job, not the owner's, and belongs on Activity > Decisions — and
// the header badge counts only the owner items the attention view returns, going quiet (and routing to the
// Decisions page) exactly where L0 says nothing needs the owner.
func TestWorkHasNoQueueAndBadgeCountsOwnerOnly(t *testing.T) {
	src := func(file string) string {
		t.Helper()
		b, err := fs.ReadFile(webui.StaticFS(), file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	work := src("views/work.js")
	if bad := regexp.MustCompile(`renderQueue|loadQueue|lib/attention\.js|work-queue`).FindString(work); bad != "" {
		t.Errorf("views/work.js still wires up the Needs-you queue: found %q", bad)
	}

	app := src("app.js")
	if !strings.Contains(app, "api.getAttention))?.owner") {
		t.Error("app.js no longer reads the attention view's owner list for the badge")
	}
	if regexp.MustCompile(`state\.attention\s*=\s*Array\.isArray\(view\?\.items\)`).MatchString(app) {
		t.Error("app.js still counts the merged items list, not the owner-only split, for the badge")
	}
	if !strings.Contains(app, `href: "#/activity/decisions"`) {
		t.Error("the needs-you badge no longer links to #/activity/decisions")
	}
	if !regexp.MustCompile(`if\s*\(state\.attention > 0\)`).MatchString(app) {
		t.Error("the badge is no longer hidden when nothing needs the owner")
	}

	activity := src("views/activity.js")
	if !strings.Contains(activity, "decisions") {
		t.Error("views/activity.js has no Decisions section")
	}
	if !strings.Contains(activity, "view.owner") || !strings.Contains(activity, "view.l3") {
		t.Error("views/activity.js's Decisions section does not read the attention view's owner/l3 split")
	}
}

// TestWorkCountsTheOwnerLinesOfTheBoard holds the count that Work takes from the board's lines against L0's
// split of the same lines, and that neither #/work nor #/now asks for the attention view as well.
func TestWorkCountsTheOwnerLinesOfTheBoard(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	asks := []domain.Ask{
		{Kind: domain.AskProductTradeoff},
		{Kind: domain.AskProductTradeoff, OwnerReason: "handed over"},
		{Kind: domain.AskProductTradeoff, UniquelyHuman: "taste"},
		{Kind: domain.AskIrreversibleRisk},
		{Kind: domain.AskAuthorization},
		{Kind: domain.AskAuthorization, SupervisorSince: &since},
	}
	view, owner := workBoard(nil), 0
	for i, ask := range asks {
		ask.ID = domain.ID(fmt.Sprintf("ask-%d", i))
		if ask.NeedsPerson() {
			owner++
		}
		view.Status = append(view.Status, domain.StatusLine{Group: domain.StatusNeedsYou, Ref: ask.ID, Title: string(ask.ID), Why: "ask", Next: "answer",
			Ask: &ask, OwnerReason: ask.OwnerReason, SupervisorSince: ask.SupervisorSince, Since: since})
	}
	for i, line := range []domain.StatusLine{
		{Group: domain.StatusStopped, Why: "failed", OwnerReason: "handed over"}, // the person's
		{Group: domain.StatusStopped, Why: "failed"},
		{Group: domain.StatusWaiting, Why: "waiting", OwnerReason: "handed over", Member: "bob"},
	} {
		line.DossierID, line.Title, line.Since = domain.ID(fmt.Sprintf("item-%d", i)), fmt.Sprintf("Item %d", i), since
		view.Status = append(view.Status, line)
	}
	owner++

	var attention atomic.Int32
	h := newWorkShellWith(t, view, true, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/views/attention" {
				attention.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	badge := fmt.Sprintf(`document.getElementById("needs-badge")?.textContent === "%d"`, owner)
	for _, route := range []string{"work", "now"} {
		page.Navigate(t, h.srv.URL+"/?"+route+"#/"+route)
		page.Wait(t, `location.hash === "#/work" && `+badge)
	}
	boards := h.boards.Load()
	page.Eval(t, `document.getElementById("btn-refresh").click()`)
	waitUntil(t, "board refresh", func() bool { return h.boards.Load() > boards })
	page.Wait(t, badge)
	if got := attention.Load(); got != 0 {
		t.Errorf("Work asked for attention %d times, want 0", got)
	}
	page.AssertClean(t)
	page.Eval(t, `location.hash = "#/fleet"`)
	page.Wait(t, badge)
	page.Eval(t, `document.getElementById("btn-refresh").click()`)
	waitUntil(t, "attention read on another page", func() bool { return attention.Load() > 0 })
}
