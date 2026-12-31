package webui_test

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestSwitchKeyboardNavigationAcrossPages verifies that all four pages (Work, Activity, Insights,
// Joining) and Insights' time windows share one switch component with a sliding mark, proper roles,
// roving tabindex, and Arrow/Home/End keyboard navigation (skipping disabled windows).
func TestSwitchKeyboardNavigationAcrossPages(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	setViewport(t, browser, 1280, 900, false)

	// 1. Work: By goal / By person is a tablist with sliding mark and arrow keys.
	workView := workBoard([]wObj{{title: "Release", krs: []wKR{{title: "Ship", items: []wItem{{title: "Login"}}}}}})
	workSrv := newWorkShell(t, workView)
	browser.Navigate(t, workSrv.srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-view-mode="goal"]`)
	if got := js(`const sw = document.querySelector('.work-view-switch');
		const mark = sw?.querySelector('.switch-mark');
		const goal = sw?.querySelector('[data-view-mode="goal"]');
		const people = sw?.querySelector('[data-view-mode="people"]');
		return [sw?.getAttribute('role'), goal?.getAttribute('role'), goal?.getAttribute('aria-selected'), people?.getAttribute('aria-selected'), goal?.tabIndex, people?.tabIndex, Boolean(mark)].join('|')`); got != "tablist|tab|true|false|0|-1|true" {
		t.Errorf("Work switch initial state = %q, want tablist|tab|true|false|0|-1|true", got)
	}
	browser.Eval(t, `(() => {
		const goal = document.querySelector('[data-view-mode="goal"]');
		goal.focus();
		goal.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true, cancelable: true }));
	})()`)
	browser.Wait(t, `!document.querySelector('.work-people').hidden && document.querySelector('[data-view-mode="people"]')?.getAttribute('aria-selected') === 'true'`)
	if got := js(`return [document.activeElement?.dataset.viewMode, document.querySelector('.work-view-switch')?.dataset.active].join('|')`); got != "people|1" {
		t.Errorf("Work switch after ArrowRight = %q, want people|1", got)
	}
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true, cancelable: true }))`)
	browser.Wait(t, `document.querySelector('.work-people').hidden && document.querySelector('[data-view-mode="goal"]')?.getAttribute('aria-selected') === 'true'`)
	if got := js(`return [document.activeElement?.dataset.viewMode, document.querySelector('.work-view-switch')?.dataset.active].join('|')`); got != "goal|0" {
		t.Errorf("Work switch after ArrowLeft = %q, want goal|0", got)
	}
	browser.AssertClean(t)

	// 2. Joining: macOS / Linux / WSL is a tablist with sliding mark and Arrow/Home/End keys.
	joinMux := http.NewServeMux()
	joinMux.Handle("/", webui.Handler())
	joinSrv := httptest.NewServer(joinMux)
	defer joinSrv.Close()
	browser.Navigate(t, joinSrv.URL+"/join#member=alice&token=test-token-1234567890")
	browser.WaitSelector(t, `[data-view="join"] [data-platform="macos"]`)
	if got := js(`const sw = document.querySelector('.join-switch');
		const mark = sw?.querySelector('.switch-mark');
		const tabs = [...(sw?.querySelectorAll('[role="tab"]') || [])];
		return [sw?.getAttribute('role'), tabs.length, tabs.map(b => b.tabIndex).join(','), Boolean(mark)].join('|')`); got != "tablist|3|0,-1,-1|true" {
		t.Errorf("Joining switch initial state = %q, want tablist|3|0,-1,-1|true", got)
	}
	browser.Eval(t, `(() => {
		const tab = document.querySelector('[data-platform="macos"]');
		tab.focus();
		tab.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true, cancelable: true }));
	})()`)
	browser.Wait(t, `document.querySelector('[data-panel]')?.dataset.panel === 'linux'`)
	if got := js(`return [document.activeElement?.dataset.platform, document.querySelector('.join-switch')?.dataset.active].join('|')`); got != "linux|1" {
		t.Errorf("Joining switch after ArrowRight = %q, want linux|1", got)
	}
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true, cancelable: true }))`)
	browser.Wait(t, `document.querySelector('[data-panel]')?.dataset.panel === 'wsl'`)
	if got := js(`return [document.activeElement?.dataset.platform, document.querySelector('.join-switch')?.dataset.active].join('|')`); got != "wsl|2" {
		t.Errorf("Joining switch after End = %q, want wsl|2", got)
	}
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home', bubbles: true, cancelable: true }))`)
	browser.Wait(t, `document.querySelector('[data-panel]')?.dataset.panel === 'macos'`)
	browser.AssertClean(t)

	// 3. Insights: section switch AND time windows support arrow keys (skipping disabled windows).
	insightsSrv := insightsServer(t, func(int) domain.EfficiencyView {
		eff := liveShapedEfficiency(newGovMockState().efficiency)
		// 20 days of history: 7d and 14d enabled, 28d and 90d disabled.
		since := eff.AsOf.Add(-20 * 24 * time.Hour)
		eff.HistorySince = &since
		return eff
	})
	browser.Navigate(t, insightsSrv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	browser.Wait(t, `document.querySelector('[data-days="14"]')?.getAttribute('aria-checked') === 'true'`)

	// Active window is 14d (index 1); 28d and 90d are disabled. ArrowRight wraps to 7d (skipping 28d and 90d).
	if got := js(`const w = document.querySelector('.insights-window-switch');
		const btns = [...(w?.querySelectorAll('[role="radio"]') || [])];
		return [w?.getAttribute('role'), btns.length, btns.map(b => b.tabIndex).join(','), Boolean(w?.querySelector('.switch-mark'))].join('|')`); got != "radiogroup|4|-1,0,-1,-1|true" {
		t.Errorf("Insights window switch initial state = %q, want radiogroup|4|-1,0,-1,-1|true", got)
	}
	browser.Eval(t, `(() => {
		const active = document.querySelector('[data-days="14"]');
		active.focus();
		active.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true, cancelable: true }));
	})()`)
	browser.Wait(t, `document.querySelector('[data-days="7"]')?.getAttribute('aria-checked') === 'true'`)
	if got := js(`return [document.activeElement?.dataset.days, document.querySelector('.insights-window-switch')?.dataset.active].join('|')`); got != "7|0" {
		t.Errorf("Insights window switch after ArrowRight = %q, want 7|0", got)
	}
	// ArrowLeft from 7d wraps back to 14d (skipping disabled 90d and 28d).
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true, cancelable: true }))`)
	browser.Wait(t, `document.querySelector('[data-days="14"]')?.getAttribute('aria-checked') === 'true'`)
	if got := js(`return document.activeElement?.dataset.days`); got != "14" {
		t.Errorf("Insights window switch after ArrowLeft = %q, want 14", got)
	}
	for _, step := range []struct{ key, days string }{{"ArrowDown", "7"}, {"ArrowUp", "14"}} {
		if got := js(`const event = new KeyboardEvent('keydown', { key: '` + step.key + `', bubbles: true, cancelable: true });
			document.activeElement.dispatchEvent(event);
			return [event.defaultPrevented, document.activeElement.dataset.days, document.querySelector('[role="radio"][aria-checked="true"]').dataset.days].join('|')`); got != "true|"+step.days+"|"+step.days {
			t.Errorf("Insights window after %s = %q, want prevented, focused and selected %sd", step.key, got, step.days)
		}
	}

	// Insights section switch via ArrowRight/ArrowLeft.
	browser.Eval(t, `(() => {
		const eff = document.querySelector('.insights-switch [data-section-link="efficiency"]');
		eff.focus();
		eff.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true, cancelable: true }));
	})()`)
	browser.WaitSelector(t, `[data-view="evolution"]`)
	if got := js(`return [document.activeElement?.dataset.sectionLink, document.querySelector('.insights-switch')?.dataset.active, location.hash].join('|')`); got != "evolution|1|#/insights/evolution" {
		t.Errorf("Insights section switch after ArrowRight = %q, want evolution|1|#/insights/evolution", got)
	}
	browser.AssertClean(t)

	// 4. Activity: Feed / Decisions nav switch via ArrowRight/ArrowLeft.
	var team atomic.Pointer[domain.TeamView]
	team.Store(feedView(feedLine("d1", "landed", time.Minute, "O1.KR1.W1")))
	actSrv := activityShell(t, &team)
	browser.Navigate(t, actSrv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-view="activity-feed"]`)
	browser.Eval(t, `(() => {
		const feed = document.querySelector('.activity-switch [data-section-link="feed"]');
		feed.focus();
		feed.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true, cancelable: true }));
	})()`)
	browser.WaitSelector(t, `[data-view="decisions"]`)
	if got := js(`return [document.activeElement?.dataset.sectionLink, document.querySelector('.activity-switch')?.dataset.active, location.hash].join('|')`); got != "decisions|1|#/activity/decisions" {
		t.Errorf("Activity switch after ArrowRight = %q, want decisions|1|#/activity/decisions", got)
	}
	browser.AssertClean(t)
}

