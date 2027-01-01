package webui_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Stage bodies speak in human labels and say each thing once: checks by id and phrase (latest result only), one merge
// line with a muted push chip, one "none" for an empty audit, and repeated worker runs folded into one row.
func TestDetailStagesHumanLabelsNoDuplicates(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.Eval(t, `(() => { const o = window.fetch; window.fetch = async (u, ...a) => { const r = await o(u, ...a); if (!String(u).includes("/views/dossiers/")) return r; const j = await r.json();
	  const sha = j.probe_results[0].delivery_sha256, pr = (id, check, result) => ({ id, check_id: check, result, delivery_sha256: sha, intent_rev: 1, evidence_sha256: sha });
	  j.dossier.intent.acceptance = [{ id: "suite", kind: "probe", spec: "go build ./... && go vet ./... && go test ./internal/...", required: true },
	    { id: "targeted", kind: "probe", spec: "out=$(go test ./internal/webui/ -run ^TestBoardRendersEveryRow$ -v 2>&1) && echo ok", required: true }];
	  j.probe_results = [pr("a", "suite", "fail"), pr("b", "targeted", "pass"), pr("c", "suite", "pass"), pr("d", "targeted", "pass")];
	  j.current_probes = j.probe_results.slice(-2);
	  const run = (id) => ({ id, role: "worker", model: "sonnet", node_id: "id-NODEXXXXXXXXXXXXXXXX4YYM", outcome: "succeeded", queued_at: "2026-12-15T07:00:00Z", leased_at: "2026-12-15T07:00:00Z", ended_at: "2026-12-15T07:14:00Z" });
	  j.runs = [run("r1"), run("r2")];
	  j.findings = [];
	  j.side_effects = [{ op_id: sha, action: "merge", target: "main", state: "committed", result_ref: "c73e038aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", irreversible: true }];
	  j.decisions = [{ event_id: "e1", decision: { policy_version: "policy-v2", disposition: { kind: "Proceed", reason: "policy policy-v2" } } }, { event_id: "e2", decision: { policy_version: "policy-v2", disposition: { kind: "Proceed", reason: "policy policy-v2" } } }];
	  return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } }); }; return true; })()`)
	p.open("O4.KR2.W8", "")
	text := func(stage string) string {
		return p.EvalString(t, `document.querySelector('[data-stage="`+stage+`"] .ip-stage-body').innerText.replace(/\s+/g, " ").trim()`)
	}
	p.eq("verify rows", `String(document.querySelectorAll('[data-stage="verify"] .ip-stage-body > .ip-row').length)`, "2")
	p.eq("superseded results sit with the earlier attempts", `document.querySelector('[data-stage="verify"] details summary').textContent + "|" + document.querySelectorAll('[data-stage="verify"] details .ip-row').length`, "Earlier attempts (2)|2")
	p.eq("verify labels", `[...document.querySelectorAll('[data-stage="verify"] .ip-stage-body > .ip-row > span:first-child')].map((e) => e.textContent).join("|")`, "suite — build, vet, all tests|targeted — TestBoardRendersEveryRow")
	p.eq("verify hides raw command", `String(/go test|out=/.test(document.querySelector('[data-stage="verify"]').innerText))`, "false")
	p.eq("verify latest result", `[...document.querySelectorAll('[data-stage="verify"] .ip-stage-body > .ip-row .pill')].map((e) => e.textContent).join()`, "pass,pass")
	p.eq("merge", `document.querySelector('[data-stage="merge"] .ip-stage-body').innerText.replace(/\s+/g, " ").trim()`, "Fast-forwarded main · policy-v2 allowed push to main")
	p.eq("push chip is muted", `document.querySelector('[data-stage="merge"] .pill').className`, "pill pill-muted")
	if got := text("audit"); got != "" {
		t.Errorf("audit body = %q, want empty (the summary already says no findings)", got)
	}
	p.eq("work", `[...document.querySelectorAll('[data-stage="work"] .ip-row')].map((r) => r.innerText.replace(/\s+/g, " ").trim()).join("|")`, "sonnet · node 4YYM succeeded|sonnet · node 4YYM ↗ no transcript yet succeeded")
	p.eq("evidence has an accessible name, no visible label", `document.querySelector('[data-stage="work"] [data-evidence]').getAttribute("aria-label")`, "Evidence")
}

