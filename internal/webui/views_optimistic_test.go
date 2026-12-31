package webui_test

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
)

const (
	phraseW8   = "Needs you · Confirm · delivered 11m ago"
	rowPhrase  = `document.querySelector('.item-row[data-key="O4.KR2.W8"] [data-phrase]').textContent`
	toastCount = `String(document.querySelectorAll("#toast-stack .toast").length)`
)

// holdClock stops the page's clock for every setTimeout made from now on: a timer runs only when window.__clock.advance
// reaches it, in order of time. writes counts the POST requests the page has started, so none can hide on its way.
const holdClock = `(() => {
  const [set, clear, send] = [window.setTimeout, window.clearTimeout, window.fetch];
  const timers = new Map();
  let now = 0, last = 0;
  const settle = () => new Promise((resolve) => set(resolve, 0));
  window.setTimeout = (fn, ms = 0, ...args) => (timers.set(--last, { at: now + ms, run: () => fn(...args) }), last);
  window.clearTimeout = (id) => timers.delete(id) || clear(id);
  window.fetch = (url, opts) => { if (opts?.method === "POST") window.__clock.writes++; return send(url, opts); };
  window.__clock = { timers, writes: 0, async advance(ms) {
    const end = now + ms;
    for (;;) {
      const [id, timer] = [...timers].filter(([, { at }]) => at <= end).sort(([, a], [, b]) => a.at - b.at)[0] || [];
      if (!timer) break;
      timers.delete(id);
      now = timer.at;
      timer.run();
      await settle();
    }
    now = end;
    await settle();
  } };
  return true;
})()`

const undoToasts = `String(document.querySelectorAll("#toast-stack [data-undo]").length)`

// advance moves the held clock and checks how many writes the page has started by then.
func (p *detailPage) advance(ms, writes int) {
	p.t.Helper()
	p.Eval(p.t, fmt.Sprintf(`window.__clock.advance(%d)`, ms))
	if got := p.EvalString(p.t, `window.__clock.writes`); got != fmt.Sprint(writes) {
		p.t.Fatalf("%s write(s) started after %dms more, want %d", got, ms, writes)
	}
}

// actNow starts an action on the page; the result lands in window.__result.
func (p *detailPage) actNow(handle, id, name, opts string) {
	p.t.Helper()
	p.Eval(p.t, fmt.Sprintf(`window.__result = null; void window.__act(window.__ctx, { dossier_id: %q, handle: %q }, %q, %s).then((v) => (window.__result = v))`, id, handle, name, opts))
}

// waitUntil polls cond until it returns true or cdp.WaitTimeout elapses.
func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(cdp.WaitTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func (p *detailPage) waitPosts(f *detailFixture, n int) []detailPost {
	p.t.Helper()
	waitUntil(p.t, fmt.Sprintf("%d write(s)", n), func() bool { return len(f.postsNow()) >= n })
	return f.postsNow()
}

// endUndoWindow checks that the first action writes nothing until its 5s are over, and returns the write that follows.
func (p *detailPage) endUndoWindow(f *detailFixture) []detailPost {
	p.t.Helper()
	p.Wait(p.t, undoToasts+` === "1"`)
	p.advance(4999, 0)
	p.eq("undo is offered to the end", undoToasts, "1")
	p.advance(1, 1)
	return p.waitPosts(f, 1)
}

func TestToastReturnsFocusToApprove(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 800)
	p.open("O4.KR2.W8", "confirm")
	const approve = ".action-bar [data-action=approve]"
	for _, button := range []string{"[data-undo]", ".toast-x"} {
		p.Eval(t, `document.querySelector(".action-bar [data-action=approve]").focus()`)
		p.Click(t, approve)
		p.WaitSelector(t, button)
		p.Eval(t, fmt.Sprintf("document.querySelector(%q).focus()", button))
		p.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "text": "\r"}, nil)
		p.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
		p.eq("dismissed "+button, `document.querySelector(".toast")?.dataset.leaving || "gone"`, "true")
		p.Wait(t, toastCount+` === "0"`)
		p.eq("focus after "+button, `document.activeElement.dataset.action || document.activeElement.tagName`, "approve")
		if button == "[data-undo]" && len(f.postsNow()) != 0 {
			t.Error("Undo sent the approval")
		}
	}
	p.waitPosts(f, 1)
}

