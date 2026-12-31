package webui_test

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// The queue's two collaborators (WP-E) are replaced by recorders, so this test pins only the queue: act() is
// called and nothing else is, and a decision stays pending until the test settles it.
const queuePage = `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1">
<link rel="stylesheet" href="/styles.css"><link rel="stylesheet" href="/css/motion.css"><link rel="stylesheet" href="/css/attention.css">
<body><div id="host"></div><div style="height:3000px"></div>
<script type="module">
import { renderQueue } from "/lib/attention.js";
window.__acts = []; window.__settle = [];
window.show = (items, idle) => document.getElementById("host").replaceChildren(renderQueue({ isHuman: true }, { items, idle }));
window.patch = (items) => renderQueue({ isHuman: true }, { items });
window.item = (id, next = "approve", extra = {}) => ({ group: "needs_you", why: { answer: "ask", acknowledge: "finding" }[next] || "decision", next, since: "2026-12-11T09:00:00Z", dossier_id: id, ref: "ref-" + id, handle: "O1.KR1." + id, title: "title " + id, ...extra });
document.body.dataset.ready = "1";
</script>`

const optimisticStub = `export function act(ctx, item, name, extra) {
  return new Promise((resolve) => { window.__acts.push({ handle: item.handle, name, ...extra }); window.__settle.push(resolve); });
}`

const itemDetailStub = `export function openItem(ctx, handle, stage) { (window.__opened ||= []).push(handle); }`

func queueServer(t *testing.T) *httptest.Server {
	t.Helper()
	js := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, body)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/q.html", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, queuePage) })
	mux.HandleFunc("/lib/optimistic.js", js(optimisticStub))
	mux.HandleFunc("/lib/item-detail.js", js(itemDetailStub))
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func queueBrowser(t *testing.T, srv *httptest.Server, touch bool) *cdp.Page {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	b := cdp.Start(t, ctx, cdp.RequireChromium(t))
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	if touch {
		b.Call(t, "Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true}, nil)
	}
	b.Navigate(t, srv.URL+"/q.html")
	b.Wait(t, `document.body.dataset.ready === "1"`)
	return b
}

// TestNeedsYouQueueActsOnlyThroughAct pins the queue's content, its single write path and its leave/undo flow.
func TestNeedsYouQueueActsOnlyThroughAct(t *testing.T) {
	t.Parallel()
	// The module has no request code and never imports the action client.
	src, err := fs.ReadFile(webui.StaticFS(), "lib/attention.js")
	if err != nil {
		t.Fatal(err)
	}
	if bad := regexp.MustCompile(`fetch\(|XMLHttpRequest|sendBeacon|actions\.js`).Find(src); bad != nil {
		t.Errorf("attention.js contains %q", bad)
	}

	b := queueBrowser(t, queueServer(t), false)
	b.Eval(t, `show([item("a"), item("b", "answer", { ask: { id: "ref-b", options: ["yes", "no"] }, question: "go?" })])`)
	// "open" is navigation, not an action (tagged data-nav, never data-action): a viewer keeps it.
	if got := b.EvalString(t, `Array.from(document.querySelectorAll("[data-attention-item]")).map((c) => c.querySelector(".queue-handle").textContent + "|" + c.querySelector(".queue-title").textContent + "|" + Array.from(c.querySelectorAll(".queue-actions button")).map((x) => x.dataset.action || x.dataset.nav).join(",")).join(" ; ")`); got != "O1.KR1.a|title a|approve,reject,open ; O1.KR1.b|title b|answer,answer,open" {
		t.Errorf("items = %q", got)
	}
	if got := b.EvalInt(t, `Array.from(document.querySelectorAll(".queue-actions button, .queue-reason button")).filter((x) => x.offsetParent && x.getBoundingClientRect().height < 44).length`); got != 0 {
		t.Errorf("%d buttons under 44px", got)
	}

	// Approve calls act once, the item collapses, the next item has focus and the count ticks down.
	b.Click(t, `[data-attention-item] [data-action="approve"]`)
	b.Wait(t, `document.querySelectorAll("[data-attention-item]").length === 1 && document.querySelector(".queue-count").textContent === "1"`)
	if got := b.EvalString(t, `JSON.stringify(window.__acts) + (document.activeElement === document.querySelector("[data-attention-item]"))`); got != `[{"handle":"O1.KR1.a","name":"approve"}]true` {
		t.Errorf("after approve: %s", got)
	}
	// Undo brings the item back at its original position.
	b.Eval(t, `window.__settle[0]("undone")`)
	b.Wait(t, `document.querySelectorAll("[data-attention-item]").length === 2`)
	if got := b.EvalString(t, `Array.from(document.querySelectorAll(".queue-handle")).map((x) => x.textContent).join()`); got != "O1.KR1.a,O1.KR1.b" {
		t.Errorf("order after undo = %s", got)
	}

	// An SSE update keeps the surviving nodes and inserts the newcomer.
	b.Eval(t, `window.__keep = document.querySelector("[data-attention-item]"); patch([item("c"), item("a"), item("b", "answer", { ask: { id: "ref-b", options: ["yes", "no"] }, question: "go?" })])`)
	b.Wait(t, `document.querySelectorAll("[data-attention-item]").length === 3`)
	if got := b.EvalString(t, `String(document.querySelectorAll("[data-attention-item]")[1] === window.__keep)`); got != "true" {
		t.Error("an update replaced a surviving item")
	}

	// Nothing waiting: one muted line, no item, no heading.
	b.Eval(t, `patch([])`)
	b.Wait(t, `document.querySelectorAll("[data-attention-item]").length === 0`)
	if got := b.EvalString(t, `document.querySelector(".queue-idle").textContent + "|" + document.querySelector(".queue-heading").hidden`); got != "None waiting on you alone|true" {
		t.Errorf("empty = %q", got)
	}
}

func TestNeedsYouDecisionRequests(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"reject", "dismiss", "acknowledge"} {
		t.Run(action, func(t *testing.T) {
			f := newDetailFixture()
			b := openDetailPage(t, f, "#/work", 800)
			next := "acknowledge"
			if action == "reject" {
				next = "approve"
			}
			b.Eval(t, fmt.Sprintf(`(async () => {
  const { renderQueue } = await import("/lib/attention.js");
  document.body.append(renderQueue(window.__ctx, {items: [{
    dossier_id: "d-w8", handle: "O4.KR2.W8", title: "Review", next: %q, ref: %q
  }]}));
})()`, next, findingA))
			b.Eval(t, holdClock)
			b.Click(t, fmt.Sprintf(`[data-attention-item] [data-action=%q]`, action))
			if action != "acknowledge" {
				const input = ".queue-reason-input"
				b.Wait(t, `document.activeElement === document.querySelector(".queue-reason-input")`)
				for _, value := range []string{"", "   "} {
					b.SetInput(t, input, value)
					for _, event := range []string{"keyDown", "keyUp"} {
						b.Call(t, "Input.dispatchKeyEvent", map[string]any{
							"type": event, "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "text": "\r",
						}, nil)
					}
					b.eq("empty reason leaves the row ready", `String(document.activeElement.matches(".queue-reason-input") &&
  document.querySelector('[data-action="reason-send"]').disabled && !document.querySelector("[data-item-panel]"))`, "true")
					b.advance(5000, 0)
				}
				b.SetInput(t, input, " missing test ")
				b.Click(t, `[data-action="reason-send"]`)
			}
			post := b.endUndoWindow(f)[0]
			if action == "reject" {
				if post.Path != "/api/v1/verdicts" || post.Body["decision"] != action || post.Body["reason"] != "missing test" {
					t.Fatalf("verdict request = %+v", post)
				}
				return
			}
			if post.Path != "/api/v1/findings/"+findingA+"/decide" || post.Body["finding_id"] != findingA ||
				post.Body["action"] != map[string]string{"dismiss": "dismissed", "acknowledge": "acknowledged"}[action] || (action == "dismiss" && post.Body["reason"] != "missing test") {
				t.Fatalf("finding request = %+v", post)
			}
		})
	}
}

