package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

func TestPageFaultJoinHomeLeavesJoin(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := signedInNonWorkServer(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/join")
	browser.WaitSelector(t, `[data-view="join"]`)
	browser.AssertClean(t)

	href := browser.EvalString(t, `(() => {
		const a = [...document.querySelectorAll('[data-view="join"] a')].find((el) => el.textContent.includes("Go to the app"));
		return a ? a.getAttribute("href") : "";
	})()`)
	if href == "#/work" || href == "" {
		t.Fatalf("join home link href = %q, want path leaving /join", href)
	}

	browser.Eval(t, `(() => {
		const a = [...document.querySelectorAll('[data-view="join"] a')].find((el) => el.textContent.includes("Go to the app"));
		a.click();
	})()`)
	browser.Wait(t, `location.pathname === "/" && !document.querySelector('[data-view="join"]')`)
	browser.AssertClean(t)
}

func TestPageFaultJoinLanguageAndThemeControls(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	for _, url := range []string{
		srv.URL + "/join#member=alice&token=test-invite-token-0123456789abcdef",
		srv.URL + "/join",
	} {
		browser.Navigate(t, url)
		browser.WaitSelector(t, `[data-view="join"]`)
		browser.AssertClean(t)

		if browser.EvalString(t, `String(document.querySelector(".topbar"))`) != "null" {
			t.Fatalf("%s: expected no signed-in topbar on /join", url)
		}
		if browser.Eval(t, `Boolean(document.getElementById("btn-lang") && document.getElementById("btn-theme"))`) != true {
			t.Fatalf("%s: join page missing #btn-lang or #btn-theme controls", url)
		}

		// Both presses must work from a single focus on the language button.
		browser.Eval(t, `document.getElementById("btn-lang").focus()`)
		for _, lang := range []string{"zh", "en"} {
			browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "text": "\r"}, nil)
			browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
			browser.Wait(t, `document.documentElement.lang === "`+lang+`"`)
			if lang == "zh" {
				if heading := browser.EvalString(t, `document.querySelector('[data-view="join"] h1')?.textContent || ""`); !strings.Contains(heading, "加入") {
					t.Fatalf("%s: language toggle did not translate join heading: %q", url, heading)
				}
			}
			if focus := browser.EvalString(t, `document.activeElement.id || document.activeElement.tagName`); focus != "btn-lang" {
				t.Fatalf("%s: focus after switching to %s = %q, want btn-lang", url, lang, focus)
			}
		}

		// Toggle theme and verify persistence.
		before := browser.EvalString(t, `document.documentElement.dataset.theme || ""`)
		browser.Click(t, "#btn-theme")
		browser.Wait(t, `Boolean(document.documentElement.dataset.theme)`)
		after := browser.EvalString(t, `document.documentElement.dataset.theme`)
		if after == before || (after != "light" && after != "dark") {
			t.Fatalf("%s: theme toggle did not switch theme (before=%q after=%q)", url, before, after)
		}
		if saved := browser.EvalString(t, `localStorage.getItem("teuet.theme") || ""`); saved != after {
			t.Fatalf("%s: theme choice not saved in localStorage (got %q, want %q)", url, saved, after)
		}
		// Reset theme for next iteration.
		browser.Eval(t, `localStorage.removeItem("teuet.theme"); delete document.documentElement.dataset.theme;`)
	}
}

func TestPageFaultDetailPanelDoesNotShiftViewRoot(t *testing.T) {
	t.Parallel()
	p := openDetailPage(t, newDetailFixture(), "#/work", 800)
	setViewport(t, p.Page, 1920, 800, false)

	beforeLeft := p.Eval(t, `document.querySelector(".view-root").getBoundingClientRect().left`).(float64)
	beforeMargin := p.EvalString(t, `getComputedStyle(document.querySelector(".view-root")).marginRight`)
	transitionProp := p.EvalString(t, `getComputedStyle(document.querySelector(".view-root")).transitionProperty`)
	if strings.Contains(transitionProp, "margin-right") {
		t.Fatalf(".view-root still transitions margin-right: %q", transitionProp)
	}

	p.open("O4.KR2.W8", "")
	p.WaitSelector(t, `[data-item-panel]`)

	afterLeft := p.Eval(t, `document.querySelector(".view-root").getBoundingClientRect().left`).(float64)
	afterMargin := p.EvalString(t, `getComputedStyle(document.querySelector(".view-root")).marginRight`)
	if math.Abs(afterLeft-beforeLeft) > 0.5 || afterMargin != beforeMargin {
		t.Fatalf("opening item detail shifted .view-root: left %.1f->%.1f, marginRight %s->%s", beforeLeft, afterLeft, beforeMargin, afterMargin)
	}
}

func signedInNonWorkServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/demo/config", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]bool{"demo": false})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"auth": map[string]any{
				"principal": map[string]any{"id": "alice", "kind": "human"},
				"owner":     "alice",
			},
		})
	})
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "contract_version": 6})
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"owner": []any{}, "l3": []any{}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"contract_version": 6, "lanes": []any{}, "lines": []any{}})
	})
	mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"contract_version": 6, "entries": []any{}, "members": []any{}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestPageFaultTopbarStableBetweenShortAndLongPages(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := signedInNonWorkServer(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 1280, 800, false)

	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-view="activity"]`)
	browser.AssertClean(t)

	gutter := browser.EvalString(t, `getComputedStyle(document.documentElement).scrollbarGutter`)
	if gutter != "stable" {
		t.Fatalf("html scrollbar-gutter = %q, want stable", gutter)
	}

	shortRight := browser.Eval(t, `document.getElementById("account-menu").getBoundingClientRect().right`).(float64)
	shortWidth := browser.Eval(t, `document.querySelector(".topbar").getBoundingClientRect().width`).(float64)

	// Make the page taller than the viewport so a vertical scrollbar appears.
	browser.Eval(t, `(() => {
		const spacer = document.createElement("div");
		spacer.id = "test-tall-spacer";
		spacer.style.height = "2000px";
		document.getElementById("view-root").appendChild(spacer);
	})()`)
	browser.Wait(t, `document.documentElement.scrollHeight > innerHeight + 500`)

	longRight := browser.Eval(t, `document.getElementById("account-menu").getBoundingClientRect().right`).(float64)
	longWidth := browser.Eval(t, `document.querySelector(".topbar").getBoundingClientRect().width`).(float64)

	if math.Abs(longRight-shortRight) > 0.5 || math.Abs(longWidth-shortWidth) > 0.5 {
		t.Fatalf("topbar shifted between short and long page: width %.1f->%.1f, account-menu right %.1f->%.1f", shortWidth, longWidth, shortRight, longRight)
	}
}

func TestPageFaultHiddenPagePausesAllSpinners(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := signedInNonWorkServer(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	// Activity page (not Work): observeLiveMotion is not running here.
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-view="activity"]`)
	browser.AssertClean(t)

	// Mount a standard .loading-state spinner outside .work.
	browser.Eval(t, `(() => {
		const el = document.createElement("div");
		el.id = "test-spinner";
		el.className = "loading-state";
		el.textContent = "Loading…";
		document.getElementById("view-root").appendChild(el);
	})()`)

	if state := browser.EvalString(t, `getComputedStyle(document.getElementById("test-spinner"), "::before").animationPlayState`); state != "running" {
		t.Fatalf("spinner animationPlayState while visible = %q, want running", state)
	}

	browser.Eval(t, `(() => {
		Object.defineProperty(document, "visibilityState", { configurable: true, value: "hidden" });
		document.dispatchEvent(new Event("visibilitychange"));
	})()`)

	if hiddenAttr := browser.EvalString(t, `document.documentElement.dataset.pageHidden || ""`); hiddenAttr != "true" {
		t.Fatalf("html[data-page-hidden] while hidden = %q, want true", hiddenAttr)
	}
	if state := browser.EvalString(t, `getComputedStyle(document.getElementById("test-spinner"), "::before").animationPlayState`); state != "paused" {
		t.Fatalf("spinner outside Work animationPlayState while hidden = %q, want paused", state)
	}

	browser.Eval(t, `(() => {
		Object.defineProperty(document, "visibilityState", { configurable: true, value: "visible" });
		document.dispatchEvent(new Event("visibilitychange"));
	})()`)
	if state := browser.EvalString(t, `getComputedStyle(document.getElementById("test-spinner"), "::before").animationPlayState`); state != "running" {
		t.Fatalf("spinner animationPlayState after returning visible = %q, want running", state)
	}
}