// TestItemDetailPhoneAttemptAndProbeLinesSingleLine: at phone width an attempt line (worker model/node truncated)
// and a probe line (label plus its Evidence button) each stay on one row instead of wrapping into a ragged
// two- or three-line block.
func TestItemDetailPhoneAttemptAndProbeLinesSingleLine(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 800)
	endedAt := time.Now().UTC().Add(-52 * time.Minute).Format(time.RFC3339)
	p.Eval(t, fmt.Sprintf(`(() => { const o = window.fetch; window.fetch = async (u, ...a) => { const r = await o(u, ...a); if (!String(u).includes("/views/dossiers/")) return r; const j = await r.json();
	  j.dossier.intent.acceptance[0].spec = "out=$(go test ./internal/webui -run '^TestBoardRendersEveryItemExpandedByDefaultWithoutScrolling$' -v 2>&1) && echo ok";
	  j.runs.push({ id: "run-a3", role: "worker", model: "claude-opus-5-5-extended-thinking-maximum-quality-review-variant", node_id: "id-NODEXXXXXXXXXXXXXXXX4YYM", outcome: "failed", queued_at: %q, leased_at: %q, ended_at: %q });
	  j.attempts = [
	    { attempt_no: 1, intent_rev: 1, run_ids: ["run-1"], verification: { result: "pass" } },
	    { attempt_no: 2, intent_rev: 1, run_ids: ["run-1"], verification: { result: "pass" } },
	    { attempt_no: 3, intent_rev: 2, run_ids: ["run-a3"], verification: { result: "fail" } },
	    { attempt_no: 4, intent_rev: 3, run_ids: ["run-1"], verification: { result: "pass" } },
	  ];
	  return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } }); }; return true; })()`, endedAt, endedAt, endedAt))
	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 1, "mobile": true}, nil)
	p.open("O4.KR2.W8", "")

	oneLineRow := `(sel) => { const row = document.querySelector(sel); if (!row) return "missing"; const tops = [...row.children].map((c) => Math.round(c.getBoundingClientRect().top)); return String(Math.max(...tops) - Math.min(...tops) < 4); }`
	p.eq("attempt 3 (long model/node) stays on one line", `(`+oneLineRow+`)('.ip-attempt[data-attempt="3"]')`, "true")
	p.eq("the attempt's worker text is truncated, not wrapped", `(() => { const w = document.querySelector('.ip-attempt[data-attempt="3"] .ip-attempt-worker'); return String(w.scrollWidth > w.clientWidth && w.getBoundingClientRect().height < 30); })()`, "true")
	p.eq("a probe line stays on one line", `(`+oneLineRow+`)('.ip-probe')`, "true")
	p.eq("the probe's Evidence button sits on the same line as its label", `(() => { const row = document.querySelector(".ip-probe"); const label = row.querySelector(".ip-probe-label"), ev = row.querySelector("[data-evidence]"); return String(Math.abs(label.getBoundingClientRect().top - ev.getBoundingClientRect().top) < 4); })()`, "true")
}

