package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// railFixture serves a fixed board/view pair for the pipeline rail, context-line and stepping tests. board and
// view are supplied whole so each test can shape exactly the Objective/KR/pipeline/attempts/verdicts it needs
// to exercise.
type railFixture struct {
	board map[string]any
	view  func(id string) map[string]any
}

func (f *railFixture) start(t *testing.T) *httptest.Server {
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
		writeTestJSON(w, 200, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, f.board) })
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 200, f.view(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")))
	})
	mux.HandleFunc("/api/v1/actions/", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"found": false}) })
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func openRailPage(t *testing.T, srv *httptest.Server, hash string, width, height int, mobile bool) *detailPage {
	t.Helper()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": mobile}, nil)
	b.Navigate(t, srv.URL+"/h.html"+hash)
	b.Wait(t, `window.__detail && window.__act`)
	return &detailPage{Page: b, t: t, url: srv.URL}
}

// simpleItemView is a minimal dossier view: enough shape for the panel to paint without erroring, nothing more.
func simpleItemView(id, state string) map[string]any {
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "x", "state": state, "waiting_on": "human", "rev": 1,
			"intent": map[string]any{"goal": "Do the thing.", "acceptance": []any{}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{}, "attempts": []any{}, "runs": []any{},
		"artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{},
		"side_effects": []any{}, "decisions": []any{}, "findings": []any{},
		"cost": map[string]any{"value": 0.0}, "evidence": map[string]any{"event_ids": []string{}, "artifact_hashes": []string{}}}
}

// TestItemDetailNamesObjectiveAndKeyResult: the panel head names the Objective and KR in the board's own
// titles, each inside a link, and the old `>` breadcrumb is gone.
func TestItemDetailNamesObjectiveAndKeyResult(t *testing.T) {
	t.Parallel()
	rows := []any{cellOf("d-ctx1", "O9.KR5.W1", "Some item", "delivered", "confirm", "waiting_human", true,
		step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0))}
	board := map[string]any{"contract_version": 1, "lanes": []any{map[string]any{
		"objective": map[string]any{"id": "o9", "handle": "O9", "title": "Portal redesign"},
		"key_results": []any{map[string]any{
			"progress": map[string]any{"key_result": map[string]any{"id": "kr5", "handle": "O9.KR5", "title": "Board renders every item"}},
			"rows":     rows,
		}},
	}}}
	f := &railFixture{board: board, view: func(id string) map[string]any { return simpleItemView(id, "delivered") }}
	srv := f.start(t)
	p := openRailPage(t, srv, "#/work", 1280, 900, false)
	p.open("O9.KR5.W1", "")

	p.eq("objective context is a link naming the Objective's title", `(() => { const a = document.querySelector('[data-ctx="o"]'); return a.tagName + "|" + a.textContent.includes("Portal redesign"); })()`, "A|true")
	p.eq("KR context is a link naming the KR's title", `(() => { const a = document.querySelector('[data-ctx="kr"]'); return a.tagName + "|" + a.textContent.includes("Board renders every item"); })()`, "A|true")
	p.eq("the breadcrumb separator is gone", `String(!!document.querySelector(".ip-crumb") || /[^-]>[^=]/.test(document.querySelector("[data-item-head]").innerText))`, "false")
}

// TestItemDetailHeadShowsObjectiveAndKRTitlesOnLiveShapedData guards against the live board shape (handles like
// O5/O5.KR1, long titles): the two context lines still name the Objective and KR, not a raw breadcrumb such as
// "05 > KR1 > W21".
func TestItemDetailHeadShowsObjectiveAndKRTitlesOnLiveShapedData(t *testing.T) {
	t.Parallel()
	rows := []any{cellOf("d-live1", "O5.KR1.W21", "Detail panel: pipeline rail, context, stepping", "delivered", "confirm", "waiting_human", true,
		step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0))}
	board := map[string]any{"contract_version": 1, "lanes": []any{map[string]any{
		"objective": map[string]any{"id": "o5", "handle": "O5", "title": "The portal reads as a polished product, not a dashboard of raw state"},
		"key_results": []any{map[string]any{
			"progress": map[string]any{"key_result": map[string]any{"id": "kr1", "handle": "O5.KR1", "title": "The Board shows every work item's current stage without a click"}},
			"rows":     rows,
		}},
	}}}
	f := &railFixture{board: board, view: func(id string) map[string]any { return simpleItemView(id, "delivered") }}
	srv := f.start(t)
	p := openRailPage(t, srv, "#/work", 1280, 900, false)
	p.open("O5.KR1.W21", "")

	p.eq("objective context names the Objective's title", `(() => { const a = document.querySelector('[data-ctx="o"]'); return a.tagName + "|" + a.textContent.includes("The portal reads as a polished product"); })()`, "A|true")
	p.eq("KR context names the KR's title", `(() => { const a = document.querySelector('[data-ctx="kr"]'); return a.tagName + "|" + a.textContent.includes("The Board shows every work item's current stage"); })()`, "A|true")
	p.eq("no raw breadcrumb like 05 > KR1 > W21", `String(/\d+\s*>\s*KR\d+\s*>\s*W\d+/.test(document.querySelector("[data-item-head]").innerText))`, "false")
}

