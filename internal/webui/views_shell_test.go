package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestWebShellControlSystem asserts the top bar reads as one kit: every action is the same
// button shape, the principal kind is a status pill, and the phone header never overflows.
func TestWebShellControlSystem(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": 3, "as_of": "2026-12-11T09:00:00Z"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/now")
	browser.WaitSelector(t, `#btn-sign-out`)
	browser.Eval(t, `document.getElementById("account-menu").open = true`)

	// Every account-menu action is one control: same classes, same height.
	const shape = `JSON.stringify(Array.from(document.querySelectorAll(".topbar button")).map((b) => [b.className, getComputedStyle(b).height, getComputedStyle(b).borderRadius]).filter((v, i, a) => a.findIndex((w) => w.join() === v.join()) === i))`
	if got, want := browser.EvalString(t, shape), `[["btn btn-ghost btn-sm","32px","6px"]]`; got != want {
		t.Errorf("top-bar controls are not one kit: got %s want %s", got, want)
	}

	// The principal kind is status, not an action.
	if got := browser.EvalString(t, `(() => { const k = document.querySelector('.auth-principal [data-role="kind"]'); return k.tagName + " " + k.classList.contains("pill") + " " + k.classList.contains("btn"); })()`); got != "SPAN true false" {
		t.Errorf("principal kind should be a status pill, got %q", got)
	}

	// Phone: the header stays inside the viewport and controls keep 44px targets.
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 360, "height": 740, "deviceScaleFactor": 2, "mobile": true}, nil)
	browser.Wait(t, `window.innerWidth <= 400`)
	if got := browser.EvalString(t, `(() => { const h = document.querySelector(".topbar"); return String(h.scrollWidth <= h.clientWidth) + " " + Math.min(...Array.from(h.querySelectorAll("button")).filter((b) => b.offsetParent).map((b) => b.getBoundingClientRect().height)); })()`); got != "true 44" {
		t.Errorf("mobile header overflows or has small targets: %q", got)
	}
}

// TestSignedOutPageOffersSignIn covers the signed-out first screen of a non-demo deployment
// (pub-d-cancel.png): the page behind the sign-in dialog is a real page with its own Sign in
// button, so Cancel never leaves it blank; the dialog's copy is plain, not kernel jargon
// ("Authenticate with L0 Kernel", "Principal Bearer Token", "HttpOnly SameSite=Strict"); a bad
// token shows a friendly error, never the raw API text; and Refresh/Export Snapshot, which both
// act on data nobody is signed in to read, do not show at all.
func TestSignedOutPageOffersSignIn(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &signedOutFixture{}
	srv := f.start(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Navigate(t, srv.URL+"/#/work")
	b.WaitSelector(t, "#login-token-input")

	modalText := b.EvalString(t, `document.getElementById("modal-root").textContent`)
	for _, jargon := range []string{"L0 Kernel", "Bearer Token", "SameSite"} {
		if strings.Contains(modalText, jargon) {
			t.Errorf("sign-in dialog still shows developer jargon %q:\n%s", jargon, modalText)
		}
	}

	// Cancel: the page behind the dialog is already a real signed-out page, not blank.
	b.Eval(t, `[...document.querySelectorAll('#modal-root button')].find((btn) => btn.textContent.trim() === "Cancel")?.click()`)
	b.Wait(t, `document.getElementById("modal-root").classList.contains("hidden")`)
	bodyText := strings.TrimSpace(b.EvalString(t, `document.getElementById("view-root").textContent`))
	if bodyText == "" {
		t.Fatal("cancelling sign-in leaves a blank page")
	}
	if !strings.Contains(bodyText, "Sign in") {
		t.Errorf("signed-out page offers no Sign in affordance:\n%s", bodyText)
	}

	// Data actions are hidden entirely while signed out, not merely disabled.
	b.Eval(t, `document.getElementById("account-menu").open = true`)
	if got := b.EvalString(t, `String(document.getElementById("btn-refresh").hidden) + " " + String(document.getElementById("btn-export-snapshot").hidden)`); got != "true true" {
		t.Errorf("Refresh/Export hidden while signed out = %q, want \"true true\"", got)
	}

	// Reopen from the page's own Sign in button and submit a bad token: the error is friendly,
	// never the raw "invalid or missing credentials: send Authorization: Bearer <token>" API text.
	b.Eval(t, `document.getElementById("btn-sign-in-page").click()`)
	b.WaitSelector(t, "#login-token-input")
	b.Eval(t, `(() => {
		const inp = document.getElementById("login-token-input");
		inp.value = "wrong-token";
		inp.form.requestSubmit();
	})()`)
	b.Wait(t, `!document.getElementById("login-error").classList.contains("hidden")`)
	errText := b.EvalString(t, `document.getElementById("login-error").textContent`)
	if strings.Contains(errText, "Bearer") || strings.Contains(errText, "credentials") {
		t.Errorf("bad-token error still shows the raw API text: %q", errText)
	}

	if n := f.early.Load(); n != 0 {
		t.Errorf("%d protected read(s) served before sign-in", n)
	}
}

// TestExpandAllToggles covers the Work view's "Expand all" button (SPEC §2.1): with every Key
// Result already open (nothing folds by default), the button must already read "Collapse all";
// clicking it shuts every Key Result and flips the label to "Expand all"; clicking again reopens
// every one of them and flips the label back — a toggle, not a one-shot action that keeps saying
// "Expand all" forever.
func TestExpandAllToggles(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{
		{title: "KR one", items: landed(1)},
		{title: "KR two", items: landed(1)},
	}}})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.AssertClean(t)

	label := func() string { return browser.EvalString(t, `document.querySelector(".now-expand").textContent`) }
	openKRs := func() int { return browser.EvalInt(t, `document.querySelectorAll('.kr[aria-expanded="true"]').length`) }

	if got := label(); got != "Collapse all" {
		t.Fatalf("label with every KR already open = %q, want %q", got, "Collapse all")
	}
	if got := openKRs(); got != 2 {
		t.Fatalf("open KRs before any click = %d, want 2", got)
	}

	browser.Click(t, ".now-expand")
	browser.Wait(t, `document.querySelectorAll('.kr[aria-expanded="true"]').length === 0`)
	if got := label(); got != "Expand all" {
		t.Errorf("label after collapsing every KR = %q, want %q", got, "Expand all")
	}

	browser.Click(t, ".now-expand")
	browser.Wait(t, `document.querySelectorAll('.kr[aria-expanded="true"]').length === 2`)
	if got := label(); got != "Collapse all" {
		t.Errorf("label after expanding every KR again = %q, want %q", got, "Collapse all")
	}
}