func TestOptimisticRepeatPress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, handle, button string }{
		{"approve", "O4.KR2.W8", "[data-action=approve]"},
		{"answer", "O4.KR2.W13", "[data-ask=ask-alice-item]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDetailFixture()
			f.holdWrite = make(chan struct{})
			release := sync.OnceFunc(func() { close(f.holdWrite) })
			defer release()
			p := openDetailPage(t, f, "#/work", 800)
			p.open(tc.handle, "confirm")
			p.WaitSelector(t, tc.button)
			p.Eval(t, fmt.Sprintf("document.querySelector(%q).focus()", tc.button))
			p.Eval(t, holdClock)
			p.Click(t, tc.button)
			p.Wait(t, undoToasts+` === "1"`)
			p.Eval(t, `window.__undo = document.querySelector("[data-undo]")`)
			p.advance(2000, 0)
			p.Click(t, tc.button)
			p.advance(2999, 0)
			p.eq("original undo", `String(window.__undo.isConnected)`, "true")
			p.advance(1, 1)
			p.waitPosts(f, 1)
			p.Click(t, tc.button)
			p.advance(5000, 1)
			p.eq("no new undo during send", undoToasts, "0")
			release()
			p.Wait(t, `window.__refreshes === 1`)
			p.advance(5000, 1)
			p.eq("no second job", undoToasts, "0")
		})
	}
}

func TestOptimisticReloadRefusal(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 800)
	p.open("O4.KR2.W8", "confirm")
	p.WaitSelector(t, "[data-action=approve]")
	p.Eval(t, holdClock)
	p.Eval(t, `window.__fetch = window.fetch;
window.fetch = (url, opts) => url.endsWith("/views/dossiers/d-w8") ? Promise.reject(new Error("offline")) : window.__fetch(url, opts)`)
	p.Click(t, "[data-action=approve]")
	p.advance(5000, 0)
	p.eq("reason and Retry", `String(!!document.querySelector('[data-toast="danger"] [data-retry]') && document.querySelector('[data-toast="danger"]').textContent.includes("offline"))`, "true")
	if t.Failed() {
		return
	}
	p.Eval(t, `window.fetch = window.__fetch`)
	p.Click(t, "[data-retry]")
	p.Wait(t, undoToasts+` === "1"`)
	p.Click(t, "[data-undo]")
	p.advance(5000, 0)
}

