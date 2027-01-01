package webui_test

import (
	"context"
	"fmt"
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

func TestExtensionMotion(t *testing.T) {
	b := extensionBrowser(t)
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
	defer backend.Close()
	b.Navigate(t, extensionPortal(t, "one="+backend.URL, "two="+backend.URL+"/slow")+"/#/insights")
	b.WaitSelector(t, ".insights-body [data-view=efficiency]")
	b.WaitSelector(t, extensionTab)
	b.Eval(t, `(() => {
		const start = document.startViewTransition.bind(document);
		window.swaps = 0;
		document.startViewTransition = fn => { window.swaps++; return start(fn); };
		window.motion = () => {
			const mark = getComputedStyle(document.querySelector(".switch-mark"));
			const body = getComputedStyle(document.querySelector(".section-fade"));
			return [mark.transition, body.animation].join("|");
		};
	})()`)
	b.Click(t, ".insights-switch a:last-of-type")
	b.WaitSelector(t, ".insights-body.section-fade")
	insights := b.EvalString(t, "motion()")
	b.Click(t, extensionTab)
	b.WaitSelector(t, extensionFrame)
	b.Eval(t, `(() => {
		const body = document.querySelector(".extension-body");
		window.heightBefore = body.offsetHeight;
		window.heights = [];
		new ResizeObserver(() => heights.push(body.offsetHeight)).observe(body);
	})()`)
	b.Click(t, ".extension-tabs a:last-of-type")
	b.WaitSelector(t, ".extension-body.section-fade .skeleton-stack")
	if b.Eval(t, `document.querySelector(".extension-body").offsetHeight !== heightBefore ||
		!document.querySelector(".extension-body iframe").hidden`) == true {
		t.Fatal("loading changed the frame area or exposed an unpainted frame")
	}
	close(release)
	b.WaitSelector(t, extensionFrame)
	if b.Eval(t, "heights.some(height => height !== heightBefore)") == true {
		t.Fatal("frame area resized while switching")
	}
	if got := b.EvalString(t, "motion()"); got != insights {
		t.Errorf("extension motion %s, insights %s", got, insights)
	}
	b.Click(t, ".nav-tab[data-view=work]")
	b.WaitSelector(t, ".w-row")
	if got := b.EvalInt(t, "swaps"); got != 2 {
		t.Fatalf("expected a view transition in each direction, got %d", got)
	}
	b.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
	b.Click(t, extensionTab)
	b.WaitSelector(t, extensionFrame)
	b.Click(t, ".extension-tabs a:first-of-type")
	b.Wait(t, `document.querySelector(".extension-body.section-fade iframe:not([hidden])")?.title === "one"`)
	if b.Eval(t, `swaps !== 2 || document.querySelector(".extension-body").offsetHeight !== heightBefore ||
		document.getAnimations().some(a => a.effect.getTiming().duration > 1 && a.transitionProperty === "transform")`) == true {
		t.Fatal("reduced motion or frame height changed")
	}
	b.AssertClean(t)
}

func TestExtensionNarrow(t *testing.T) {
	b := extensionBrowser(t)
	backend := httptest.NewServer(http.FileServer(http.Dir("../../examples/extension")))
	defer backend.Close()
	base := extensionPortal(t, "checks="+backend.URL, "reports="+backend.URL, "deployments="+backend.URL)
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