// TestItemDetailStepsWithinKeyResultWithoutClosing: prev/next, `j`/`k`, and a phone header swipe step through
// the KR's rows (cancelled skipped) without closing the panel or pushing history.
func TestItemDetailStepsWithinKeyResultWithoutClosing(t *testing.T) {
	t.Parallel()
	rows := []any{
		cellOf("d-s0", "O2.KR1.W0", "Cancelled filler", "cancelled", "work", "pending", false,
			step("work", "pending", 0), step("verify", "pending", 0), step("review", "pending", 0), step("audit", "pending", 0), step("merge", "pending", 0), step("confirm", "pending", 0)),
		cellOf("d-s1", "O2.KR1.W1", "First item", "confirmed", "confirm", "passed", false,
			step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "passed", 1)),
		cellOf("d-s2", "O2.KR1.W2", "Second item", "delivered", "confirm", "waiting_human", true,
			step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0)),
		cellOf("d-s3", "O2.KR1.W3", "Third item", "delivered", "confirm", "waiting_human", true,
			step("work", "passed", 1), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0)),
	}
	board := map[string]any{"contract_version": 1, "lanes": []any{map[string]any{
		"objective":   map[string]any{"id": "o2", "handle": "O2", "title": "Stepping objective"},
		"key_results": []any{map[string]any{"progress": map[string]any{"key_result": map[string]any{"id": "kr1", "handle": "O2.KR1", "title": "Stepping KR"}}, "rows": rows}},
	}}}
	f := &railFixture{board: board, view: func(id string) map[string]any { return simpleItemView(id, "delivered") }}
	srv := f.start(t)
	p := openRailPage(t, srv, "#/work", 1280, 900, false)
	p.open("O2.KR1.W2", "")

	p.eq("position reads 2 of 3 (the cancelled row does not count)", `String(document.querySelector("[data-pos]").textContent.includes("2 of 3"))`, "true")

	p.Eval(t, `window.__node = document.querySelector(".item-panel"); window.__h = history.length`)
	p.Click(t, `[data-step="next"]`)
	p.Wait(t, `document.querySelector("[data-item-title]").textContent.includes("Third item")`)
	p.eq("next: same panel node", `String(window.__node === document.querySelector(".item-panel"))`, "true")
	p.eq("next: history.length unchanged", `String(history.length - window.__h)`, "0")
	p.eq("next: hash replaced to the third item", `String(location.hash.includes("O2.KR1.W3"))`, "true")
	p.eq("next is disabled on the last item", `document.querySelector('[data-step="next"]').disabled`, "true")

	p.open("O2.KR1.W2", "")
	p.Eval(t, `window.__node2 = document.querySelector(".item-panel"); window.__h2 = history.length`)
	p.Eval(t, `document.dispatchEvent(new KeyboardEvent("keydown", { key: "j", bubbles: true }))`)
	p.Wait(t, `document.querySelector("[data-item-title]").textContent.includes("Third item")`)
	p.eq("j: same panel node", `String(window.__node2 === document.querySelector(".item-panel"))`, "true")
	p.eq("j: history.length unchanged", `String(history.length - window.__h2)`, "0")

	// Phone: a 120px leftward drag on the sheet header steps to the next item (section 3.5).
	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 700, "deviceScaleFactor": 1, "mobile": true}, nil)
	p.Call(t, "Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true, "maxTouchPoints": 1}, nil)
	p.Navigate(t, p.url+"/h.html#/work")
	p.Wait(t, `window.__detail`)
	p.open("O2.KR1.W2", "")
	touch := func(kind string, x, ts float64) {
		pts := []map[string]any{{"x": x, "y": 22}}
		if kind == "touchEnd" {
			pts = []map[string]any{}
		}
		p.Call(t, "Input.dispatchTouchEvent", map[string]any{"type": kind, "touchPoints": pts, "timestamp": ts}, nil)
	}
	ts := float64(time.Now().UnixNano()) / 1e9
	touch("touchStart", 300, ts)
	for i := 1; i <= 8; i++ {
		ts += 0.020
		touch("touchMove", 300-120*float64(i)/8, ts)
	}
	touch("touchEnd", 0, ts)
	p.Wait(t, `document.querySelector("[data-item-title]").textContent.includes("Third item")`)
}

