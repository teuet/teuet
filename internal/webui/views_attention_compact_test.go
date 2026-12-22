package webui_test

import "testing"

// TestNeedsYouItemIsCompact pins the item's three lines: handle · title, kind + clamped summary, buttons.
func TestNeedsYouItemIsCompact(t *testing.T) {
	t.Parallel()
	b := queueBrowser(t, queueServer(t), false)
	b.Eval(t, `show([item("a", "finding", { title: "Portal redesign wave ".repeat(30), summary: "P1 · " + "Fix the thing before delivery. ".repeat(40) }),
		item("b", "confirm", { summary: "probes 3/3 · review approve · audit 0 open" })])`)
	if got := b.EvalString(t, `Array.from(document.querySelectorAll("[data-attention-item]")).map((c) => c.querySelector(".queue-summary")?.textContent.slice(0, 12)).join("|")`); got != "P1 · Fix the|probes 3/3 ·" {
		t.Errorf("summaries = %q", got)
	}
	if got := b.EvalInt(t, `Math.round(Math.max(...Array.from(document.querySelectorAll("[data-attention-item]")).map((c) => c.getBoundingClientRect().height)))`); got > 170 {
		t.Errorf("phone item is %dpx tall", got)
	}
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 800, "deviceScaleFactor": 1, "mobile": false}, nil)
	if got := b.EvalInt(t, `Math.round(Math.max(...Array.from(document.querySelectorAll("[data-attention-item]")).map((c) => c.getBoundingClientRect().height)))`); got > 120 {
		t.Errorf("desktop item is %dpx tall", got)
	}
}
