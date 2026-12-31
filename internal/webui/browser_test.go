package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func TestWebShellHeadlessBrowser(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	const (
		validToken  = "tok-human-alice-secret-1234"
		sessionVal  = "sess-alice-ok"
		artifactSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	var (
		mu          sync.Mutex
		writes      []recordedWrite
		sseRelease  = make(chan struct{})
		sseReleased bool
		healthAsOf  = "2026-12-11T09:00:00Z"
	)

	recordWrite := func(r *http.Request) map[string]any {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		writes = append(writes, recordedWrite{Method: r.Method, Path: r.URL.Path, Body: body})
		mu.Unlock()
		return body
	}

	isAuthed := func(r *http.Request) bool {
		if c, err := r.Cookie("teuet_session"); err == nil && c.Value == sessionVal {
			return true
		}
		return r.Header.Get("Authorization") == "Bearer "+validToken
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asOf := healthAsOf
		mu.Unlock()
		writeTestJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"mode":             "team",
			"is_leader":        true,
			"contract_version": 3,
			"as_of":            asOf,
		})
	})

	mux.HandleFunc("/api/v1/auth/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.SetCookie(w, &http.Cookie{
				Name: "teuet_session", Value: "", Path: "/", MaxAge: -1,
				HttpOnly: true, SameSite: http.SameSiteStrictMode,
			})
			writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		var req struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" {
			tok = req.Token
		}
		if tok != validToken {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid token", "code": "unauthorized"})
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name: "teuet_session", Value: sessionVal, Path: "/",
			HttpOnly: true, SameSite: http.SameSiteStrictMode,
		})
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		if !isAuthed(r) {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required", "code": "unauthorized"})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"auth": map[string]any{
				"principal": map[string]any{"id": "alice", "kind": "human"},
				"owner":     "alice",
				"token_id":  "tok-1",
				"scope":     map[string]any{},
			},
		})
	})

	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		if !isAuthed(r) {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required", "code": "unauthorized"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, ": connected\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-sseRelease:
			fmt.Fprintf(w, "id: 42\nevent: dossier.steered\ndata: %s\n\n",
				`{"cursor":42,"event":{"event_id":"ev-42","kind":"dossier.steered","entity_kind":"dossier","entity_id":"dos-42"}}`)
			if flusher != nil {
				flusher.Flush()
			}
		case <-r.Context().Done():
			return
		}
		<-r.Context().Done()
	})

	mux.HandleFunc("/api/v1/audit", func(w http.ResponseWriter, r *http.Request) {
		if !isAuthed(r) {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []map[string]any{
			{
				"event_id":    "ev-audit-001",
				"kind":        "verdict.recorded",
				"entity_kind": "verdict",
				"entity_id":   "ver-99",
				"dossier_id":  "dos-42",
				"dossier_rev": 3,
				"actor":       map[string]any{"id": "alice", "kind": "human"},
				"at":          "2026-12-11T09:05:00Z",
				"detail": map[string]any{
					"reason_code":        "accepted_delivery",
					"human_intervention": true,
					"artifact_hashes":    []string{artifactSHA},
					"changes": []map[string]any{
						{"field": "state", "before": "delivered", "after": "confirmed"},
					},
				},
			},
		}})
	})

	mux.HandleFunc("/api/v1/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		if !isAuthed(r) {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Artifact-Type", "log")
		w.Header().Set("X-Secret-Scan", "redacted")
		w.Header().Set("X-Artifact-Size", "68")
		_, _ = io.WriteString(w, "run completed cleanly\nAuthorization: [REDACTED]\nexit_code=0")
	})

	// What L0 serves for a delivery of two commits: the first with message and diff, the second
	// from before nodes handed either over.
	mux.HandleFunc("GET /api/v1/dossiers/dos-1/commits/c0ffee", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "commit "+strings.Repeat("a", 40)+"\n\n    first: say hello\n\n    Because it is polite.\n\n"+
			"diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n line\n+commit to it\n\n"+
			"commit "+strings.Repeat("b", 40)+"\n\nThe commit message was not recorded.\n\nNo patch was recorded for this commit.\n")
	})

	// All SPEC §14.1 write endpoints for lib/api.js round-trip verification.
	writeRoutes := []string{
		"/api/v1/verdicts",
		"/api/v1/verdicts/",
		"/api/v1/asks/",
		"/api/v1/dossiers/",
		"/api/v1/objectives/",
		"/api/v1/proposals/",
		"/api/v1/genome/rollback",
		"/api/v1/findings/",
	}
	for _, p := range writeRoutes {
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if !isAuthed(r) {
				writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
				return
			}
			recordWrite(r)
			writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
		})
	}

	// Fake sibling views mounted ONLY inside this test server so we can exercise the real web-shell
	// router, lib/{api,format,components}.js, SSE auto-refresh, drawer, modal, and snapshot download.
	mux.HandleFunc("/views/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'")
		viewName := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/views/"), ".js")
		fmt.Fprintf(w, `
import * as api from "/lib/api.js";
import * as fmt from "/lib/format.js";
import * as ui from "/lib/components.js";

window.__webShellRenderCounts = window.__webShellRenderCounts || {};
window.__webShellApi = api;
window.__webShellFmt = fmt;

export async function render(root, ctx) {
  if (!ctx.me) {
    throw new api.APIError("authentication required", { status: 401, code: "unauthorized" });
  }
  const view = %q;
  window.__webShellCtx = ctx;
  window.__webShellRenderCounts[view] = (window.__webShellRenderCounts[view] || 0) + 1;
  ctx.setFreshness("2026-12-11T09:05:00Z", 3);

  const native = ui.dossierLink(null, "dos/encoded #1", "Native dossier link");
  native.id = "native-dossier-link";
  const enhanced = ui.dossierLink({
    navigate(hash) {
      window.__enhancedDossierRoute = hash;
      ctx.navigate(hash);
    },
  }, "dos/encoded #1", "Enhanced dossier link");
  enhanced.id = "enhanced-dossier-link";
  root.append(native, enhanced);

  const evidence = { event_ids: ["ev-audit-001"], artifact_hashes: [%q] };
  root.append(
    ui.renderSectionHeader("View: " + view, {
      subtitle: ctx.route.params.id ? "Dossier " + ctx.route.params.id : "Rendered by shell",
      count: window.__webShellRenderCounts[view],
      evidence,
      ctx,
    }),
    ui.el("div", { class: "grid-3", id: "shell-demo-grid" },
      ui.el("div", { class: "kpi-block" },
        ui.el("div", { class: "kpi-label" }, "Measured Cost"),
        ui.renderReading({ value: 12.5, basis: "measured", freshness: "2026-12-11T09:05:00Z" }, fmt.fmtUSD),
      ),
      ui.el("div", { class: "kpi-block" },
        ui.el("div", { class: "kpi-label" }, "Estimated Quota"),
        ui.renderReading({ value: 0.72, basis: "estimated", freshness: "2026-12-11T09:05:00Z" }, fmt.fmtPct),
      ),
      ui.el("div", { class: "kpi-block" },
        ui.el("div", { class: "kpi-label" }, "Missing Metric (K7)"),
        ui.renderReading({ unavailable: "no probe receipt recorded" }, fmt.fmtNum),
      ),
    ),
    ui.el("div", { class: "block stack-sm" },
      ui.renderBarRow("Active runs", { value: 0.65, basis: "measured" }, "65%%", "ok"),
      ui.renderBarRow("Missing bar", { unavailable: "pool offline" }, "", "warn"),
      ui.el("div", { class: "row wrap" },
        ui.renderStatusPill("confirmed"),
        ui.renderStatusPill("human-relayed"),
        ui.renderStatusPill("P0"),
      ),
    ),
    ui.renderEmptyState("No open alerts", "All fleet checks nominal."),
  );
}
`, viewName, artifactSHA)
	})

	// Use the source entry with the synthetic view modules above.
	mux.HandleFunc("/startup.js", serveSourceEntry)
	mux.Handle("/", webui.Handler())

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	browser := cdp.Start(t, ctx, chromeBin)
	browser.AllowBootstrap401(true)

	browser.Navigate(t, srv.URL+"/#/work")

	// 1. Unauthenticated boot opens login modal and displays Sign in required.
	browser.Wait(t, `Boolean(document.querySelector('#login-token-input'))`)
	sseInitial := browser.EvalString(t, `document.getElementById('sse-label').textContent`)
	if sseInitial != "Sign in required" {
		t.Fatalf("initial sse label=%q want 'Sign in required'", sseInitial)
	}
	// openModal({ actions: null }) must not render a stray literal "null" under the form
	// (Node.append stringifies non-Node args; openLoginModal always omits `actions`).
	if modalText := browser.EvalString(t, `document.getElementById('modal-root').innerText`); strings.Contains(modalText, "null") {
		t.Fatalf("login modal rendered a stray %q: %s", "null", modalText)
	}

	// 2. Authenticate via login modal -> HttpOnly cookie, zero localStorage, auth bar updates.
	browser.Eval(t, fmt.Sprintf(`(() => {
		const inp = document.getElementById('login-token-input');
		inp.value = %q;
		inp.form.requestSubmit();
	})()`, validToken))

	browser.Wait(t, `document.querySelector('[data-principal-id="alice"]') !== null && document.getElementById('sse-label').textContent === 'Live stream'`)

	lsLen := browser.EvalInt(t, `window.localStorage.length`)
	if lsLen != 0 {
		t.Fatalf("localStorage.length=%d want 0 (K5: tokens never stored in localStorage)", lsLen)
	}

	// 3. Verify freshness bar, K7 unavailable badge, measured vs estimated pills. Sign-in and the
	// view's data fetch+render are two independent async paths (the SSE label flips as soon as the
	// stream opens, not when the route's view has finished rendering), so wait for the view's own
	// deterministic readiness signal -- its render count and KPI grid landing in the DOM -- before
	// sampling body text; sampling right after the sign-in Wait races that render under load.
	browser.Wait(t, `(window.__webShellRenderCounts.work || 0) >= 1 && document.getElementById('shell-demo-grid') !== null`)
	bodyText := browser.EvalString(t, `document.body.innerText`)
	for _, want := range []string{
		"Live stream",
		"$12.50",
		"measured",
		"72.0%",
		"est.",
		"Unavailable",
		"no probe receipt recorded",
		"pool offline",
	} {
		if !strings.Contains(bodyText, want) {
			t.Errorf("page text missing %q\nfull text:\n%s", want, bodyText)
		}
	}

	// 4. Verify live SSE named event triggers debounced automatic refresh.
	beforeCount := browser.EvalInt(t, `window.__webShellRenderCounts.work || 0`)
	mu.Lock()
	healthAsOf = "2026-12-11T09:06:00Z"
	if !sseReleased {
		sseReleased = true
		close(sseRelease)
	}
	mu.Unlock()
	browser.Wait(t, fmt.Sprintf(`(window.__webShellRenderCounts.work || 0) > %d`, beforeCount))

	// 5. Verify hash routing across all 4 destinations + active tab aria-current.
	routes := []struct {
		hash     string
		wantView string
		wantText string
	}{
		{"#/work/dos-42", "work", "Dossier dos-42"},
		{"#/activity", "activity", "View: activity"},
		{"#/insights/efficiency", "insights", "View: insights"},
		{"#/fleet", "fleet", "View: fleet"},
		{"#/work", "work", "View: work"},
	}
	for _, rt := range routes {
		browser.Eval(t, fmt.Sprintf(`window.location.hash = %q`, rt.hash))
		browser.Wait(t, fmt.Sprintf(`document.querySelector('[data-view=%q].active[aria-current="page"]') !== null && document.getElementById('view-root').innerText.includes(%q)`, rt.wantView, rt.wantText))
	}

	for _, link := range []string{"#native-dossier-link", "#enhanced-dossier-link"} {
		browser.Click(t, link)
		browser.Wait(t, `location.hash === "#/work/dos%2Fencoded%20%231" && document.getElementById('view-root').innerText.includes("Dossier dos/encoded #1")`)
		if link == "#enhanced-dossier-link" {
			browser.Wait(t, `window.__enhancedDossierRoute === "#/dossier/dos%2Fencoded%20%231"`)
		}
		browser.Eval(t, `location.hash = "#/work"`)
		browser.Wait(t, `document.getElementById('view-root').innerText.includes("View: work")`)
	}

	// 6. Verify EvidenceDrawer drill-down (audit rows + CAS artifact viewer).
	browser.Click(t, `.btn-evidence`)
	browser.Wait(t, `!document.getElementById('evidence-drawer').classList.contains('hidden') && document.getElementById('drawer-body').innerText.includes('verdict.recorded') && document.getElementById('drawer-body').innerText.includes('Authorization: [REDACTED]')`)
	drawerText := browser.EvalString(t, `document.getElementById('drawer-body').innerText`)
	if !strings.Contains(drawerText, "scan:redacted") {
		t.Errorf("EvidenceDrawer missing scan:redacted badge: %s", drawerText)
	}
	browser.Click(t, `#drawer-close`)
	browser.Wait(t, `document.getElementById('evidence-drawer').classList.contains('hidden')`)

	// A commit opens as the commit: object ID, message and diff of each, what was not recorded
	// said in the reader's language, and a download of the same text.
	commitShown := func(lang string) string {
		browser.Eval(t, `window.__webShellCtx.openArtifact("c0ffee", "Commit", "dos-1")`)
		browser.Wait(t, `document.querySelectorAll('#drawer-body [data-commit]').length === 2 && document.documentElement.lang === "`+lang+`"`)
		return browser.EvalString(t, `JSON.stringify([...document.querySelectorAll('#drawer-body [data-commit]')].map((c) => [
			c.querySelector('.ip-commit-oid').textContent, c.querySelector('.ip-commit-message')?.textContent || "",
			[...c.querySelectorAll('[data-diff-file]')].map((f) => f.dataset.diffFile + " +" + f.querySelectorAll('.ip-diff-add').length).join(),
			[...c.querySelectorAll('[data-commit-note]')].map((n) => n.textContent).join(" / ")]).concat(
			[document.querySelector('#drawer-body [data-commit-download]').getAttribute("href")]))`)
	}
	oidA, oidB := "commit "+strings.Repeat("a", 40), "commit "+strings.Repeat("b", 40)
	const commitHref = `"/api/v1/dossiers/dos-1/commits/c0ffee"`
	if got, want := commitShown("en"), `[["`+oidA+`","first: say hello\n\nBecause it is polite.","a.go +1",""],["`+oidB+
		`","","","The commit message was not recorded. / No patch was recorded for this commit."],`+commitHref+`]`; got != want {
		t.Errorf("commit in the drawer = %s, want %s", got, want)
	}
	browser.Click(t, `#btn-lang`)
	if got, want := commitShown("zh"), `[["`+oidA+`","first: say hello\n\nBecause it is polite.","a.go +1",""],["`+oidB+
		`","","","未记录提交说明。 / 未记录此提交的补丁。"],`+commitHref+`]`; got != want {
		t.Errorf("commit in the drawer (zh) = %s, want %s", got, want)
	}
	browser.Click(t, `#btn-lang`)
	browser.Click(t, `#drawer-close`)
	browser.Wait(t, `document.getElementById('evidence-drawer').classList.contains('hidden') && document.documentElement.lang === "en"`)

	// 7. Verify lib/format.js pure display helpers in Chromium.
	fmtCheck := browser.EvalString(t, `(() => {
		const f = window.__webShellFmt;
		return JSON.stringify({
			sid: f.shortID("dossier-000012345678"),
			sh: f.shortHash("cas:sha256:abcdef012345678900"),
			usd: f.fmtUSD(4.5),
			pct: f.fmtPct(0.125, 1),
			dur: f.fmtDurationSec(3725),
			rel: f.fmtRelative("2026-12-11T09:00:00Z", "2026-12-11T09:05:00Z"),
			hum: f.isHuman({ auth: { principal: { id: "alice", kind: "human" } } }),
			l3: f.isHuman({ auth: { principal: { id: "bot", kind: "l3" } } }),
		});
	})()`)
	var fmtGot map[string]any
	if err := json.Unmarshal([]byte(fmtCheck), &fmtGot); err != nil {
		t.Fatalf("unmarshal format check: %v", err)
	}
	if fmtGot["sid"] != "12345678" || fmtGot["sh"] != "abcdef012345" || fmtGot["usd"] != "$4.50" ||
		fmtGot["pct"] != "12.5%" || fmtGot["dur"] != "1h 2m" || fmtGot["rel"] != "5m ago" ||
		fmtGot["hum"] != true || fmtGot["l3"] != false {
		t.Fatalf("unexpected format helper outputs: %+v", fmtGot)
	}

	// 8. Verify headless PNG screenshot capture succeeds.
	browser.Screenshot(t)

	// 9. Verify Sign out clears session cookie and re-opens login modal.
	browser.Click(t, `#btn-sign-out`)
	browser.Wait(t, `Boolean(document.querySelector('#login-token-input')) && document.getElementById('sse-label').textContent === 'Sign in required'`)

	// 11. Assert zero console errors and zero uncaught page exceptions (including zero CSP violations).
	browser.AssertClean(t)
}

type recordedWrite struct {
	Method string
	Path   string
	Body   map[string]any
}

// The synthetic view tests exercise the shell against view modules supplied by their mux.
func serveSourceEntry(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	fmt.Fprintf(w, "import { start } from %q;\nstart();\n", "/app.js?v="+webui.AssetsVersion())
}

func bundledModuleURL(t *testing.T, browser *cdp.Page, name string) string {
	t.Helper()
	query := browser.EvalString(t, `new URL(document.getElementById("app-entry").src).search`)
	return name + query + "&bundle"
}
