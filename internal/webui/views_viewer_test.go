package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// viewerFixture fakes L0 for the demo serving mode: one board with a delivered item waiting on a human, an
// open ask and an open finding on that item's dossier view. /auth/me serves whatever principal kind the test
// last set, so a single server exercises both a viewer and a human session.
type viewerFixture struct {
	mu     sync.Mutex
	kind   string
	writes int // every write route increments this; a viewer must never reach one
}

const (
	viewerKRID   = "kr1"
	viewerDosID  = "d-kr1-1"
	viewerHandle = "O1.KR1.W1"
)

func (f *viewerFixture) setKind(kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kind = kind
}

func (f *viewerFixture) getKind() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.kind
}

func (f *viewerFixture) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *viewerFixture) board() domain.BoardView {
	return boardFixture([][]krSpec{{{id: viewerKRID, title: "KR1", counts: [5]int{0, 0, 1, 0, 0}}}})
}

// dossierView carries one delivered item with an open Ask and an open finding (requirement 1's fixture).
func (f *viewerFixture) dossierView(id string) map[string]any {
	return map[string]any{
		"contract_version": domain.ReadContractVersion, "as_of": "2026-12-17T09:00:00Z",
		"dossier": map[string]any{"id": id, "handle": viewerHandle, "state": "delivered", "waiting_on": "human", "rev": 3,
			"intent":   map[string]any{"goal": "Render everything for the demo serving mode."},
			"delivery": map[string]any{"artifact_sha256": strings.Repeat("ab", 32), "intent_rev": 1, "delivered_at": "2026-12-17T08:00:00Z"}},
		"intent_history": []any{}, "attempts": []any{}, "artifact_links": []any{}, "probe_results": []any{},
		"verdicts": []any{}, "side_effects": []any{}, "decisions": []any{}, "conflicts": []any{}, "runs": []any{}, "artifacts": []any{},
		"asks":     []any{map[string]any{"id": "ask-1", "state": "open", "question": "Proceed with the irreversible merge?", "options": []string{"approve", "hold"}}},
		"findings": []any{map[string]any{"id": "finding-1", "state": "open", "severity": "P1", "category": "policy", "recommended_action": "Return the item to its owner."}},
	}
}

func (f *viewerFixture) attention() map[string]any {
	owner := []any{map[string]any{
		"group": "needs_you", "why": "ask", "next": "answer", "ref": "ask-1", "dossier_id": viewerDosID, "handle": viewerHandle,
		"title": "Proceed with the irreversible merge?", "question": "Proceed with the irreversible merge?",
		"ask": map[string]any{"id": "ask-1", "options": []string{"approve", "hold"}},
	}}
	return map[string]any{"owner": owner, "l3": []any{}}
}

func (f *viewerFixture) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-17T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": f.getKind()}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, f.board()) })
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, f.dossierView(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")))
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, f.attention()) })
	mux.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, fleetFixture(true)) })
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, domain.EfficiencyView{ContractVersion: domain.ReadContractVersion, AsOf: time.Now()})
	})
	mux.HandleFunc("/api/v1/views/evolution", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, domain.EvolutionView{ContractVersion: domain.ReadContractVersion, AsOf: time.Now()})
	})
	mux.HandleFunc("/api/v1/rules", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, []domain.RuleSummary{}) })
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	write := func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.writes++
		f.mu.Unlock()
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
	for _, p := range []string{"/api/v1/verdicts", "/api/v1/dossiers/", "/api/v1/findings/", "/api/v1/asks/"} {
		mux.HandleFunc(p, write)
	}
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// actionControlSelector matches every control that can mutate fleet state: the action bar and its buttons, an
// ask-answer option, a finding decision, an inline reason field, and the held action tray. "retry" (a refetch,
// never a write) and the queue's "open" (navigation, tagged data-nav not data-action) are deliberately excluded.
const actionControlSelector = `.action-bar, [data-action]:not([data-action="retry"]), [data-option], ` +
	`[data-finding="acknowledge"], [data-finding="dismiss"], [data-reason-form], .queue-reason, .w-reason, ` +
	`.more-menu, #action-tray:not([hidden])`

func countActionControls(t *testing.T, b *cdp.Page) int {
	t.Helper()
	return b.EvalInt(t, `document.querySelectorAll(`+"`"+actionControlSelector+"`"+`).length`)
}

