package webui_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestDetailSwitchAndRefresh(t *testing.T) {
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			f := newDetailFixture()
			p := openDetailPage(t, f, "#/work", 760)
			setViewport(t, p.Page, width, 760, width == 390)
			p.Eval(t, `window.__warm().then(() => true)`)
			p.fetchOverride(t, `j.dossier.intent.goal = "First\n\nSecond"; if (window.updated) {
				j.dossier.intent.goal += " revised";
				j.evidence = {event_ids: ["one", "two"]};
			}`)
			p.open("O4.KR2.W8", "")
			p.Eval(t, `window.q = s => document.querySelector(s);
				window.height = n => n.getBoundingClientRect().height;
				window.work = q('[data-stage="work"] .ip-stage-body').firstElementChild;
				q(".ip-goal-toggle").click();
				q(".ip-history summary").click();
				q('[data-action="reject"]').click()`)
			p.Wait(t, `q("[data-reason-input]") && q(".ip-history-body").children.length && !q(".item-panel").getAnimations({subtree:true}).length`)
			p.Eval(t, `window.draft = q("[data-reason-input]");
				draft.value = "Keep this";
				draft.dispatchEvent(new Event("input"));
				q(".ip-body").scrollTop = 150;
				window.topBefore = q(".ip-body").scrollTop;
				window.updated = true`)
			p.Eval(t, `(async () => {
				const board = await __warm();
				await __detail.refreshItem(__ctx, board, new Set(["d-w8"]));
				return true;
			})()`)
			p.eq("refresh kept work, folds, reading place and draft", `JSON.stringify([
				work === q('[data-stage="work"] .ip-stage-body').firstElementChild,
				q(".ip-history").open, q(".ip-goal-rest").textContent, !q(".ip-goal-rest").hidden,
				q(".ip-body").scrollTop === topBefore, document.activeElement === draft, draft.value
			])`, `[true,true,"Second revised",true,true,true,"Keep this"]`)
			hold := make(chan struct{})
			f.set(func() { f.hold = hold })
			p.Eval(t, holdClock)
			p.Eval(t, `window.old = q(".ip-goal");
				window.shown = q(".ip-body").scrollHeight;
				window.form = draft.form;
				q('[data-step="next"]').click();
				form.requestSubmit();
				q(".item-panel").dispatchEvent(new KeyboardEvent("keydown", {key:"a", bubbles:true}))`)
			p.eq("switch immediately retires the draft and keeps inert content", `JSON.stringify([
				q("[data-item-title]").textContent.startsWith("Landed"), !q("[data-action-bar]"),
				old.isConnected, !!old.closest("[inert]"), height(old)>0
			])`, `[true,true,true,true,true]`)
			p.Eval(t, `window.__clock.advance(119)`)
			p.eq("content still shown", `String(height(old)>0)`, "true")
			p.Eval(t, `window.__clock.advance(1)`)
			p.eq("placeholder holds the old height", `String(!!q("[data-loading]") && !height(old) && Math.abs(q(".ip-body").scrollHeight-shown)<=1)`, "true")
			close(hold)
			p.Wait(t, `q('[data-stage="confirm"]').textContent.includes("alice")`)
			p.eq("only the new action", `[...document.querySelectorAll("[data-action]")].map(n=>n.dataset.action).join()`, "info")
			p.eq("no submission", `String(__clock.writes)`, "0")
		})
	}
}

func TestDetailFoldGeometry(t *testing.T) {
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			p := openDetailPage(t, newDetailFixture(), "#/work", 760)
			setViewport(t, p.Page, width, 760, width == 390)
			p.open("O4.KR2.W8", "")
			p.Eval(t, `window.q = s => document.querySelector(s);
				window.half = n => {
					const a = n.getAnimations()[0];
					a.pause();
					a.currentTime = a.effect.getTiming().duration / 2;
					return n.getBoundingClientRect().height;
				};
				window.head = q('[data-stage="work"] .ip-stage-head');
				window.fold = head.nextElementSibling;
				head.click();
				window.mid = half(fold)`)
			p.Eval(t, `new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))))`)
			p.eq("rail follows the moving stage", `String(Math.abs(q(".ip-rail-seg").getBoundingClientRect().bottom -
				q('[data-stage="verify"] .ip-glyph').getBoundingClientRect().top) < 1)`, "true")
			p.eq("reverse starts at the displayed height", `(() => {
				head.click();
				return String(Math.abs(parseFloat(fold.getAnimations()[0].effect.getKeyframes()[0].height) - mid) < 1)
			})()`, "true")
			p.Eval(t, animateLog)
			p.Eval(t, `const send = window.fetch;
				window.fetch = (url, opts) => String(url).includes("/audit?") && !window.release ?
					new Promise(resolve => window.release = () => resolve(send(url,opts))) : send(url,opts);
				q(".ip-history summary").scrollIntoView({block:"center"});
				q(".ip-history summary").click();
				window.historyBody = q(".ip-history-body");
				window.loading = half(historyBody);
				release()`)
			p.Wait(t, `historyBody.children.length > 1`)
			p.eq("audit rows grow from the loading height", `(() => {
				const frames = __anims.filter(a => a.cls === "ip-history-body").at(1)?.animation.effect.getKeyframes();
				return String(!!frames && Math.abs(parseFloat(frames[0].height)-loading)<1 && parseFloat(frames[1].height)>loading)
			})()`, "true")
		})
	}
}