func TestDetailRunShowsEffort(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.Eval(t, `(() => { const o = window.fetch; window.fetch = async (u, ...a) => {
		const r = await o(u, ...a);
		const url = String(u);
		if (url.includes("/views/board")) {
			const b = await r.json();
			const w8 = b.lanes[0].key_results[0].rows[0];
			w8.pipeline[0].worker = { node_id: "id-NODEXXXXXXXXXXXXXXXX4YYM", runtime: "gemini", model: "gemini-4-neon", effort: "medium", role: "worker" };
			return new Response(JSON.stringify(b), { status: 200, headers: { "content-type": "application/json" } });
		}
		if (!url.includes("/views/dossiers/")) return r;
		const j = await r.json();
		j.runs = [
			{ id: "run-1", role: "worker", runtime: "gemini", model: "gemini-4-neon", effort: "medium", node_id: "id-NODEXXXXXXXXXXXXXXXX4YYM", outcome: "succeeded", queued_at: "2026-12-15T07:00:00Z", leased_at: "2026-12-15T07:00:00Z", ended_at: "2026-12-15T07:14:00Z" },
		];
		j.attempts = [{ attempt_no: 1, intent_rev: 1, run_ids: ["run-1"], verification: { result: "pass" } }];
		return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } });
	}; return true; })()`)
	p.open("O4.KR2.W8", "")

	p.eq("work stage header shows model and effort", `String(document.querySelector('[data-stage="work"] .ip-meta').innerText.includes("gemini-4-neon · medium"))`, "true")
	// A delivered item's run row also carries the delivery's own Evidence arrow (merged there instead
	// of a second, bare arrow on its own line below -- L3 screenshot review #1).
	p.eq("work stage run row shows model and effort", `document.querySelector('[data-stage="work"] .ip-row').innerText.replace(/\s+/g, " ").trim()`, "gemini-4-neon · medium · node 4YYM ↗ no transcript yet succeeded")
	p.eq("attempt row shows model and effort", `document.querySelector('.ip-attempt .ip-attempt-worker').textContent`, "gemini-4-neon · medium · node 4YYM")
}

func TestDetailDesignPanelShowsMetadata(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.Eval(t, `(() => { const o = window.fetch; window.fetch = async (u, ...a) => {
		const r = await o(u, ...a);
		const url = String(u);
		if (url.includes("/views/board")) {
			const b = await r.json();
			const w8 = b.lanes[0].key_results[0].rows[0];
			w8.pipeline.unshift({
				stage: "design",
				status: "flagged",
				design_by: "supervisor",
				review_decision: "reject",
				review_reason: "Drop the extra layer and keep one helper.",
				artifacts: ["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"],
			});
			return new Response(JSON.stringify(b), { status: 200, headers: { "content-type": "application/json" } });
		}
		if (url.includes("/artifacts/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")) {
			return new Response(JSON.stringify({ text: "One-page design by alice." }), { status: 200, headers: { "content-type": "application/json" } });
		}
		return r;
	}; return true; })()`)
	p.open("O4.KR2.W8", "")

	p.eq("design stage shows who requested it", `document.querySelector('[data-stage="design"] .ip-design-by').textContent`, "Requested by supervisor")
	p.eq("design stage shows review decision", `document.querySelector('[data-stage="design"] .ip-design-review').textContent`, "Design review: changes requested")
	p.eq("design stage shows review findings", `document.querySelector('[data-stage="design"] .ip-design-reason').textContent`, "Drop the extra layer and keep one helper.")
}

