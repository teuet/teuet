package webui_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestEvolutionHumanOnlyParamsLayoutAndTrajectorySize: the human-only parameter list is a full-width wrapping list of
// chips that each fit their text, and the version trajectory stays at reading size on a wide screen.
func TestEvolutionHumanOnlyParamsLayoutAndTrajectorySize(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView { return domain.EfficiencyView{} })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	num := func(expr string) float64 { f, _ := strconv.ParseFloat(js(expr), 64); return f }

	for _, vp := range []struct {
		width  int
		mobile bool
	}{{1280, false}, {390, true}} {
		setViewport(t, browser, vp.width, 900, vp.mobile)
		browser.Navigate(t, srv.URL+"/?r="+strconv.Itoa(vp.width)+"#/insights/evolution")
		browser.WaitSelector(t, `[data-forbidden-zone] code`)
		// The human-only parameters fold closed by default; open it to measure its reflowed layout.
		browser.Eval(t, `document.querySelector('[data-forbidden-zone]').open = true`)
		const box = `document.querySelector('[data-forbidden-zone] .fold-body > :last-child')`
		if got := num(`return ` + box + `.getBoundingClientRect().width`); got < float64(min(300, vp.width-60)) {
			t.Errorf("%dpx: human-only parameter list is %.0fpx wide", vp.width, got)
		}
		if got := js(`return [...document.querySelectorAll('[data-forbidden-zone] code')].filter((c) => c.scrollWidth > c.clientWidth || c.getBoundingClientRect().width < c.scrollWidth).length`); got != "0" {
			t.Errorf("%dpx: %s parameter chips are narrower than their text", vp.width, got)
		}
		if got := num(`return document.querySelector('[data-forbidden-zone] .fold-body p').getBoundingClientRect().width`); got < float64(min(300, vp.width-60)) {
			t.Errorf("%dpx: human-only description is %.0fpx wide", vp.width, got)
		}
		if vp.width == 1280 {
			if got := num(`return document.querySelector('.evo-track').getBoundingClientRect().width`); got <= 0 || got > 640 {
				t.Errorf("version track is %.0fpx wide, want 1..640", got)
			}
			if got := num(`return document.querySelector('.evo-dot-caption').getBoundingClientRect().height`); got <= 0 || got > 40 {
				t.Errorf("version track caption is %.0fpx tall, want body size", got)
			}
		}
		if vp.mobile {
			checkEvolutionBadgeContrast(t, browser)
		}
	}
	browser.AssertClean(t)
}

func checkEvolutionBadgeContrast(t *testing.T, browser *cdp.Page) {
	t.Helper()
	browser.WaitSelector(t, ".evo-dot .evo-live-tag")
	for _, theme := range []string{"light", "dark"} {
		browser.Eval(t, `document.documentElement.dataset.theme = "`+theme+`"`)
		for _, selector := range []string{".is-live .evo-dot", ".evo-live-tag"} {
			// Composite the badge layers on the page surface before measuring contrast.
			colors := strings.Fields(browser.EvalString(t, `(() => {
				const node = document.querySelector("`+selector+`");
				const ctx = document.createElement("canvas").getContext("2d", {willReadFrequently: true});
				const paint = color => {
					ctx.fillStyle = color;
					ctx.fillRect(0, 0, 1, 1);
					return "#" + [...ctx.getImageData(0, 0, 1, 1).data].slice(0, 3)
						.map(n => n.toString(16).padStart(2, "0")).join("");
				};
				const dot = getComputedStyle(node.closest(".evo-dot"));
				paint(dot.getPropertyValue("--surface"));
				const base = paint(dot.backgroundColor);
				const style = getComputedStyle(node);
				const bg = node.matches(".evo-dot") ? base : paint(style.backgroundColor);
				return bg + " " + paint(style.color);
			})()`))
			ratio := contrast(colors[0], colors[1])
			t.Logf("%s %s contrast %.2f:1", theme, selector, ratio)
			if ratio < 4.5 {
				t.Errorf("%s %s contrast %.2f:1, want at least 4.5:1", theme, selector, ratio)
			}
		}
	}
}