func TestDetailRefreshKeepsHistory(t *testing.T) {
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			p := openDetailPage(t, newDetailFixture(), "#/work", 760)
			setViewport(t, p.Page, width, 760, width == 390)
			p.Eval(t, `window.__warm().then(() => true)`)
			p.fetchOverride(t, `if (window.updated) j.evidence = {event_ids: ["one", "two"]};`)
			p.Eval(t, `window.rows = 20; const send = window.fetch;
				window.fetch = (url, opts) => String(url).includes("/audit?") ? Promise.resolve(Response.json({
					items: Array.from({length: window.rows}, (_, i) => ({event_id: "e" + i, kind: "changed"}))
				})) : send(url, opts); true`)
			p.open("O4.KR2.W8", "")
			p.Eval(t, `window.q = s => document.querySelector(s);
				window.summary = q(".ip-history summary");
				summary.click()`)
			p.Wait(t, `q(".ip-history-body .ip-fold")`)
			p.Eval(t, `q(".ip-history-body .ip-fold summary").click();
				summary.focus();
				window.updated = true;
				window.rows = 21`)
			p.Eval(t, `(async () => {
				const board = await __warm();
				await __detail.refreshItem(__ctx, board, new Set(["d-w8"]));
				return true;
			})()`)
			p.Wait(t, `q(".ip-history-body").querySelectorAll(".ip-history-row").length === 21`)
			p.eq("earlier rows stay unfolded", `String(q(".ip-history-body .ip-fold").open)`, "true")
			p.eq("history summary keeps focus", `String(document.activeElement === summary)`, "true")
		})
	}
}

// animateLog records every Element.animate call from now on, so a test can say which nodes ran which animation.
const animateLog = `window.__anims = []; const o = Element.prototype.animate; Element.prototype.animate = function (f, opts) { const animation = o.apply(this, arguments); window.__anims.push({ cls: String(this.className), dur: opts && opts.duration, keys: JSON.stringify(f), animation }); return animation; }; true`

