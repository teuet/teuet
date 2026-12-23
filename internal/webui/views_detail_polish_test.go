package webui_test

import (
	"strings"
	"testing"
)

// Detail pane stage timeline polish (dossier id-QONWIJVZJAKRDWIKG5HLG5OMDB): the rail connects the six stage
// icons without crossing them, the Build badge reflects the delivery rather than a superseded run, the
// delivery line shows once, and a custom shell probe shows its own spec instead of a dangling "custom check".

// railCheck reports "ok" when every rail segment is centred (±1px) on both icons it joins and overlaps no
// icon's own box, or a short failure tag otherwise.
const railCheck = `(() => {
  const glyphs = [...document.querySelectorAll('[data-item-panel] [data-stage] .ip-glyph')];
  const segs = [...document.querySelectorAll('[data-item-panel] .ip-rail-seg')];
  if (segs.length !== glyphs.length - 1) return "count:" + segs.length + "/" + glyphs.length;
  for (let i = 0; i < segs.length; i++) {
    const sr = segs[i].getBoundingClientRect();
    const cx = sr.left + sr.width / 2;
    const a = glyphs[i].getBoundingClientRect(), b = glyphs[i + 1].getBoundingClientRect();
    const aCx = a.left + a.width / 2, bCx = b.left + b.width / 2;
    if (Math.abs(cx - aCx) > 1 || Math.abs(cx - bCx) > 1) return "x-mismatch@" + i;
    for (const g of glyphs) {
      const gr = g.getBoundingClientRect();
      if (sr.top < gr.bottom && sr.bottom > gr.top) return "overlap@" + i;
    }
  }
  return "ok";
})()`

func TestDetailRailConnectsStageIconsWithoutCrossing(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O4.KR2.W8", "") // work passed, verify passed, review skipped, audit flagged, merge passed, confirm waiting_human

	p.eq("rail at desktop 1280", railCheck, "ok")
	// work->verify and verify->review both solid (two consecutively-passed stages from the top); the rest dashed.
	p.eq("solid segments", `[...document.querySelectorAll('[data-item-panel] .ip-rail-seg')].map((s) => s.dataset.solid).join()`, "true,true,false,false,false")

	p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 760, "deviceScaleFactor": 2, "mobile": true}, nil)
	p.Eval(t, `window.dispatchEvent(new Event("resize"))`)
	p.eq("rail at phone 390", railCheck, "ok")
	p.eq("solid segments at phone width", `[...document.querySelectorAll('[data-item-panel] .ip-rail-seg')].map((s) => s.dataset.solid).join()`, "true,true,false,false,false")
}

// TestBuildStageUsesDeliveryOutcomeNotLatestRun: a cancelled worker run after the item already delivered is a
// superseded attempt, not the Build stage's own outcome; the badge must still read "succeeded".
func TestBuildStageUsesDeliveryOutcomeNotLatestRun(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.fetchOverride(t, `j.runs.push({ id: "run-2", role: "worker", model: "sonnet", node_id: "id-NODEXXXXXXXXXXXXXXXX4PMQ", outcome: "cancelled", queued_at: "2026-12-15T07:20:00Z", leased_at: "2026-12-15T07:20:00Z", ended_at: "2026-12-15T07:25:00Z" });`)
	p.open("O4.KR2.W8", "")

	p.eq("build badge status", `document.querySelector('[data-stage="work"] .pill').dataset.status`, "ok")
	p.eq("build badge text", `document.querySelector('[data-stage="work"] .pill').textContent`, "succeeded")
	if text := p.EvalString(t, `document.querySelector('[data-stage="work"] .ip-row').textContent`); strings.Contains(text, "cancelled") {
		t.Errorf("build stage run row = %q, want the delivered item's badge to read succeeded, not the superseded run's cancelled", text)
	}
}

// TestDeliveryLineShownOnce: the "delivery <sha> · rev N · N artifacts" line must appear exactly once in the
// panel (the stage meta line), not again as a duplicate row in the stage body.
func TestDeliveryLineShownOnce(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.open("O4.KR2.W8", "")

	n := p.EvalString(t, `String((document.querySelector('[data-item-panel]').innerText.match(/delivery [0-9a-f]+ · rev \d+ · \d+ artifacts?/g) || []).length)`)
	if n != "1" {
		t.Errorf("delivery line occurrences = %s, want 1", n)
	}
	// The body still carries a (bare) Evidence link to the delivery artifact.
	p.eq("delivery evidence link", `String(document.querySelectorAll('[data-stage="work"] [data-evidence]').length >= 1)`, "true")
}

// TestCustomProbeShowsSpecSnippet: a custom shell check with no recognizable -run/build/vet/test name shows its
// own spec in short form, in monospace, instead of the dangling-looking "t2 — custom check" label.
func TestCustomProbeShowsSpecSnippet(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	spec := "sh scripts/custom_check.sh --strict --quiet"
	p.fetchOverride(t, `j.dossier.intent.acceptance[0] = { id: "t2", kind: "probe", spec: "`+spec+`", required: true };
	  j.probe_results[0] = { id: "p1", check_id: "t2", result: "pass", delivery_sha256: j.probe_results[0].delivery_sha256, intent_rev: 1, evidence_sha256: j.probe_results[0].delivery_sha256 };
	  j.probe_results.length = 1; j.current_probes = j.probe_results;`)
	p.open("O4.KR2.W8", "")

	label := p.EvalString(t, `document.querySelector('.ip-probe .ip-probe-label').textContent`)
	if !strings.HasPrefix(label, "t2 — ") {
		t.Fatalf("probe label = %q, want it to start with \"t2 — \"", label)
	}
	if strings.Contains(label, "custom check") || strings.Contains(label, "自定义检查") {
		t.Errorf("probe label = %q, want the check's own spec, not the custom-check fallback", label)
	}
	if !strings.Contains(label, spec) {
		t.Errorf("probe label = %q, want it to contain the check's spec %q", label, spec)
	}
	specEl := p.EvalString(t, `document.querySelector('.ip-probe .ip-probe-label code')?.textContent || ""`)
	if specEl != spec {
		t.Errorf("probe spec snippet = %q, want it in a monospace <code> element reading %q", specEl, spec)
	}
	family := p.EvalString(t, `getComputedStyle(document.querySelector('.ip-probe .ip-probe-label code')).fontFamily`)
	if !strings.Contains(strings.ToLower(family), "mono") {
		t.Errorf("probe spec font-family = %q, want a monospace font", family)
	}
}
