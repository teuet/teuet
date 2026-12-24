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

// attemptsFixture serves a Work board with one item and a dossier view carrying four attempts —
// the first two folded from dossiers that were folded into it (SPEC §2.6) — to exercise the
// detail panel's Attempts section (SPEC §14.1): every attempt, folded ones included, collapsed
// to the latest three with the rest one tap away.
type attemptsFixture struct{}

func (f *attemptsFixture) board() map[string]any {
	rows := []any{cellOf("d-a1", "O6.KR1.W4", "Item with folded retries", "delivered", "work", "passed", false,
		step("work", "passed", 4), step("verify", "passed", 1), step("review", "passed", 1), step("audit", "passed", 1), step("merge", "passed", 1), step("confirm", "waiting_human", 0))}
	return map[string]any{"contract_version": 1, "lanes": []any{map[string]any{"objective": map[string]any{"id": "o6", "title": "O6"}, "key_results": []any{map[string]any{"rows": rows}}}}}
}

func (f *attemptsFixture) view(id string) map[string]any {
	attempt := func(n int, foldedFrom, runID string) map[string]any {
		a := map[string]any{"attempt_no": n, "intent_rev": 1, "run_ids": []string{runID},
			"verification": map[string]any{"result": "fail", "evidence_refs": []string{}}}
		if foldedFrom != "" {
			a["folded_from"] = foldedFrom
		}
		return a
	}
	runs := []any{}
	for i, rid := range []string{"run-1", "run-2", "run-3", "run-4"} {
		start := time.Now().Add(-time.Duration(4-i) * time.Hour).UTC()
		runs = append(runs, map[string]any{"id": rid, "role": "worker", "model": "sonnet", "node_id": "id-NODEXXXXXXXXXXXXXXXX4PMQ",
			"outcome": "failed", "queued_at": start.Format(time.RFC3339), "ended_at": start.Add(10 * time.Minute).Format(time.RFC3339)})
	}
	attempts := []any{
		attempt(1, "O6.KR3.W1", "run-1"),
		attempt(2, "O6.KR3.W2", "run-2"),
		attempt(3, "", "run-3"),
		attempt(4, "", "run-4"),
	}
	return map[string]any{"contract_version": 1, "as_of": time.Now().UTC().Format(time.RFC3339),
		"dossier": map[string]any{"id": id, "handle": "O6.KR1.W4", "state": "delivered", "waiting_on": "human", "rev": 5,
			"intent": map[string]any{"goal": "Deliver despite retries.", "acceptance": []any{}}},
		"risk":           map[string]any{"class": "code_config", "why": "recorded by L0", "requires": "probe"},
		"intent_history": []any{}, "attempts": attempts, "runs": runs,
		"artifacts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{}, "asks": []any{}, "conflicts": []any{},
		"side_effects": []any{}, "decisions": []any{}, "findings": []any{},
		"cost": map[string]any{"value": 0.0}, "evidence": map[string]any{"event_ids": []string{}, "artifact_hashes": []string{}}}
}

func (f *attemptsFixture) start(t *testing.T) *httptest.Server {
	return startAttemptsServer(t, f.board, f.view)
}

func startAttemptsServer(t *testing.T, board func() map[string]any, view func(string) map[string]any) *httptest.Server {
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
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, board()) })
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 200, view(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")))
	})
	mux.HandleFunc("/api/v1/actions/", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, 200, map[string]any{"found": false}) })
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestDetailShowsAttemptsIncludingFolded(t *testing.T) {
	t.Parallel()
	f := &attemptsFixture{}
	srv := f.start(t)
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
	b.Navigate(t, srv.URL+"/h.html#/work/O6.KR1.W4?stage=work")
	b.Wait(t, `document.querySelector('[data-section="attempts"] .ip-label')`)

	// Collapsed to the latest 3 (attempts 2, 3, 4); attempt 1, folded from the earlier dossier, sits one tap away.
	if got := b.EvalString(t, `[...document.querySelectorAll('[data-section="attempts"] > .ip-attempt')].map((r) => r.dataset.attempt).join()`); got != "2,3,4" {
		t.Errorf("visible attempts = %q, want %q", got, "2,3,4")
	}
	if got := b.EvalString(t, `String(!!document.querySelector('[data-section="attempts"] details'))`); got != "true" {
		t.Fatal("earlier attempts should sit behind a details disclosure")
	}
	earlier := b.EvalString(t, `document.querySelector('[data-section="attempts"] details').textContent`)
	if !strings.Contains(earlier, "folded from O6.KR3.W1") {
		t.Errorf("earlier attempts block = %q, want it to name the folded dossier O6.KR3.W1", earlier)
	}
	if got := b.EvalString(t, `document.querySelector('[data-section="attempts"] details [data-attempt="1"]').textContent`); !strings.Contains(got, "Attempt 1") {
		t.Errorf("attempt 1 label = %q", got)
	}

	// Each visible attempt row names its worker/model, its outcome, and its intent revision.
	row2 := b.EvalString(t, `document.querySelector('[data-section="attempts"] [data-attempt="2"]').textContent`)
	if !strings.Contains(row2, "sonnet") || !strings.Contains(row2, "fail") || !strings.Contains(row2, "rev 1") {
		t.Errorf("attempt 2 row = %q, want worker, outcome, and intent revision", row2)
	}
}