func TestPanelActionSettlement(t *testing.T) {
	for _, width := range []int{1280, 390} {
		for _, lang := range []string{"en", "zh"} {
			t.Run(fmt.Sprintf("%d/%s", width, lang), func(t *testing.T) {
				t.Parallel()
				f := newDetailFixture()
				f.steerText = "Check the second example after the dependency lands\n<keep this literal>"
				f.auditOverride = historyRows("d-w8", 1)
				f.auditOverride[0]["kind"] = "steer.applied"
				f.auditOverride[0]["entity_id"] = "s1"
				p := openDetailPage(t, f, "#/work", 844)
				setViewport(t, p.Page, width, 844, width == 390)
				p.Eval(t, fmt.Sprintf(`window.__setLang(%q)`, lang))
				p.open("O4.KR2.W8", "confirm")
				p.Click(t, "[data-history] summary")
				p.WaitSelector(t, "[data-event=hev-0]")
				p.eq("note with author and time", `(() => {
  const row = document.querySelector('[data-event="hev-0"]');
  return row.textContent.includes("alice") && row.querySelector("[title]").title === "2026-12-01T08:00:00Z" && row.textContent.includes("Check the second example after the dependency lands\n<keep this literal>") && row.scrollWidth <= row.clientWidth;
})()`, "true")
				p.Click(t, "[data-more] summary")
				p.Click(t, "[data-action=park]")
				p.WaitSelector(t, "[data-reason-input]")
				p.SetInput(t, "[data-reason-input]", "Await a decision")
				p.Eval(t, holdClock)
				p.Eval(t, `window.__online = window.fetch;
window.fetch = (url, opts) => opts?.method === "POST" ? Promise.reject(new Error("offline")) : window.__online(url, opts)`)
				p.Click(t, "[data-reason-send]")
				p.WaitSelector(t, "[data-undo]")
				p.eq("menu closed", `String(document.querySelector("[data-more]").open)`, "false")
				p.eq("footer clear", `String(document.querySelector(".toast").getBoundingClientRect().bottom <= document.querySelector(".action-bar").getBoundingClientRect().top)`, "true")
				// Layout can put the toast under a stationary pointer without a mouse move.
				p.Eval(t, `document.querySelector("[data-undo-toast]").dispatchEvent(new MouseEvent("mouseenter"))`)
				p.advance(5000, 0)
				if got := p.EvalString(t, `String(!!document.querySelector('[data-toast="warn"]'))`); got != "true" {
					t.Error("stationary pointer held the write")
					p.Eval(t, `document.querySelector("[data-undo-toast]").dispatchEvent(new MouseEvent("mouseleave"))`)
					p.advance(5000, 0)
				}
				p.Eval(t, `window.fetch = window.__online`)
				p.Click(t, "[data-tray-key] button")
				p.eq("retry has no draft form", `String(document.querySelector("[data-action-reason]").getClientRects().length)`, "0")
				p.Click(t, "[data-check]")
				p.Wait(t, `!document.querySelector("[data-send-again]").hidden`)
				p.Click(t, "[data-send-again]")
				p.Wait(t, `document.querySelector("#action-tray").hidden`)
				p.Wait(t, `!document.querySelector(".action-sheet")`)
				p.Wait(t, toastCount+` === "0"`)
				p.eq("retry sheet closed", `document.querySelector("#modal-root").textContent`, "")
				p.Click(t, "[data-more] summary")
				p.Click(t, "[data-action=cancel]")
				p.WaitSelector(t, "[data-hold]")
				p.eq("hold label", `document.querySelector("[data-hold]").textContent`, map[string]string{"en": "Press and hold to confirm", "zh": "长按以确认"}[lang])
				p.SetInput(t, "[data-action-reason]", "No longer needed")
				p.Eval(t, `document.querySelector("[data-hold]").dispatchEvent(new PointerEvent("pointerdown"))`)
				p.advance(1000, 2)
				p.Wait(t, `!document.querySelector(".action-sheet")`)
				p.eq("cancel sheet closed", `document.querySelector("#modal-root").textContent`, "")
				cancel := p.waitPosts(f, 2)[1]
				payload, _ := cancel.Body["payload"].(map[string]any)
				if cancel.Body["scope"] != "cancel" || payload["note"] != "No longer needed" {
					t.Fatalf("cancel request = %+v", cancel)
				}
			})
		}
	}
}

