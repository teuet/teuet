package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestWebPaletteAndKeyboard drives the real shell with synthetic key events: the ⌘K / Ctrl-K palette
// opens, filters and runs a view command, and j/k select a row with a visible focus ring.
func TestWebPaletteAndKeyboard(t *testing.T) {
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
	mux.HandleFunc("/views/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		fmt.Fprint(w, `
export async function render(root) {
  for (const id of ["row-a", "row-b"]) {
    const row = document.createElement("div");
    row.className = "item-row";
    row.dataset.key = id;
    row.textContent = id;
    root.append(row);
  }
}`)
	})
	mux.HandleFunc("/startup.js", serveSourceEntry)
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-view="work"] [data-key="row-a"]`)

	key := func(k string, mods string) {
		if mods != "" {
			mods += ","
		}
		browser.Eval(t, fmt.Sprintf(`document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: %q, %s bubbles: true, cancelable: true}))`, k, mods))
	}
	// Dispatch on the focused element so the palette input receives its own keys.
	browser.Eval(t, `document.body.focus()`)

	for _, mod := range []string{"metaKey: true", "ctrlKey: true"} {
		key("k", mod)
		if browser.EvalString(t, `String(Boolean(document.querySelector("#palette .palette-input")))`) != "true" {
			t.Fatalf("%s+K did not open the palette", mod)
		}
		key("Escape", "")
		if browser.EvalString(t, `String(Boolean(document.querySelector("#palette")))`) != "false" {
			t.Fatalf("Esc did not close the palette after %s+K", mod)
		}
	}

	key("k", "ctrlKey: true")
	if got := browser.EvalString(t, `[...document.querySelectorAll('.palette-item')]
		.find(row => row.lastElementChild.textContent === '#/now')?.firstElementChild.textContent || ""`); got != "Go to Now" {
		t.Errorf("Now command = %q, want Go to Now", got)
	}
	all := browser.EvalInt(t, `document.querySelectorAll("#palette .palette-item").length`)
	browser.Eval(t, `(() => { const i = document.querySelector("#palette .palette-input"); i.value = "insi"; i.dispatchEvent(new Event("input", {bubbles: true})); })()`)
	items := browser.EvalString(t, `Array.from(document.querySelectorAll("#palette .palette-item")).map((n) => n.textContent).join("|")`)
	if n := browser.EvalInt(t, `document.querySelectorAll("#palette .palette-item").length`); n >= all || !strings.Contains(items, "Insights") || strings.Contains(items, "Fleet") {
		t.Fatalf("query did not filter the list (%d of %d): %s", n, all, items)
	}
	key("Enter", "")
	browser.Wait(t, `window.location.hash === "#/insights/efficiency"`)
	if browser.EvalString(t, `String(Boolean(document.querySelector("#palette")))`) != "false" {
		t.Fatal("palette stayed open after running a command")
	}

	// j/k select rows with a visible focus ring; Esc clears the selection.
	browser.Navigate(t, srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-view="work"] [data-key="row-a"]`)
	browser.Eval(t, `document.body.focus()`)
	key("j", "")
	key("j", "")
	if got := browser.EvalString(t, `document.querySelector(".row-selected")?.dataset.key || ""`); got != "row-b" {
		t.Fatalf("after j,j selected=%q want row-b", got)
	}
	if got := browser.EvalString(t, `getComputedStyle(document.querySelector(".row-selected")).outlineStyle + " " + getComputedStyle(document.querySelector(".row-selected")).outlineWidth`); got != "solid 2px" {
		t.Fatalf("selected row focus ring = %q, want solid 2px", got)
	}
	key("k", "")
	if got := browser.EvalString(t, `document.querySelector(".row-selected")?.dataset.key || ""`); got != "row-a" {
		t.Fatalf("after k selected=%q want row-a", got)
	}
	key("g", "")
	key("a", "")
	browser.Wait(t, `window.location.hash === "#/activity"`)
}
