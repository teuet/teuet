package webui_test

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
