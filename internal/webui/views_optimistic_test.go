package webui_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

const (
	phraseW8   = "Needs you · Confirm · delivered 11m ago"
	rowPhrase  = `document.querySelector('.item-row[data-key="O4.KR2.W8"] [data-phrase]').textContent`
	toastCount = `String(document.querySelectorAll("#toast-stack .toast").length)`
)

// actNow starts an action on the page and returns when the call was made; the result lands in window.__result.
func (p *detailPage) actNow(handle, id, name, opts string) time.Time {
	p.t.Helper()
	at := time.Now()
	p.Eval(p.t, fmt.Sprintf(`window.__result = null; void window.__act(window.__ctx, { dossier_id: %q, handle: %q }, %q, %s).then((v) => (window.__result = v))`, id, handle, name, opts))
	return at
}

func (p *detailPage) waitPosts(f *detailFixture, n int, within time.Duration) []detailPost {
	p.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if got := f.postsNow(); len(got) >= n {
			return got
		}
		time.Sleep(25 * time.Millisecond)
	}
	p.t.Fatalf("%d write(s) after %s, want %d", len(f.postsNow()), within, n)
	return nil
}

func TestOptimisticActionUndoRollbackAndHeldConfirm(t *testing.T) {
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
		time.Sleep(3 * time.Second)
		if n := len(f.postsNow()); n != 0 {
			t.Fatalf("%d write(s) before the undo window ended", n)
		}
		p.Click(t, `#toast-stack [data-undo]`)
		p.Wait(t, `window.__result === "undone"`)
		p.eq("phrase restored", rowPhrase, phraseW8)
		p.eq("toast gone", toastCount, "0")
		p.eq("no pending mark", `String(document.querySelector('.item-row[data-key="O4.KR2.W8"]').hasAttribute("data-pending"))`, "false")
		time.Sleep(3 * time.Second) // past the original 5s
		if n := len(f.postsNow()); n != 0 {
			t.Errorf("an undone action wrote %d request(s)", n)
		}
	})

	t.Run("WriteArrivesAfterFiveSecondsOrAtOnceOnPagehide", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		prefetch(p)
		t0 := p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		posts := p.waitPosts(f, 1, 8*time.Second)
		if d := posts[0].At.Sub(t0); d < 4500*time.Millisecond || d > 6*time.Second {
			t.Errorf("write arrived %v after the action, want 4.5s to 6s", d)
		}
		if b := posts[0].Body; posts[0].Path != "/api/v1/verdicts" || b["decision"] != "approve" || b["dossier_id"] != "d-w8" || b["provenance"] != "human" {
			t.Errorf("verdict = %+v", posts[0])
		}
		p.Wait(t, `window.__result === "sent"`)
		time.Sleep(1500 * time.Millisecond)
		if n := len(f.postsNow()); n != 1 {
			t.Fatalf("%d writes, want exactly one", n)
		}
		t1 := p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		time.Sleep(time.Second)
		if n := len(f.postsNow()); n != 1 {
			t.Fatalf("second action wrote early (%d)", n)
		}
		at := time.Now()
		p.Eval(t, `window.dispatchEvent(new Event("pagehide"))`)
		posts = p.waitPosts(f, 2, 2*time.Second)
		if d := posts[1].At.Sub(at); d > time.Second || posts[1].At.Sub(t1) > 3*time.Second {
			t.Errorf("pagehide flush took %v", d)
		}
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
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		p.waitPosts(f, 1, 8*time.Second)
		p.eq("optimistic", rowPhrase, "Approving…")
		close(hold)
		p.Wait(t, `document.querySelector('#toast-stack [data-toast="danger"]')`)
		p.eq("rolled back with the toast", rowPhrase+` + "|" + document.querySelector('.item-row[data-key="O4.KR2.W8"]').hasAttribute("data-pending")`, phraseW8+"|false")
		p.eq("the server's reason, Retry and Open", `(() => { const t = document.querySelector('[data-toast="danger"]'); return [t.textContent.includes("the delivery changed under you"), !!t.querySelector("[data-retry]"), !!t.querySelector("[data-open]")].join(); })()`, "true,true,true")
		p.eq("result", `window.__result`, "refused")
		time.Sleep(10200 * time.Millisecond)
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
		p.Eval(t, `window.__wire.TIMING.hard = 1200`)
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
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
		p.Eval(t, `document.querySelector("[data-hold]").dispatchEvent(new PointerEvent("pointerdown", { bubbles: true }))`)
		time.Sleep(900 * time.Millisecond)
		if n := len(f.postsNow()); n != 0 {
			t.Fatalf("wrote %d request(s) before the hold finished", n)
		}
		posts := p.waitPosts(f, 1, 2*time.Second)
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
		p.Click(t, `[data-reason-send]`)
		p.Wait(t, `document.querySelector("#toast-stack [data-undo]")`)
		p.eq("optimistic reject", rowPhrase+` + "|" + document.querySelector(".ip-phrase").textContent`, "Rejecting…|Rejecting…")
		p.Eval(t, `document.dispatchEvent(new KeyboardEvent("keydown", { key: "z", bubbles: true }))`) // z undoes the newest
		p.Wait(t, `window.__result === "undone"`)
		p.eq("phrase back", rowPhrase, phraseW8)
		time.Sleep(300 * time.Millisecond)
		if n := len(f.postsNow()); n != 0 {
			t.Errorf("an undone reject wrote %d", n)
		}
	})

	t.Run("SecondActionOnTheItemFlushesTheFirst", func(t *testing.T) {
		t.Parallel()
		f := newDetailFixture()
		p := openDetailPage(t, f, "#/work", 800)
		prefetch(p)
		p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		time.Sleep(500 * time.Millisecond)
		at := time.Now()
		p.Eval(t, `void window.__act(window.__ctx, { dossier_id: "d-w8", handle: "O4.KR2.W8" }, "info", { reason: "fyi" }).then((v) => (window.__result2 = v))`)
		posts := p.waitPosts(f, 1, 2*time.Second)
		if posts[0].Path != "/api/v1/verdicts" || posts[0].At.Sub(at) > 1500*time.Millisecond {
			t.Errorf("first write = %+v after %v", posts[0], posts[0].At.Sub(at))
		}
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
		t0 := p.actNow("O4.KR2.W8", "d-w8", "approve", `{}`)
		posts := p.waitPosts(f, 1, 8*time.Second)
		if d := posts[0].At.Sub(t0); d < 4500*time.Millisecond || d > 6*time.Second {
			t.Errorf("under reduced motion the write arrived after %v, want 4.5s to 6s", d)
		}
	})
}
