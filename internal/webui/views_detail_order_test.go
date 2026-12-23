package webui_test

import "testing"

// The panel leads with the stages; the raw task prompt is reference material at the end, one paragraph until opened.
func TestDetailPanelStagesBeforeGoalAndGoalClamped(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.Eval(t, `window.__goal = "### Task\n- first item\n- **second** item\n\nSecond paragraph of the prompt.\n\n" + "filler ".repeat(300)`)
	p.Eval(t, `(() => { const o = window.fetch; window.fetch = async (u, ...a) => { const r = await o(u, ...a); if (!String(u).includes("/views/dossiers/")) return r; const j = await r.json(); j.dossier.intent.goal = window.__goal; j.dossier.intent.acceptance = null; return new Response(JSON.stringify(j), { status: 200, headers: { "content-type": "application/json" } }); }; return true; })()`)
	p.open("O4.KR2.W8", "")

	p.eq("order", `[...document.querySelector(".ip-body").children].map((c) => c.dataset.stage || c.dataset.section || "intro").join()`, "intro,pipeline,goal,attempts,records")
	p.eq("goal is plain text", `document.querySelector(".ip-goal-text").textContent`, "Task\n• first item\n• second item")
	p.eq("rest hidden", `String(document.querySelector(".ip-goal-rest").hidden)`, "true")
	p.eq("toggle offered", `document.querySelector(".ip-goal-toggle").textContent`, "Show full goal")
	p.eq("no stray null", `String(document.querySelector(".ip-goal").innerText.includes("null"))`, "false")
	p.eq("clamped to 4 lines", `(() => { const e = document.querySelector(".ip-goal-text"), lh = parseFloat(getComputedStyle(e).lineHeight) || 20; return String(e.clientHeight <= lh * 4 + 2); })()`, "true")
	p.eq("no raw hashes", `String(/###|\*\*/.test(document.querySelector(".ip-goal").innerText))`, "false")
	p.eq("title has no focus ring on open", `String(document.activeElement === document.querySelector("[data-item-title]"))`, "false")

	p.Click(t, ".ip-goal-toggle")
	p.eq("expanded in place", `String(!document.querySelector(".ip-goal-rest").hidden && /Second paragraph/.test(document.querySelector(".ip-goal").innerText))`, "true")
	p.eq("toggle label", `document.querySelector(".ip-goal-toggle").textContent`, "Show less")
}
