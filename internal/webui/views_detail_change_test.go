package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

const changePatchHash = "cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34"

type changeDetailFixture struct {
	detailFixture
	patchMu       sync.Mutex
	patchHits     int
	patchBody     string
	changeByID    map[string]map[string]any
	probeByID     map[string][]any
	checksByID    map[string][]any
	boardOverride map[string]any
	viewOverride  func(map[string]any)
}

func newChangeDetailFixture() *changeDetailFixture {
	return &changeDetailFixture{
		detailFixture: *newDetailFixture(),
		changeByID:    map[string]map[string]any{},
		probeByID:     map[string][]any{},
		checksByID:    map[string][]any{},
	}
}

func (f *changeDetailFixture) patchCount() int {
	f.patchMu.Lock()
	defer f.patchMu.Unlock()
	return f.patchHits
}

func (f *changeDetailFixture) startChange(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/h.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", strictCSP)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(detailHarnessHTML))
	})
	mux.HandleFunc("/harness.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", strictCSP)
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(strings.ReplaceAll(detailHarnessJS, "__V__", webui.AssetsVersion())))
	})
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"ok": true}) })
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		kind := f.kind
		f.mu.Unlock()
		writeTestJSON(w, 200, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": kind}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		if f.boardOverride != nil {
			writeTestJSON(w, 200, f.boardOverride)
			return
		}
		writeTestJSON(w, 200, f.board())
	})
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")
		v := f.view(id)
		if checks, ok := f.checksByID[id]; ok {
			v["dossier"].(map[string]any)["intent"].(map[string]any)["acceptance"] = checks
		}
		if probes, ok := f.probeByID[id]; ok {
			v["probe_results"] = probes
			v["current_probes"] = probes
		}
		if ch, ok := f.changeByID[id]; ok {
			f.mu.Lock()
			kind := f.kind
			f.mu.Unlock()
			copyCh := make(map[string]any, len(ch))
			for k, val := range ch {
				if kind == "viewer" && (k == "patch_ref" || k == "patch_url") {
					continue
				}
				copyCh[k] = val
			}
			v["change"] = copyCh
		}
		if f.viewOverride != nil {
			f.viewOverride(v)
		}
		writeTestJSON(w, 200, v)
	})
	mux.HandleFunc("/api/v1/cas/objects/", func(w http.ResponseWriter, r *http.Request) {
		f.patchMu.Lock()
		f.patchHits++
		body := f.patchBody
		f.patchMu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/api/v1/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		f.patchMu.Lock()
		f.patchHits++
		body := f.patchBody
		f.patchMu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/api/v1/audit", func(w http.ResponseWriter, r *http.Request) {
		rows := f.auditOverride
		if rows == nil {
			rows = historyRows(r.URL.Query().Get("dossier_id"), 17)
		}
		writeTestJSON(w, 200, map[string]any{"items": rows})
	})
	mux.HandleFunc("/api/v1/actions/", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"found": false}) })
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func openChangePage(t *testing.T, f *changeDetailFixture, width, height int, mobile bool) *detailPage {
	t.Helper()
	chromeBin := cdp.RequireChromium(t)
	srv := f.startChange(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height, "deviceScaleFactor": 1, "mobile": mobile,
	}, nil)
	b.Navigate(t, srv.URL+"/h.html#/work")
	b.Wait(t, `window.__detail && window.__act`)
	return &detailPage{Page: b, t: t, url: srv.URL}
}

