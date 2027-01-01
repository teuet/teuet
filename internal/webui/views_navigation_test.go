package webui_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func TestNavigationKeepsPage(t *testing.T) {
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			server := newPortalServer(t)
			page, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, page, width, 800, width == 390)
			page.Navigate(t, server.URL+"/#/work")
			page.WaitSelector(t, ".work-tree[data-settled] .w-row")
			page.Eval(t, holdClock)
			release := server.holdViews()
			defer func() {
				if release != nil {
					release()
				}
			}()
			page.Eval(t, `window.oldPage = document.querySelector(".work");
				document.querySelector(".nav-tab[data-view=insights]").click()`)
			page.WaitSelector(t, ".nav-tab.active[data-view=insights]")
			page.Eval(t, `__clock.advance(119)`)
			if got := page.EvalString(t, `[oldPage.isConnected, oldPage.querySelector(".w-row")?.textContent.length > 0].join()`); got != "true,true" {
				t.Errorf("old page and text before placeholder: %s", got)
			}
			page.Eval(t, `__clock.advance(1)`)
			page.WaitSelector(t, "#view-root [data-skeleton=page]")
			release()
			release = nil
			page.WaitSelector(t, "[data-view=efficiency]")
			release = server.holdViews()
			page.Eval(t, `window.row = document.querySelector(".insights-windows");
				window.body = document.querySelector('[data-view=efficiency]');
				window.topBefore = body.getBoundingClientRect().top;
				document.querySelector("[data-section-link=evolution]").click()`)
			if got := page.EvalString(t, `[row.hidden, body.isConnected, body.getBoundingClientRect().top === topBefore].join()`); got != "false,true,true" {
				t.Errorf("pending Evolution changed window visibility, body or position: %s", got)
			}
			page.Eval(t, `__clock.advance(120)`)
			page.WaitSelector(t, ".insights-skeleton")
			if page.EvalString(t, "row.hidden && !body.isConnected") != "true" {
				t.Error("window and body did not leave together")
			}
			release()
			release = nil
			page.WaitSelector(t, "[data-forbidden-zone] summary")
			page.Eval(t, `const summary = document.querySelector("[data-forbidden-zone] summary");
				summary.scrollIntoView({block:'center'});
				summary.click()`)
			if page.EvalInt(t, `document.querySelector("[data-forbidden-zone] .fold-body").getAnimations().length`) == 0 {
				t.Error("human-only parameters opened without unfolding")
			}
			page.Eval(t, `window.placeholders = [];
				new MutationObserver(records => {
					for (const r of records) for (const n of r.addedNodes)
						if (n.dataset?.skeleton === "page") placeholders.push(n);
				}).observe(document.querySelector("#view-root"), {childList:true});
				document.querySelector(".nav-tab[data-view=work]").click()`)
			page.WaitSelector(t, ".work .w-row")
			if count := page.EvalInt(t, "placeholders.length"); count != 0 {
				t.Errorf("cached navigation showed %d page placeholders", count)
			}

			page.AssertClean(t)
		})
	}
}

