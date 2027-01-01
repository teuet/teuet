package webui_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func listPages(t *testing.T, url string, check func(*testing.T, *cdp.Page)) {
	t.Helper()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			page, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, page, width, 900, width == 390)
			page.Navigate(t, url)
			check(t, page)
			page.AssertClean(t)
		})
	}
}

func TestDecisionsKeepsReasonDuringRefresh(t *testing.T) {
	h := newWorkShell(t, workBoard(nil))
	h.attention = domain.AttentionView{
		Owner: []domain.StatusLine{{Ref: "a", Title: "Review", Next: "approve"}, {Ref: "b", Title: "Check", Next: "approve"}},
		L3:    []domain.StatusLine{{Ref: "c", Title: "Inspect", Next: "look"}},
	}
	listPages(t, h.srv.URL+"/#/activity/decisions", func(t *testing.T, page *cdp.Page) {
		page.WaitSelector(t, `[data-key="b"] [data-action="reject"]`)
		page.Eval(t, `(() => {
			document.querySelector('[data-key="b"] [data-action="reject"]').click();
			window.field = document.activeElement;
			field.value = "reconsider";
			field.setSelectionRange(4, 4);
			window.line = document.querySelector(".decisions-l3-row");
			const fetchPage = window.fetch;
			window.fetch = async (url, ...args) => {
				const response = await fetchPage(url, ...args);
				if (!String(url).endsWith("/views/attention")) return response;
				const data = await response.json();
				data.owner.reverse();
				data.l3[0].title = "Checked";
				return Response.json(data);
			};
		})()`)
		h.push()
		page.Wait(t, `document.querySelector(".decisions-l3-row")?.textContent.includes("Checked")`)
		if got := page.EvalString(t, `[document.activeElement === field, field.value, field.selectionStart, field.selectionEnd,
			field.closest("form").hidden, line === document.querySelector(".decisions-l3-row")].join()`); got != "true,reconsider,4,4,false,true" {
			t.Errorf("focus, text, selection, hidden, supervisor row = %s", got)
		}
	})
}

func TestActivityLiveEntryAndPaging(t *testing.T) {
	var team atomic.Pointer[domain.TeamView]
	team.Store(feedView())
	srv := activityShell(t, &team)
	listPages(t, srv.URL+"/#/activity", func(t *testing.T, page *cdp.Page) {
		page.WaitSelector(t, ".feed > *")
		bulk := feedLine("bulk", "landed", 0, "W1", "W2", "W3", "W4")
		view := feedView(bulk)
		view.Decisions.NextCursor = "next"
		team.Store(view)
		refreshActivity(t, page)
		page.WaitSelector(t, ".feed-more")
		page.Eval(t, `window.__bulk = document.querySelector(".feed-entry"); document.querySelector(".feed-more").click()`)
		page.Wait(t, `__bulk.querySelector(".feed-expand") && !__bulk.querySelector(".feed-expand").getAnimations().length`)
		page.Eval(t, `window.__expanded = __bulk.querySelector(".feed-expand"); __bulk.focus()`)
		bulk.Items = append(bulk.Items, domain.TeamDecisionItem{Handle: "W5", DossierID: "d-W5"})
		view = feedView(bulk)
		view.Decisions.NextCursor = "next"
		team.Store(view)
		refreshActivity(t, page)
		if got := page.EvalString(t, `[__bulk === document.querySelector(".feed-entry"), __bulk.getAttribute("aria-expanded"),
			__bulk.querySelector(".feed-more").hidden, __bulk.querySelector(".feed-expand")?.innerText.includes("W5")].join()`); got != "true,true,true,true" {
			t.Errorf("same entry, expanded, hidden toggle, new line = %s", got)
		}
		if page.Eval(t, `__expanded.isConnected && document.activeElement === __bulk`) != true {
			t.Error("expanded content or focus was lost")
		}
		page.Eval(t, `(() => {
			const fetchPage = window.fetch;
			window.fetch = (url, ...args) => String(url).includes("decisions_cursor=")
				? new Promise(resolve => { window.release = () => fetchPage(url, ...args).then(resolve); })
				: fetchPage(url, ...args);
			window.more = document.querySelector('[data-key="show-more"]');
			window.label = more.textContent;
			more.click();
		})()`)
		if got := page.EvalString(t, `[more.disabled, more.getAttribute("aria-busy"), more.textContent !== label].join()`); got != "true,true,true" {
			t.Errorf("disabled, busy, visible feedback = %s", got)
		}
		team.Store(feedView(feedLine("older", "reject", time.Minute, "W6")))
		page.Eval(t, `window.__pagingMotion = false;
			const animate = Element.prototype.animate;
			Element.prototype.animate = function(frames, options) {
				if (this.dataset.key === "decision:older") window.__pagingMotion = frames[0].height === "0px";
				return animate.call(this, frames, options);
			};
			release()`)
		page.WaitSelector(t, `[data-key="decision:older"]`)
		if page.Eval(t, `window.__pagingMotion`) != true {
			t.Error("the next page appeared without entering")
		}
		team.Store(feedView())
	})
}