// TestCancelledRowsShowCancelled covers cancelled items inside a Key Result's "N cancelled" fold
// (SPEC §2.6, D3): cancelled work is settled history, so its row must read "Cancelled" (or
// "Cancelled · <date>"), never a stale pre-cancel live headline like "Failed · Merge" or
// "Running · Confirm".
func TestCancelledRowsShowCancelled(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: landed(1), cancelled: 2}}}})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 1`)
	browser.AssertClean(t)

	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-toggle').click()`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-rows').hidden === false`)
	browser.Wait(t, `document.querySelectorAll('.kr-cancel-rows .w-row').length === 2`)

	phrases := browser.EvalString(t, `JSON.stringify([...document.querySelectorAll('.kr-cancel-rows .w-phrase')].map((p) => p.textContent))`)
	if strings.Contains(phrases, "Failed") || strings.Contains(phrases, "Running") {
		t.Errorf("cancelled rows still show a live headline phrase: %s", phrases)
	}
	if !strings.Contains(phrases, "Cancelled") {
		t.Errorf("cancelled rows do not say Cancelled: %s", phrases)
	}
}

// TestLiveRefetchIsDebounced covers the read-only UX sweep's finding that the Work view refetched
// the whole board and attention view once per live event — 5 times in 65s, twice within 400ms.
// A burst of events inside one quiet window must now coalesce into a single refetch, and that
// refetch must wait out a real debounce window (>=2s), not fire within a few hundred milliseconds.
func TestLiveRefetchIsDebounced(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	var boardFetches, attentionFetches atomic.Int32
	events := make(chan struct{}, 8)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": 3, "as_of": "2026-12-11T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		boardFetches.Add(1)
		writeTestJSON(w, http.StatusOK, workBoard([]wObj{{title: "Objective", krs: []wKR{{title: "KR", items: landed(1)}}}}))
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		attentionFetches.Add(1)
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}, "owner": []any{}, "l3": []any{}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		n := 0
		for {
			select {
			case <-events:
				n++
				fmt.Fprintf(w, "id: %d\nevent: dossier.steered\ndata: {\"cursor\":%d,\"event\":{\"event_id\":\"ev-%d\"}}\n\n", n, n, n)
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 1`)
	browser.AssertClean(t)

	boardBefore, attnBefore := boardFetches.Load(), attentionFetches.Load()

	for i := 0; i < 5; i++ {
		events <- struct{}{}
		time.Sleep(80 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	if got := boardFetches.Load() - boardBefore; got != 0 {
		t.Fatalf("board refetched %d time(s) within ~900ms of a live-event burst; want it debounced by >=2s", got)
	}
	if got := attentionFetches.Load() - attnBefore; got != 0 {
		t.Fatalf("attention refetched %d time(s) within ~900ms of a live-event burst; want it debounced by >=2s", got)
	}

	time.Sleep(2 * time.Second)
	if got := boardFetches.Load() - boardBefore; got != 1 {
		t.Errorf("board refetches once the debounce window settled = %d, want exactly 1 coalesced fetch", got)
	}
	if got := attentionFetches.Load() - attnBefore; got != 1 {
		t.Errorf("attention refetches once the debounce window settled = %d, want exactly 1 coalesced fetch", got)
	}
}