// TestDetailWhatItDidLeadsWithChange verifies Requirement 1 and Requirement 3 (mobile readability):
// the "What it did" block leads the Detail body above the pipeline with Changed as the lead sentence,
// Decision and Risk as two short lines, Evidence as compact test chips marked pass/fail from probe
// results, areas as a compact bar/row list without full file listings, and empty fields omitted.
func TestDetailWhatItDidLeadsWithChange(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.checksByID["d-w8"] = []any{
		map[string]any{"id": "t1", "kind": "probe", "spec": `go test ./internal/dispatch -run "^TestSchedulerRoutesByCapability$"`, "required": true},
		map[string]any{"id": "t2", "kind": "probe", "spec": `go test ./internal/dispatch -run "^TestSchedulerRejectsOverCap$"`, "required": true},
	}
	f.probeByID["d-w8"] = []any{
		map[string]any{"id": "p1", "check_id": "t1", "result": "pass", "delivery_sha256": hashA, "intent_rev": 1, "recorded_at": "2026-12-17T08:00:00Z"},
		map[string]any{"id": "p2", "check_id": "t2", "result": "fail", "delivery_sha256": hashA, "intent_rev": 1, "recorded_at": "2026-12-17T08:00:00Z"},
	}
	f.changeByID["d-w8"] = map[string]any{
		"closeout": map[string]any{
			"changed":  "Routes worker runs by model capability tags instead of hardcoded tiers.",
			"decision": "Used a single capability matcher rather than separate tier tables.",
			"evidence": "TestSchedulerRoutesByCapability, TestSchedulerRejectsOverCap",
			"risk":     "Nodes without declared tags fall back to default routing.",
		},
		"areas": []any{
			map[string]any{"component": "internal/dispatch", "files": 3, "added": 81, "deleted": 12},
			map[string]any{"component": "internal/domain", "files": 1, "added": 14, "deleted": 2},
		},
		"tests_added": []string{"TestSchedulerRoutesByCapability", "TestSchedulerRejectsOverCap"},
		"totals":      map[string]any{"files": 4, "added": 95, "deleted": 14},
	}
	// Second item with only Changed + Areas: Decision, Risk, and Evidence must be omitted (no placeholders).
	f.changeByID["d-w9"] = map[string]any{
		"closeout": map[string]any{
			"changed": "Tightened retry backoff for idle nodes.",
		},
		"areas": []any{
			map[string]any{"component": "internal/nodeagent", "files": 1, "added": 9, "deleted": 3},
		},
	}

	t.Run("desktop", func(t *testing.T) {
		p := openChangePage(t, f, 1280, 900, false)
		p.open("O4.KR2.W8", "")

		// Block sits at the top of the Detail body, above the pipeline.
		p.eq("section order", `[...document.querySelector(".ip-body").children].map((c) => c.dataset.section || "intro").join()`, "intro,change,pipeline,goal,attempts,records")
		p.eq("heading", `document.querySelector('.ip-change .ip-label').textContent`, "What it did")
		p.eq("lead sentence", `document.querySelector('[data-change="changed"]').textContent`, "Routes worker runs by model capability tags instead of hardcoded tiers.")
		p.eq("decision line", `String(document.querySelector('[data-change="decision"]').textContent.includes("single capability matcher"))`, "true")
		p.eq("worker risk excluded from the change summary", `String(Boolean(document.querySelector('[data-change="risk"]')))`, "false")

		// Evidence chips name the tests and reflect pass/fail from probe results.
		p.eq("chip count", `String(document.querySelectorAll('[data-test-chip]').length)`, "2")
		p.eq("pass chip", `document.querySelector('[data-test-chip="TestSchedulerRoutesByCapability"]').dataset.result`, "pass")
		p.eq("fail chip", `document.querySelector('[data-test-chip="TestSchedulerRejectsOverCap"]').dataset.result`, "fail")

		// Compact areas list shows component + added/deleted, with no full file listing by default.
		p.eq("areas count", `String(document.querySelectorAll('.ip-area-row').length)`, "2")
		p.eq("first area text", `document.querySelector('[data-area="internal/dispatch"]').innerText.replace(/\s+/g, " ").trim()`, "internal/dispatch +81 −12")
		p.eq("no diff viewer by default", `String(Boolean(document.querySelector('[data-diff-viewer]')))`, "false")

		// Empty/missing fields are omitted, never rendered as placeholders.
		p.open("O4.KR2.W9", "")
		p.WaitSelector(t, `[data-change="changed"]`)
		p.eq("w9 changed present", `document.querySelector('[data-change="changed"]').textContent`, "Tightened retry backoff for idle nodes.")
		p.eq("w9 decision omitted", `String(Boolean(document.querySelector('[data-change="decision"]')))`, "false")
		p.eq("w9 risk omitted", `String(Boolean(document.querySelector('[data-change="risk"]')))`, "false")
		p.eq("w9 evidence omitted", `String(Boolean(document.querySelector('[data-change="evidence"]')))`, "false")
		p.eq("w9 area present", `document.querySelector('[data-area="internal/nodeagent"]').innerText.replace(/\s+/g, " ").trim()`, "internal/nodeagent +9 −3")
	})

	// Mobile 390px: lead sentence and areas remain readable without horizontal overflow.
	t.Run("mobile", func(t *testing.T) {
		mp := openChangePage(t, f, 390, 844, true)
		mp.open("O4.KR2.W8", "")
		mp.eq("mobile lead visible", `String(document.querySelector('[data-change="changed"]').getBoundingClientRect().width > 0)`, "true")
		mp.eq("mobile areas visible", `String(document.querySelector('[data-area="internal/dispatch"]').getBoundingClientRect().height > 0)`, "true")
		mp.eq("mobile no horizontal overflow", `String(document.querySelector('.ip-body').scrollWidth <= document.querySelector('.ip-body').clientWidth + 1)`, "true")
	})
}