func TestNavigationItemReturnsToActivity(t *testing.T) {
	var team atomic.Pointer[domain.TeamView]
	lines := []domain.TeamDecision{feedLine("bulk", "landed", time.Minute, "O1.KR1.W1", "O1.KR1.W2", "O1.KR1.W3", "O1.KR1.W4")}
	for i := 1; i <= 24; i++ {
		lines = append(lines, feedLine(fmt.Sprint(i), "landed", time.Duration(i+1)*time.Minute, fmt.Sprintf("O2.KR1.W%d", i)))
	}
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/views/team" {
				writeTestJSON(w, http.StatusOK, team.Load())
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			team.Store(feedView(lines...))
			setViewport(t, page, width, 650, width == 390)
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/activity?kind=landed")
			page.WaitSelector(t, ".feed-more")
			page.Eval(t, `document.querySelector(".feed-more").click()`)
			page.Wait(t, `document.querySelector(".feed-expand")?.getAnimations().length === 0`)
			page.Eval(t, `window.savedExpand = document.querySelector(".feed-expand");
				window.link = savedExpand.querySelector(".feed-handle");
				window.label = link.textContent;
				scrollTo(0,link.getBoundingClientRect().top - 180);
				window.y = scrollY;
				link.focus({preventScroll:true});
				link.click()`)
			page.WaitSelector(t, "[data-item-panel] .ip-goal-text")
			if got := page.EvalString(t, "location.hash"); got != "#/work/O1.KR1.W4" {
				t.Fatalf("item address: %s", got)
			}
			team.Store(feedView(append(lines, feedLine("older", "landed", time.Hour, "O2.KR2.W1"))...))
			page.Eval(t, `document.querySelector("#btn-refresh").click()`)
			page.Wait(t, `document.querySelector('[data-key="decision:older"]') || document.querySelector(".work")`)
			if got := page.EvalString(t, `[savedExpand.isConnected, link.isConnected && link.textContent === label, document.querySelector(".nav-tab.active").dataset.view].join()`); got != "true,true,activity" {
				t.Errorf("refresh behind panel: %s", got)
			}
			page.Eval(t, `document.querySelector("[data-item-panel] [data-close]").click()`)
			page.Wait(t, `!document.querySelector("[data-item-panel]") && !location.hash.startsWith("#/work/")`)
			if got := page.EvalString(t, `[location.hash, savedExpand.isConnected, scrollY === y, document.activeElement === link].join()`); got != "#/activity?kind=landed,true,true,true" {
				t.Errorf("returned to %s", got)
			}
			for _, dismiss := range []string{
				`history.back()`,
				`(document.querySelector("[data-item-scrim]") || document.querySelector("#view-root")).click()`,
				`document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key:"Escape", bubbles:true}))`,
			} {
				page.Eval(t, "link.click()")
				page.WaitSelector(t, "[data-item-panel] .ip-goal-text")
				page.Eval(t, dismiss)
				page.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/activity?kind=landed"`)
				if got := page.EvalString(t, `[savedExpand.isConnected, scrollY === y, link.textContent === label].join()`); got != "true,true,true" {
					t.Errorf("after %s: %s", dismiss, got)
				}
			}
			page.AssertClean(t)
		})
	}
}

func TestNavigationDecisionsAndDirectLinks(t *testing.T) {
	h := newWorkShellWith(t, portalFixture(), false)
	h.attention = domain.AttentionView{L3: []domain.StatusLine{{
		Group: domain.StatusSupervisor, DossierID: "d-O1.KR1.W1", Handle: "O1.KR1.W1", Title: "Review",
	}}}
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			setViewport(t, page, width, 800, width == 390)
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/activity/decisions")
			page.WaitSelector(t, ".decisions-l3-row")
			page.Eval(t, `window.switchNode = document.querySelector(".activity-switch");
				document.querySelector(".decisions-l3-row").click()`)
			page.WaitSelector(t, "[data-item-panel] .ip-goal-text")
			page.Eval(t, `document.querySelector("[data-item-panel] [data-close]").click()`)
			page.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/activity/decisions"`)
			if got := page.EvalString(t, `[switchNode.isConnected, document.querySelector(".decisions-l3-row")?.textContent.includes("Review")].join()`); got != "true,true" {
				t.Errorf("Decisions after closing: %s", got)
			}
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1")
			page.WaitSelector(t, "[data-item-panel] .ip-goal-text")
			page.WaitSelector(t, ".work .w-row")
			page.Eval(t, `document.querySelector("[data-item-panel] [data-close]").click()`)
			page.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/work"`)
			page.AssertClean(t)
		})
	}
}

