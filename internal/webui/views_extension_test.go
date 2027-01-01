package webui_test

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

type extensionMember struct{ kernel.Service }

func (extensionMember) AuthenticateToken(context.Context, domain.Hash) (domain.AuthenticatedPrincipal, error) {
	return domain.AuthenticatedPrincipal{Owner: "alice", Principal: domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}}, nil
}

// Keep the portal fixtures for ledger reads and use the real authenticated proxy for pages.
func extensionPortal(t *testing.T, entries ...string) string {
	t.Helper()
	portal := newPortalServer(t)
	proxy, err := api.NewServer(api.Config{Service: extensionMember{}, PortalExtensions: entries, WebUI: portal.Config.Handler})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", portal.Config.Handler)
	mux.Handle("/", proxy.Handler(api.TransportHTTP))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Cleanup(server.CloseClientConnections)
	return server.URL
}

func extensionBrowser(t *testing.T) *cdp.Page {
	t.Helper()
	b, cancel := workBrowser(t)
	t.Cleanup(cancel)
	b.Call(t, "Network.setExtraHTTPHeaders", map[string]any{"headers": map[string]string{"Authorization": "Bearer human-secret"}}, nil)
	return b
}

const extensionTab = ".nav-tab[data-view=ext]"
const extensionFrame = ".extension-body iframe:not([hidden])"