func TestDetailTranslatesExternalChange(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.changeByID["d-w9"] = map[string]any{"closeout": map[string]any{"changed": "Changed on the external system"}}
	f.viewOverride = func(v map[string]any) {
		v["comments"] = []any{map[string]any{
			"author": "alice", "text": "Clarify the explanation.", "decision": "adopt",
			"delivery": "delivery-1", "reason": "Explain the retry condition.",
		}}
	}
	srv := f.startChange(t)
	b, cancel := workBrowser(t)
	defer cancel()
	b.Navigate(t, srv.URL+"/h.html#/work")
	b.Eval(t, `localStorage.setItem("teuet.lang", "zh")`)
	b.Navigate(t, srv.URL+"/h.html?zh#/work")
	b.Wait(t, `window.__detail`)
	b.Eval(t, `void window.__detail.openItem(window.__ctx, "O4.KR2.W9")`)
	b.WaitSelector(t, `[data-change="changed"]`)
	if got := b.EvalString(t, `document.querySelector('[data-change="changed"]').textContent`); got != "在外部系统上发生了变更" {
		t.Fatalf("external change = %q", got)
	}
	for _, locale := range []struct{ lang, label, decision string }{
		{"zh", "外部评论", "已采纳"}, {"en", "External comments", "Adopted"},
	} {
		b.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, locale.lang))
		b.Navigate(t, srv.URL+"/h.html?"+locale.lang+"#/work")
		b.Wait(t, `window.__detail`)
		b.Eval(t, `void window.__detail.openItem(window.__ctx, "O4.KR2.W9")`)
		b.Wait(t, fmt.Sprintf(`document.querySelector(".ip-goal")?.textContent.includes(%q)`, locale.label))
		got := b.EvalString(t, `document.querySelector(".ip-goal li").textContent`)
		for _, text := range []string{"alice", "delivery-1", "Explain the retry condition.", locale.decision} {
			if !strings.Contains(got, text) {
				t.Fatalf("%s comment = %q, want %q", locale.lang, got, text)
			}
		}
	}

}