func TestNavigationWorkFolds(t *testing.T) {
	board := workBoard([]wObj{{title: "Release", krs: []wKR{
		{title: "First", items: landed(25)}, {title: "Second", items: landed(25)},
		{title: "Third", items: append(landed(25), wItem{state: domain.DossierDelivered, needs: true})},
	}}})
	for i := range board.Lanes[0].KeyResults[0].Rows {
		board.Lanes[0].KeyResults[0].Rows[i].First = i < 3
	}
	h := newWorkShell(t, board)
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			setViewport(t, page, width, 800, width == 390)
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/work")
			page.WaitSelector(t, ".work-tree[data-settled] .kr-band")
			checkMapFold(t, page, false)
			page.Eval(t, `window.band = document.querySelector('[data-key="kr:kr-1-2"] .kr-band');
				scrollBy(0,band.getBoundingClientRect().top - 145)`)
			if width == 1280 {
				page.WaitSelector(t, ".o-block.is-compact")
				page.Eval(t, `scrollBy(0,band.getBoundingClientRect().top - 145)`)
			}
			page.Wait(t, "Math.abs(band.getBoundingClientRect().top - 145) < 2")
			key(t, page, "e")
			for _, action := range []string{"e", "Collapse all", "Expand all"} {
				if action != "e" {
					key(t, page, "/")
					page.WaitSelector(t, ".palette-input")
					page.Eval(t, fmt.Sprintf(`(() => { const input = document.querySelector(".palette-input");
						input.value = %q;
						input.dispatchEvent(new Event("input", {bubbles:true}));
						document.querySelector(".palette-item").click() })()`, action))
				}
				page.Wait(t, `document.querySelector(".work-tree").dataset.settled`)
				if y := page.EvalInt(t, "Math.round(band.getBoundingClientRect().top)"); y < 143 || y > 147 {
					t.Errorf("%s moved the band to %d", action, y)
				}
			}
			page.Eval(t, `const row = document.querySelector('.w-row[data-needs=true]');
				row.scrollIntoView({block:"center"});
				row.click()`)
			page.Wait(t, `window.__opened?.length && !document.querySelector("[data-item-panel]")`)
			if got := page.EvalString(t, `(async () => {
                window.press = key => document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key, bubbles:true}));
                window.openReason = () => new Promise(resolve => {
                    document.addEventListener("focusin", e => {
                        resolve(e.target.matches(".w-reason-input") && e.target.form.getAnimations().length > 0);
                    }, {once:true});
                    press("r");
                });
                return String(await openReason());
            })()`); got != "true" {
				t.Errorf("reason opening: %s", got)
			}
			if got := page.EvalString(t, `(async () => {
                window.reason = document.activeElement;
                reason.value = "Check the logs";
                const opening = reason.form.getAnimations()[0];
                if (opening) opening.currentTime = opening.effect.getTiming().duration / 2;
                press("Escape");
                const closing = reason.form?.getAnimations()[0];
                if (closing) closing.currentTime = closing.effect.getTiming().duration / 2;
                await openReason();
                return [document.activeElement === reason, reason.value].join();
            })()`); got != "true,Check the logs" {
				t.Errorf("reason after reversal: %s", got)
			}
			page.Eval(t, `press("Escape")`)
			page.Wait(t, `!document.querySelector(".w-reason")`)
			page.AssertClean(t)
		})
	}
}

func TestNavigationTallMap(t *testing.T) {
	objectives := make([]wObj, 13)
	for i := range objectives {
		objectives[i] = wObj{title: "Release", krs: []wKR{{title: "Review", items: []wItem{{state: domain.DossierRunning}}}}}
	}
	h := newWorkShell(t, workBoard(objectives))
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 390, 800, true)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".work-tree[data-settled] .kr-band")
	checkMapFold(t, page, true)
	// A late first frame must not end the fold before the map has its height back.
	page.Eval(t, `document.querySelector("[data-view-mode=people]").click()`)
	page.Wait(t, `mapNode.hidden && !clip.getAnimations().length`)
	page.Eval(t, `document.querySelector("[data-view-mode=goal]").click();
		for (const end = performance.now() + 150; performance.now() < end;);`)
	page.Wait(t, `!clip.style.maxHeight && !clip.getAnimations().length`)
	if got := page.EvalString(t, `Math.abs(y() - startY) < 1 ? "" : "switch at " + y() + ", want " + startY`); got != "" {
		t.Error(got)
	}
	page.AssertClean(t)
}

func checkMapFold(t *testing.T, page *cdp.Page, tall bool) {
	t.Helper()
	page.Eval(t, fmt.Sprintf(`window.tall = %t;
		window.mapNode = document.querySelector(".goal-map");
		window.clip = mapNode.parentElement;
		window.bar = document.querySelector(".work-view-bar");
		window.y = () => bar.getBoundingClientRect().top;
		window.height = mapNode.offsetHeight;
		if (tall) scrollBy(0, y() - 518);
		window.startY = y();
		window.halfway = mode => {
			const before = y();
			document.querySelector("[data-view-mode=" + mode + "]").click();
			const motion = clip.getAnimations()[0];
			if (mapNode.hidden || !motion || Math.abs(y() - before) > 1) return mode + " jumped: " + before + " to " + y();
			motion.pause();
			motion.currentTime = motion.effect.getTiming().duration / 2;
			return mapNode.offsetHeight === height ? "" : "map resized during " + mode;
		}`, tall))
	if got := page.EvalString(t, `(() => {
		if (tall && height <= 1200) return "short map: " + height;
		const error = halfway("people");
		window.middle = y();
		if (error || middle >= startY) return error || "closing: " + startY + " to " + middle;
		const reverse = halfway("goal");
		if (reverse || y() <= middle || y() >= startY) return reverse || "opening: " + middle + " to " + y();
		return halfway("people");
	})()`); got != "" {
		t.Fatal(got)
	}
	page.Eval(t, `clip.getAnimations()[0].finish()`)
	page.Wait(t, `mapNode.hidden`)
	if got := page.EvalString(t, `(() => {
		const end = y();
		if (end >= middle) return "closing ended at " + end;
		return halfway("goal") || (end < y() && y() < startY ? "" : "opening midpoint: " + y());
	})()`); got != "" {
		t.Fatal(got)
	}
	page.Eval(t, `clip.getAnimations()[0].finish()`)
	page.Wait(t, `Math.abs(y() - startY) < 1 && !clip.getAnimations().length && !document.querySelector(".work-tree").hidden`)
}