func TestPageFaultLinkedAskRingFollowsFocusOnly(t *testing.T) {
	t.Parallel()
	askDeepLinkBrowsers(t, false, func(t *testing.T, page *cdp.Page, link string, writes *atomic.Int32) {
		page.Navigate(t, link+askTarget)
		waitForLinkedAsk(t, page)

		if inlineOutline := page.EvalString(t, `document.querySelector('[data-ask-target]').style.outline`); inlineOutline != "" {
			t.Fatalf("linked ask still sets inline outline: %q", inlineOutline)
		}

		// Move focus to one of the option buttons; the article's focus ring must disappear.
		page.Eval(t, `document.querySelector('[data-ask-target] [data-option]').focus()`)
		page.Wait(t, `document.activeElement !== document.querySelector('[data-ask-target]')`)
		if style := page.EvalString(t, `getComputedStyle(document.querySelector('[data-ask-target]')).outlineStyle`); style != "none" {
			t.Fatalf("linked ask kept outline after losing focus: outlineStyle = %q, want none", style)
		}
		requireAskWrites(t, writes, 0)
	})
}

func TestPageFaultsFirstGlanceChinese(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	estimated := domain.BasisEstimated
	effNote := "cache_writes_priced_as_input, missing shared run cost: missing token breakdown (94), no price declared (84), missing shared supervisor usage: no price declared (3)"
	fleetNote := "403/1133 items priced, cache_writes_priced_as_input, missing shared run cost: missing token breakdown (94), no price declared (84)"
	longTitle := "Verify that the branch no longer has stale refs after a failed merge. Keep the full title visible on wide screens without cutting it short"

	mock := newGovMockState()
	eff := coverageShapedEfficiency(mock.efficiency)
	eff.AsOf = now
	eff.Primary[0].Reading = domain.Reading[float64]{Value: ptrFloat(6.07), Basis: &estimated, Freshness: &now, Note: effNote}
	eff.Primary[0].Ratio = &domain.MetricRatio{Numerator: 403, Denominator: 1133}
	eff.Primary[0].SampleSize = 1133
	evo := mock.evolution
	evo.AsOf = now
	evo.Evidence = domain.Evidence{EventCount: 12}

	fleetView := fleetFixture(true)
	fleetView.AsOf = now

	teamView := domain.TeamView{
		ContractVersion:      domain.ReadContractVersion,
		AsOf:                 now,
		CostPerConfirmedItem: domain.Reading[float64]{Value: ptrFloat(6.07), Basis: &estimated, Freshness: &now, Note: fleetNote},
		CostWindowDays:       28,
		Decisions: domain.TeamPage[domain.TeamDecision]{
			Total: 1,
			Items: []domain.TeamDecision{{
				ID: "dec-1", Actor: "alice", Kind: "landed", At: now.Add(-15 * time.Minute), Total: 1,
				Items: []domain.TeamDecisionItem{{DossierID: "d-1", Handle: "O1.KR1.W1", Title: longTitle}},
			}},
		},
	}

	attentionView := domain.AttentionView{
		Owner: []domain.StatusLine{{
			Group: domain.StatusNeedsYou, Ref: "ask-retry", Handle: "O1.KR1.W1", Title: "Retry work?",
			Why: "ask", Next: "answer", Question: "Rework limit reached. Retry or cancel?", Since: now.Add(-5 * time.Minute),
			Ask: &domain.Ask{ID: "ask-retry", Kind: domain.AskProductTradeoff, Addressee: "alice", Options: []string{"rerun_check", "retry", "cancel", "custom_keep"}},
		}, {
			Group: domain.StatusNeedsYou, Ref: "ask-back", Handle: "O1.KR1.W2", DossierID: "d-2",
			Why: "ask", Next: "answer", Question: "The item is missing a header.", Since: now,
			Ask: &domain.Ask{ID: "ask-back", Kind: domain.AskProductTradeoff, Addressee: "alice",
				RootCauseKey: domain.AboutWorkBack.Key("d-2:bob"), Options: []string{"change", "open_item", "explain"}},
		}},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/demo/config", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]bool{"demo": false})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice"},
		})
	})
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "contract_version": domain.ReadContractVersion})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"contract_version": domain.ReadContractVersion, "lanes": []any{}, "lines": []any{}})
	})
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"contract_version": domain.ReadContractVersion, "objectives": []any{}, "key_results": []any{}, "dossiers": []any{}})
	})
	mux.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, fleetView)
	})
	mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, teamView)
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, attentionView)
	})
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, eff)
	})
	mux.HandleFunc("/api/v1/views/evolution", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, evo)
	})
	mux.HandleFunc("/api/v1/rules", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, []any{})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "UTC"}, nil)
	browser.Call(t, "Page.enable", nil, nil)
	browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": `if (location.protocol.startsWith('http') && !localStorage.getItem('teuet.lang')) localStorage.setItem('teuet.lang', 'zh');`,
	}, nil)

	// 1. Evolution .evidence-link on 390px: keeps 44px touch height, draws no box frame.
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, srv.URL+"/#/insights/evolution")
	browser.WaitSelector(t, `[data-view="evolution"] .evidence-link`)
	var evLink struct {
		Height      float64 `json:"height"`
		BoxShadow   string  `json:"boxShadow"`
		BorderWidth string  `json:"borderWidth"`
	}
	rawEv := browser.EvalString(t, `(() => {
		const el = document.querySelector('[data-view="evolution"] .evidence-link');
		const cs = getComputedStyle(el);
		return JSON.stringify({ height: el.getBoundingClientRect().height, boxShadow: cs.boxShadow, borderWidth: cs.borderTopWidth });
	})()`)
	if err := json.Unmarshal([]byte(rawEv), &evLink); err != nil {
		t.Fatal(err)
	}
	if evLink.Height < 44 {
		t.Errorf("Evolution .evidence-link touch height = %.1fpx, want >= 44", evLink.Height)
	}
	if evLink.BoxShadow != "none" || evLink.BorderWidth != "0px" {
		t.Errorf("Evolution .evidence-link draws a frame over its 44px touch area: boxShadow=%q borderWidth=%q", evLink.BoxShadow, evLink.BorderWidth)
	}

	// 2 & 3a. Efficiency .pill-estimated in .kpi-block + Chinese cost note with unfolding.
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-verdict="cost_per_confirmed_dossier"] .pill-estimated`)
	var pillGeom struct {
		PillW  float64 `json:"pillW"`
		BlockW float64 `json:"blockW"`
	}
	rawPill := browser.EvalString(t, `(() => {
		const block = document.querySelector('[data-verdict="cost_per_confirmed_dossier"]');
		const pill = block.querySelector('.pill-estimated');
		return JSON.stringify({ pillW: pill.getBoundingClientRect().width, blockW: block.getBoundingClientRect().width });
	})()`)
	if err := json.Unmarshal([]byte(rawPill), &pillGeom); err != nil {
		t.Fatal(err)
	}
	if pillGeom.PillW > 96 || pillGeom.PillW >= pillGeom.BlockW*0.6 {
		t.Errorf("Efficiency .pill-estimated stretched across .kpi-block: pill=%.1fpx block=%.1fpx", pillGeom.PillW, pillGeom.BlockW)
	}
	effVerdictBefore := browser.EvalString(t, `document.querySelector('[data-verdict="cost_per_confirmed_dossier"]').innerText`)
	for _, want := range []string{"缓存写入按输入价格计算", "缺少共享运行成本：缺少令牌用量明细（94），未声明价格（84）"} {
		if !strings.Contains(effVerdictBefore, want) {
			t.Errorf("Efficiency verdict missing zh cost note %q in %q", want, effVerdictBefore)
		}
	}
	for _, leak := range []string{"cache_writes_priced_as_input", "missing shared run cost", "missing token breakdown", "no price declared"} {
		if strings.Contains(effVerdictBefore, leak) {
			t.Errorf("Efficiency verdict leaks raw English %q in %q", leak, effVerdictBefore)
		}
	}
	if browser.EvalString(t, `String(document.querySelector('[data-verdict="cost_per_confirmed_dossier"] details.reason-more')?.open)`) != "false" {
		t.Errorf("Efficiency 3rd cost note clause should start folded in details.reason-more")
	}
	// Inspect the actual keyframes in the click task, including an immediate reversal.
	motion := browser.EvalString(t, `(() => {
		const note = document.querySelector('[data-verdict="cost_per_confirmed_dossier"] details.reason-more');
		const summary = note.querySelector('summary');
		const frames = [];
		for (let i = 0; i < 3; i++) {
			summary.click();
			frames.push(...note.getAnimations({subtree: true}).flatMap(a => a.effect.getKeyframes()));
		}
		const keys = new Set(frames.flatMap(f => Object.keys(f)));
		return [...keys].filter(k => !['offset', 'computedOffset', 'easing', 'composite'].includes(k)).sort().join(',');
	})()`)
	if motion != "opacity" {
		t.Errorf("cost note animated properties = %q, want opacity", motion)
	}
	browser.Wait(t, `document.querySelector('[data-verdict="cost_per_confirmed_dossier"] details.reason-more').open === true`)
	effVerdictAfter := browser.EvalString(t, `document.querySelector('[data-verdict="cost_per_confirmed_dossier"]').innerText`)
	if !strings.Contains(effVerdictAfter, "缺少共享主管用量：未声明价格（3）") {
		t.Errorf("Efficiency unfolded cost note missing 3rd clause in %q", effVerdictAfter)
	}

	// 3b. Fleet cost note in Chinese: first two shown, 3rd on unfolding.
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-cost`)
	if height := browser.Eval(t, `document.querySelector('.fleet-cost details.reason-more summary').getBoundingClientRect().height`).(float64); height < 44 {
		t.Errorf("Fleet cost note touch height = %.1fpx, want >= 44", height)
	}
	fleetBefore := browser.EvalString(t, `document.querySelector('[data-view="fleet"] .fleet-cost').innerText`)
	for _, want := range []string{"1133 个工作项中有 403 个成本已知", "缓存写入按输入价格计算"} {
		if !strings.Contains(fleetBefore, want) {
			t.Errorf("Fleet cost note missing %q in %q", want, fleetBefore)
		}
	}
	for _, leak := range []string{"items priced", "cache_writes_priced_as_input", "missing shared run cost"} {
		if strings.Contains(fleetBefore, leak) {
			t.Errorf("Fleet cost note leaks raw English %q in %q", leak, fleetBefore)
		}
	}
	if browser.EvalString(t, `String(document.querySelector('[data-view="fleet"] .fleet-cost details.reason-more')?.open)`) != "false" {
		t.Errorf("Fleet 3rd cost note clause should start folded in details.reason-more")
	}
	browser.Click(t, `[data-view="fleet"] .fleet-cost details.reason-more summary`)
	browser.Wait(t, `document.querySelector('[data-view="fleet"] .fleet-cost details.reason-more').open === true`)
	fleetAfter := browser.EvalString(t, `document.querySelector('[data-view="fleet"] .fleet-cost').innerText`)
	if !strings.Contains(fleetAfter, "缺少共享运行成本：缺少令牌用量明细（94），未声明价格（84）") {
		t.Errorf("Fleet unfolded cost note missing 3rd clause in %q", fleetAfter)
	}
	// Clicking again folds it back cleanly.
	browser.Click(t, `[data-view="fleet"] .fleet-cost details.reason-more summary`)
	browser.Wait(t, `document.querySelector('[data-view="fleet"] .fleet-cost details.reason-more').open === false`)

	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		snap := func(name string) {
			if err := os.WriteFile(filepath.Join(dir, name+".png"), browser.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, theme := range []string{"light", "dark"} {
			browser.Eval(t, fmt.Sprintf(`localStorage.setItem('teuet.theme', %q); document.documentElement.dataset.theme = %q;`, theme, theme))
			for _, vp := range []struct {
				w      int
				mobile bool
			}{{1280, false}, {390, true}} {
				setViewport(t, browser, vp.w, 844, vp.mobile)
				for _, pg := range []struct{ name, hash, wait string }{
					{"evo", "#/insights/evolution", `[data-view="evolution"] .evidence-link`},
					{"eff", "#/insights/efficiency", `[data-verdict="cost_per_confirmed_dossier"] .pill-estimated`},
					{"fleet", "#/fleet", `[data-view="fleet"] .fleet-cost`},
					{"decisions", "#/activity/decisions", `[data-attention-item] [data-option="retry"]`},
					{"feed", "#/activity", `[data-key="decision:dec-1"] .feed-title`},
				} {
					browser.Navigate(t, srv.URL+"/"+pg.hash)
					browser.WaitSelector(t, pg.wait)
					if overflow := browser.EvalString(t, `String(document.documentElement.scrollWidth > innerWidth)`); overflow != "false" {
						t.Errorf("%s %s %dpx has horizontal overflow", pg.name, theme, vp.w)
					}
					snap(fmt.Sprintf("%s-%s-%d", pg.name, theme, vp.w))
				}
			}
		}
		browser.Eval(t, `localStorage.removeItem('teuet.theme'); delete document.documentElement.dataset.theme;`)
		setViewport(t, browser, 1280, 900, false)
	}

	setViewport(t, browser, 1280, 900, false)
	// 4. Decisions ask options in Chinese (known translated, unknown kept verbatim).
	browser.Navigate(t, srv.URL+"/#/activity/decisions")
	browser.WaitSelector(t, `[data-attention-item] [data-option="retry"]`)
	options := `(option => JSON.stringify([...document.querySelector('[data-option="' + option + '"]').closest('[data-attention-item]').querySelectorAll('[data-option]')].map(b => [b.dataset.option, b.textContent])))`
	gotOpts := browser.EvalString(t, options+`("retry")`)
	if got := browser.EvalString(t, options+`("open_item")`); got != `[["change","修改"],["open_item","新建工作项"],["explain","解释"]]` {
		t.Errorf("Decisions zh work return options = %s", got)
	}
	wantOpts := `[["rerun_check","重跑检查"],["retry","重试"],["cancel","取消"],["custom_keep","custom_keep"]]`
	if gotOpts != wantOpts {
		t.Errorf("Decisions zh ask options = %s, want %s", gotOpts, wantOpts)
	}

	// 5 & 6. Feed day label in Chinese + full title with CSS ellipsis.
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:dec-1"] .feed-title`)
	dayText := browser.EvalString(t, `document.querySelector('.feed-day-label').textContent`)
	if !strings.Contains(dayText, "12月31日") || !strings.Contains(dayText, "周四") || strings.Contains(dayText, "Thu") || strings.Contains(dayText, "Dec") {
		t.Errorf("Feed zh day label = %q, want Chinese date without English month/weekday", dayText)
	}
	feedTitle := strings.TrimSpace(browser.EvalString(t, `document.querySelector('[data-key="decision:dec-1"] .feed-title').textContent`))
	if feedTitle != longTitle {
		t.Errorf("Feed title was cut in DOM:\n got: %q\nwant: %q", feedTitle, longTitle)
	}
	ellipsisStyle := browser.EvalString(t, `(() => {
		const cs = getComputedStyle(document.querySelector('[data-key="decision:dec-1"] .feed-title'));
		return [cs.overflowX, cs.textOverflow, cs.whiteSpace].join("|");
	})()`)
	if ellipsisStyle != "hidden|ellipsis|nowrap" {
		t.Errorf("Feed .feed-title CSS = %q, want hidden|ellipsis|nowrap", ellipsisStyle)
	}

	// Switch to English and confirm day label & ask options stay clean in English too.
	browser.Eval(t, `localStorage.setItem('teuet.lang', 'en')`)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `html[lang="en"] .feed-day-label`)
	enDay := browser.EvalString(t, `document.querySelector('.feed-day-label').textContent`)
	if !strings.Contains(enDay, "Thu 31 Dec") {
		t.Errorf("Feed en day label = %q, want Thu 31 Dec", enDay)
	}
	browser.Navigate(t, srv.URL+"/#/activity/decisions")
	browser.WaitSelector(t, `html[lang="en"] [data-attention-item] [data-option="retry"]`)
	gotEnOpts := browser.EvalString(t, options+`("retry")`)
	if got := browser.EvalString(t, options+`("open_item")`); got != `[["change","Change"],["open_item","Open item"],["explain","Explain"]]` {
		t.Errorf("Decisions en work return options = %s", got)
	}
	wantEnOpts := `[["rerun_check","Rerun check"],["retry","Retry"],["cancel","Cancel"],["custom_keep","custom_keep"]]`
	if gotEnOpts != wantEnOpts {
		t.Errorf("Decisions en ask options = %s, want %s", gotEnOpts, wantEnOpts)
	}
	browser.AssertClean(t)
	_ = fmt.Sprint
}