// TestViewerModeRendersNoActionControls pins requirement 1: a viewer session (/auth/me kind "viewer") renders
// zero action controls anywhere in the real shell - Work, Work's item detail, Activity (feed and decisions),
// Fleet and Insights - and the command palette offers no action entries either; a human session against the
// identical fixture shows them.
func TestViewerModeRendersNoActionControls(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &viewerFixture{kind: "viewer"}
	srv := f.start(t)

	bctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, bctx, chromeBin)

	routes := []string{"#/work", "#/work/" + viewerHandle, "#/activity", "#/activity/decisions", "#/fleet", "#/insights/efficiency", "#/insights/evolution"}

	// --- viewer: every route renders zero action controls ---
	for _, hash := range routes {
		b.Navigate(t, srv.URL+"/"+hash)
		b.Wait(t, `document.getElementById('view-root').children.length > 0`)
		b.Wait(t, `!document.getElementById('view-root').querySelector('[data-skeleton]')`)
		b.Wait(t, routeReadyExpr(hash)) // the one route-specific host the controls would mount into, settled
		if n := countActionControls(t, b); n != 0 {
			t.Errorf("viewer at %s: %d action controls rendered, want 0", hash, n)
		}
	}

	// The command palette is navigation-only for a viewer: no action entries.
	b.Navigate(t, srv.URL+"/#/work")
	b.Click(t, "#btn-search")
	b.WaitSelector(t, "#palette")
	if n := b.EvalInt(t, `document.querySelectorAll('#palette [data-action], #palette [data-option]').length`); n != 0 {
		t.Errorf("viewer command palette has %d action entries, want 0", n)
	}
	b.Eval(t, `document.getElementById('palette')?.remove()`)

	// The fixed keyboard-shortcut path (work.js 'a'/'r') must not reach a write for a viewer either.
	b.Navigate(t, srv.URL+"/#/work")
	b.Click(t, ".w-row")
	b.Wait(t, `document.querySelector('.w-row[aria-current="true"]') !== null`)
	before := f.writeCount()
	b.Eval(t, `document.dispatchEvent(new KeyboardEvent("keydown", { key: "a", bubbles: true }))`)
	b.Eval(t, `document.dispatchEvent(new KeyboardEvent("keydown", { key: "r", bubbles: true }))`)
	// Confirm neither shortcut triggers a write or opens an inline reason form for a viewer.
	time.Sleep(200 * time.Millisecond)
	if after := f.writeCount(); after != before {
		t.Errorf("viewer keyboard shortcut reached a write route: writes %d -> %d", before, after)
	}
	if n := b.EvalInt(t, `document.querySelectorAll('.w-reason').length`); n != 0 {
		t.Errorf("viewer keyboard shortcut opened an inline reason form")
	}

	// --- human: the identical fixture shows the action controls the viewer never sees ---
	f.setKind("human")
	for _, hash := range []struct{ hash, want string }{
		{"#/work/" + viewerHandle, "the item detail action bar"},
		{"#/activity/decisions", "the needs-you queue actions"},
	} {
		b.Navigate(t, srv.URL+"/"+hash.hash)
		b.Wait(t, `document.getElementById('view-root').children.length > 0`)
		b.Wait(t, actionMountedExpr(hash.hash))
		if n := countActionControls(t, b); n == 0 {
			t.Errorf("human at %s: 0 action controls rendered, want >0 (%s)", hash.hash, hash.want)
		}
	}
}

// actionMountedExpr builds the wait expression for the human-session assertions below: the action bar or the
// queue's action buttons must have actually mounted before the count is read.
func actionMountedExpr(hash string) string {
	if hash == "#/activity/decisions" {
		return `document.querySelector('.queue-actions button') !== null`
	}
	return `document.querySelector('.action-bar') !== null`
}

// routeReadyExpr builds the wait expression for the viewer-session loop above: the one route-specific host the
// action controls would mount into (had the session been human), fully settled - not just the generic
// list/page skeleton, since the item-detail panel and the Decisions queue mount through their own fetch,
// independent of the Work tree's or Insights' own skeleton.
func routeReadyExpr(hash string) string {
	switch hash {
	case "#/work/" + viewerHandle:
		return `document.querySelector('[data-item-panel] .ip-goal-text') !== null`
	case "#/activity/decisions":
		return `document.querySelector('[data-section="needs-you"] .queue-item, [data-section="needs-you"] .queue-idle:not([hidden])') !== null`
	default:
		return `true`
	}
}

// TestViewerSeesReadOnlyNotice pins requirement 2: a viewer session shows a slim, calm "Read-only view" notice
// in the top bar at once (no account-menu click needed), never a modal and never a 403 toast; a human session
// shows neither the notice nor any toast.
func TestViewerSeesReadOnlyNotice(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &viewerFixture{kind: "viewer"}
	srv := f.start(t)

	bctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, bctx, chromeBin)

	b.Navigate(t, srv.URL+"/#/work")
	b.Wait(t, `document.getElementById('view-root').children.length > 0`)
	b.WaitSelector(t, "#viewer-notice")
	if got := b.EvalString(t, `document.getElementById('viewer-notice').textContent.trim()`); got != "Read-only view" {
		t.Errorf(`viewer notice text = %q, want "Read-only view"`, got)
	}
	// Visible without opening the account menu.
	if got := b.EvalString(t, `getComputedStyle(document.getElementById('viewer-notice')).display`); got == "none" {
		t.Error("viewer notice is not visible in the top bar")
	}
	if b.EvalString(t, `String(document.getElementById('modal-root').classList.contains('hidden'))`) != "true" {
		t.Error("a viewer session opened a modal on load")
	}
	if n := b.EvalInt(t, `document.querySelectorAll('.toast-danger').length`); n != 0 {
		t.Errorf("a viewer session showed %d danger toast(s) on load, want 0", n)
	}

	f.setKind("human")
	b.Navigate(t, srv.URL+"/#/work")
	b.Wait(t, `document.getElementById('view-root').children.length > 0`)
	b.Wait(t, `document.querySelector('[data-principal-id]') !== null`)
	if b.EvalString(t, `String(Boolean(document.getElementById('viewer-notice')))`) != "false" {
		t.Error("a human session still shows the read-only viewer notice")
	}
}