func TestNavigationItemPanelStaysLive(t *testing.T) {
	var goal atomic.Value
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if id, ok := strings.CutPrefix(r.URL.Path, "/api/v1/views/dossiers/"); ok {
				view := boardDossier(id)
				view["dossier"].(map[string]any)["intent"] = map[string]any{"goal": goal.Load()}
				writeTestJSON(w, http.StatusOK, view)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	h.attention = domain.AttentionView{L3: []domain.StatusLine{{
		Group: domain.StatusSupervisor, DossierID: "d-O1.KR1.W1", Handle: "O1.KR1.W1", Title: "Review",
	}}}
	page, cancel := workBrowser(t)
	defer cancel()
	goal.Store("first goal")
	page.Navigate(t, h.srv.URL+"/#/activity/decisions")
	page.WaitSelector(t, ".decisions-l3-row")
	page.Eval(t, `document.querySelector(".decisions-l3-row").click()`)
	page.Wait(t, `document.querySelector("[data-item-panel] .ip-goal-text")?.textContent.includes("first goal")`)
	goal.Store("second goal")
	page.Eval(t, `document.querySelector("#btn-refresh").click()`)
	page.Wait(t, `document.querySelector("[data-item-panel] .ip-goal-text")?.textContent.includes("second goal")`)
	page.AssertClean(t)
}

func TestNavigationLinkIntoWorkReachesTarget(t *testing.T) {
	objectives := make([]wObj, 7)
	for i := range objectives {
		objectives[i] = wObj{title: "Release", krs: []wKR{
			{title: "Build", items: landed(20)}, {title: "Review", items: landed(20)}, {title: "Ship", items: landed(20)},
		}}
	}
	h := newWorkShellWith(t, workBoard(objectives), false)
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		setViewport(t, page, width, 900, width == 390)
		for _, target := range []struct{ handle, node string }{
			{"O7", `.o-block:last-of-type .o-head`},
			{"O7.KR1", `[data-key="kr:kr-7-1"] .kr-band`},
			{"O7.KR1.W3", `.w-row[data-key="w:d-O7.KR1.W3"]`},
			{"O7.KR1.W3", ""},
		} {
			name := target.handle
			if target.node == "" {
				name += "/reader-scroll"
			}
			t.Run(fmt.Sprintf("%d/%s", width, name), func(t *testing.T) {
				page.Navigate(t, "about:blank")
				page.Navigate(t, h.srv.URL+"/#/activity")
				page.WaitSelector(t, ".view-activity")
				// Let the detached tree spend more than two frames waiting for the swap.
				page.Eval(t, fmt.Sprintf(`const transition = document.startViewTransition.bind(document);
					document.startViewTransition = put => {
						const done = (async () => {
							for (let i = 0; i < 3; i++) await new Promise(requestAnimationFrame);
							await transition(put).updateCallbackDone;
						})();
						return {ready: done, finished: done, updateCallbackDone: done};
					};
					if (%t) {
						const restore = window.scrollTo;
						window.scrollTo = () => {
							window.scrollTo = restore;
							window.scrollTo(0, 120);
						};
					}`, target.node == ""))
				page.Eval(t, fmt.Sprintf(`location.hash = "#/work/%s"`, target.handle))
				if target.node == "" {
					page.WaitSelector(t, ".work-tree[data-settled]")
					if got := page.EvalInt(t, "scrollY"); got != 120 {
						t.Errorf("reader scrolled to 120, ended at %d", got)
					}
					return
				}
				onScreen := func(visit string) {
					page.WaitSelector(t, ".work-tree[data-settled] "+target.node)
					if got := page.EvalString(t, fmt.Sprintf(`(() => {
						const r = document.querySelector(%q).getBoundingClientRect();
						return r.top >= 0 && r.bottom <= innerHeight ? "" : "top=" + r.top + " scroll=" + scrollY;
					})()`, target.node)); got != "" {
						t.Error(visit, got)
					}
				}
				onScreen("first visit: ")
				// The same link again, after the reader left Work scrolled elsewhere.
				page.Eval(t, `scrollTo(0, 300); location.hash = "#/activity"`)
				page.WaitSelector(t, ".view-activity")
				page.Eval(t, fmt.Sprintf(`location.hash = "#/work/%s"`, target.handle))
				onScreen("second visit: ")
				page.AssertClean(t)
			})
		}
	}
}