func TestExtensionTab(t *testing.T) {
	b := extensionBrowser(t)
	b.Navigate(t, extensionPortal(t)+"/#/ext/missing/")
	b.WaitSelector(t, ".w-row")
	if b.Eval(t, `document.querySelectorAll(".nav-tab").length !== 4 || location.hash !== "#/work"`) == true {
		t.Fatal("unregistered extension accessible")
	}
	var offline atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><p>%s</p><a href="/x/checks/next">Next</a>`, r.URL.RequestURI())
	}))
	defer backend.Close()
	first := "reports=" + backend.URL
	b.Navigate(t, extensionPortal(t, first)+"/#/work")
	b.WaitSelector(t, extensionTab)
	b.Click(t, extensionTab)
	b.WaitSelector(t, extensionFrame)
	if b.Eval(t, `document.querySelector(".extension-tabs") || document.querySelector(".extension-source").textContent !== "reports · Team extension · Non-ledger data"`) != false {
		t.Fatal("single extension must have a named source and no switch")
	}
	base := extensionPortal(t, first, "checks="+backend.URL)
	b.Navigate(t, base+"/#/ext/checks/a/b?filter=one")
	b.WaitSelector(t, extensionFrame)
	b.Wait(t, `document.querySelector("iframe").contentDocument.querySelector("p").innerText === "/a/b?filter=one"`)
	b.Eval(t, `window.originalFrame = document.querySelector("iframe");
		originalFrame.contentWindow.history.pushState({}, "", "/x/checks/filter")`)
	if got := b.EvalString(t, "location.hash"); got != "#/ext/checks/filter" {
		t.Fatalf("pushState left the portal at %q", got)
	}
	b.Eval(t, `document.querySelector("iframe").contentWindow.history.replaceState({}, "", "/x/checks/filtered?state=one")`)
	b.Wait(t, `location.hash === "#/ext/checks/filtered?state=one"`)
	b.Eval(t, "history.back()")
	b.Wait(t, `location.hash === "#/ext/checks/a/b?filter=one"`)
	b.Eval(t, "history.forward()")
	b.Wait(t, `location.hash === "#/ext/checks/filtered?state=one"`)
	if b.Eval(t, `originalFrame !== document.querySelector("iframe")`) == true {
		t.Fatal("history traversal replaced the extension frame")
	}
	b.Eval(t, "history.back()")
	b.Wait(t, `location.hash === "#/ext/checks/a/b?filter=one"`)
	b.Eval(t, `document.querySelector("iframe").contentDocument.querySelector("a").click()`)
	b.Wait(t, `location.hash === "#/ext/checks/next"`)
	b.Eval(t, "history.back()")
	b.Wait(t, `location.hash === "#/ext/checks/a/b?filter=one"`)
	b.Click(t, "#btn-lang")
	b.Wait(t, `document.querySelector(".extension-source")?.textContent === "团队扩展 · 非账本数据" && document.querySelector("iframe")?.contentDocument?.documentElement.lang === "zh"`)
	b.Click(t, "#btn-theme")
	b.Wait(t, `document.querySelector("iframe")?.contentDocument?.documentElement.dataset.theme === document.documentElement.dataset.theme`)
	b.Eval(t, "window.beforeReload = true")
	b.Call(t, "Page.reload", map[string]any{}, nil)
	b.Wait(t, "!window.beforeReload")
	b.WaitSelector(t, extensionFrame)
	b.Wait(t, `document.querySelector("iframe").contentDocument.querySelector("p").innerText === "/a/b?filter=one"`)
	offline.Store(true)
	b.Click(t, ".extension-tabs a:first-of-type")
	b.Wait(t, `document.querySelector(".error-state-msg")?.textContent === "reports 暂时连不上" && document.querySelector(".extension-tabs a[aria-current]").textContent === "reports"`)
	offline.Store(false)
	b.Click(t, ".error-state button")
	b.WaitSelector(t, extensionFrame)
	b.Eval(t, "history.back()")
	b.Wait(t, `location.hash === "#/ext/checks/a/b?filter=one" && document.querySelector("iframe")?.contentDocument?.querySelector("p")?.innerText === "/a/b?filter=one"`)
	b.Click(t, ".nav-tab[data-view=work]")
	b.WaitSelector(t, ".w-row")
	b.Click(t, extensionTab)
	b.WaitSelector(t, extensionFrame)
	b.Wait(t, `location.hash === "#/ext/checks/a/b?filter=one"`)
	b.Eval(t, `window.dispatchEvent(new KeyboardEvent("keydown", {key:"k", ctrlKey:true}))`)
	b.SetInput(t, ".palette-input", "reports")
	b.Click(t, ".palette-item.is-active")
	b.Wait(t, `location.hash === "#/ext/reports/"`)
	b.AssertClean(t)
}

func slowExtension(t *testing.T) (string, chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow/" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<!doctype html><link rel=stylesheet href=/portal.css><p>Team</p>")
	}))
	t.Cleanup(backend.Close)
	return extensionPortal(t, "one="+backend.URL, "two="+backend.URL+"/slow"), release
}

func TestExtensionSwitchKeeps(t *testing.T) {
	b := extensionBrowser(t)
	base, release := slowExtension(t)
	setViewport(t, b, 390, 844, true)
	b.Navigate(t, base+"/#/ext/one/")
	b.WaitSelector(t, extensionFrame)
	b.Eval(t, `(() => {
		document.documentElement.dataset.theme = "dark";
		const start = document.startViewTransition.bind(document);
		window.swaps = 0;
		document.startViewTransition = fn => { window.swaps++; return start(fn); };
	})()`)
	b.Click(t, ".extension-tabs a:last-of-type")
	b.WaitSelector(t, "iframe[title=two]")
	if b.Eval(t, `(() => {
		const old = document.querySelector("iframe[title=one]");
		const next = document.querySelector("iframe[title=two]");
		return old?.contentDocument.body.innerText === "Team" && old.offsetHeight > 0 &&
			getComputedStyle(next).visibility === "hidden" && swaps === 0;
	})()`) != true {
		t.Error("old page disappeared while the next page was loading")
	}
	close(release)
	b.Wait(t, `document.querySelector("iframe:not([hidden])")?.title === "two"`)
	if b.EvalInt(t, "swaps") != 1 {
		t.Error("expected one view transition on replacement")
	}
	b.AssertClean(t)
}

func TestExtensionFirstLoad(t *testing.T) {
	b := extensionBrowser(t)
	base, release := slowExtension(t)
	setViewport(t, b, 390, 844, true)
	b.Navigate(t, base+"/#/ext/two/")
	b.WaitSelector(t, ".extension-body .skeleton-stack")
	if b.Eval(t, `(() => {
		const area = document.querySelector(".extension-body").getBoundingClientRect();
		window.contentTop = area.top;
		return area.bottom === innerHeight - parseFloat(getComputedStyle(document.querySelector("main")).paddingBottom);
	})()`) != true {
		t.Error("first load did not fill the content area")
	}
	close(release)
	b.WaitSelector(t, extensionFrame)
	if b.Eval(t, "document.querySelector('iframe').getBoundingClientRect().top !== contentTop") == true {
		t.Error("content moved when the frame appeared")
	}
	b.AssertClean(t)
}

func TestExtensionMotion(t *testing.T) {
	b := extensionBrowser(t)
	base, release := slowExtension(t)
	b.Navigate(t, base+"/#/insights")
	b.WaitSelector(t, ".insights-body [data-view=efficiency]")
	b.WaitSelector(t, extensionTab)
	b.Eval(t, `(() => {
		const start = document.startViewTransition.bind(document);
		window.swaps = 0;
		document.startViewTransition = fn => { window.swaps++; return start(fn); };
	})()`)
	b.Click(t, extensionTab)
	b.WaitSelector(t, extensionFrame)
	b.Eval(t, `(() => {
		const body = document.querySelector(".extension-body");
		window.heightBefore = body.offsetHeight;
		window.heights = [];
		new ResizeObserver(() => heights.push(body.offsetHeight)).observe(body);
	})()`)
	b.Click(t, ".extension-tabs a:last-of-type")
	b.WaitSelector(t, "iframe[title=two]")
	close(release)
	b.Wait(t, `document.querySelector("iframe:not([hidden])")?.title === "two"`)
	if b.Eval(t, "heights.some(height => height !== heightBefore)") == true {
		t.Fatal("frame area resized while switching")
	}
	b.Click(t, ".nav-tab[data-view=work]")
	b.WaitSelector(t, ".w-row")
	if got := b.EvalInt(t, "swaps"); got != 3 {
		t.Fatalf("expected transitions into, within and out of Extensions, got %d", got)
	}
	b.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
	b.Click(t, extensionTab)
	b.WaitSelector(t, extensionFrame)
	b.Click(t, ".extension-tabs a:first-of-type")
	b.Wait(t, `document.querySelector(".extension-body iframe:not([hidden])")?.title === "one"`)
	if b.Eval(t, `swaps !== 3 || document.querySelector(".extension-body").offsetHeight !== heightBefore ||
		document.getAnimations().some(a => a.effect.getTiming().duration > 1 && a.transitionProperty === "transform")`) == true {
		t.Fatal("reduced motion or frame height changed")
	}
	b.AssertClean(t)
}

func TestExtensionNarrow(t *testing.T) {
	b := extensionBrowser(t)
	backend := httptest.NewServer(http.FileServer(http.Dir("../../examples/extension")))
	defer backend.Close()
	base := extensionPortal(t, "checks="+backend.URL, "reports="+backend.URL, "deployments="+backend.URL, "releases="+backend.URL, "builds="+backend.URL)
	setViewport(t, b, 320, 844, true)
	b.Navigate(t, base+"/#/ext/checks/")
	b.WaitSelector(t, extensionFrame)
	b.Click(t, "#btn-theme")
	b.Wait(t, `document.querySelector("iframe").contentDocument.documentElement.dataset.theme === document.documentElement.dataset.theme`)
	for _, lang := range []string{"en", "zh"} {
		if lang == "zh" {
			b.Click(t, "#btn-lang")
		}
		b.Wait(t, fmt.Sprintf(`document.querySelector("iframe:not([hidden])")?.contentDocument?.documentElement.lang === %q`, lang))
		for _, width := range []int{320, 390} {
			setViewport(t, b, width, 844, true)
			if overflow := b.EvalString(t, `(() => {
				const page = document.querySelector("iframe").contentDocument;
				const nodes = [document.documentElement, document.querySelector(".topbar"), document.querySelector(".nav-tabs"),
					...document.querySelectorAll(".nav-tab"), page.documentElement, page.body, page.querySelector("table")];
				return nodes.filter(n => n.scrollWidth > n.clientWidth).map(n => n.className + ":" + n.scrollWidth + "/" + n.clientWidth).join(", ");
			})()`); overflow != "" {
				t.Errorf("%s at %dpx: %s", lang, width, overflow)
			}
			if b.Eval(t, `(() => {
				const page = document.querySelector("iframe").contentDocument;
				const tab = getComputedStyle(document.querySelector(".nav-tab[data-view=ext]"));
				const source = getComputedStyle(document.querySelector(".extension-source"));
				const area = getComputedStyle(document.querySelector(".page[data-view=ext]"));
				const [a,b,c] = page.querySelectorAll(".kpi-block");
				return tab.color === source.color && tab.borderBottomColor === tab.color &&
					area.borderTopColor === tab.color && area.borderTopWidth === "2px" &&
					getComputedStyle(document.querySelector(".nav-tab[data-view=ext]"), "::before").width === "1px" &&
					getComputedStyle(page.body).backgroundColor === getComputedStyle(document.body).backgroundColor &&
					a.offsetTop === b.offsetTop && c.offsetTop > b.offsetTop &&
					getComputedStyle(page.querySelector("tbody tr")).display === "grid" &&
					page.querySelector("td a").href.startsWith("https://") &&
					document.querySelector(".extension-tabs").scrollWidth > document.querySelector(".extension-tabs").clientWidth;
			})()`) != true {
				t.Errorf("%s at %dpx: missing responsive cards, numbers, links or scrolling tabs", lang, width)
			}
		}
	}
	b.Eval(t, `document.querySelector("iframe").contentDocument.querySelector(".extension-filters button:last-child").click()`)
	b.Wait(t, `document.querySelector("iframe").contentDocument.querySelectorAll("tbody tr:not([hidden])").length === 1`)
	b.AssertClean(t)
}

func TestExtensionTabRemembers(t *testing.T) {
	b := extensionBrowser(t)
	backend := httptest.NewServer(http.NotFoundHandler())
	defer backend.Close()
	base := extensionPortal(t, "one="+backend.URL, "two="+backend.URL)
	b.Navigate(t, base+"/#/ext/two/")
	b.WaitSelector(t, ".error-state")
	// A new browser tab starts with empty session storage.
	b.Eval(t, "sessionStorage.clear()")
	b.Navigate(t, base+"/#/work")
	b.WaitSelector(t, extensionTab)
	if got := b.EvalString(t, fmt.Sprintf("document.querySelector(%q).hash", extensionTab)); got != "#/ext/two/" {
		t.Fatalf("tab opens %s, want the last used extension", got)
	}
}

func TestExtensionRefresh(t *testing.T) {
	b := extensionBrowser(t)
	var reads atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, "<!doctype html><p>%d</p>", reads.Add(1))
	}))
	defer backend.Close()
	b.Navigate(t, extensionPortal(t, "checks="+backend.URL)+"/#/ext/checks/")
	b.Wait(t, `document.querySelector(".extension-body iframe:not([hidden])")?.contentDocument?.querySelector("p")?.textContent === "1"`)
	b.Click(t, "#btn-refresh")
	b.Wait(t, `document.querySelector(".extension-body iframe:not([hidden])")?.contentDocument?.querySelector("p")?.textContent === "2"`)
	b.AssertClean(t)
}

func extensionExample(t *testing.T) *cdp.Page {
	t.Helper()
	b := extensionBrowser(t)
	backend := httptest.NewServer(http.FileServer(http.Dir("../../examples/extension")))
	t.Cleanup(backend.Close)
	setViewport(t, b, 390, 844, true)
	b.Navigate(t, extensionPortal(t, "checks="+backend.URL, "reports="+backend.URL, "deployments="+backend.URL, "release-checks="+backend.URL)+"/#/ext/release-checks/")
	b.WaitSelector(t, extensionFrame)
	return b
}

func extensionLayouts(t *testing.T, b *cdp.Page, check func()) {
	t.Helper()
	for _, theme := range []string{"light", "dark"} {
		b.Eval(t, fmt.Sprintf("document.documentElement.dataset.theme = %q", theme))
		b.Wait(t, fmt.Sprintf("document.querySelector('iframe').contentDocument.documentElement.dataset.theme === %q", theme))
		for _, width := range []int{390, 1440} {
			setViewport(t, b, width, 844, width == 390)
			check()
		}
	}
	b.AssertClean(t)
}

func TestExtensionFrameFits(t *testing.T) {
	b := extensionExample(t)
	const fits = `(() => {
		const f = document.querySelector("iframe:not([hidden])");
		if (!f) return false;
		const {body, documentElement: root} = f.contentDocument;
		return Math.abs(f.clientHeight - body.getBoundingClientRect().bottom) <= 1 &&
			root.scrollHeight === root.clientHeight && f.parentElement.clientHeight === f.clientHeight &&
			(innerWidth > 640 || body.querySelectorAll("tbody tr:not([hidden])").length < 4 ||
				document.documentElement.scrollHeight > innerHeight);
	})()`
	if b.Eval(t, fits) != true {
		t.Errorf("390px frame height %d, content height %d", b.EvalInt(t, "document.querySelector('iframe').clientHeight"), b.EvalInt(t, "document.querySelector('iframe').contentDocument.body.offsetHeight"))
		return
	}
	extensionLayouts(t, b, func() {
		b.Wait(t, fits)
		b.Eval(t, "window.scrollTo(0, document.documentElement.scrollHeight)")
		if b.Eval(t, "document.querySelector('iframe').getBoundingClientRect().bottom <= innerHeight") != true {
			t.Error("page scroll cannot reach the last row")
		}
		full := b.EvalInt(t, "document.querySelector('iframe').clientHeight")
		for _, filter := range []string{"last", "first"} {
			b.Eval(t, "document.querySelector('iframe').contentDocument.querySelector('.extension-filters button:"+filter+"-child').click()")
			b.Wait(t, fits)
			height := b.EvalInt(t, "document.querySelector('iframe').clientHeight")
			if (filter == "last" && height >= full) || (filter == "first" && height != full) {
				t.Errorf("%s filter height %d, full height %d", filter, height, full)
			}
		}
	})
	b.Eval(t, `(() => {
		window.beforeLanguage = document.querySelector("iframe");
		beforeLanguage.contentDocument.querySelector(".extension-filters button:last-child").click();
	})()`)
	b.Wait(t, fits)
	b.Click(t, "#btn-lang")
	b.Wait(t, "document.querySelector('iframe:not([hidden])')?.contentDocument.documentElement.lang === 'zh'")
	b.Wait(t, fits)
	if b.Eval(t, "beforeLanguage !== document.querySelector('iframe') || beforeLanguage.contentDocument.querySelectorAll('tbody tr:not([hidden])').length !== 1") == true {
		t.Error("changing language reset the active filter")
	}
}

func TestExtensionScrollKept(t *testing.T) {
	b := extensionExample(t)
	setViewport(t, b, 390, 500, true)
	const fitted = `(() => {
		const f = document.querySelector("iframe:not([hidden])");
		return Math.abs(f.clientHeight - f.contentDocument.body.getBoundingClientRect().bottom) <= 1;
	})()`
	b.Wait(t, fitted)
	b.Eval(t, "window.scrollTo(0, 100)")
	kept := func(change string) {
		t.Helper()
		b.Wait(t, fitted)
		if got := b.EvalInt(t, "Math.round(scrollY)"); got != 100 {
			t.Errorf("%s moved the scroll position from 100 to %d", change, got)
			b.Eval(t, "window.scrollTo(0, 100)")
		}
	}
	for _, filter := range []string{"nth-child(2)", "first-child"} {
		b.Eval(t, fmt.Sprintf("window.height = document.querySelector('iframe').clientHeight; document.querySelector('iframe').contentDocument.querySelector('.extension-filters button:%s').click()", filter))
		b.Wait(t, "document.querySelector('iframe').clientHeight !== height")
		kept("filter " + filter)
	}
	b.Eval(t, "window.height = document.querySelector('iframe').clientHeight")
	setViewport(t, b, 500, 500, true)
	b.Wait(t, "document.querySelector('iframe').clientHeight !== height")
	kept("a wider window")
	b.AssertClean(t)
}

func TestExtensionTopLine(t *testing.T) {
	b := extensionExample(t)
	extensionLayouts(t, b, func() {
		if b.Eval(t, `(() => {
			const rect = sel => document.querySelector(sel).getBoundingClientRect();
			const page = rect(".page"), bar = rect(".extension-bar"), source = rect(".extension-source");
			return page.top === rect(".topbar").bottom && bar.top === page.top + 2 &&
				getComputedStyle(document.querySelector(".extension-bar")).borderBottomWidth === "1px" &&
				source.right === rect("iframe").right && rect(".extension-tabs").left === rect("iframe").left &&
				(innerWidth > 640 || source.top >= rect(".extension-tabs").bottom);
		})()`) != true {
			t.Errorf("misaligned extension bars at %dpx", b.EvalInt(t, "innerWidth"))
		}
		shot, err := png.Decode(bytes.NewReader(b.Screenshot(t)))
		if err != nil {
			t.Fatal(err)
		}
		y := b.EvalInt(t, "document.querySelector('.topbar').offsetHeight")
		width := b.EvalInt(t, "document.body.clientWidth")
		for _, x := range []int{0, width / 2, width - 1} {
			for row := y; row <= y+2; row++ {
				r, g, blue, _ := shot.At(x, row).RGBA()
				if (blue > r && r > g) != (row < y+2) {
					t.Errorf("wrong top rule at (%d,%d) on a %dpx page", x, row, width)
				}
			}
		}
	})
}

func TestExtensionSubTabs(t *testing.T) {
	b := extensionExample(t)
	extensionLayouts(t, b, func() {
		b.Wait(t, `(() => {
			const active = document.querySelector(".extension-tabs [aria-current]");
			const bounds = active.parentElement.getBoundingClientRect();
			const tab = active.getBoundingClientRect();
			return tab.right <= bounds.right + 1 && tab.left >= bounds.left - 1;
		})()`)
		b.Call(t, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseMoved",
			"x":    b.EvalInt(t, "Math.round(document.querySelector('.extension-tabs [aria-current]').getBoundingClientRect().left + 10)"),
			"y":    b.EvalInt(t, "document.querySelector('.extension-tabs').offsetTop + 10"),
		}, nil)
		if b.Eval(t, `(() => {
			const tabs = document.querySelector(".extension-tabs");
			const current = tabs.querySelector("[aria-current=page]");
			const selected = getComputedStyle(current);
			const work = document.querySelector(".nav-tab[data-view=work]");
			work.classList.add("active");
			const top = getComputedStyle(work);
			return tabs.querySelectorAll("a").length === 4 &&
				selected.borderBottomWidth === "2px" && selected.borderBottomColor === top.borderBottomColor &&
				selected.color === top.color && [...tabs.querySelectorAll("a")].every(a => getComputedStyle(a).textDecorationLine === "none");
		})()`) != true {
			t.Errorf("selected tab style at %dpx", b.EvalInt(t, "innerWidth"))
		}
	})
}

func TestExtensionExampleFilter(t *testing.T) {
	b := extensionExample(t)
	extensionLayouts(t, b, func() {
		for i := range 3 {
			if b.Eval(t, fmt.Sprintf(`(() => {
				const buttons = [...document.querySelector("iframe").contentDocument.querySelectorAll(".extension-filters button")];
				const selected = buttons[%d];
				selected.click();
				const color = getComputedStyle(selected).backgroundColor;
				return buttons.every(button => (button === selected) === (button.getAttribute("aria-pressed") === "true") &&
					(button === selected) === (getComputedStyle(button).backgroundColor === color));
			})()`, i)) != true {
				t.Errorf("filter %d has indistinguishable selection at %dpx", i, b.EvalInt(t, "innerWidth"))
			}
		}
	})
}

func TestExtensionTabBack(t *testing.T) {
	b := extensionBrowser(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><p>%s</p><a href="/x/checks/next">Next</a>`, r.URL.Path)
	}))
	defer backend.Close()
	b.Navigate(t, extensionPortal(t, "checks="+backend.URL)+"/#/work")
	b.WaitSelector(t, extensionTab)
	b.Click(t, extensionTab)
	shows := func(hash, page string) {
		b.Wait(t, fmt.Sprintf(`location.hash === %q && document.querySelector(".extension-body iframe:not([hidden])")?.contentDocument?.querySelector("p")?.textContent === %q`, hash, page))
	}
	shows("#/ext/checks/", "/")
	b.Eval(t, `document.querySelector("iframe").contentDocument.querySelector("a").click()`)
	shows("#/ext/checks/next", "/next")
	// Leaving removes the frame, so each page visited needs its own portal history entry.
	b.Click(t, ".nav-tab[data-view=work]")
	b.WaitSelector(t, ".w-row")
	b.Eval(t, "history.back()")
	shows("#/ext/checks/next", "/next")
	b.Eval(t, "history.back()")
	shows("#/ext/checks/", "/")
	b.AssertClean(t)
}