// TestSwitchBackForwardKeepsChromeAndScroll verifies that browser Back and Forward between
// Efficiency and Evolution (Insights), and between Feed and Decisions (Activity), slide in place
// without rebuilding the page, keeping chrome nodes connected, scroll position, and switch focus.
func TestSwitchBackForwardKeepsChromeAndScroll(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	setViewport(t, browser, 1280, 700, false)

	// Insights: Efficiency -> Evolution -> Back -> Forward.
	insightsSrv := insightsServer(t, func(int) domain.EfficiencyView {
		return liveShapedEfficiency(newGovMockState().efficiency)
	})
	browser.Navigate(t, insightsSrv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)

	browser.Eval(t, `(() => {
		window.__insChrome = [
			document.querySelector('#view-root [data-view="insights"]'),
			document.querySelector('.page-header'),
			document.querySelector('.insights-switch'),
			document.querySelector('.insights-switch .switch-mark'),
		];
		window.scrollTo(0, 120);
		const evo = document.querySelector('[data-section-link="evolution"]');
		evo.focus({ preventScroll: true });
		evo.click();
	})()`)
	browser.WaitSelector(t, `[data-view="evolution"]`)
	if got := js(`return window.__insChrome.every((n) => n && n.isConnected) && document.querySelector('.insights-switch').dataset.active === '1'`); got != "true" {
		t.Fatalf("Insights forward click rebuilt chrome or missed active=1")
	}

	// Browser Back: Evolution -> Efficiency without rebuilding the page.
	browser.Eval(t, `history.back()`)
	browser.WaitSelector(t, `[data-view="efficiency"]`)
	if got := js(`return [
		window.__insChrome.every((n) => n && n.isConnected),
		document.querySelector('.insights-switch').dataset.active,
		document.activeElement?.dataset.sectionLink,
		window.scrollY > 0,
	].join('|')`); got != "true|0|efficiency|true" {
		t.Errorf("Insights after Back = %q, want true|0|efficiency|true", got)
	}

	// Browser Forward: Efficiency -> Evolution without rebuilding the page.
	browser.Eval(t, `history.forward()`)
	browser.WaitSelector(t, `[data-view="evolution"]`)
	if got := js(`return [
		window.__insChrome.every((n) => n && n.isConnected),
		document.querySelector('.insights-switch').dataset.active,
		document.activeElement?.dataset.sectionLink,
	].join('|')`); got != "true|1|evolution" {
		t.Errorf("Insights after Forward = %q, want true|1|evolution", got)
	}

	// Back hides the focused window picker. The destination link must take focus.
	browser.Click(t, `[data-section-link="efficiency"]`)
	browser.WaitSelector(t, `[data-view="efficiency"]`)
	browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "key": "Tab", "windowsVirtualKeyCode": 9}, nil)
	browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "windowsVirtualKeyCode": 9}, nil)
	browser.Wait(t, `document.activeElement.matches('[role="radio"][aria-checked="true"]')`)
	browser.Eval(t, `history.back()`)
	browser.WaitSelector(t, `[data-view="evolution"]`)
	if got := js(`return document.activeElement.dataset.sectionLink || document.activeElement.tagName`); got != "evolution" {
		t.Errorf("focus after Back from the window picker = %q, want evolution", got)
	}
	browser.AssertClean(t)

	// Activity: Feed -> Decisions -> Back -> Forward.
	var team atomic.Pointer[domain.TeamView]
	lines := make([]domain.TeamDecision, 0, 25)
	for i := 1; i <= 25; i++ {
		lines = append(lines, feedLine("d-"+string(rune('a'+i%26))+string(rune('0'+i/10)), "landed", time.Duration(i)*time.Hour, "O1.KR1.W1"))
	}
	team.Store(feedView(lines...))
	actSrv := activityShell(t, &team)
	browser.Navigate(t, actSrv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-view="activity-feed"] .feed-entry`)

	browser.Eval(t, `(() => {
		window.__actChrome = [
			document.querySelector('#view-root [data-view="activity"]'),
			document.querySelector('.page-header'),
			document.querySelector('.activity-switch'),
			document.querySelector('.activity-switch .switch-mark'),
		];
		window.scrollTo(0, 60);
		const dec = document.querySelector('[data-section-link="decisions"]');
		if (window.scrollY !== 60 || dec.getBoundingClientRect().top < 48) throw Error("expected a scrolled Feed with the switch visible");
		dec.focus({ preventScroll: true });
		dec.click();
	})()`)
	browser.WaitSelector(t, `[data-view="decisions"]`)
	if got := browser.EvalInt(t, `window.scrollY`); got != 0 {
		t.Fatalf("empty Decisions should clamp scroll to zero, got %d", got)
	}
	if got := js(`return window.__actChrome.every((n) => n && n.isConnected) && document.querySelector('.activity-switch').dataset.active === '1'`); got != "true" {
		t.Fatalf("Activity click rebuilt chrome or missed active=1")
	}

	// Browser Back: Decisions -> Feed without rebuilding the page.
	browser.Eval(t, `history.back()`)
	browser.WaitSelector(t, `[data-view="activity-feed"]`)
	if got := browser.EvalInt(t, `window.scrollY`); got != 60 {
		t.Errorf("Feed scroll after Back = %d, want 60", got)
	}
	if got := js(`return [
		window.__actChrome.every((n) => n && n.isConnected),
		document.querySelector('.activity-switch').dataset.active,
		document.activeElement?.dataset.sectionLink,
	].join('|')`); got != "true|0|feed" {
		t.Errorf("Activity after Back = %q, want true|0|feed", got)
	}

	// Browser Forward: Feed -> Decisions without rebuilding the page.
	browser.Eval(t, `history.forward()`)
	browser.WaitSelector(t, `[data-view="decisions"]`)
	if got := js(`return [
		window.__actChrome.every((n) => n && n.isConnected),
		document.querySelector('.activity-switch').dataset.active,
		document.activeElement?.dataset.sectionLink,
	].join('|')`); got != "true|1|decisions" {
		t.Errorf("Activity after Forward = %q, want true|1|decisions", got)
	}
	browser.AssertClean(t)
}

// TestInsightsSwitchDoesNotJumpOnPhone verifies that switching from Efficiency to Evolution on a
// 390px phone viewport leaves the Insights switch at the exact same vertical position instead of
// pulling it upward when the window picker hides.
func TestInsightsSwitchDoesNotJumpOnPhone(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	setViewport(t, browser, 390, 844, true)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		return liveShapedEfficiency(newGovMockState().efficiency)
	})
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)

	topBefore := browser.EvalInt(t, `Math.round(document.querySelector('.insights-switch').getBoundingClientRect().top)`)
	winTop := browser.EvalInt(t, `Math.round(document.querySelector('[data-days="28"]').getBoundingClientRect().top)`)
	if winTop <= topBefore {
		t.Errorf("window picker top (%d) should sit below the section switch (%d)", winTop, topBefore)
	}

	browser.Eval(t, `document.querySelector('[data-section-link="evolution"]').click()`)
	browser.WaitSelector(t, `[data-view="evolution"]`)
	topAfter := browser.EvalInt(t, `Math.round(document.querySelector('.insights-switch').getBoundingClientRect().top)`)
	if math.Abs(float64(topAfter-topBefore)) > 1 {
		t.Errorf("Insights switch jumped on phone: top before = %d, top after = %d (delta %dpx)", topBefore, topAfter, topAfter-topBefore)
	}

	// Quick second click reverses cleanly back to Efficiency without a wrong end state.
	browser.Eval(t, `(() => {
		document.querySelector('[data-section-link="efficiency"]').click();
		document.querySelector('[data-section-link="evolution"]').click();
		document.querySelector('[data-section-link="efficiency"]').click();
	})()`)
	browser.WaitSelector(t, `[data-view="efficiency"]`)
	if got := browser.EvalString(t, `document.querySelector('.insights-switch').dataset.active + '|' + location.hash`); got != "0|#/insights/efficiency" {
		t.Errorf("after rapid toggle = %q, want 0|#/insights/efficiency", got)
	}

	// Reduced motion disables the switch mark transform transition immediately.
	browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
	if got := browser.EvalString(t, `(() => {
		const cs = getComputedStyle(document.querySelector('.insights-switch .switch-mark'));
		return String(!cs.transitionProperty.includes('transform') && parseFloat(cs.transitionDuration) <= 0.001);
	})()`); got != "true" {
		t.Errorf("reduced motion switch-mark still transitions transform: %s", browser.EvalString(t, `(() => { const cs = getComputedStyle(document.querySelector('.insights-switch .switch-mark')); return cs.transitionProperty + ' / ' + cs.transitionDuration; })()`))
	}
	browser.AssertClean(t)
}
