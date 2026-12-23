package webui_test

import "testing"

// TestDetailAttemptShowsTranscriptLink: an attempt whose artifact_hashes include a log-type
// artifact (the node's run transcript, SPEC §9.1, §11.3) gets its own Transcript evidence link;
// an attempt with no log artifact gets none.
func TestDetailAttemptShowsTranscriptLink(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.Eval(t, `(() => { const o = window.fetch; window.fetch = async (u, ...a) => { const r = await o(u, ...a); if (!String(u).includes("/views/dossiers/")) return r; const j = await r.json();
	  j.attempts = [
	    { attempt_no: 1, intent_rev: 1, run_ids: ["run-1"], verification: { result: "fail" }, artifact_hashes: ["aaaa"] },
	    { attempt_no: 2, intent_rev: 1, run_ids: ["run-1"], verification: { result: "pass" }, artifact_hashes: ["bbbb", "c".repeat(64)] },
	  ];
	  j.artifacts = [{ sha256: "aaaa", type: "diff", size: 12 }, { sha256: "bbbb", type: "diff", size: 12 }, { sha256: "c".repeat(64), type: "log", secret_scan: "clean", size: 900 }];
	  return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } }); }; return true; })()`)
	p.open("O4.KR2.W8", "")

	p.eq("attempt 1 (no log artifact) has no transcript link", `String(!!document.querySelector('.ip-attempt[data-attempt="1"] [data-evidence]'))`, "false")
	p.eq("attempt 2 (has a log artifact) shows a transcript link", `document.querySelector('.ip-attempt[data-attempt="2"] [data-evidence]')?.getAttribute("aria-label")`, "Transcript")

	p.Eval(t, `document.querySelector('.ip-attempt[data-attempt="2"] [data-evidence]').click()`)
	p.eq("clicking it opens the log artifact by hash", `JSON.stringify(window.__opened.at(-1))`, `{"sha":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","title":"Transcript"}`)
}

// TestDetailBuildStageShowsTranscriptLinkOnce: a delivered item whose BUILD stage had more than one
// worker run shows exactly one Evidence arrow on the run line -- it no longer also gets a second,
// bare arrow of its own underneath the outcome pill for the delivery (L3 screenshot review #1).
func TestDetailBuildStageShowsTranscriptLinkOnce(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.Eval(t, `(() => { const o = window.fetch; window.fetch = async (u, ...a) => { const r = await o(u, ...a); if (!String(u).includes("/views/dossiers/")) return r; const j = await r.json();
	  j.runs = [
	    { id: "run-1", role: "worker", model: "sonnet", node_id: "id-NODEXXXXXXXXXXXXXXXX4PMQ", outcome: "failed", queued_at: "2026-12-15T06:00:00Z", leased_at: "2026-12-15T06:00:00Z", ended_at: "2026-12-15T06:10:00Z" },
	    { id: "run-2", role: "worker", model: "sonnet", node_id: "id-NODEXXXXXXXXXXXXXXXX4PMQ", outcome: "succeeded", queued_at: "2026-12-15T07:00:00Z", leased_at: "2026-12-15T07:00:00Z", ended_at: "2026-12-15T07:14:00Z" },
	  ];
	  return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } }); }; return true; })()`)
	p.open("O4.KR2.W8", "")

	p.eq("the BUILD stage body has exactly one Evidence arrow", `String(document.querySelectorAll('[data-stage="work"] .ip-stage-body [data-evidence]').length)`, "1")
}
