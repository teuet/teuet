package webui_test

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestMissingItemPanelShowsOnlyMessage: navigating to #/work/<handle> for a handle the board does
// not carry opens the panel with only the message "No item <handle>", the handle exactly as typed
// (goal item 1) -- never lowercased -- and no title, phrase or six-stage pipeline drawn for an item
// that does not exist.
func TestMissingItemPanelShowsOnlyMessage(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := portalFixture() // carries no handle matching the one navigated to below
	h := newWorkShellWith(t, view, false)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	check := func() {
		browser.Navigate(t, h.srv.URL+"/#/work/O3.KR9.W99")
		browser.WaitSelector(t, `.ip-error`)

		if got := js(`return document.querySelector('.ip-error').textContent`); got != "No item O3.KR9.W99" {
			t.Errorf("error message = %q, want %q", got, "No item O3.KR9.W99")
		}
		if got := js(`return document.querySelector('.ip-intro').hidden`); got != "true" {
			t.Error("the intro (handle/title/phrase) is still shown for an unknown item")
		}
		if got := js(`return document.querySelector('[data-section="pipeline"]').hidden`); got != "true" {
			t.Error("the six-stage pipeline is still drawn for an unknown item")
		}
	}
	check()
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	check()
	browser.AssertClean(t)
}