func TestItemDetailOpensInstantlyAndDragsToDismiss(t *testing.T) {
	t.Parallel()
	t.Run("PaintsFromTheRowWhileTheViewIsHeld", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		hold := make(chan struct{})
		f.hold = hold
		p := openDetailPage(t, f, "#/work", 800)
		p.Eval(t, `window.__warm().then(() => true)`)
		var got struct {
			Ms             float64
			Title          string
			Phrase         string
			PipelineHidden bool
			CtxO           string
			CtxKr          string
			Skeleton       int
			Loading        bool
		}
		p.Eval(t, holdClock)
		raw := p.EvalString(t, `(async () => {
  const t0 = performance.now();
  void window.__detail.openItem(window.__ctx, "O4.KR2.W8", "");
  await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
  return String(performance.now() - t0);
})()`)
		// Drive the production whenSlow timer (80ms) on the controlled clock: no skeleton before 80ms, one detail skeleton by 100ms while stages wait.
		p.Eval(t, `window.__clock.advance(79)`)
		if got := p.EvalString(t, `String(document.querySelectorAll("[data-item-panel] [data-skeleton]").length)`); got != "0" {
			t.Errorf("skeletons before 80ms whenSlow delay = %s, want 0", got)
		}
		p.Eval(t, `window.__clock.advance(21)`)
		stateRaw := p.EvalString(t, `(() => {
  const q = (s) => document.querySelector(s);
  return JSON.stringify({ ms: `+raw+`, title: q("[data-item-title]").textContent, phrase: q(".ip-phrase").textContent, pipelineHidden: Boolean(q('[data-section="pipeline"]')?.hidden),
    ctxO: q('[data-ctx="o"] .ip-ctx-title').textContent, ctxKr: q('[data-ctx="kr"] .ip-ctx-title').textContent,
    skeleton: document.querySelectorAll("[data-item-panel] [data-skeleton]").length, loading: /loading/i.test(q("[data-item-panel]").innerText) });
})()`)
		if err := json.Unmarshal([]byte(stateRaw), &got); err != nil {
			t.Fatal(err)
		}
		if os.Getenv("TEUET_PERF") == "1" && got.Ms > 100 {
			t.Errorf("instant paint took %.1fms, want <= 100ms", got.Ms)
		}
		if got.Title != "Board: everything expanded by default" || got.Phrase == "" || !got.PipelineHidden || got.CtxO != "O4" || got.CtxKr != "KR2" {
			t.Errorf("instant paint = %+v", got)
		}
		if got.Skeleton != 1 || got.Loading {
			t.Errorf("held view: %d skeleton blocks, loading text %v", got.Skeleton, got.Loading)
		}
		close(hold)
		p.Wait(t, `document.querySelector(".ip-goal-text") && !document.querySelector("[data-skeleton]") && !document.querySelector('[data-section="pipeline"]').hidden`)
	})

	t.Run("PrefetchedItemOpensHydrated", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		p.Eval(t, `window.__detail.prefetchItem(window.__ctx, "O4.KR2.W8").then(() => true)`)
		views, boards := f.count("/api/v1/views/dossiers/"), f.count("/api/v1/views/board")
		raw := p.EvalString(t, `(async () => {
  const done = window.__detail.openItem(window.__ctx, "O4.KR2.W8", "");
  await new Promise((r) => requestAnimationFrame(r));
  const out = [document.querySelectorAll("[data-skeleton]").length, !!document.querySelector(".ip-goal-text")];
  await done;
  return JSON.stringify(out);
})()`)
		if raw != "[0,true]" {
			t.Errorf("after prefetch: skeletons and hydrated = %s", raw)
		}
		if f.count("/api/v1/views/dossiers/") != views || f.count("/api/v1/views/board") != boards {
			t.Errorf("open after prefetch issued requests: views %d->%d, board %d->%d", views, f.count("/api/v1/views/dossiers/"), boards, f.count("/api/v1/views/board"))
		}
	})

	t.Run("DesktopSlidesOnceAndSecondItemReplaces", func(t *testing.T) {
		t.Parallel()
		p := openDetailPage(t, newDetailFixture(), "#/work", 800)
		p.Eval(t, animateLog)
		p.Eval(t, `location.hash = "#/work"; window.__h = history.length`)
		p.open("O4.KR2.W8", "")
		p.eq("one panel animation, 240ms, transform", `JSON.stringify(window.__anims.filter((a) => a.cls.includes("item-panel")).map((a) => [a.dur, a.keys.includes("translateX")]))`, "[[240,true]]")
		p.eq("pushed one entry", `String(history.length - window.__h)`, "1")
		p.Eval(t, `window.__node = document.querySelector(".item-panel"); window.__anims = []`)
		p.open("O4.KR2.W9", "")
		p.Wait(t, `document.querySelector("[data-item-title]").textContent.startsWith("Landed")`)
		p.eq("panel node kept", `String(window.__node === document.querySelector(".item-panel"))`, "true")
		p.eq("no panel animation for the second item", `String(window.__anims.filter((a) => a.cls.includes("item-panel")).length)`, "0")
		p.eq("replaced, not pushed", `String(history.length - window.__h) + location.hash`, "1#/work/O4.KR2.W9")
		p.Eval(t, `history.back()`)
		p.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/work"`)
	})

	t.Run("PhoneSheetDragsToDismiss", func(t *testing.T) {
		t.Parallel()
		p := openDetailPage(t, newDetailFixture(), "#/work", 560)
		p.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 560, "deviceScaleFactor": 1, "mobile": true}, nil)
		p.Call(t, "Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true, "maxTouchPoints": 1}, nil)
		touch := func(kind string, y, ts float64) {
			pts := []map[string]any{{"x": 195, "y": y}}
			if kind == "touchEnd" {
				pts = []map[string]any{}
			}
			p.Call(t, "Input.dispatchTouchEvent", map[string]any{"type": kind, "touchPoints": pts, "timestamp": ts}, nil)
		}
		drag := func(y0, dy float64, steps int, step time.Duration) {
			ts := float64(time.Now().UnixNano()) / 1e9
			touch("touchStart", y0, ts)
			for i := 1; i <= steps; i++ {
				ts += step.Seconds()
				touch("touchMove", y0+dy*float64(i)/float64(steps), ts)
			}
			touch("touchEnd", 0, ts)
		}
		reopen := func() {
			p.Navigate(t, p.url+"/h.html#/work")
			p.Wait(t, `window.__detail`)
			p.open("O4.KR2.W8", "")
		}
		reopen()
		p.eq("navrow 44px with a 36x4 grabber", `(() => { const h = document.querySelector(".ip-navrow").getBoundingClientRect(), g = document.querySelector(".ip-grabber").getBoundingClientRect(); return [h.height, g.width, g.height].join(); })()`, "44,36,4")
		h := p.EvalFloat(`document.querySelector("[data-item-panel]").getBoundingClientRect().height`)

		// 10% from the header springs back, still open at translateY(0).
		p.Eval(t, animateLog)
		drag(22, 0.1*h, 12, 60*time.Millisecond)
		p.Wait(t, `window.__spring = window.__anims.find((a) => a.cls.includes("item-panel") && a.keys.includes("translateY(0px)"))`)
		p.Eval(t, `window.__spring.animation.finished.then(() => true)`)
		p.eq("still open at translateY(0)", `document.querySelector("[data-item-panel]").style.transform + "|" + Math.round(document.querySelector("[data-item-panel]").getBoundingClientRect().top) + "|" + location.hash`, "translateY(0px)|0|#/work/O4.KR2.W8")

		// A drag that starts on a body scrolled to 200px does not move the sheet.
		p.Eval(t, `document.querySelector(".ip-body").scrollTop = 200`)
		if got := p.EvalFloat(`document.querySelector(".ip-body").scrollTop`); got < 150 {
			t.Fatalf("body does not scroll (%v); the fixture is too short", got)
		}
		drag(300, 150, 10, 30*time.Millisecond)
		p.eq("sheet unmoved", `Math.round(document.querySelector("[data-item-panel]").getBoundingClientRect().top) + "|" + document.querySelector("[data-item-panel]").style.transform`, "0|translateY(0px)")

		// 40% from the header dismisses it and restores #/work.
		drag(22, 0.4*h, 8, 20*time.Millisecond)
		p.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/work"`)

		// From a body at the top, the same drag dismisses too.
		p.open("O4.KR2.W8", "")
		p.Eval(t, `document.querySelector(".ip-body").scrollTop = 0`)
		drag(200, 0.5*h, 8, 20*time.Millisecond)
		p.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/work"`)
	})

	t.Run("ColdLoadOpensOnTheStage", func(t *testing.T) {
		t.Parallel()
		p := openDetailPage(t, newDetailFixture(), "#/work/O4.KR2.W8?stage=audit", 520)
		p.Wait(t, `document.querySelector(".ip-goal-text") && document.querySelector("[data-item-panel]").getAnimations().length === 0`)
		p.Wait(t, fmtInBody("audit"))
		p.eq("url untouched", `location.hash`, "#/work/O4.KR2.W8?stage=audit")
		p.pressEscape()
		p.Wait(t, `!document.querySelector("[data-item-panel]") && location.hash === "#/work"`)
	})
}

// TestItemDetailOpensScrolledToTop: opening an item with no stage requested, and stepping to another item the
// same way, always lands the panel body at the top — never mid-way down at whatever stage happens to be
// running.
func TestItemDetailOpensScrolledToTop(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 520)
	p.open("O4.KR2.W8", "")
	p.eq("opens scrolled to the top", `String(document.querySelector(".ip-body").scrollTop)`, "0")

	p.Eval(t, `document.querySelector(".ip-body").scrollTop = 300`)
	p.open("O4.KR2.W9", "")
	p.Wait(t, `document.querySelector("[data-item-title]").textContent.startsWith("Landed")`)
	p.eq("stepped item also starts at the top", `String(document.querySelector(".ip-body").scrollTop)`, "0")
}

func fmtInBody(stage string) string {
	return `(() => { const b = document.querySelector(".ip-body").getBoundingClientRect(), s = document.querySelector('[data-stage="` + stage + `"]').getBoundingClientRect(); return s.top >= b.top - 2 && s.top < b.bottom - 20; })()`
}

func (p *detailPage) EvalFloat(js string) float64 {
	p.t.Helper()
	return float64(p.Eval(p.t, js).(float64))
}