func TestOptimisticUnknownAnswer(t *testing.T) {
	t.Parallel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			f := newDetailFixture()
			f.mode = "hang"
			p := openDetailPage(t, f, "#/work", 800)
			setViewport(t, p.Page, width, 800, width == 390)
			p.open("O4.KR2.W13", "confirm")
			const button = "[data-ask=ask-alice-item]"
			p.WaitSelector(t, button)
			p.Eval(t, `window.__before = document.querySelector(".ip-phrase").textContent`)
			p.Eval(t, holdClock)
			p.Eval(t, `window.__wire.TIMING.hard = 1200`)
			p.Click(t, button)
			p.endUndoWindow(f)
			p.advance(1200, 1)
			p.WaitSelector(t, `[data-toast="warn"]`)
			const matchesTray = `String(document.querySelector(".ip-phrase").textContent === document.querySelector("[data-tray-key]").firstElementChild.textContent)`
			p.eq("panel matches tray", matchesTray, "true")
			p.eq("covered controls", `(() => {
  const toast = document.querySelector('[data-toast="warn"]').getBoundingClientRect();
  return [...document.querySelectorAll(".item-panel button, .item-panel summary")]
    .filter(b => !b.closest("#toast-stack") && b.getClientRects().length)
    .filter(b => {
      const r = b.getBoundingClientRect();
      const body = b.closest(".ip-body")?.getBoundingClientRect();
      if (body && (toast.bottom <= body.top || toast.top >= body.bottom)) return false;
      return r.left < toast.right && r.right > toast.left && r.top < toast.bottom && r.bottom > toast.top;
    }).map(b => b.textContent).join(",");
})()`, "")
			p.Eval(t, `window.__detail.openItem(window.__ctx, "O4.KR2.W13", "confirm", true)`)
			p.eq("still unknown after repaint", matchesTray, "true")
			p.Click(t, "[data-tray-key] button")
			p.Eval(t, `window.fetch = () => Promise.resolve(Response.json({found: true}))`)
			p.Click(t, "[data-check]")
			p.Wait(t, `!document.querySelector(".action-sheet")`)
			p.Wait(t, toastCount+` === "0"`)
			p.eq("panel restored after L0 answers", `String(document.querySelector(".ip-phrase").textContent === window.__before)`, "true")
			p.eq("tray cleared", `String(document.getElementById("action-tray").hidden)`, "true")
		})
	}
}