func TestActivityFiltersAndEarlierMoveRows(t *testing.T) {
	var team atomic.Pointer[domain.TeamView]
	var lines []domain.TeamDecision
	for i := range 41 {
		lines = append(lines, feedLine(fmt.Sprint(i), "reject", time.Duration(i)*time.Minute, fmt.Sprintf("O1.KR1.W%d", i+1)))
	}
	team.Store(feedView(lines...))
	listPages(t, activityShell(t, &team).URL+"/#/activity", func(t *testing.T, page *cdp.Page) {
		page.WaitSelector(t, `[data-key="earlier"]`)
		if got := page.EvalString(t, `(() => {
			const row = document.querySelector(".feed-entry");
			const height = row.getBoundingClientRect().height;
			document.querySelector('[data-filter="landed"]').click();
			const exit = row.getAnimations()[0];
			if (!exit) { document.querySelector('[data-filter="all"]').click(); return "no exit"; }
			exit.pause();
			exit.currentTime = exit.effect.getTiming().duration / 2;
			const middle = row.getBoundingClientRect().height;
			document.querySelector('[data-filter="all"]').click();
			const back = row.getAnimations()[0];
			if (!back || row !== document.querySelector(".feed-entry")) return "lost row";
			if (middle <= 0 || middle >= height || Math.abs(row.getBoundingClientRect().height - middle) > 1) return "jump";
			back.finish();
			return Math.abs(row.getBoundingClientRect().height - height) <= 1 ? "" : "wrong height";
		})()`); got != "" {
			t.Error(got)
		}
		page.Wait(t, `!document.querySelector("[data-leaving]") && !document.querySelector(".feed").getAnimations({subtree:true}).length`)
		if got := page.EvalString(t, `(() => {
			const button = document.querySelector('[data-key="earlier"]');
			button.scrollIntoView({block: "center", behavior: "instant"});
			button.click();
			const row = document.querySelector('[data-key="decision:40"]');
			return [row.getAnimations().length > 0, button.getAnimations().length > 0].join();
		})()`); got != "true,true" {
			t.Errorf("earlier entering, leaving = %s", got)
		}
		page.Wait(t, `!document.querySelector("[data-leaving]") && !document.querySelector(".feed").getAnimations({subtree:true}).length`)
		page.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
		if got := page.EvalString(t, `(() => {
			document.querySelector('[data-filter="landed"]').click();
			const empty = document.querySelector(".feed").children.length;
			document.querySelector('[data-filter="all"]').click();
			return [empty, document.querySelectorAll(".feed-entry").length, document.querySelector(".feed").getAnimations({subtree:true}).length].join();
		})()`); got != "1,41,0" {
			t.Errorf("reduced motion empty, restored, animations = %s", got)
		}
	})
}

func TestWorkPeopleKeepsUnchangedRows(t *testing.T) {
	board := func(title string) domain.BoardView {
		view := workBoard([]wObj{{title: "Goal", krs: []wKR{{title: "Review", items: landed(1)}}}})
		view.People = []domain.PersonStatus{
			{Member: "alice", Running: []domain.PersonItem{{Title: "Review"}}},
			{Member: "bob", Running: []domain.PersonItem{{Title: title}}},
		}
		return view
	}
	h := newWorkShell(t, board("Check"))
	listPages(t, h.srv.URL+"/#/work", func(t *testing.T, page *cdp.Page) {
		page.WaitSelector(t, `[data-view-mode="people"]`)
		page.Eval(t, `document.querySelector('[data-view-mode="people"]').click()`)
		page.Wait(t, `document.querySelector(".people-item")?.checkVisibility()`)
		page.Eval(t, `window.person = document.querySelector(".people-row"); window.action = person.querySelector("button"); action.focus()`)
		h.serve(board("Checked"))
		h.push()
		page.Wait(t, `document.querySelector('[data-member="bob"]')?.textContent.includes("Checked")`)
		if got := page.EvalString(t, `[person === document.querySelector(".people-row"), document.activeElement === action].join()`); got != "true,true" {
			t.Errorf("same row, focused action = %s", got)
		}
		h.serve(board("Check"))
	})
}

func TestInsightsReducedMotionKeepsRows(t *testing.T) {
	srv := insightsServer(t, func(days int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		view.DossierCosts = []domain.DossierCostRow{{DossierID: "a", Handle: "O1.KR1.W1", Title: "Review"}}
		if days == 7 {
			view.DossierCosts = append(view.DossierCosts, domain.DossierCostRow{DossierID: "b", Handle: "O1.KR1.W2", Title: "Check"})
		}
		return view
	})
	listPages(t, srv.URL+"/#/insights/efficiency", func(t *testing.T, page *cdp.Page) {
		page.WaitSelector(t, `[data-dossier-id="a"]`)
		page.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
		page.Eval(t, `window.__row = document.querySelector('[data-dossier-id="a"]');
			window.__entered = false;
			const animate = Element.prototype.animate;
			Element.prototype.animate = function(frames, options) {
				if (this.dataset.dossierId === "b") window.__entered = true;
				return animate.call(this, frames, options);
			};
			[...document.querySelectorAll(".insights-window-switch button")].find(b => b.textContent === "7d").click()`)
		page.WaitSelector(t, `[data-dossier-id="b"]`)
		if got := page.EvalString(t, `[__row.isConnected, __entered, document.querySelector('[data-dossier-id="b"]').checkVisibility()].join()`); got != "true,false,true" {
			t.Errorf("same row, animated, new row visible = %s", got)
		}
	})
}
