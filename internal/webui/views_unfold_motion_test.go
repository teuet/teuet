package webui_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestUnfoldMotionOutsideWork verifies that unfolding parts outside Work (item detail stages, long goal,
// earlier rounds/attempts, history, diff slot and files including large fade-only diffs and raw/formatted
// toggle, action-bar menu and inline reason field, action-sheet details, Decisions reason field, Activity
// expanded bulk entry, Fleet offline machines, Efficiency unavailable details, top-bar account menu, and
// smooth/instant keyboard row scrolling) animate softly below 250ms, reverse cleanly on a quick second click,
// never delay actions, and finish immediately under prefers-reduced-motion.
func TestUnfoldMotionOutsideWork(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	// Build a board with one delivered item so action-bar has approve/reject + more menu.
	board := markFirst(workBoard([]wObj{
		{title: "Core goals", krs: []wKR{
			{title: "Ship smoothly", items: []wItem{
				{state: domain.DossierDelivered, needs: true, title: "Polish unfolding motion"},
				{state: domain.DossierOpen, title: "Second item"},
				{state: domain.DossierOpen, title: "Third item"},
			}},
		}},
	}))
	fillOverview(&board)
	cell := board.Lanes[0].KeyResults[0].Rows[0]
	dossierID := cell.DossierID
	handle := cell.Handle

	// Build a unified diff with: a small code file, an added markdown file, and a large 160-line file (> LARGE_FILE_LINES=100).
	var bigLines strings.Builder
	bigLines.WriteString("diff --git a/big.go b/big.go\n--- a/big.go\n+++ b/big.go\n@@ -1,2 +1,162 @@\n package big\n")
	for i := range 160 {
		fmt.Fprintf(&bigLines, "+var line%d = %d\n", i, i)
	}
	patchText := strings.Join([]string{
		"diff --git a/small.go b/small.go",
		"--- a/small.go",
		"+++ b/small.go",
		"@@ -1,2 +1,4 @@",
		" package small",
		"+// added line 1",
		"+// added line 2",
		" func main() {}",
		"diff --git a/docs/plan.md b/docs/plan.md",
		"--- /dev/null",
		"+++ b/docs/plan.md",
		"@@ -0,0 +1,4 @@",
		"+# Plan",
		"+",
		"+Smooth unfolding everywhere.",
		"+- One helper in `lib/motion.js`.",
		bigLines.String(),
	}, "\n")

	longGoal := "First paragraph describing the item goal in plain words.\n\nSecond paragraph with more details about the requirements and edge cases.\n\nThird paragraph explaining acceptance."
	patchHash := strings.Repeat("a", 64)
	dossierPayload := map[string]any{
		"allowed_actions":  deliveryActions,
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"dossier": map[string]any{
			"id":    dossierID,
			"owner": "alice",
			"state": "delivered",
			"rev":   3,
			"intent": map[string]any{
				"rev":  1,
				"goal": longGoal,
				"acceptance": []map[string]any{
					{"id": "c1", "kind": "probe", "spec": "go test ./..."},
				},
			},
			"delivery": map[string]any{
				"artifact_sha256": patchHash,
				"intent_rev":      1,
			},
		},
		"present": map[string]any{
			"delivery_current": true,
			"run_ids":          []string{"run-cur"},
			"verdict_ids":      []string{"v-cur"},
		},
		"runs": []map[string]any{
			{"id": "run-old", "role": "worker", "model": "claude", "outcome": "failed", "ended_at": now.Add(-2 * time.Hour).Format(time.RFC3339)},
			{"id": "run-cur", "role": "worker", "model": "claude", "outcome": "succeeded", "ended_at": now.Add(-10 * time.Minute).Format(time.RFC3339)},
		},
		"verdicts": []map[string]any{
			{"id": "v-old", "provenance": "agent", "decision": "reject", "reason": "Earlier round issue"},
			{"id": "v-cur", "provenance": "agent", "decision": "approve", "reason": "Looks good"},
		},
		"attempts": []map[string]any{
			{"run_ids": []string{"run-old"}, "intent_rev": 1, "failure_class": "verify_failed"},
			{"run_ids": []string{"run-old"}, "intent_rev": 1, "failure_class": "verify_failed"},
			{"run_ids": []string{"run-old"}, "intent_rev": 1, "failure_class": "verify_failed"},
			{"run_ids": []string{"run-cur"}, "intent_rev": 1, "verification": map[string]any{"result": "pass"}},
		},
		"evidence": map[string]any{"event_ids": []string{"ev-1", "ev-2"}},
		"change": map[string]any{
			"closeout":     map[string]any{"changed": "Softened unfolding outside Work."},
			"docs_changed": []string{"docs/plan.md"},
			"patch_url":    "/api/v1/artifacts/" + patchHash,
		},
		"risk": map[string]any{"class": "irreversible", "why": "test"},
	}

	auditPayload := []map[string]any{
		{"event_id": "ev-1", "kind": "dossier.created", "at": now.Add(-3 * time.Hour).Format(time.RFC3339), "actor": map[string]any{"id": "alice", "kind": "human"}},
		{"event_id": "ev-2", "kind": "dossier.delivered", "at": now.Add(-10 * time.Minute).Format(time.RFC3339), "actor": map[string]any{"id": "worker-1", "kind": "worker"}},
	}

	teamPayload := map[string]any{
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"decisions": map[string]any{
			"total": 1,
			"items": []map[string]any{
				{
					"id": "bulk-1", "kind": "landed", "at": now.Add(-5 * time.Minute).Format(time.RFC3339), "actor": "bob", "total": 5,
					"items": []map[string]any{
						{"handle": "O1.KR1.W1", "title": "First item"},
						{"handle": "O1.KR1.W2", "title": "Second item"},
						{"handle": "O1.KR1.W3", "title": "Third item"},
						{"handle": "O1.KR1.W4", "title": "Fourth item"},
						{"handle": "O1.KR1.W5", "title": "Fifth item"},
					},
				},
			},
		},
		"steers":           map[string]any{"items": []any{}},
		"relayed_verdicts": map[string]any{"items": []any{}},
	}

	attentionPayload := map[string]any{
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"owner": []map[string]any{
			{
				"dossier_id": dossierID,
				"handle":     handle,
				"title":      "Polish unfolding motion",
				"why":        "confirm",
				"next":       "approve",
				"since":      now.Add(-15 * time.Minute).Format(time.RFC3339),
			},
		},
		"l3": []any{},
	}

	nowPayload := map[string]any{
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"nodes": map[string]any{
			"basis": "measured",
			"value": []map[string]any{
				{"id": "id-online-1", "owner": "alice", "healthy": true, "last_heartbeat": map[string]any{"value": now.Add(-5 * time.Second).Format(time.RFC3339)}},
				{"id": "id-offline-1", "owner": "bob", "healthy": false, "last_heartbeat": map[string]any{"value": now.Add(-48 * time.Hour).Format(time.RFC3339)}},
			},
		},
		"pools": map[string]any{"basis": "measured", "value": []any{}},
		"active_runs": map[string]any{
			"basis": "measured",
			"value": []map[string]any{
				{
					"id":         "run-cur",
					"node_id":    "id-online-1",
					"dossier_id": dossierID,
					"handle":     handle,
					"title":      "Polish unfolding motion",
					"role":       "worker",
					"stage":      "implement",
					"leased_at":  now.Add(-2 * time.Minute).Format(time.RFC3339),
				},
			},
		},
		"repositories": map[string]any{"basis": "measured", "value": []any{}},
	}

	efficiencyPayload := map[string]any{
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"window":           map[string]any{"from": now.Add(-28 * 24 * time.Hour).Format(time.RFC3339), "to": now.Format(time.RFC3339)},
		"primary": []map[string]any{
			{"name": "linkage_rate", "category": "primary", "sample_size": 0, "reading": map[string]any{"unavailable": "no_window_observations"}},
		},
		"diagnostic": []any{},
		"weight":     []any{},
	}

	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/"):
				writeTestJSON(w, http.StatusOK, dossierPayload)
			case r.URL.Path == "/api/v1/audit":
				writeTestJSON(w, http.StatusOK, auditPayload)
			case r.URL.Path == "/api/v1/artifacts/"+patchHash:
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte(patchText))
			case r.URL.Path == "/api/v1/views/team":
				writeTestJSON(w, http.StatusOK, teamPayload)
			case r.URL.Path == "/api/v1/views/attention":
				writeTestJSON(w, http.StatusOK, attentionPayload)
			case r.URL.Path == "/api/v1/views/now":
				writeTestJSON(w, http.StatusOK, nowPayload)
			case r.URL.Path == "/api/v1/views/efficiency":
				writeTestJSON(w, http.StatusOK, efficiencyPayload)
			case r.URL.Path == "/api/v1/views/goals":
				writeTestJSON(w, http.StatusOK, map[string]any{"contract_version": domain.ReadContractVersion, "as_of": now.Format(time.RFC3339), "dag": []any{}})
			case strings.HasPrefix(r.URL.Path, "/api/v1/dossiers/") && r.Method == http.MethodPost:
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
			default:
				next.ServeHTTP(w, r)
			}
		})
	}

	h := newWorkShellWith(t, board, false, wrap)
	page, cancel := workBrowser(t)
	defer cancel()

	// Reusable fold verifier (height + opacity < 250ms, clipped, right end state, mid-flight reversal on second click).
	const probeHelper = `window.__checkFold = async (triggerSel, targetSel, isOpen, { clickTwice = true, fadeOnly = false } = {}) => {
		const trigger = document.querySelector(triggerSel);
		const target = document.querySelector(targetSel);
		if (!trigger || !target) return "missing:" + triggerSel + "|" + targetSel;
		const wasOpen = isOpen();
		let fullH = wasOpen ? target.getBoundingClientRect().height : 0;
		trigger.click();
		const anim = target.getAnimations()[0];
		if (!anim) return "no-anim:" + targetSel;
		const dur = anim.effect.getTiming().duration;
		if (!(dur > 0 && dur < 250)) return "bad-dur:" + dur;
		const frames = anim.effect.getKeyframes();
		const hasHeight = frames.some((f) => "height" in f);
		if (fadeOnly && hasHeight) return "expected-fade-only-got-height:" + targetSel;
		if (!fadeOnly && !hasHeight) return "expected-height-got-fade-only:" + targetSel;
		anim.pause();
		anim.currentTime = dur / 2;
		const midH = target.getBoundingClientRect().height;
		const midO = parseFloat(getComputedStyle(target).opacity);
		const ov = getComputedStyle(target).overflow;
		anim.play();
		await anim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		// A late response can retarget the loading fold from its current height.
		await Promise.all(target.getAnimations().map(a => a.finished.catch(() => {})));
		if (isOpen() === wasOpen) return "wrong-end-1:" + targetSel;
		if (!wasOpen) fullH = target.getBoundingClientRect().height;
		if (!fadeOnly) {
			if (!(midH > 0 && midH < fullH)) return "mid-height:" + midH + "/" + fullH;
			if (ov !== "hidden") return "not-clipped:" + ov;
		}
		if (!(midO > 0 && midO < 1)) return "mid-opacity:" + midO;
		if (clickTwice) {
			const beforeTwo = isOpen();
			trigger.click();
			const a1 = target.getAnimations()[0];
			if (!a1) return "no-anim-rev1:" + targetSel;
			a1.pause();
			a1.currentTime = a1.effect.getTiming().duration / 2;
			trigger.click();
			const a2 = target.getAnimations()[0];
			if (!a2) return "no-anim-rev2:" + targetSel;
			await a2.finished.catch(() => {});
			await new Promise((r) => requestAnimationFrame(r));
			if (isOpen() !== beforeTwo) return "wrong-end-after-two-clicks:" + targetSel;
		}
		return "";
	};`

	// 1. Desktop (1280px): top-bar account menu + item detail + diff + action-bar + action-sheet.
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, "#btn-sign-out")
	page.Eval(t, probeHelper)

	// 1a. Top bar account menu.
	if got := page.EvalString(t, `window.__checkFold('#account-menu > summary', '#account-menu .account-panel', () => document.querySelector('#account-menu').open)`); got != "" {
		t.Errorf("account menu fold: %s", got)
	}
	page.Eval(t, `document.querySelector('#account-menu > summary').click()`)
	page.Wait(t, `!document.querySelector('#account-menu').open`)

	// 1b. Pipeline stage fold (.ip-stage-head -> .ip-stage-body).
	page.Navigate(t, h.srv.URL+"/#/work/"+handle)
	page.Wait(t, `document.querySelector(".item-panel [data-section='change']") !== null && document.querySelector(".action-bar") !== null`)
	page.Wait(t, `document.querySelector('[data-stage="work"] .ip-stage-body').getAnimations().length === 0`)
	page.Eval(t, probeHelper)
	if got := page.EvalString(t, `window.__checkFold('[data-stage="work"] .ip-stage-head', '[data-stage="work"] .ip-stage-body', () => !document.querySelector('[data-stage="work"] .ip-stage-body').hidden)`); got != "" {
		t.Errorf("item-detail stage fold: %s", got)
	}
	page.Eval(t, `document.querySelector('[data-stage="work"] .ip-stage-head').click()`)
	page.Wait(t, `!document.querySelector('[data-stage="work"] .ip-stage-body').hidden && document.querySelector('[data-stage="work"] .ip-stage-body').getAnimations().length === 0`)

	// 1c. Earlier rounds (<details class="ip-fold" data-earlier-round>).
	if got := page.EvalString(t, `window.__checkFold('[data-stage="work"] [data-earlier-round] summary', '[data-stage="work"] [data-earlier-round] .ip-part', () => document.querySelector('[data-stage="work"] [data-earlier-round]').open)`); got != "" {
		t.Errorf("item-detail earlier rounds fold: %s", got)
	}

	// 1d. Long goal text (.ip-goal-toggle -> .ip-goal-rest).
	page.Eval(t, `document.querySelector('.ip-goal-toggle').scrollIntoView({ behavior: "instant", block: "center" })`)
	if got := page.EvalString(t, `window.__checkFold('.ip-goal-toggle', '.ip-goal-rest', () => !document.querySelector('.ip-goal-rest').hidden)`); got != "" {
		t.Errorf("item-detail long goal fold: %s", got)
	}

	// 1e. Earlier attempts (.ip-attempts-earlier).
	page.Eval(t, `document.querySelector('.ip-attempts-earlier summary').scrollIntoView({ behavior: "instant", block: "center" })`)
	if got := page.EvalString(t, `window.__checkFold('.ip-attempts-earlier summary', '.ip-attempts-earlier .ip-part', () => document.querySelector('.ip-attempts-earlier').open)`); got != "" {
		t.Errorf("item-detail earlier attempts fold: %s", got)
	}

	// 1f. History (.ip-history).
	page.Eval(t, `document.querySelector('.ip-history summary').scrollIntoView({ behavior: "instant", block: "center" })`)
	if got := page.EvalString(t, `window.__checkFold('.ip-history > summary', '.ip-history-body', () => document.querySelector('.ip-history').open)`); got != "" {
		t.Errorf("item-detail history fold: %s", got)
	}

	// 1g. Diff slot, small file, markdown raw/rendered toggle, and large file (fade-only).
	page.Eval(t, `document.querySelector('[data-change-action="diff"]').scrollIntoView({ behavior: "instant", block: "start" })`)
	if got := page.EvalString(t, `window.__checkFold('[data-change-action="diff"]', '[data-diff-slot]', () => !document.querySelector('[data-diff-slot]').hidden, { clickTwice: false })`); got != "" {
		t.Errorf("item-detail diff slot fold: %s", got)
	}
	page.Wait(t, `document.querySelector('[data-diff-file="small.go"]') !== null && document.querySelector('[data-diff-file="big.go"]') !== null`)
	if got := page.EvalString(t, `window.__checkFold('[data-diff-file="small.go"] summary', '[data-diff-file="small.go"] .ip-diff-table', () => document.querySelector('[data-diff-file="small.go"]').open)`); got != "" {
		t.Errorf("diff small file fold: %s", got)
	}
	page.Eval(t, `document.querySelector('[data-diff-toggle="docs/plan.md"]').scrollIntoView({ behavior: "instant", block: "center" })`)
	if got := page.EvalString(t, `window.__checkFold('[data-diff-toggle="docs/plan.md"]', '[data-diff-file="docs/plan.md"] .ip-diff-table', () => !document.querySelector('[data-diff-file="docs/plan.md"] .ip-diff-table').hidden, { clickTwice: false })`); got != "" {
		t.Errorf("diff raw/rendered toggle: %s", got)
	}
	page.Eval(t, `document.querySelector('[data-diff-file="big.go"] summary').scrollIntoView({ behavior: "instant", block: "center" })`)
	if got := page.EvalString(t, `window.__checkFold('[data-diff-file="big.go"] summary', '[data-diff-file="big.go"] .ip-diff-table', () => document.querySelector('[data-diff-file="big.go"]').open, { fadeOnly: true })`); got != "" {
		t.Errorf("diff large file fade-only: %s", got)
	}

	// 1h. Action bar menu (.more-menu) and inline reason field ([data-reason-form]).
	if got := page.EvalString(t, `window.__checkFold('.action-bar .more-menu > summary', '.action-bar .more-items', () => document.querySelector('.action-bar .more-menu').open)`); got != "" {
		t.Errorf("action-bar menu fold: %s", got)
	}
	page.Eval(t, `document.querySelector('.action-bar .more-menu > summary').click()`)
	page.Wait(t, `!document.querySelector('.action-bar .more-menu').open`)

	if got := page.EvalString(t, `(async () => {
		// A recent reason makes the form taller than the buttons.
		localStorage.setItem("teuet.reasons", JSON.stringify(["Check the result"]));
		const before = document.querySelector(".ab-main").getBoundingClientRect().height;
		document.querySelector('.action-bar [data-action="reject"]').click();
		const t0 = Date.now();
		let form = null;
		while (!(form = document.querySelector('[data-reason-form="reject"]')) && Date.now() - t0 < 2000) await new Promise((r) => setTimeout(r, 10));
		if (!form) return "missing-reason-form";
		if (document.activeElement !== form.querySelector('input')) return "input-not-focused";
		const anim = form.getAnimations()[0];
		if (!anim) return "no-anim-reason-form";
		const dur = anim.effect.getTiming().duration;
		if (!(dur > 0 && dur < 250)) return "bad-dur:" + dur;
		if (Math.abs(parseFloat(anim.effect.getKeyframes()[0].height) - before) > 1) return "wrong-start";
		await anim.finished.catch(() => {});
		form.querySelector('button[type="button"]').click();
		const closeAnim = form.getAnimations()[0];
		if (!closeAnim) return "no-close-anim-reason-form";
		if (closeAnim.effect.getTiming().duration !== dur) return "different-duration";
		if (Math.abs(parseFloat(closeAnim.effect.getKeyframes().at(-1).height) - before) > 1) return "wrong-end";
		await closeAnim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		if (document.querySelector('[data-reason-form="reject"]')) return "form-not-removed";
		return "";
	})()`); got != "" {
		t.Errorf("action-bar reason form: %s", got)
	}

	// 1i. Action sheet hold-alt <details> (open Cancel hold sheet via more menu).
	page.Eval(t, `document.querySelector('.action-bar .more-menu > summary').click()`)
	page.Wait(t, `document.querySelector('.action-bar .more-menu').open`)
	page.Eval(t, `document.querySelector('.action-bar [data-action="cancel"]').click()`)
	page.Wait(t, `document.querySelector('.hold-alt summary') !== null`)
	if got := page.EvalString(t, `window.__checkFold('.hold-alt > summary', '.hold-alt .hold-alt-body', () => document.querySelector('.hold-alt').open)`); got != "" {
		t.Errorf("action-sheet hold-alt fold: %s", got)
	}
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		for _, theme := range []string{"light", "dark"} {
			page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("unfold-detail-1280-%s.png", theme)), page.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		page.Eval(t, `document.documentElement.dataset.theme = "light"`)
	}
	page.Eval(t, `document.querySelector('[data-cancel]').click()`)
	page.Wait(t, `document.getElementById('modal-root').classList.contains('hidden')`)
	page.Eval(t, `document.querySelector('[data-close]').click()`)
	page.Wait(t, `document.querySelector('.item-panel') === null`)

	// 2. Activity bulk entry (.feed-more -> .feed-expand).
	page.Navigate(t, h.srv.URL+"/#/activity")
	page.Wait(t, `document.querySelector('[data-key="decision:bulk-1"] .feed-more') !== null`)
	page.Eval(t, probeHelper)
	if got := page.EvalString(t, `(async () => {
		const trigger = document.querySelector('[data-key="decision:bulk-1"] .feed-more');
		trigger.click();
		const box = document.querySelector('[data-key="decision:bulk-1"] .feed-expand');
		if (!box) return "missing-expand";
		const anim = box.getAnimations()[0];
		if (!anim) return "no-open-anim";
		const dur = anim.effect.getTiming().duration;
		if (!(dur > 0 && dur < 250)) return "bad-open-dur:" + dur;
		await anim.finished.catch(() => {});
		// Close by clicking the entry; verify close animation and removal.
		document.querySelector('[data-key="decision:bulk-1"]').click();
		const closeAnim = box.getAnimations()[0];
		if (!closeAnim) return "no-close-anim";
		// Quick second click mid-flight reverses cleanly back to open.
		closeAnim.pause();
		closeAnim.currentTime = closeAnim.effect.getTiming().duration / 2;
		document.querySelector('[data-key="decision:bulk-1"] .feed-more').click();
		const revAnim = box.getAnimations()[0];
		if (!revAnim) return "no-rev-anim";
		await revAnim.finished.catch(() => {});
		if (!box.isConnected || box.hidden) return "rev-wrong-state";
		// Now close all the way and verify removal.
		document.querySelector('[data-key="decision:bulk-1"]').click();
		const finalAnim = box.getAnimations()[0];
		if (finalAnim) await finalAnim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		if (document.querySelector('[data-key="decision:bulk-1"] .feed-expand')) return "not-removed-on-close";
		return "";
	})()`); got != "" {
		t.Errorf("activity bulk entry fold: %s", got)
	}

	// 3. Decisions / Attention reason field (.queue-reason).
	page.Navigate(t, h.srv.URL+"/#/activity/decisions")
	page.Wait(t, `document.querySelector('.queue-item [data-action="reject"]') !== null`)
	if got := page.EvalString(t, `(async () => {
		document.querySelector('.queue-item [data-action="reject"]').click();
		const form = document.querySelector('.queue-item .queue-reason');
		if (!form || form.hidden) return "reason-not-opened";
		if (document.activeElement !== form.querySelector('input')) return "reason-not-focused";
		const anim = form.getAnimations()[0];
		if (!anim) return "no-open-anim";
		const dur = anim.effect.getTiming().duration;
		if (!(dur > 0 && dur < 250)) return "bad-dur:" + dur;
		await anim.finished.catch(() => {});
		form.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
		const closeAnim = form.getAnimations()[0];
		if (!closeAnim) return "no-close-anim";
		await closeAnim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		if (!form.hidden) return "reason-not-hidden";
		return "";
	})()`); got != "" {
		t.Errorf("attention reason field fold: %s", got)
	}

	// 4. Fleet offline machines (.fleet-offline).
	page.Navigate(t, h.srv.URL+"/#/fleet")
	page.Wait(t, `document.querySelector('.fleet-offline summary') !== null && document.querySelector('.fleet-worker') !== null`)
	page.Eval(t, probeHelper)
	if got := page.EvalString(t, `window.__checkFold('.fleet-offline > summary', '.fleet-offline-body', () => document.querySelector('.fleet-offline').open)`); got != "" {
		t.Errorf("fleet offline fold: %s", got)
	}

	// 5. Efficiency unavailable details (.reading-unavail).
	page.Navigate(t, h.srv.URL+"/#/insights/efficiency")
	page.Wait(t, `document.querySelector('tr[data-metric="linkage_rate"] .reading-unavail summary') !== null`)
	page.Eval(t, `document.querySelector('tr[data-metric="linkage_rate"] .reading-unavail').scrollIntoView({ behavior: "instant", block: "center" })`)
	page.Eval(t, probeHelper)
	if got := page.EvalString(t, `window.__checkFold('tr[data-metric="linkage_rate"] .reading-unavail > summary', 'tr[data-metric="linkage_rate"] .reading-unavail-reason', () => document.querySelector('tr[data-metric="linkage_rate"] .reading-unavail').open)`); got != "" {
		t.Errorf("efficiency details fold: %s", got)
	}

	// 6. keys.js scrollIntoView: smooth on single press, instant ("auto") while key is held down (repeat: true).
	if got := page.EvalString(t, `(() => {
		const calls = [];
		const orig = Element.prototype.scrollIntoView;
		Element.prototype.scrollIntoView = function(opts) { calls.push(opts?.behavior || ""); };
		try {
			document.body.dispatchEvent(new KeyboardEvent("keydown", { key: "j", repeat: false, bubbles: true }));
			document.body.dispatchEvent(new KeyboardEvent("keydown", { key: "j", repeat: true, bubbles: true }));
		} finally {
			Element.prototype.scrollIntoView = orig;
		}
		return calls.join(",");
	})()`); got != "smooth,auto" {
		t.Errorf("keys.js scrollIntoView behaviors = %q, want %q", got, "smooth,auto")
	}

	// 7. Phone (390px) visual check on item detail + account menu.
	setViewport(t, page, 390, 844, true)
	page.Navigate(t, h.srv.URL+"/#/work/"+handle)
	page.Wait(t, `document.querySelector(".item-panel [data-section='change']") !== null`)
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		page.Eval(t, `document.querySelector('[data-change-action="diff"]').click()`)
		page.Wait(t, `document.querySelector('[data-diff-file="small.go"]') !== null`)
		for _, theme := range []string{"light", "dark"} {
			page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("unfold-detail-390-%s.png", theme)), page.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		page.Eval(t, `document.documentElement.dataset.theme = "light"`)
	}

	// 8. prefers-reduced-motion: reduce -> every kind finishes at once with zero animations, and keys.js uses auto.
	page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
	}, nil)
	page.Navigate(t, h.srv.URL+"/#/fleet")
	page.Wait(t, `document.querySelector('.fleet-offline summary') !== null && document.querySelector('.fleet-worker') !== null`)
	if got := page.EvalString(t, `(() => {
		const bad = [];
		const checkInstant = (triggerSel, targetSel, checkFn) => {
			document.querySelector(triggerSel).click();
			const target = document.querySelector(targetSel);
			const active = target.getAnimations().filter((a) => (a.effect?.getTiming?.().duration || 0) > 1);
			if (active.length !== 0) bad.push("animated:" + targetSel);
			if (!checkFn()) bad.push("wrong-state:" + targetSel);
		};
		checkInstant('#account-menu > summary', '#account-menu .account-panel', () => document.querySelector('#account-menu').open === true);
		checkInstant('.fleet-offline > summary', '.fleet-offline-body', () => document.querySelector('.fleet-offline').open === true);
		let behavior = "";
		const orig = Element.prototype.scrollIntoView;
		Element.prototype.scrollIntoView = function(opts) { behavior = opts?.behavior || ""; };
		try {
			document.body.dispatchEvent(new KeyboardEvent("keydown", { key: "j", repeat: false, bubbles: true }));
		} finally {
			Element.prototype.scrollIntoView = orig;
		}
		if (behavior !== "auto") bad.push("keys-behavior:" + behavior);
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("reduced motion checks failed: %s", got)
	}
	page.AssertClean(t)
}