func TestOptimisticActionUndoRollbackAndHeldConfirm(t *testing.T) {
	t.Parallel()
	prefetch := func(p *detailPage) {
		p.Eval(p.t, `window.__detail.prefetchItem(window.__ctx, "O4.KR2.W8").then(() => true)`)
	}

	t.Run("TapAppliesAtOnceAndUndoSendsNothing", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		hold := make(chan struct{})
		f.set(func() { f.holdWrite = hold })
		defer close(hold)
		p := openDetailPage(t, f, "#/work", 800)
		prefetch(p)
		p.Eval(t, holdClock)
		p.Eval(t, `window.__t0 = performance.now(); window.__result = null; void window.__act(window.__ctx, { dossier_id: "d-w8", handle: "O4.KR2.W8" }, "approve").then((v) => (window.__result = v))`)
		p.Wait(t, `document.querySelector('.item-row[data-key="O4.KR2.W8"] [data-phrase]').textContent === "Approving…"`)
		raw := p.EvalString(t, `(() => {
  const row = document.querySelector('.item-row[data-key="O4.KR2.W8"]');
  return JSON.stringify({ ms: performance.now() - window.__t0, phrase: row.querySelector("[data-phrase]").textContent, pending: row.hasAttribute("data-pending"), toasts: document.querySelectorAll("#toast-stack .toast").length, undo: document.querySelectorAll("#toast-stack [data-undo]").length });
})()`)
		var got struct {
			Ms      float64
			Phrase  string
			Pending bool
			Toasts  int
			Undo    int
		}
		_ = json.Unmarshal([]byte(raw), &got)
		if os.Getenv("TEUET_PERF") == "1" && got.Ms > 100 {
			t.Errorf("tap took %.1fms, want <= 100ms", got.Ms)
		}
		if got.Phrase != "Approving…" || !got.Pending || got.Toasts != 1 || got.Undo != 1 {
			t.Errorf("tap = %s", raw)
		}
		p.advance(4999, 0)
		p.eq("one timer ends the undo window", `(() => {
  const due = [...window.__clock.timers].filter(([, { at }]) => at === 5000);
  window.__send = due[0];
  return String(due.length);
})()`, "1")
		p.Click(t, `#toast-stack [data-undo]`)
		p.Wait(t, `window.__result === "undone"`)
		p.eq("undo cancels the timer", `String(window.__clock.timers.has(window.__send[0]))`, "false")
		p.eq("phrase restored", rowPhrase, phraseW8)
		p.Wait(t, toastCount+` === "0"`)
		p.eq("no pending mark", `String(document.querySelector('.item-row[data-key="O4.KR2.W8"]').hasAttribute("data-pending"))`, "false")
		p.Eval(t, `void window.__send[1].run()`) // a callback that fires all the same must find the job undone
		p.advance(5000, 0)                       // past the original 5s
		if n := len(f.postsNow()); n != 0 {
			t.Errorf("an undone action wrote %d request(s)", n)
		}
	})

	t.Run("WriteArrivesAfterFiveSecondsOrAtOnceOnPagehide", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		prefetch(p)
		p.Eval(t, holdClock)
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		posts := p.endUndoWindow(f)
		if b := posts[0].Body; posts[0].Path != "/api/v1/verdicts" || b["decision"] != "approve" || b["dossier_id"] != "d-w8" || b["provenance"] != "human" {
			t.Errorf("verdict = %+v", posts[0])
		}
		p.Wait(t, `window.__result === "sent"`)
		p.advance(5000, 1)
		if n := len(f.postsNow()); n != 1 {
			t.Fatalf("%d writes, want exactly one", n)
		}
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		p.Wait(t, undoToasts+` === "1"`)
		p.advance(4999, 1)
		if n := len(f.postsNow()); n != 1 {
			t.Fatalf("second action wrote early (%d)", n)
		}
		p.Eval(t, `window.dispatchEvent(new Event("pagehide"))`) // the clock stands still: only pagehide can send
		p.waitPosts(f, 2)
	})

	t.Run("RefusalRollsBackWithTheReasonAndStaysForRetry", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		f.mode = "refuse"
		// Hold the refusal response so the optimistic "Approving…" label is observed before it can
		// possibly roll back: under load the round trip to sample the DOM can itself take longer than
		// the write's own debounce window, so a single unguarded sample can race past the transient
		// state entirely. Blocking the response removes the race instead of tightening the poll.
		hold := make(chan struct{})
		f.set(func() { f.holdWrite = hold })
		p := openDetailPage(t, f, "#/work", 800)
		prefetch(p)
		p.Eval(t, holdClock)
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		p.endUndoWindow(f)
		p.eq("optimistic", rowPhrase, "Approving…")
		close(hold)
		p.Wait(t, `document.querySelector('#toast-stack [data-toast="danger"]')`)
		p.eq("rolled back with the toast", rowPhrase+` + "|" + document.querySelector('.item-row[data-key="O4.KR2.W8"]').hasAttribute("data-pending")`, phraseW8+"|false")
		p.eq("the server's reason, Retry and Open", `(() => { const t = document.querySelector('[data-toast="danger"]'); return [t.textContent.includes("the delivery changed under you"), !!t.querySelector("[data-retry]"), !!t.querySelector("[data-open]")].join(); })()`, "true,true,true")
		p.eq("result", `window.__result`, "refused")
		p.advance(10200, 1)
		p.eq("toast still there after 10s", `String(!!document.querySelector('[data-toast="danger"]'))`, "true")
		f.set(func() { f.mode = "ok" })
		p.Click(t, `[data-retry]`)
		p.Wait(t, `document.querySelector("#toast-stack [data-undo]")`)
		p.eq("retry runs the optimistic flow", rowPhrase, "Approving…")
		p.Click(t, `#toast-stack [data-undo]`)
	})

	t.Run("NoAnswerKeepsPendingAndListsTheTray", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		f.mode = "hang"
		p := openDetailPage(t, f, "#/work", 800)
		prefetch(p)
		p.Eval(t, holdClock)
		p.Eval(t, `window.__wire.TIMING.hard = 1200`)
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		p.endUndoWindow(f)
		p.advance(1200, 1)
		p.Wait(t, `window.__result === "unknown"`)
		p.eq("still pending, nothing rolled back", rowPhrase+` + "|" + document.querySelector('.item-row[data-key="O4.KR2.W8"]').hasAttribute("data-pending")`, "Approving…|true")
		p.eq("tray lists the item", `String(!document.getElementById("action-tray").hidden && /O4\.KR2\.W8/.test(document.getElementById("action-tray").textContent))`, "true")
	})

	t.Run("HoldWeightOpensTheHeldSheetAndWritesOnlyAfterTheHold", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		p.Eval(t, `window.__detail.prefetchItem(window.__ctx, "O4.KR2.W10").then(() => true)`)
		p.actNow("O4.KR2.W10", "d-w10", "approve", `{}`)
		p.WaitSelector(t, `form[data-action-sheet][data-weight="hold"]`)
		p.eq("no undo toast", `String(document.querySelectorAll("[data-undo]").length)`, "0")
		p.SetInput(t, `[data-action-reason]`, "committed upstream")
		p.Eval(t, holdClock)
		p.Eval(t, `document.querySelector("[data-hold]").dispatchEvent(new PointerEvent("pointerdown", { bubbles: true }))`)
		p.advance(999, 0)
		p.advance(1, 1)
		posts := p.waitPosts(f, 1)
		if posts[0].Path != "/api/v1/verdicts" || posts[0].Body["dossier_id"] != "d-w10" {
			t.Errorf("held write = %+v", posts[0])
		}
		p.eq("no undo toast after", `String(document.querySelectorAll("[data-undo]").length)`, "0")
	})

	t.Run("RejectAsksInlineThenRunsTheOptimisticFlow", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		p.actNow("O4.KR2.W8", "d-w8", "reject", `{}`)
		p.WaitSelector(t, `[data-action-bar] [data-reason-input]`)
		p.Wait(t, `document.activeElement.matches("[data-reason-input]")`)
		p.eq("no modal", `String(document.querySelectorAll("form[data-action-sheet], #modal-root > *").length)`, "0")
		p.eq("field is in the footer", `String(document.querySelector("[data-item-panel]").lastElementChild.contains(document.activeElement))`, "true")
		if n := len(f.postsNow()); n != 0 {
			t.Fatalf("wrote %d before the reason", n)
		}
		p.SetInput(t, `[data-reason-input]`, "does not meet the acceptance")
		p.Eval(t, holdClock)
		p.Click(t, `[data-reason-send]`)
		p.Wait(t, `document.querySelector("#toast-stack [data-undo]")`)
		p.eq("optimistic reject", rowPhrase+` + "|" + document.querySelector(".ip-phrase").textContent`, "Rejecting…|Rejecting…")
		p.Click(t, "[data-action=reject]")
		p.advance(0, 0)
		p.eq("repeat keeps undo", undoToasts, "1")
		p.Eval(t, `document.dispatchEvent(new KeyboardEvent("keydown", { key: "z", bubbles: true }))`) // z undoes the newest
		p.Wait(t, `window.__result === "undone"`)
		p.eq("phrase back", rowPhrase, phraseW8)
		p.advance(5500, 0)
		if n := len(f.postsNow()); n != 0 {
			t.Errorf("an undone reject wrote %d", n)
		}
	})

	t.Run("SecondActionOnTheItemFlushesTheFirst", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		hold := make(chan struct{})
		f.set(func() { f.holdWrite = hold })
		p := openDetailPage(t, f, "#/work", 800)
		prefetch(p)
		p.Eval(t, holdClock)
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		p.Wait(t, undoToasts+` === "1"`)
		if n := len(f.postsNow()); n != 0 {
			t.Fatalf("%d write(s) before the second action", n)
		}
		p.Eval(t, `void window.__act(window.__ctx, { dossier_id: "d-w8", handle: "O4.KR2.W8" }, "info", { reason: "fyi" }).then((v) => (window.__result2 = v))`)
		posts := p.waitPosts(f, 1)
		if posts[0].Path != "/api/v1/verdicts" {
			t.Errorf("first write = %+v", posts[0])
		}
		// The clock stands still and the first write is still unanswered: the second action is not queued yet.
		p.Wait(t, undoToasts+` === "0"`)
		close(hold)
		p.Wait(t, `window.__result === "sent" && document.querySelector("#toast-stack [data-undo]")`)
		p.eq("second is queued, not sent", `String(document.querySelectorAll("#toast-stack [data-undo]").length)`, "1")
		if n := len(f.postsNow()); n != 1 {
			t.Fatalf("%d writes, want 1 (the second is still in its window)", n)
		}
		p.Click(t, `#toast-stack [data-undo]`)
		p.Wait(t, `window.__result2 === "undone"`)
	})

	t.Run("ReducedMotionHasNoSlideAndKeepsTheFiveSecondWindow", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		p.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]any{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
		p.Navigate(t, p.url+"/h.html#/work")
		p.Wait(t, `window.__detail`)
		p.Eval(t, animateLog)
		p.open("O4.KR2.W8", "")
		p.eq("open, no transform animation", `String(document.querySelectorAll("[data-item-panel]").length) + "|" + window.__anims.filter((a) => a.keys.includes("transform") && a.cls.includes("item-panel")).length`, "1|0")
		p.Eval(t, holdClock)
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		p.endUndoWindow(f)
	})
}

func TestOptimisticAskAnswerSendsReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, askID, kind, option, reason string
	}{
		{"authorization", "ask-auth-1", "authorization", "approve", "checked the release window"},
		{"decline_irreversible", "ask-irrev-1", "irreversible_risk", "deny", "freeze is still active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDetailFixture()
			f.asksOverride = []any{map[string]any{
				"id": tc.askID, "kind": tc.kind, "addressee": "alice", "state": "open",
				"question": "Proceed with deployment?", "options": []string{"approve", "deny"},
			}}
			p := openDetailPage(t, f, "#/work", 800)
			p.open("O4.KR2.W8", "confirm")
			btn := fmt.Sprintf(`[data-ask=%q][data-option=%q]`, tc.askID, tc.option)
			p.WaitSelector(t, btn)
			p.Click(t, btn)
			p.WaitSelector(t, `[data-action-bar] [data-reason-input]`)
			p.SetInput(t, `[data-action-bar] [data-reason-input]`, tc.reason)
			p.Eval(t, holdClock)
			p.Click(t, `[data-action-bar] [data-reason-send]`)
			posts := p.endUndoWindow(f)
			if got := posts[0]; got.Path != "/api/v1/asks/"+tc.askID+"/answer" ||
				got.Body["ask_id"] != tc.askID || got.Body["option"] != tc.option ||
				got.Body["reason"] != tc.reason || got.Body["action_token"] == "" {
				t.Fatalf("answer request = %+v, want reason %q", got, tc.reason)
			}
		})
	}

	t.Run("sheet_sends_reason", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		p.Eval(t, `(async () => {
  const { openAskSheet } = await import("/lib/action-sheet.js");
  openAskSheet(window.__ctx, { id: "ask-sheet-1", kind: "authorization", addressee: "alice", question: "Authorize?" }, "approve");
})()`)
		p.WaitSelector(t, `form[data-action-sheet] [data-action-reason]`)
		p.SetInput(t, `form[data-action-sheet] [data-action-reason]`, "verified on staging")
		p.Click(t, `form[data-action-sheet] [data-confirm]`)
		posts := p.waitPosts(f, 1)
		if got := posts[0]; got.Path != "/api/v1/asks/ask-sheet-1/answer" ||
			got.Body["ask_id"] != "ask-sheet-1" || got.Body["option"] != "approve" ||
			got.Body["reason"] != "verified on staging" || got.Body["action_token"] == "" {
			t.Fatalf("sheet answer request = %+v, want reason %q", got, "verified on staging")
		}
	})
}