// TestDetailDiffOnDemandAndHiddenForViewer verifies Requirement 3 (mobile full-width diff) and the
// owner decision that superseded the original Requirement 2: "View changes" and "Read the design"
// both open the same on-demand, git-style diff view — a file list with +/- counts, then per-file
// collapsible unified diffs with line numbers and +/- colouring, large files collapsed, and an
// added markdown file rendered formatted by default with a toggle to its raw diff. Both controls
// are hidden for viewers and no patch fetch occurs for them.
func TestDetailDiffOnDemandAndHiddenForViewer(t *testing.T) {
	t.Parallel()
	var largeLines strings.Builder
	largeLines.WriteString("diff --git a/internal/dispatch/large_generated.go b/internal/dispatch/large_generated.go\n")
	largeLines.WriteString("--- /dev/null\n+++ b/internal/dispatch/large_generated.go\n@@ -0,0 +1,115 @@\n")
	for i := 1; i <= 115; i++ {
		fmt.Fprintf(&largeLines, "+// generated line %d\n", i)
	}

	samplePatch := strings.Join([]string{
		"diff --git a/internal/dispatch/scheduler.go b/internal/dispatch/scheduler.go",
		"--- a/internal/dispatch/scheduler.go",
		"+++ b/internal/dispatch/scheduler.go",
		"@@ -10,3 +10,4 @@ func route() {",
		" \tkeep := true",
		"-\toldCall()",
		"+\tnewCall()",
		"+\textraLine(" + strings.Repeat("argument, ", 24) + "last)",
		" \treturn keep",
		"diff --git a/docs/design.md b/docs/design.md",
		"--- /dev/null",
		"+++ b/docs/design.md",
		"@@ -0,0 +1,6 @@",
		"+# Routing Design",
		"+",
		"+We route by **capability tags** using `matchCaps`.",
		"+",
		"+- Deterministic selection",
		"+- Fallback to default pool",
		largeLines.String(),
	}, "\n")

	f := newChangeDetailFixture()
	f.patchBody = samplePatch
	f.changeByID["d-w8"] = map[string]any{
		"closeout": map[string]any{
			"changed":  "Added capability-based routing and design note.",
			"decision": "Kept routing deterministic in L0.",
		},
		"areas": []any{
			map[string]any{"component": "internal/dispatch", "files": 2, "added": 117, "deleted": 1},
			map[string]any{"component": "docs", "files": 1, "added": 6, "deleted": 0},
		},
		"docs_changed": []string{"docs/design.md"},
		"patch_ref":    changePatchHash,
		"totals":       map[string]any{"files": 3, "added": 123, "deleted": 1},
	}

	// 1. Human session: patch is NOT fetched until "View changes" is clicked.
	t.Run("human", func(t *testing.T) {
		p := openChangePage(t, f, 1280, 900, false)
		p.open("O4.KR2.W8", "")
		p.eq("view changes button shown", `document.querySelector('[data-change-action="diff"]').textContent`, "View changes")
		p.eq("read design button shown", `document.querySelector('[data-change-action="design"]').textContent`, "Read the design")
		p.eq("raw patch hash never in panel text", `String(document.querySelector('.item-panel').innerText.includes("`+changePatchHash+`"))`, "false")
		if got := f.patchCount(); got != 0 {
			t.Fatalf("patch fetched eagerly on open: hits=%d want 0", got)
		}

		// Click "View changes" -> fetches patch once and renders the one git-style diff view: a file
		// list up top, then each file as a collapsible per-file unified diff.
		p.Click(t, `[data-change-action="diff"]`)
		p.WaitSelector(t, `[data-diff-viewer] [data-diff-file="internal/dispatch/scheduler.go"]`)
		if got := f.patchCount(); got != 1 {
			t.Fatalf("patch hits after View changes = %d, want 1", got)
		}
		p.eq("file list shows every changed file", `String(document.querySelectorAll('.ip-diff-filelist-row').length)`, "3")
		p.eq("small file expanded", `String(document.querySelector('[data-diff-file="internal/dispatch/scheduler.go"]').open)`, "true")
		p.eq("large file collapsed", `String(document.querySelector('[data-diff-file="internal/dispatch/large_generated.go"]').open)`, "false")
		p.eq("has add line", `String(document.querySelectorAll('[data-diff-file="internal/dispatch/scheduler.go"] .ip-diff-add').length)`, "2")
		p.eq("has del line", `String(document.querySelectorAll('[data-diff-file="internal/dispatch/scheduler.go"] .ip-diff-del').length)`, "1")
		p.eq("has line numbers", `document.querySelector('[data-diff-file="internal/dispatch/scheduler.go"] .ip-diff-del .ip-diff-ln').textContent`, "11")

		// The added markdown file renders formatted, inside its own file panel of that same view (no
		// second tree), with a toggle to its raw diff.
		p.WaitSelector(t, `[data-diff-file="docs/design.md"] [data-doc-path="docs/design.md"] h1`)
		p.eq("design heading", `document.querySelector('[data-diff-file="docs/design.md"] [data-doc-path="docs/design.md"] h1').textContent`, "Routing Design")
		p.eq("design bold text", `document.querySelector('[data-diff-file="docs/design.md"] strong').textContent`, "capability tags")
		p.eq("design inline code", `document.querySelector('[data-diff-file="docs/design.md"] [data-doc-path] code').textContent`, "matchCaps")
		p.eq("design list items", `String(document.querySelectorAll('[data-diff-file="docs/design.md"] li').length)`, "2")
		p.eq("raw diff hidden by default for added markdown", `document.querySelector('[data-diff-file="docs/design.md"] .ip-diff-table').hidden`, "true")
		p.Click(t, `[data-diff-toggle="docs/design.md"]`)
		p.eq("raw diff toggle reveals the hunk table", `document.querySelector('[data-diff-file="docs/design.md"] .ip-diff-table').hidden`, "false")
		p.eq("formatted doc hides once raw diff is shown", `document.querySelector('[data-diff-file="docs/design.md"] [data-doc-path]').hidden`, "true")
		if got := f.patchCount(); got != 1 {
			t.Fatalf("toggling raw diff refetched the patch: hits=%d want 1 (cached)", got)
		}

		// Closing and reopening the same view through "Read the design" instead of "View changes"
		// shows the cached content again with no extra fetch (one view, two entry points).
		p.Click(t, `[data-change-action="diff"]`)
		p.eq("view hidden after closing", `document.querySelector('[data-diff-slot]').hidden`, "true")
		p.Click(t, `[data-change-action="design"]`)
		p.WaitSelector(t, `[data-diff-viewer] [data-diff-file="internal/dispatch/scheduler.go"]`)
		if got := f.patchCount(); got != 1 {
			t.Fatalf("reopening via Read the design refetched the patch: hits=%d want 1 (cached)", got)
		}
	})

	// 2. Mobile 390px: diff viewer opens full-width without page overflow.
	t.Run("mobile", func(t *testing.T) {
		mp := openChangePage(t, f, 390, 844, true)
		mp.open("O4.KR2.W8", "")
		mp.Click(t, `[data-change-action="diff"]`)
		mp.WaitSelector(t, `[data-diff-viewer] [data-diff-file="internal/dispatch/scheduler.go"]`)
		mp.eq("mobile diff full width", `String(Math.round(document.querySelector('[data-diff-viewer]').getBoundingClientRect().width) >= 388)`, "true")
		mp.eq("long line scrolls inside the diff only", `(() => {
			const table = document.querySelector(".ip-diff-table");
			const panel = document.querySelector(".ip-body");
			table.scrollLeft = table.scrollWidth;
			const end = table.querySelectorAll(".ip-diff-add .ip-diff-code")[1];
			const right = table.getBoundingClientRect().right;
			const text = document.createRange();
			text.selectNodeContents(end);
			return String(table.scrollLeft > 0 && text.getBoundingClientRect().right <= right + 1
				&& table.firstElementChild.offsetWidth === table.scrollWidth
				&& right <= innerWidth && panel.scrollWidth <= panel.clientWidth
				&& document.documentElement.scrollWidth <= innerWidth);
		})()`, "true")
	})

	// 3. Viewer session: patch is withheld, buttons are hidden, summary remains readable, zero new patch hits.
	t.Run("viewer", func(t *testing.T) {
		hitsBeforeViewer := f.patchCount()
		f.set(func() { f.kind = "viewer" })
		vp := openChangePage(t, f, 1280, 900, false)
		vp.open("O4.KR2.W8", "")
		vp.eq("viewer sees changed summary", `document.querySelector('[data-change="changed"]').textContent`, "Added capability-based routing and design note.")
		vp.eq("viewer sees areas", `String(document.querySelectorAll('.ip-area-row').length)`, "2")
		vp.eq("viewer hides View changes", `String(Boolean(document.querySelector('[data-change-action="diff"]')))`, "false")
		vp.eq("viewer hides Read the design", `String(Boolean(document.querySelector('[data-change-action="design"]')))`, "false")
		if got := f.patchCount(); got != hitsBeforeViewer {
			t.Fatalf("viewer session fetched patch: before=%d after=%d", hitsBeforeViewer, got)
		}
	})
}