// TestDetailPhoneEvidenceDrawerAbovePanelAndReturnsFocus: at 390px opening the evidence drawer from
// inside the item panel raises both the drawer and its backdrop above the panel, and closing it
// returns focus to the button that opened it.
func TestDetailPhoneEvidenceDrawerAbovePanelAndReturnsFocus(t *testing.T) {
	t.Parallel()
	h := newWorkShellWith(t, krRouteFixture(), false)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1")
	browser.WaitSelector(t, `[data-item-panel] .ip-records [data-evidence]`)
	browser.Eval(t, `(() => {
		const o = window.fetch;
		window.fetch = async (u, ...a) => String(u).includes("/api/v1/audit")
			? new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "content-type": "application/json" } })
			: o(u, ...a);
		return true;
	})()`)

	browser.Eval(t, `(() => {
		const btn = document.querySelector('[data-item-panel] .ip-records [data-evidence]');
		btn.focus();
		btn.click();
		return true;
	})()`)
	browser.Wait(t, `!document.getElementById("evidence-drawer").classList.contains("hidden")`)
	browser.Eval(t, `Promise.all(document.getElementById("evidence-drawer").getAnimations().map(a => a.finished)).then(() => true)`)

	if got := browser.EvalString(t, `(() => {
		const z = (el) => parseInt(getComputedStyle(el).zIndex, 10) || 0;
		const panel = document.querySelector(".item-panel");
		const backdrop = document.getElementById("drawer-backdrop");
		const drawer = document.getElementById("evidence-drawer");
		const r = drawer.getBoundingClientRect();
		const hit = document.elementFromPoint(r.left + r.width / 2, r.top + 30);
		return [z(drawer) > z(backdrop), z(backdrop) > z(panel), drawer.contains(hit), drawer.contains(document.activeElement)].join("|");
	})()`); got != "true|true|true|true" {
		t.Errorf("drawer/backdrop layering and focus over item panel = %q, want true|true|true|true", got)
	}
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && !t.Failed() {
		if err := os.WriteFile(filepath.Join(dir, "detail-drawer-en-390.png"), browser.Screenshot(t), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	browser.Eval(t, `document.getElementById("drawer-close").click()`)
	browser.Wait(t, `document.getElementById("evidence-drawer").classList.contains("hidden")`)
	if got := browser.EvalString(t, `String(document.activeElement === document.querySelector('[data-item-panel] .ip-records [data-evidence]'))`); got != "true" {
		t.Errorf("focus returned to evidence trigger = %q, want true", got)
	}
	// A Safari tap can activate a button without moving focus from the panel.
	if got := browser.EvalString(t, `(() => {
		const panel = document.querySelector('[data-item-panel]');
		const btn = panel.querySelector('.ip-records [data-evidence]');
		panel.focus();
		btn.click();
		document.getElementById("drawer-close").click();
		return String(document.activeElement === btn);
	})()`); got != "true" {
		t.Errorf("focus after a tap without button focus = %q, want true", got)
	}
	browser.AssertClean(t)
}

// TestDetailPhoneLandedTwiceDoesNotScrollSideways: an item whose work landed twice carries a
// target@<sha256> suffix on the second merge; at 390px it shows the branch and a short commit
// without causing the item panel or page to scroll sideways.
func TestDetailPhoneLandedTwiceDoesNotScrollSideways(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 844)
	fullDigest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	p.Eval(t, fmt.Sprintf(`(() => { const o = window.fetch; window.fetch = async (u, ...a) => {
		const r = await o(u, ...a);
		if (!String(u).includes("/views/dossiers/")) return r;
		const j = await r.json();
		j.side_effects = [
			{ op_id: "op-1", action: "merge", target: "refs/heads/main", state: "committed", result_ref: "aaaaaaa111111111111111111111111111111111", irreversible: true },
			{ op_id: "op-2", action: "merge", target: "refs/heads/main@%s", state: "committed", result_ref: "bbbbbbb222222222222222222222222222222222", irreversible: true },
		];
		return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } });
	}; return true; })()`, fullDigest))
	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": true}, nil)
	p.open("O4.KR2.W8", "")

	p.eq("merge body shows branch and short commit", `(() => {
		const text = document.querySelector('[data-stage="merge"] .ip-stage-body').innerText;
		return [text.includes("main@0123456"), !text.includes("0123456789abcdef")].join("|");
	})()`, "true|true")
	p.eq("no horizontal overflow at 390px", `(() => {
		const body = document.querySelector(".ip-body");
		const panel = document.querySelector(".item-panel");
		return [
			document.documentElement.scrollWidth <= document.documentElement.clientWidth,
			panel.scrollWidth <= panel.clientWidth,
			body.scrollWidth <= body.clientWidth,
		].join("|");
	})()`, "true|true|true")
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && !t.Failed() {
		if err := os.WriteFile(filepath.Join(dir, "detail-merge-en-390.png"), p.Screenshot(t), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