func TestOptimisticRetryAfterConflict(t *testing.T) {
	t.Parallel()

	t.Run("SteerRetryReadsFreshRevision", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		f.rev = 3
		f.mode = "conflict"
		p := openDetailPage(t, f, "#/work", 800)
		p.open("O4.KR2.W8", "confirm")
		p.Click(t, "[data-more] summary")
		p.Click(t, "[data-action=park]")
		p.WaitSelector(t, "[data-reason-input]")
		p.SetInput(t, "[data-reason-input]", "wait for upstream")
		p.Eval(t, holdClock)
		p.Click(t, "[data-reason-send]")
		posts := p.endUndoWindow(f)
		if got := posts[0].Body["base_rev"]; got != float64(3) {
			t.Fatalf("first base_rev = %v, want 3", got)
		}
		p.WaitSelector(t, `[data-toast="danger"] [data-retry]`)
		f.set(func() {
			f.rev = 4
			f.mode = "ok"
		})
		p.Click(t, `[data-toast="danger"] [data-retry]`)
		p.Wait(t, `document.querySelectorAll('#toast-stack [data-undo-toast]:not([data-leaving="true"])').length === 1`)
		p.advance(5000, 2)
		posts = p.waitPosts(f, 2)
		if got := posts[1].Body["base_rev"]; got != float64(4) {
			t.Fatalf("retry base_rev = %v, want 4", got)
		}
		payload, _ := posts[1].Body["payload"].(map[string]any)
		park, _ := payload["park"].(map[string]any)
		if park["text"] != "wait for upstream" {
			t.Fatalf("retry park payload = %+v, want text preserved", payload)
		}
	})

	for _, decision := range []string{"approve", "reject"} {
		t.Run("VerdictRetryOpensChangedDelivery_"+decision, func(t *testing.T) {
			t.Parallel()
			f := newDetailFixture()
			f.deliverySHA = hashA
			f.mode = "conflict"
			p := openDetailPage(t, f, "#/work", 800)
			p.open("O4.KR2.W8", "confirm")
			p.Eval(t, holdClock)
			p.Click(t, fmt.Sprintf("[data-action=%s]", decision))
			if decision == "reject" {
				p.WaitSelector(t, "[data-reason-input]")
				p.SetInput(t, "[data-reason-input]", "missing edge case")
				p.Click(t, "[data-reason-send]")
			}
			posts := p.endUndoWindow(f)
			if got := posts[0].Body["artifact_sha256"]; got != hashA {
				t.Fatalf("first artifact_sha256 = %v, want %s", got, hashA)
			}
			p.WaitSelector(t, `[data-toast="danger"] [data-retry]`)
			const hashB = "cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34"
			f.set(func() {
				f.deliverySHA = hashB
				f.mode = "ok"
			})
			getsBefore := f.count("/api/v1/views/dossiers/")
			p.Click(t, `[data-toast="danger"] [data-retry]`)
			waitUntil(t, "item reloaded on retry", func() bool { return f.count("/api/v1/views/dossiers/") > getsBefore })
			p.advance(5000, 1)
			if n := len(f.postsNow()); n != 1 {
				t.Fatalf("retry sent verdict for unseen delivery (%d posts): %+v", n, f.postsNow())
			}
			p.eq("no live undo toast for unseen delivery", `String(document.querySelectorAll('#toast-stack [data-undo-toast]:not([data-leaving="true"])').length)`, "0")
			p.WaitSelector(t, `[data-item-panel][data-handle="O4.KR2.W8"]`)
		})
	}
}
