package webui_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestSharedErrorStatesToastsAndFleetFold verifies:
//   - read failures in Work, Fleet, Activity (Feed and Decisions), Insights and the app shell all render
//     the shared .error-state[role="alert"] with danger border/background and one button.btn.btn-sm[data-action="retry"];
//   - a failed refresh in Insights raises a .toast.toast-danger (danger border, not blue) and toastTone refuses unknown tones;
//   - offline machines in Fleet use the shared .fold disclosure and unfold via reveal().
func TestSharedErrorStatesToastsAndFleetFold(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	var failBoard, failNow, failTeam, failAttention, failEff atomic.Bool
	var failNodesSection atomic.Bool

	board := markFirst(workBoard([]wObj{
		{title: "Core goals", krs: []wKR{
			{title: "Ship smoothly", items: []wItem{
				{state: domain.DossierDelivered, title: "Unified error state"},
			}},
		}},
	}))
	fillOverview(&board)

	eff := liveShapedEfficiency(newGovMockState().efficiency)
	fleetOK := fleetFixture(true)
	fleetOK.Nodes = domain.Measured([]domain.NodeStatus{
		{ID: nodeAID, Owner: "alice", Runtimes: []string{"claude"}, LastHeartbeat: domain.Measured(now.Add(-5*time.Second), now), Healthy: true},
		{ID: nodeBID, Owner: "bob", Runtimes: []string{"codex"}, LastHeartbeat: domain.Unavailable[time.Time]("no_heartbeat_recorded", now), Healthy: false},
	}, now)
	teamOK := feedView(feedLine("a", "landed", time.Minute, "O1.KR1.W1"))

	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/views/board":
				if failBoard.Load() {
					http.Error(w, "board boom", http.StatusServiceUnavailable)
					return
				}
			case "/api/v1/views/now":
				if failNow.Load() {
					http.Error(w, "fleet boom", http.StatusServiceUnavailable)
					return
				}
				v := fleetOK
				if failNodesSection.Load() {
					v.Nodes = domain.Unavailable[[]domain.NodeStatus]("nodes_offline", now)
				}
				writeTestJSON(w, http.StatusOK, v)
				return
			case "/api/v1/views/team":
				if failTeam.Load() {
					http.Error(w, "feed boom", http.StatusServiceUnavailable)
					return
				}
				writeTestJSON(w, http.StatusOK, teamOK)
				return
			case "/api/v1/views/attention":
				if failAttention.Load() {
					http.Error(w, "decisions boom", http.StatusServiceUnavailable)
					return
				}
				writeTestJSON(w, http.StatusOK, map[string]any{
					"contract_version": domain.ReadContractVersion,
					"as_of":            now.Format(time.RFC3339),
					"needs_you":        []any{},
					"l3_handling":      []any{},
				})
				return
			case "/api/v1/views/efficiency":
				if failEff.Load() {
					http.Error(w, "insights boom", http.StatusServiceUnavailable)
					return
				}
				writeTestJSON(w, http.StatusOK, eff)
				return
			}
			next.ServeHTTP(w, r)
		})
	}

	h := newWorkShellWith(t, board, false, wrap)
	page, cancel := workBrowser(t)
	defer cancel()

	// Helper: assert the visible error element matches the shared .error-state look and button.
	checkErrorState := func(where string) {
		t.Helper()
		page.WaitSelector(t, `#view-root .error-state[role="alert"] button.btn.btn-sm[data-action="retry"]`)
		got := page.EvalString(t, `(() => {
			const el = document.querySelector('#view-root .error-state[role="alert"]');
			if (!el) return "missing";
			const btn = el.querySelector('button.btn.btn-sm[data-action="retry"]');
			if (!btn) return "missing-btn";
			if (el.classList.contains('banner')) return "still-banner";
			const cs = getComputedStyle(el);
			const probe = document.createElement('div');
			probe.style.cssText = 'position:fixed;visibility:hidden;border-left:3px solid var(--danger);background:var(--danger-bg)';
			document.body.appendChild(probe);
			const pcs = getComputedStyle(probe);
			const ok = cs.borderLeftWidth === '3px' && cs.borderLeftColor === pcs.borderLeftColor && cs.backgroundColor === pcs.backgroundColor;
			probe.remove();
			return ok ? "ok" : "style:" + cs.borderLeftWidth + "|" + cs.borderLeftColor + "!=" + pcs.borderLeftColor + "|" + cs.backgroundColor + "!=" + pcs.backgroundColor;
		})()`)
		if got != "ok" {
			t.Errorf("%s: shared .error-state check = %q, want ok", where, got)
		}
	}

	// 1. Work read failure.
	failBoard.Store(true)
	page.Navigate(t, h.srv.URL+"/#/work")
	checkErrorState("work")
	failBoard.Store(false)

	// 2. Fleet page failure, then section failure, then healthy offline fold.
	failNow.Store(true)
	page.Navigate(t, h.srv.URL+"/#/fleet")
	checkErrorState("fleet-page")
	failNow.Store(false)

	failNodesSection.Store(true)
	page.Eval(t, `document.querySelector('#view-root .fleet-error button[data-action="retry"]').click()`)
	page.Wait(t, `!document.querySelector('#view-root .fleet-error') && Boolean(document.querySelector('[data-section="nodes"] .error-state'))`)
	checkErrorState("fleet-section")
	failNodesSection.Store(false)

	page.Eval(t, `document.querySelector('[data-section="nodes"] .error-state button[data-action="retry"]').click()`)
	page.WaitSelector(t, `[data-view="fleet"] details.fold.fleet-offline > summary`)
	foldCheck := page.EvalString(t, `(() => {
		const det = document.querySelector('[data-view="fleet"] details.fold.fleet-offline');
		if (!det) return "not-.fold";
		const body = det.querySelector(':scope > .fold-body.fleet-offline-body');
		if (!body) return "missing-fold-body";
		const sum = det.querySelector(':scope > summary');
		if (sum.getBoundingClientRect().height < 43.5) return "summary-short:" + Math.round(sum.getBoundingClientRect().height);
		return "ok";
	})()`)
	if foldCheck != "ok" {
		t.Errorf("fleet offline fold = %q, want ok", foldCheck)
	}

	// 3. Activity Feed failure.
	failTeam.Store(true)
	page.Navigate(t, h.srv.URL+"/#/activity")
	checkErrorState("activity-feed")
	failTeam.Store(false)

	// 4. Activity Decisions failure.
	failAttention.Store(true)
	page.Navigate(t, h.srv.URL+"/#/activity/decisions")
	checkErrorState("activity-decisions")
	failAttention.Store(false)

	// 5. Insights initial load failure, then recovery, then failed refresh -> danger toast (not blue!).
	failEff.Store(true)
	page.Navigate(t, h.srv.URL+"/#/insights/efficiency")
	checkErrorState("insights-initial")
	failEff.Store(false)

	page.Eval(t, `document.querySelector('#view-root .error-state button[data-action="retry"]').click()`)
	page.WaitSelector(t, `[data-view="efficiency"] .metric-table`)

	// Trigger a failed refresh while data is already shown (switch time window): must emit .toast.toast-danger with --danger border.
	failEff.Store(true)
	page.Eval(t, `document.querySelector('.insights-windows .ui-switch-item[aria-checked="false"]').click()`)
	page.WaitSelector(t, `#toast-stack .toast`)
	toastCheck := page.EvalString(t, `(() => {
		const toast = document.querySelector('#toast-stack .toast');
		if (!toast) return "missing";
		if (!toast.classList.contains('toast-danger')) return "wrong-class:" + toast.className;
		const cs = getComputedStyle(toast);
		const probe = document.createElement('div');
		probe.style.cssText = 'position:fixed;visibility:hidden;border-left:4px solid var(--danger)';
		document.body.appendChild(probe);
		const danger = getComputedStyle(probe).borderLeftColor;
		probe.remove();
		return cs.borderLeftColor === danger ? "ok" : "wrong-border:" + cs.borderLeftColor + "!=" + danger;
	})()`)
	if toastCheck != "ok" {
		t.Errorf("insights failed refresh toast = %q, want ok", toastCheck)
	}
	failEff.Store(false)

	// 6. toastTone refuses unknown tones (e.g. 'error', 'bogus').
	toneCheck := page.EvalString(t, `(async () => {
		const m = await import('/lib/components.js');
		if (typeof m.toastTone !== 'function') return 'missing-toastTone';
		for (const ok of ['info', 'ok', 'warn', 'danger']) {
			if (m.toastTone(ok) !== ok) return 'bad-valid:' + ok;
		}
		for (const bad of ['error', 'bogus', '']) {
			let threw = false;
			try { m.toastTone(bad); } catch (e) { threw = e instanceof RangeError; }
			if (!threw) return 'accepted-bad:' + bad;
		}
		return 'ok';
	})()`)
	if toneCheck != "ok" {
		t.Errorf("toastTone guard = %q, want ok", toneCheck)
	}

	// 7. App shell view-load failure (blocked lazy module import on a fresh document).
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, `.w-row`)
	page.Call(t, "Network.setBlockedURLs", map[string]any{"urls": []string{h.srv.URL + "/*"}}, nil)
	page.Eval(t, `document.querySelector('.nav-tab[data-view="activity"]').click()`)
	checkErrorState("app-shell")
	page.Call(t, "Network.setBlockedURLs", map[string]any{"urls": []string{}}, nil)
}