// touch sends one finger down at (x, y), moves it by (dx, dy) in steps and lifts it.
func touch(t *testing.T, b *cdp.Page, x, y, dx, dy float64) {
	t.Helper()
	send := func(kind string, px, py, ts float64) {
		pts := []map[string]any{}
		if kind != "touchEnd" {
			pts = append(pts, map[string]any{"x": px, "y": py})
		}
		b.Call(t, "Input.dispatchTouchEvent", map[string]any{"type": kind, "touchPoints": pts, "timestamp": ts}, nil)
	}
	ts := float64(time.Now().UnixNano()) / 1e9
	send("touchStart", x, y, ts)
	for i := 1; i <= 8; i++ {
		ts += 0.016
		send("touchMove", x+dx*float64(i)/8, y+dy*float64(i)/8, ts)
	}
	send("touchEnd", x+dx, y+dy, ts)
}

// TestNeedsYouSwipeArmsButNeverApproves pins the phone swipe: it arms and rests open, never calls act itself.
func TestNeedsYouSwipeArmsButNeverApproves(t *testing.T) {
	t.Parallel()
	b := queueBrowser(t, queueServer(t), true)
	b.Eval(t, `show([item("a"), item("b")])`)
	centre := `(() => { const r = document.querySelector("[data-attention-item] .queue-title").getBoundingClientRect(); return [r.left + 20, r.top + r.height / 2]; })()`
	xy := func() (float64, float64) {
		return float64(b.EvalInt(t, centre+`[0]`)), float64(b.EvalInt(t, centre+`[1]`))
	}
	confirmVisible := `(() => { const c = document.querySelector('[data-action="confirm-approve"]'); return getComputedStyle(c).visibility === "visible" && getComputedStyle(c.parentElement).display !== "none"; })()`

	// 60px springs back and uncovers no button.
	b.Eval(t, holdClock)
	x, y := xy()
	touch(t, b, x, y, 60, 0)
	b.Wait(t, `!document.querySelector("[data-attention-item]").classList.contains("is-settling") && new DOMMatrix(getComputedStyle(document.querySelector("[data-attention-item]")).transform).m41 === 0`)
	if got := b.EvalString(t, `new DOMMatrix(getComputedStyle(document.querySelector("[data-attention-item]")).transform).m41 + "|" + `+confirmVisible); got != "0|false" {
		t.Errorf("short swipe = %q", got)
	}

	// A mostly vertical drag leaves the item alone.
	touch(t, b, x, y+200, 15, -80)
	b.Wait(t, `scrollY > 0`)
	if got := b.EvalString(t, `new DOMMatrix(getComputedStyle(document.querySelector("[data-attention-item]")).transform).m41 + "|" + (scrollY > 0)`); got != "0|true" {
		t.Errorf("vertical drag = %s, want an untouched item and a scrolled page", got)
	}
	b.Eval(t, `scrollTo(0, 0)`)

	// 120px right arms: the item rests open with a Confirm button and nothing was sent.
	touch(t, b, x, y, 120, 0)
	b.Wait(t, `document.querySelector("[data-attention-item]").parentElement.dataset.open === "approve" && !document.querySelector("[data-attention-item]").classList.contains("is-settling") && new DOMMatrix(getComputedStyle(document.querySelector("[data-attention-item]")).transform).m41 > 100`)
	if got := b.EvalString(t, confirmVisible+` + "|" + window.__acts.length + "|" + (new DOMMatrix(getComputedStyle(document.querySelector("[data-attention-item]")).transform).m41 > 100)`); got != "true|0|true" {
		t.Errorf("armed swipe = %q", got)
	}
	// A queue update keeps it open and its node.
	b.Eval(t, `window.__keep = document.querySelector("[data-attention-item]"); patch([item("z"), item("a"), item("b")])`)
	b.Wait(t, `document.querySelectorAll("[data-attention-item]").length === 3`)
	if got := b.EvalString(t, `String(document.querySelectorAll("[data-attention-item]")[1] === window.__keep && document.querySelectorAll("[data-attention-item]")[1].parentElement.dataset.open === "approve")`); got != "true" {
		t.Error("update closed or replaced the open item")
	}
	// Without a tap it closes itself between 3.5s and 5s (measured on the page's controlled clock).
	b.Eval(t, `window.__clock.advance(3500)`)
	if b.EvalString(t, `String(window.__keep.parentElement.dataset.open === "approve")`) != "true" {
		t.Error("closed before 3.5s")
	}
	b.Eval(t, `window.__clock.advance(1500)`)
	b.Wait(t, `window.__keep.parentElement.dataset.open !== "approve" && !window.__keep.classList.contains("is-settling")`)

	// Re-arm and tap Confirm: act is called once.
	x, y = float64(b.EvalInt(t, `(() => { const r = window.__keep.querySelector(".queue-title").getBoundingClientRect(); return r.left + 20; })()`)), float64(b.EvalInt(t, `(() => { const r = window.__keep.querySelector(".queue-title").getBoundingClientRect(); return r.top + r.height / 2; })()`))
	touch(t, b, x, y, 120, 0)
	b.Wait(t, `window.__keep.parentElement.dataset.open === "approve" && !window.__keep.classList.contains("is-settling")`)
	b.Eval(t, `window.__keep.parentElement.querySelector('[data-action="confirm-approve"]').click()`)
	if got := b.EvalString(t, `JSON.stringify(window.__acts)`); got != `[{"handle":"O1.KR1.a","name":"approve"}]` {
		t.Errorf("acts after confirm = %s", got)
	}

	// A left swipe opens the reason field and writes nothing.
	x, y = float64(b.EvalInt(t, `(() => { const r = document.querySelector("[data-attention-item] .queue-title").getBoundingClientRect(); return r.left + r.width - 20; })()`)), float64(b.EvalInt(t, `(() => { const r = document.querySelector("[data-attention-item] .queue-title").getBoundingClientRect(); return r.top + r.height / 2; })()`))
	touch(t, b, x, y, -120, 0)
	b.Wait(t, `document.querySelector(".queue-reason:not([hidden])")`)
	if got := b.EvalInt(t, `window.__acts.length`); got != 1 {
		t.Errorf("a left swipe wrote: %d acts", got)
	}
}