// TestBuildKeepsOwnEarlierAttempt: beside two folded attempts, Build counts and lists the item's own two.
func TestBuildKeepsOwnEarlierAttempt(t *testing.T) {
	t.Parallel()
	f := &attemptsFixture{}
	srv := startAttemptsServer(t, f.board, func(id string) map[string]any {
		v := f.view(id)
		runs := v["runs"].([]any)
		v["runs"], v["folded_runs"] = runs[2:], runs[:2]
		return v
	})
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Navigate(t, srv.URL+"/h.html#/work/O6.KR1.W4?stage=work")
	b.Wait(t, `document.querySelector('[data-stage="work"] .ip-stage-body details')`)
	head := b.EvalString(t, `document.querySelector('[data-stage="work"] .ip-meta').textContent`)
	if !strings.Contains(head, "×2") || !strings.Contains(head, "2 runs") {
		t.Errorf("Build head = %q, want the item's own 2 runs", head)
	}
	if got := b.EvalString(t, `document.querySelector('[data-stage="work"] .ip-stage-body').textContent`); !strings.Contains(got, "1 earlier attempt") {
		t.Errorf("Build body = %q, want the item's own earlier attempt", got)
	}
	if got := b.EvalString(t, `String(document.querySelectorAll('[data-section="attempts"] [data-attempt]').length)`); got != "4" {
		t.Errorf("rows in Attempts = %s, want all 4", got)
	}
}

type foldedOnlyFixture struct{ attemptsFixture }

func (f *foldedOnlyFixture) board() map[string]any {
	rows := []any{cellOf("d-a1", "O6.KR1.W4", "Item with folded retries only", "open", "work", "pending", false,
		map[string]any{"stage": "work", "status": "pending", "attempts": 2}, step("verify", "pending", 0), step("review", "pending", 0), step("audit", "pending", 0), step("merge", "pending", 0), step("confirm", "pending", 0))}
	return map[string]any{"contract_version": 1, "lanes": []any{map[string]any{"objective": map[string]any{"id": "o6", "title": "O6"}, "key_results": []any{map[string]any{"rows": rows}}}}}
}

func (f *foldedOnlyFixture) view(id string) map[string]any {
	v := f.attemptsFixture.view(id)
	allRuns := v["runs"].([]any)
	v["runs"] = []any{}
	v["folded_runs"] = allRuns[:2]
	allAttempts := v["attempts"].([]any)
	v["attempts"] = allAttempts[:2]
	d := v["dossier"].(map[string]any)
	d["state"] = "open"
	d["waiting_on"] = ""
	return v
}

func (f *foldedOnlyFixture) start(t *testing.T) *httptest.Server {
	return startAttemptsServer(t, f.board, f.view)
}

func TestDetailFoldedRunsStayOutOfBuild(t *testing.T) {
	t.Parallel()
	f := &foldedOnlyFixture{}
	srv := f.start(t)
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
	b.Navigate(t, srv.URL+"/h.html#/work/O6.KR1.W4?stage=work")
	b.Wait(t, `document.querySelector('[data-section="attempts"] [data-attempt="2"]')`)

	for _, n := range []string{"1", "2"} {
		row := b.EvalString(t, `document.querySelector('[data-section="attempts"] [data-attempt="`+n+`"]').textContent`)
		if !strings.Contains(row, "sonnet") || !strings.Contains(row, "ago") {
			t.Errorf("attempt %s row = %q, want model and time", n, row)
		}
	}
	build := b.EvalString(t, `document.querySelector('[data-stage="work"]').textContent`)
	if strings.Contains(build, "sonnet") || strings.Contains(build, "ago") || strings.Contains(build, "×2") {
		t.Errorf("Build stage = %q, must show neither model, time nor count from folded runs", build)
	}
}