// TestPhoneTouchTargetsAt390 walks every page at 390px and fails if any visible interactive control
// is shorter than --tap (44px), except for the few explicitly named exceptions.
func TestPhoneTouchTargetsAt390(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	board := markFirst(workBoard([]wObj{
		{title: "Core goals", krs: []wKR{
			{title: "Ship smoothly", items: []wItem{
				{state: domain.DossierDelivered, needs: true, title: "Touch target polish"},
				{state: domain.DossierOpen, title: "Second item"},
			}},
		}},
	}))
	fillOverview(&board)
	cell := board.Lanes[0].KeyResults[0].Rows[0]
	dossierID := cell.DossierID
	patchHash := strings.Repeat("b", 64)
	bundleHash := strings.Repeat("c", 64)
	const files = `[{"path":"report.md","size":12}]`
	patchText := strings.Join([]string{
		"diff --git a/small.go b/small.go",
		"--- a/small.go",
		"+++ b/small.go",
		"@@ -1,2 +1,3 @@",
		" package small",
		"+// touched",
		" func main() {}",
	}, "\n")
	dossierPayload := map[string]any{
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"dossier": map[string]any{
			"id":    dossierID,
			"owner": "alice",
			"state": "delivered",
			"rev":   2,
			"intent": map[string]any{
				"rev":  1,
				"goal": "Keep touch targets at least 44 px on phones.\n\nCheck the item page.",
				"acceptance": []map[string]any{
					{"id": "c1", "kind": "probe", "spec": "go test ./..."},
				},
			},
			"delivery": map[string]any{
				"artifact_sha256": bundleHash,
				"intent_rev":      1,
			},
		},
		"present": map[string]any{
			"delivery_current": true,
			"run_ids":          []string{"run-1"},
			"verdict_ids":      []string{"v-1"},
		},
		"artifacts": []any{stageArtifact(bundleHash, "bundle", int64(len(files)))},
		"runs": []map[string]any{
			{
				"id": "run-1", "role": "worker", "model": "claude", "outcome": "succeeded",
				"ended_at": now.Add(-5 * time.Minute).Format(time.RFC3339),
			},
		},
		"verdicts": []map[string]any{
			{"id": "v-1", "provenance": "agent", "decision": "approve", "reason": "Looks good"},
		},
		"attempts": []map[string]any{
			{"run_ids": []string{"run-1"}, "intent_rev": 1, "verification": map[string]any{"result": "pass"}},
		},
		"evidence": map[string]any{"event_ids": []string{}},
		"change": map[string]any{
			"closeout":  map[string]any{"changed": "Keep touch targets at least 44 px on phones."},
			"patch_url": "/api/v1/artifacts/" + patchHash,
		},
	}

	fleetView := fleetFixture(true)
	fleetView.Nodes = domain.Measured([]domain.NodeStatus{
		{ID: nodeAID, Owner: "alice", Runtimes: []string{"claude"}, LastHeartbeat: domain.Measured(now.Add(-5*time.Second), now), Healthy: true},
		{ID: nodeBID, Owner: "bob", Runtimes: []string{"codex"}, LastHeartbeat: domain.Unavailable[time.Time]("no_heartbeat_recorded", now), Healthy: false},
	}, now)
	teamPayload := feedView(
		feedLine("a", "approve_landed", time.Minute, "O1.KR1.W1", "O1.KR1.W2", "O1.KR1.W3", "O1.KR1.W4"),
		feedLine("b", "landed", 5*time.Minute, "O1.KR1.W2"),
	)
	attentionPayload := map[string]any{
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"owner": []map[string]any{
			{
				"dossier_id": dossierID, "handle": cell.Handle,
				"title": "Touch target polish", "why": "confirm", "next": "approve",
				"since": now.Add(-15 * time.Minute).Format(time.RFC3339),
			},
		},
		"l3": []any{},
	}
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	// liveShapedEfficiency already includes unavailable readings (.reading-unavail-tag); add evidence so .evidence-link renders.
	eff.Primary[1].Evidence = domain.Evidence{EventIDs: []domain.ID{"evt-1"}}

	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/"):
				writeTestJSON(w, http.StatusOK, dossierPayload)
			case r.URL.Path == "/api/v1/artifacts/"+bundleHash:
				_, _ = w.Write([]byte(files))
			case r.URL.Path == "/api/v1/artifacts/"+patchHash:
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte(patchText))
			case r.URL.Path == "/api/v1/views/team":
				writeTestJSON(w, http.StatusOK, teamPayload)
			case r.URL.Path == "/api/v1/views/attention":
				writeTestJSON(w, http.StatusOK, attentionPayload)
			case r.URL.Path == "/api/v1/views/now":
				writeTestJSON(w, http.StatusOK, fleetView)
			case r.URL.Path == "/api/v1/views/efficiency":
				writeTestJSON(w, http.StatusOK, eff)
			case r.URL.Path == "/api/v1/views/evolution":
				writeTestJSON(w, http.StatusOK, mock.evolution)
			case r.URL.Path == "/api/v1/rules":
				writeTestJSON(w, http.StatusOK, map[string]any{"rules": []any{}})
			default:
				next.ServeHTTP(w, r)
			}
		})
	}

	h := newWorkShellWith(t, board, false, wrap)
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 390, 844, true)

	// Audit visible interactive controls on the current page.
	// Allowed exceptions (each named with why):
	//   - .meter-seg: 8px visual progress bar segment inside an objective header; each key result has its own full-size .kr-band below.
	//   - .rail-entry: compact 36px phone objective chip in the top horizontal bar so the first Work row fits in 390x844 (SPEC §14.2).
	//   - .plan-box-summary: compact one-line plan status fold above the phone objective chips for the same first-screen budget (SPEC §14.2).
	//   - .map-well[data-low="true"] details:not([open]) > summary: compact single-line closed-objective summary row in the phone goal map.
	//   - .map-items[data-state="running"] .map-item: dense running item chip inside an expanded phone map goal.
	//   - .note: inline dashed footnote cue inside dense cost-table cells (hover/tap popover, not a primary control).
	//   - .ip-ev[data-evidence]: compact inline evidence/record link in single-line probe and record rows.
	//   - .w-title: the enclosing Work row also opens the item.
	//   - .feed-handle: inline handle in a compact feed line, including one per item in a bulk entry.
	//   - Insights dossier links: inline references in metric samples, cost tables and failure lists.
	auditTouchTargets := func(label string, mustSee ...string) {
		t.Helper()
		script := fmt.Sprintf(`(() => {
			const mustSee = %q.split(',').filter(Boolean);
			const missing = mustSee.filter((sel) => !document.querySelector(sel));
			if (missing.length) return 'missing:' + missing.join(',');
			const allow = [
				'.meter-seg',
				'.rail-entry',
				'.plan-box-summary',
				'.map-well[data-low="true"] details:not([open]) > summary',
				'.map-items[data-state="running"] .map-item',
				'.note',
				'.ip-ev[data-evidence]',
				'.w-title',
				'.feed-handle',
				'.insights-body a[href^="#/dossier/"]',
				'.insights-body .cost-table a[href^="#/work/"]',
			];
			const bad = [];
			const controls = document.querySelectorAll('a[href], button, summary, input:not([type="hidden"]), select, textarea, [role="button"], [role="tab"]');
			for (const el of controls) {
				if (el.disabled || el.closest('[hidden], .hidden')) continue;
				const cs = getComputedStyle(el);
				if (cs.display === 'none' || cs.visibility === 'hidden') continue;
				const r = el.getBoundingClientRect();
				if (r.width === 0 || r.height === 0) continue;
				if (allow.some((sel) => el.matches(sel))) continue;
				if (r.height < 43.5) {
					const cls = (el.className && typeof el.className === 'string') ? '.' + el.className.trim().split(/\s+/).join('.') : '';
					bad.push(el.tagName.toLowerCase() + cls + '=' + Math.round(r.height) + 'px');
				}
			}
			return bad.join('; ');
		})()`, strings.Join(mustSee, ","))
		if got := page.EvalString(t, script); got != "" {
			t.Errorf("%s at 390px has controls below --tap (44px): %s", label, got)
		}
	}

	// 1. Work page.
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, `.w-row a.w-title`)
	auditTouchTargets("work")

	// Exercise both compact evidence layouts with the shared button.
	page.Eval(t, `(async () => {
		const { el, renderEvidenceButton } = await import('/lib/components.js');
		const sample = el('div', { id: 'evidence-sample' });
		for (const cls of ['meta-line', 'steer-line']) {
			sample.append(el('div', { class: cls }, renderEvidenceButton({event_ids: ['evt-1']}, {})));
		}
		document.body.append(sample);
	})()`)
	auditTouchTargets("compact evidence", ".meta-line .btn-evidence", ".steer-line .btn-evidence")
	page.Eval(t, `document.querySelector('#evidence-sample').remove()`)

	// 2. Item detail panel + View changes diff.
	page.Eval(t, fmt.Sprintf(`location.hash = "#/work/%s"`, cell.Handle))
	page.WaitSelector(t, `.item-panel .ip-change-btn`)
	page.Eval(t, `document.querySelector('.item-panel .ip-change-btn[data-change-action="diff"]').click()`)
	page.WaitSelector(t, `.item-panel .ip-diff-file-head`)
	page.WaitSelector(t, `.ip-file-dl`)
	auditTouchTargets("item-detail-diff", ".ip-change-btn", ".ip-diff-file-head", ".ip-ctx-link", ".ip-goal-toggle", ".ip-file-path", ".ip-file-dl")

	// 3. Activity Feed.
	page.Navigate(t, h.srv.URL+"/#/activity")
	page.WaitSelector(t, `.feed-entry .feed-more`)
	auditTouchTargets("activity-feed", ".feed-filter-btn", ".feed-more", "a.ui-switch-item")

	// 4. Activity Decisions.
	page.Navigate(t, h.srv.URL+"/#/activity/decisions")
	page.WaitSelector(t, `.queue-handle`)
	auditTouchTargets("activity-decisions", ".queue-handle")

	// 5. Fleet.
	page.Navigate(t, h.srv.URL+"/#/fleet")
	page.WaitSelector(t, `.fleet-offline > summary`)
	auditTouchTargets("fleet", ".fleet-offline > summary")

	// 6. Insights Efficiency.
	page.Navigate(t, h.srv.URL+"/#/insights/efficiency")
	page.WaitSelector(t, `[data-view="efficiency"] .metric-table`)
	auditTouchTargets("insights-efficiency", ".reading-unavail-tag", ".evidence-link")

	// 7. Insights Evolution.
	page.Eval(t, `location.hash = "#/insights/evolution"`)
	page.WaitSelector(t, `[data-view="evolution"]`)
	auditTouchTargets("insights-evolution")
}