// TestItemDetailStageRailDurationsAndTimedVerdicts: the rail joins the six glyphs, stage heads never truncate,
// a stage with a bound run shows a duration, Confirm lists verdicts newest first each with a time, and a second
// work attempt folds under Work, closed by default.
func TestItemDetailStageRailDurationsAndTimedVerdicts(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	workStep := map[string]any{"stage": "work", "status": "passed", "attempts": 2, "run_id": "run-w1", "working_seconds": 65, "ended_at": "2026-12-16T10:01:05Z",
		"worker": map[string]any{"node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "runtime": "claude", "role": "worker",
			"model": "claude-opus-5-5-extended-thinking-maximum-quality-review-variant"}}
	verify := step("verify", "passed", 1)
	verify["working_seconds"], verify["waiting_seconds"] = 0, 1
	rows := []any{cellOf("d-rail1", "O3.KR2.W1", "Rail item", "delivered", "confirm", "waiting_human", true,
		workStep, verify, step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0))}
	board := map[string]any{"contract_version": 1, "lanes": []any{map[string]any{
		"objective":   map[string]any{"id": "o3", "handle": "O3", "title": "Rail objective"},
		"key_results": []any{map[string]any{"progress": map[string]any{"key_result": map[string]any{"id": "kr2", "handle": "O3.KR2", "title": "Rail KR"}}, "rows": rows}},
	}}}
	view := func(id string) map[string]any {
		return map[string]any{"contract_version": 1, "as_of": now.Format(time.RFC3339),
			"dossier": map[string]any{"id": id, "handle": "O3.KR2.W1", "state": "delivered", "waiting_on": "human", "rev": 3,
				"intent": map[string]any{"goal": "Deliver the rail.", "acceptance": []any{}}},
			"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
			"intent_history": []any{},
			"attempts": []any{
				map[string]any{"attempt_no": 1, "intent_rev": 1, "run_ids": []string{"run-w0"}, "verification": map[string]any{"result": "fail"}},
				map[string]any{"attempt_no": 2, "intent_rev": 1, "run_ids": []string{"run-w1"}, "verification": map[string]any{"result": "pass"}},
			},
			"runs": []any{map[string]any{"id": "run-w1", "role": "worker", "model": "claude-opus-5-5-extended-thinking-maximum-quality-review-variant",
				"node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ", "outcome": "succeeded", "queued_at": "2026-12-16T10:00:00Z", "ended_at": "2026-12-16T10:01:05Z"}},
			"artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{},
			"verdicts": []any{
				map[string]any{"id": "v1", "decision": "reject", "provenance": "human", "principal": map[string]any{"id": "alice", "kind": "human"}, "reason": "not yet", "created_at": now.Add(-65 * time.Minute).Format(time.RFC3339)},
				map[string]any{"id": "v2", "decision": "approve", "provenance": "human", "principal": map[string]any{"id": "alice", "kind": "human"}, "reason": "now good", "created_at": now.Add(-5 * time.Minute).Format(time.RFC3339)},
			},
			"asks": []any{}, "conflicts": []any{}, "side_effects": []any{}, "decisions": []any{}, "findings": []any{},
			"cost": map[string]any{"value": 0.0}, "evidence": map[string]any{"event_ids": []string{}, "artifact_hashes": []string{}}}
	}
	f := &railFixture{board: board, view: view}
	srv := f.start(t)
	p := openRailPage(t, srv, "#/work", 1280, 900, false)
	p.open("O3.KR2.W1", "")

	p.eq("one rail element spans the first to the last glyph", `(() => {
	  const rails = document.querySelectorAll(".ip-rail"), glyphs = [...document.querySelectorAll(".ip-glyph")];
	  if (rails.length !== 1) return "count:" + rails.length;
	  const rail = rails[0].getBoundingClientRect(), first = glyphs[0].getBoundingClientRect(), last = glyphs[glyphs.length - 1].getBoundingClientRect();
	  return String(rail.top <= first.top + 2 && rail.bottom >= last.bottom - 2);
	})()`, "true")
	p.eq("no stage head truncates its summary", `String([...document.querySelectorAll(".ip-stage-head")].every((h) => h.scrollWidth <= h.clientWidth + 1))`, "true")
	p.eq("the bound stage shows a duration", `document.querySelector('[data-stage="work"] .ip-dur').textContent`, "working 1m 5s")
	p.eq("confirm lists approve before reject", `[...document.querySelectorAll('[data-stage="confirm"] .ip-verdict')].map((r) => r.dataset.decision).join()`, "approve,reject")
	p.eq("both verdict lines carry a time", `String([...document.querySelectorAll('[data-stage="confirm"] .ip-verdict')].every((r) => /\d+[smhd] ago/.test(r.textContent)))`, "true")
	p.eq("two work attempts fold to one earlier attempt, closed by default", `(() => {
	  const d = document.querySelector('[data-stage="work"] details');
	  return d ? (d.open ? "open" : "closed") + "|" + d.querySelector("summary").textContent : "missing";
	})()`, "closed|1 earlier attempt")

	p.Eval(t, `localStorage.setItem("teuet.lang", "zh")`)
	p.Navigate(t, srv.URL+"/h.html#/work")
	p.Wait(t, `window.__detail && window.__act`)
	p.open("O3.KR2.W1", "")
	p.eq("Chinese durations", `document.querySelector('[data-stage="verify"] .ip-dur').textContent`, "工作 0 秒 · 等待 1 秒")
	p.eq("Chinese outcome", `document.querySelector('[data-stage="work"] .ip-row .pill').textContent`, "成功")
	p.eq("Chinese attempt", `document.querySelector('[data-stage="work"] .ip-attempt').textContent.includes("版本 1")`, "true")
}
