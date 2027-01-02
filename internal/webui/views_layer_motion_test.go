package webui_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestFloatingLayersUnified verifies that every floating layer (sign-in dialog, action sheet,
// evidence drawer, account menu, action-bar menu, command palette, shortcuts overlay, and
// toast messages) shares one helper: focus moves in and returns to the opener, Escape and
// click outside close when nothing typed gets lost, closing layers reverse their entrance
// and ignore clicks/keys while leaving without delaying the user, account-menu sits
// right under its button on a 390px phone, and reduced motion snaps immediately.
func TestFloatingLayersUnified(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	board := markFirst(workBoard([]wObj{
		{title: "Core goals", krs: []wKR{
			{title: "Ship smoothly", items: []wItem{
				{state: domain.DossierDelivered, needs: true, title: "Unified floating layers"},
				{state: domain.DossierOpen, title: "Second item"},
			}},
		}},
	}))
	fillOverview(&board)
	cell := board.Lanes[0].KeyResults[0].Rows[0]
	dossierID := cell.DossierID
	handle := cell.Handle

	dossierPayload := map[string]any{
		"allowed_actions":  deliveryActions,
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"dossier": map[string]any{
			"id":    dossierID,
			"owner": "alice",
			"state": "delivered",
			"rev":   3,
			"intent": map[string]any{
				"rev":  1,
				"goal": "Unify floating layers across the web UI.",
			},
			"delivery": map[string]any{
				"artifact_sha256": strings.Repeat("b", 64),
				"intent_rev":      1,
			},
		},
		"present":  map[string]any{"delivery_current": true},
		"evidence": map[string]any{"event_ids": []string{"ev-1"}},
		"risk":     map[string]any{"class": "docs_mechanical", "why": "test"},
	}
	auditPayload := []map[string]any{
		{"event_id": "ev-1", "kind": "dossier.delivered", "at": now.Add(-5 * time.Minute).Format(time.RFC3339), "actor": map[string]any{"id": "worker-1", "kind": "worker"}},
	}

	signedIn := true
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/me" && !signedIn {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/"):
				writeTestJSON(w, http.StatusOK, dossierPayload)
			case r.URL.Path == "/api/v1/audit":
				writeTestJSON(w, http.StatusOK, auditPayload)
			case (strings.HasPrefix(r.URL.Path, "/api/v1/dossiers/") || r.URL.Path == "/api/v1/verdicts") && r.Method == http.MethodPost:
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
			default:
				next.ServeHTTP(w, r)
			}
		})
	}

	h := newWorkShellWith(t, board, false, wrap)

	// Helper to check mid-flight exit animation, inertness during exit, and clean end state.
	const exitHelper = `window.__checkExit = async (sel, triggerClose, isGone) => {
		const el = document.querySelector(sel);
		if (!el) return "missing-before:" + sel;
		el.getAnimations().forEach(a => a.finish());
		await Promise.resolve();
		triggerClose();
		const leaving = el.dataset.leaving === "true" && el.inert === true;
		const pe = getComputedStyle(el).pointerEvents;
		const anim = el.getAnimations().filter((a) => a.playState === "running" && (a.effect?.getTiming?.().duration || 0) >= 100).at(-1);
		if (!leaving) return "not-inert-or-leaving:" + sel + " leaving=" + el.dataset.leaving + " inert=" + el.inert;
		if (pe !== "none") return "pointer-events:" + pe;
		if (!anim) return "no-exit-anim:" + sel;
		const dur = anim.effect.getTiming().duration;
		if (!(dur >= 100 && dur <= 240)) return "bad-exit-dur:" + dur;
		anim.pause();
		anim.currentTime = dur * 0.25;
		const midO = parseFloat(getComputedStyle(el).opacity);
		anim.play();
		await anim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		await new Promise((r) => requestAnimationFrame(r));
		if (!el.matches(".drawer, .sheet") && !(midO > 0 && midO < 1)) return "bad-mid-opacity:" + midO;
		if (!isGone()) return "not-gone-after-exit:" + sel;
		return "";
	};
	// A render can cancel the entry or replace the panel, so look again after each wait.
	window.__settledItemPanel = async () => {
		for (;;) {
			const panel = document.querySelector(".item-panel");
			if (!panel.getAnimations().length) return panel;
			await new Promise(requestAnimationFrame);
		}
	};
	window.__checkItemExit = (panel, anim) => {
		const [hidden, shown] = anim.effect.getKeyframes();
		const travel = panel.dataset.mode === "sheet" ? "translateY(100%)" : "translateX(100%)";
		if (anim.playbackRate >= 0 || hidden.transform !== travel || shown.transform !== "none") {
			return "exit does not mirror entry: " + JSON.stringify([hidden, shown]);
		}
		return "";
	};`

	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprintf("Travel%d", width), func(t *testing.T) {
			page, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, page, width, 844, width == 390)
			page.Navigate(t, h.srv.URL+"/#/work/"+handle)
			page.WaitSelector(t, ".action-bar")
			page.Eval(t, exitHelper)
			if got := page.EvalString(t, `(async () => {
				const panel = await window.__settledItemPanel();
				const phone = panel.dataset.mode === "sheet";
				const edge = () => panel.getBoundingClientRect()[phone ? "top" : "left"];
				const start = edge();
				const errors = [];
				const seek = (el, fraction) => {
					const a = el.getAnimations()[0];
					a.pause();
					a.currentTime = fraction * a.effect.getTiming().duration;
					return a;
				};
				const close = () => panel.querySelector("[data-close]").click();
				if (phone) {
					const body = panel.querySelector(".ip-body");
					body.scrollTop = 0;
					const pointer = (type, y, time) => {
						const e = new PointerEvent(type, {clientY:y, pointerType:"mouse"});
						Object.defineProperty(e, "timeStamp", {value:time});
						body.dispatchEvent(e);
					};
					pointer("pointerdown", 100, 0);
					pointer("pointermove", 200, 500);
					const scrim = document.querySelector(".ip-scrim");
					const opacity = getComputedStyle(scrim).opacity;
					pointer("pointerup", 200, 501);
					if (getComputedStyle(scrim).opacity !== opacity) errors.push("scrim jumped on release");
					await window.__settledItemPanel();
				} else {
					const expand = panel.querySelector("[data-expand]");
					const seen = [".ip-title", "[data-close]", ".action-bar button:last-of-type"];
					const frame = () => new Promise(requestAnimationFrame);
					for (const last of [false, true]) {
						expand.click();
						const glide = panel.getAnimations({subtree:true});
						for (const a of glide) {
							a.pause();
							a.currentTime = last ? a.effect.getTiming().duration - 1 : 0;
						}
						for (const sel of seen) {
							const el = panel.querySelector(sel), r = el.getBoundingClientRect();
							if (!el.contains(document.elementFromPoint(r.left + 5, r.top + r.height / 2))) errors.push(sel + (last ? " blank at the end of collapse" : " blank at the start of expand"));
						}
						glide.forEach(a => a.finish());
						await frame();
						await frame();
					}
					expand.click();
					if (!panel.getAnimations().length) errors.push("width snapped");
					else {
						const resize = seek(panel, .5);
						const clip = parseFloat(getComputedStyle(panel).clipPath.split(" ").at(-1));
						if (!(clip > 0 && clip < start)) errors.push("missing intermediate edge " + getComputedStyle(panel).clipPath);
						expand.click();
						if (Math.abs(parseFloat(getComputedStyle(panel).clipPath.split(" ").at(-1)) - clip) > 1) errors.push("width jumped on reversal");
						const done = new Promise(resolve => resize.addEventListener("finish", resolve, {once:true}));
						resize.finish();
						await done;
					}
					if (edge() !== start) errors.push("wrong restored width " + panel.offsetWidth);
				}
				close();
				const exit = seek(panel, .5);
				const middle = edge();
				if (middle - start < (phone ? panel.offsetHeight : panel.offsetWidth) / 4) errors.push("short travel " + (middle - start));
				const next = document.querySelectorAll(".w-row")[1];
				next.click();
				await Promise.resolve();
				if (document.querySelector(".item-panel") !== panel || panel.inert) errors.push("panel replaced");
				else {
					if (Math.abs(edge() - middle) > 1) errors.push("jump on reopening");
					const enter = panel.getAnimations()[0];
					if (enter?.effect.getTiming().duration !== exit.effect.getTiming().duration) errors.push("different durations");
					if (enter) enter.finish();
				}
				return errors.join(", ");
			})()`); got != "" {
				t.Error(got)
			}
			page.Wait(t, `document.querySelector("[data-item-title]")?.textContent === "Second item"`)
			page.AssertClean(t)
		})
	}

	t.Run("SignedIn", func(t *testing.T) {
		page, cancel := workBrowser(t)
		defer cancel()

		// --- 1. Desktop (1280px): account menu, palette, shortcuts, drawer, action sheet, more menu, toast ---
		setViewport(t, page, 1280, 900, false)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.WaitSelector(t, "#btn-sign-out")
		page.Eval(t, exitHelper)

		// 1a. Account menu: focus in, Escape closes and returns focus, click outside closes and returns focus.
		if got := page.EvalString(t, `(async () => {
		const sum = document.querySelector("#account-menu > summary");
		const menu = document.querySelector("#account-menu");
		const panel = document.querySelector("#account-menu .account-panel");
		sum.focus();
		sum.click();
		if (!menu.open) return "did-not-open";
		if (!panel.contains(document.activeElement)) return "focus-not-in-panel:" + (document.activeElement?.id || document.activeElement?.tagName);
		document.activeElement.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		if (document.activeElement !== sum) return "focus-not-returned-on-escape:" + (document.activeElement?.id || document.activeElement?.tagName);
		await new Promise((r) => setTimeout(r, 240));
		if (menu.open) return "still-open-after-escape";
		// Re-open and close by click outside.
		sum.focus();
		sum.click();
		await new Promise((r) => setTimeout(r, 240));
		if (!menu.open) return "did-not-reopen";
		document.querySelector(".topbar").dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
		await new Promise((r) => setTimeout(r, 240));
		if (menu.open) return "still-open-after-outside-click";
		if (document.activeElement !== sum) return "focus-not-returned-on-outside:" + (document.activeElement?.id || document.activeElement?.tagName);
		return "";
	})()`); got != "" {
			t.Errorf("account menu: %s", got)
		}

		page.Navigate(t, h.srv.URL+"/#/work/"+handle)
		page.WaitSelector(t, ".action-bar")
		page.Eval(t, exitHelper)

		// 1b. Action-bar more menu: focus in, Escape returns focus to summary.
		if got := page.EvalString(t, `(async () => {
		const sum = document.querySelector(".action-bar .more-menu > summary");
		const menu = document.querySelector(".action-bar .more-menu");
		const items = document.querySelector(".action-bar .more-items");
		sum.focus();
		sum.click();
		if (!menu.open) return "did-not-open";
		if (!items.contains(document.activeElement)) return "focus-not-in-more:" + (document.activeElement?.tagName || "");
		document.activeElement.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		if (document.activeElement !== sum) return "focus-not-returned:" + (document.activeElement?.tagName || "");
		await new Promise((r) => setTimeout(r, 240));
		if (menu.open) return "still-open-after-escape";
		return "";
	})()`); got != "" {
			t.Errorf("more menu: %s", got)
		}

		// 1c. Action sheet (.modal.sheet): enters with animation (not animation:none), takes focus,
		// protects typed text from Escape & backdrop click, closes with mirrored exit & returns focus,
		// and a quick reopen mid-exit never leaves it hidden.
		if got := page.EvalString(t, `(async () => {
		const sum = document.querySelector(".action-bar .more-menu > summary");
		sum.click();
		await new Promise((r) => setTimeout(r, 240));
		const cancelBtn = document.querySelector('.action-bar [data-action="cancel"]');
		cancelBtn.focus();
		cancelBtn.click();
		const deadline = Date.now() + 2000;
		while (!document.querySelector("form[data-action-sheet]") && Date.now() < deadline) {
			await new Promise((r) => setTimeout(r, 15));
		}
		const modal = document.getElementById("modal-root");
		if (!modal || modal.classList.contains("hidden")) return "sheet-did-not-open";
		if (!modal.getAnimations().length) return "sheet-enter-animation-none";
		if (!modal.contains(document.activeElement)) return "sheet-did-not-take-focus:" + (document.activeElement?.tagName || "");
		// Typing protects against accidental Escape and backdrop click.
		const ta = modal.querySelector("[data-action-reason]");
		ta.value = "important reason";
		ta.dispatchEvent(new Event("input", { bubbles: true }));
		ta.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		if (modal.classList.contains("hidden") || modal.dataset.leaving === "true") return "escape-discarded-typed";
		document.getElementById("modal-backdrop").click();
		if (modal.classList.contains("hidden") || modal.dataset.leaving === "true") return "backdrop-discarded-typed";
		// Clear typed text, then Escape closes with exit animation and returns focus.
		ta.value = "";
		ta.dispatchEvent(new Event("input", { bubbles: true }));
		const exitRes = await window.__checkExit("#modal-root", () => {
			ta.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		}, () => modal.classList.contains("hidden") && modal.textContent === "");
		if (exitRes) return "sheet-exit:" + exitRes;
		if (document.activeElement !== sum) return "sheet-focus-not-returned-to-more:" + (document.activeElement?.tagName || "");
		return "";
	})()`); got != "" {
			t.Errorf("action sheet: %s", got)
		}

		// 1d. Evidence drawer: focus in & back, mirrored exit, and clicking another control during exit works immediately.
		if got := page.EvalString(t, `(async () => {
		const btn = document.querySelector(".ip-records-line button");
		if (!btn) return "missing-evidence-btn";
		btn.scrollIntoView({ behavior: "instant", block: "center" });
		btn.focus();
		btn.click();
		const drawer = document.getElementById("evidence-drawer");
		if (drawer.classList.contains("hidden")) return "drawer-did-not-open";
		if (!drawer.contains(document.activeElement)) return "drawer-did-not-take-focus";
		const exitRes = await window.__checkExit("#evidence-drawer", () => {
			document.getElementById("drawer-backdrop").click();
		}, () => drawer.classList.contains("hidden"));
		if (exitRes) return "drawer-exit:" + exitRes;
		if (document.activeElement !== btn) return "drawer-focus-not-returned:" + (document.activeElement?.className || document.activeElement?.tagName);
		// Turn around twice before the drawer reaches either edge.
		btn.click();
		const a = drawer.getAnimations()[0];
		a.pause();
		a.currentTime = a.effect.getTiming().duration / 2;
		const middle = drawer.getBoundingClientRect().left;
		if (middle <= innerWidth - drawer.offsetWidth || middle >= innerWidth) return "drawer skipped the middle";
		document.getElementById("drawer-close").click();
		if (Math.abs(drawer.getBoundingClientRect().left - middle) > 1) return "drawer jumped on close";
		btn.click();
		if (Math.abs(drawer.getBoundingClientRect().left - middle) > 1) return "drawer jumped on reopen";
		await drawer.getAnimations()[0].finished;
		if (drawer.classList.contains("hidden")) return "drawer-closed-after-reopen-mid-exit";
		document.getElementById("drawer-close").click();
		await drawer.getAnimations()[0].finished;
		await new Promise(requestAnimationFrame);
		return "";
	})()`); got != "" {
			t.Errorf("evidence drawer: %s", got)
		}

		// 1e. Command palette and Shortcuts overlay: focus at once, mirrored travel.
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `!document.querySelector(".item-panel") && document.querySelector(".w-row")`)
		page.Eval(t, exitHelper)
		page.Eval(t, `(() => {
			const search = document.getElementById("btn-search");
			search.focus();
			search.click();
			document.querySelector(".palette-box").getAnimations()[0].pause();
		})()`)
		page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "k", "text": "k"}, nil)
		page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "k"}, nil)
		if got := page.EvalString(t, `(async () => {
		const searchBtn = document.getElementById("btn-search");
		const palScrim = document.getElementById("palette");
		const palBox = document.querySelector("#palette .palette-box");
		if (!palScrim.getAnimations().length || !palBox.getAnimations().length) return "palette missing entrance";
		const input = document.querySelector("#palette .palette-input");
		if (!input || document.activeElement !== input) return "palette-focus-not-in";
		if (input.value !== "k") return "palette lost first key";
		const entrance = palBox.getAnimations()[0];
		entrance.currentTime = entrance.effect.getTiming().duration / 2;
		const top = palBox.getBoundingClientRect().top;
		const opacity = getComputedStyle(palBox).opacity;
		input.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
		searchBtn.click();
		if (document.activeElement !== input || input.value !== "k") return "palette lost the field or text";
		if (top !== palBox.getBoundingClientRect().top || opacity !== getComputedStyle(palBox).opacity) return "palette jumped";
		input.value = "";
		const palExit = await window.__checkExit("#palette .palette-box", () => {
			input.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		}, () => !document.querySelector("#palette"));
		if (palExit) return "palette-exit:" + palExit;
		if (document.activeElement !== searchBtn) return "palette-focus-not-returned:" + (document.activeElement?.id || "");
		// Shortcuts overlay: open via ?, close via click outside.
		searchBtn.focus();
		document.body.dispatchEvent(new KeyboardEvent("keydown", { key: "?", bubbles: true, cancelable: true }));
		const sc = document.getElementById("shortcuts");
		if (!sc || !sc.contains(document.activeElement)) return "shortcuts-focus-not-in";
		if (!sc.getAnimations().length) return "shortcuts missing entrance";
		const scExit = await window.__checkExit("#shortcuts", () => {
			document.querySelector(".shortcuts-scrim").click();
		}, () => !document.querySelector("#shortcuts"));
		if (scExit) return "shortcuts-exit:" + scExit;
		return "";
	})()`); got != "" {
			t.Errorf("palette/shortcuts: %s", got)
		}

		// 1f. Toast / message: never takes focus, never closes on outside click, runs leave() exit on Undo.
		page.Navigate(t, h.srv.URL+"/#/work/"+handle)
		page.WaitSelector(t, ".action-bar")
		page.Eval(t, exitHelper)
		if got := page.EvalString(t, `(async () => {
		const approveBtn = document.querySelector('.action-bar [data-action="approve"]');
		const body = document.querySelector(".ip-body");
		const top = body.getBoundingClientRect().top;
		approveBtn.focus();
		approveBtn.click();
		const deadline = Date.now() + 2000;
		while (!document.querySelector("#toast-stack [data-undo]") && Date.now() < deadline) {
			await new Promise((r) => setTimeout(r, 15));
		}
		const toast = document.querySelector("#toast-stack .toast");
		const undoBtn = document.querySelector("#toast-stack [data-undo]");
		if (!toast || !undoBtn) return "toast-did-not-open";
		if (body.getBoundingClientRect().top !== top) return "toast moved the text";
		if (document.activeElement !== approveBtn) return "toast-stole-focus:" + (document.activeElement?.tagName || "");
		document.querySelector(".ip-stage-head:not(:disabled)").click();
		if (toast.inert || toast.dataset.leaving === "true") return "stage-click-dismissed-toast";
		const undoExit = await window.__checkExit("#toast-stack .toast", () => {
			undoBtn.click();
		}, () => !toast.isConnected);
		if (undoExit) return "toast-undo-exit:" + undoExit;
		return "";
	})()`); got != "" {
			t.Errorf("toast exit: %s", got)
		}

		// A click on the page beside the desktop panel starts the same exit as its close button.
		if got := page.EvalString(t, `(async () => {
			const panel = await window.__settledItemPanel();
			document.querySelector("#view-root").click();
			const dismissed = panel.inert;
			if (!dismissed) panel.querySelector("[data-close]").click();
			const anim = panel.getAnimations().find(a => a.playState === "running");
			if (!anim) return "missing desktop exit";
			const error = window.__checkItemExit(panel, anim);
			await anim.finished.catch(() => {});
			return [dismissed ? "" : "outside click left panel open", error].filter(Boolean).join(", ");
		})()`); got != "" {
			t.Errorf("desktop item panel: %s", got)
		}
		page.Wait(t, `!document.querySelector(".item-panel")`)

		// --- 2. Phone (390px): account menu directly below its button (not 54px below) & item sheet uses shared lifecycle ---
		setViewport(t, page, 390, 844, true)
		if got := page.EvalString(t, `(async () => {
		const sum = document.querySelector("#account-menu > summary");
		const menu = document.querySelector("#account-menu");
		const panel = document.querySelector("#account-menu .account-panel");
		sum.click();
		await new Promise((r) => setTimeout(r, 240));
		if (!menu.open) return "phone-menu-did-not-open";
		const sr = sum.getBoundingClientRect();
		const pr = panel.getBoundingClientRect();
		const gap = pr.top - sr.bottom;
		sum.click();
		await new Promise((r) => setTimeout(r, 240));
		if (gap > 14 || gap < 0) return "phone-account-gap=" + Math.round(gap) + "px";
		return "";
	})()`); got != "" {
			t.Errorf("phone account menu placement: %s", got)
		}

		// 2b. Phone item sheet: closing marks panel and scrim inert with pointer-events: none during leave().
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelector('[data-key="w:`+string(dossierID)+`"]') !== null && document.querySelector(".item-panel") === null`)
		page.Eval(t, exitHelper)
		if got := page.EvalString(t, `(async () => {
		const row = document.querySelector('[data-key="w:`+string(dossierID)+`"]');
		row.focus();
		row.click();
		const deadline = Date.now() + 2000;
		while (!document.querySelector('.item-panel[data-mode="sheet"]') && Date.now() < deadline) {
			await new Promise((r) => setTimeout(r, 15));
		}
		if (!document.querySelector('.item-panel[data-mode="sheet"]')) return "phone-sheet-did-not-open";
		const panel = await window.__settledItemPanel();
		const scrim = document.querySelector(".ip-scrim");
		if (panel.dataset.mode !== "sheet" || !scrim) return "phone-sheet-did-not-open";
		scrim.click();
		const panelInert = panel.inert === true && panel.dataset.leaving === "true" && getComputedStyle(panel).pointerEvents === "none";
		const scrimInert = scrim.inert === true && scrim.dataset.leaving === "true" && getComputedStyle(scrim).pointerEvents === "none";
		if (!panelInert || !scrimInert) return "phone-sheet-not-inert:panel=" + panelInert + ",scrim=" + scrimInert;
		const anim = panel.getAnimations().find((a) => a.playState === "running");
		if (!anim) return "phone-sheet-no-exit-anim";
		const error = window.__checkItemExit(panel, anim);
		await anim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		await new Promise((r) => requestAnimationFrame(r));
		if (document.querySelector(".item-panel") || document.querySelector(".ip-scrim")) return "phone-sheet-still-mounted";
		return error;
	})()`); got != "" {
			t.Errorf("phone item sheet: %s", got)
		}

		// --- 4. Reduced motion: instant end state with no exit animation, focus still moves in & back ---
		page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
			"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
		}, nil)
		page.Navigate(t, h.srv.URL+"/#/work/"+handle)
		page.Wait(t, `document.querySelector(".ip-records-line button") !== null`)
		if got := page.EvalString(t, `(async () => {
		// Evidence drawer closes synchronously under reduced motion.
		const btn = document.querySelector(".ip-records-line button");
		btn.scrollIntoView({ behavior: "instant", block: "center" });
		btn.focus();
		btn.click();
		const drawer = document.getElementById("evidence-drawer");
		if (drawer.classList.contains("hidden")) return "reduced-drawer-did-not-open";
		document.getElementById("drawer-close").click();
		if (!drawer.classList.contains("hidden")) return "reduced-drawer-not-instant";
		if (document.activeElement !== btn) return "reduced-drawer-focus-not-returned";
		// Account menu opens and closes synchronously under reduced motion.
		const sum = document.querySelector("#account-menu > summary");
		const menu = document.querySelector("#account-menu");
		sum.focus();
		sum.click();
		if (!menu.open) return "reduced-menu-did-not-open";
		document.activeElement.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		if (menu.open) return "reduced-menu-not-instant";
		if (document.activeElement !== sum) return "reduced-menu-focus-not-returned";
		// Palette closes synchronously under reduced motion.
		const sb = document.getElementById("btn-search");
		sb.focus();
		sb.click();
		document.activeElement.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		if (document.querySelector("#palette")) return "reduced-palette-not-instant";
		if (document.activeElement !== sb) return "reduced-palette-focus-not-returned";
		// Toast closes synchronously under reduced motion.
		document.querySelector('.action-bar [data-action="approve"]').click();
		const deadline = Date.now() + 2000;
		while (!document.querySelector("#toast-stack [data-undo]") && Date.now() < deadline) {
			await new Promise((r) => setTimeout(r, 15));
		}
		const toast = document.querySelector("#toast-stack .toast");
		if (!toast) return "reduced-toast-did-not-open";
		document.querySelector("#toast-stack [data-undo]").click();
		if (toast.isConnected) return "reduced-toast-not-instant";
		// Phone item sheet closes synchronously under reduced motion (no 120ms opacity fade).
		const closeBtn = document.querySelector('.item-panel[data-mode="sheet"] [data-close]');
		if (!closeBtn) return "reduced-sheet-missing";
		closeBtn.click();
		if (document.querySelector(".item-panel") || document.querySelector(".ip-scrim")) return "reduced-sheet-not-instant";
		return "";
	})()`); got != "" {
			t.Errorf("reduced motion: %s", got)
		}

		// Optional screenshot capture for visual inspection.
		if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && !t.Failed() {
			page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
				"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "no-preference"}},
			}, nil)
			for _, theme := range []string{"light", "dark"} {
				page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
				for _, vp := range []struct {
					name   string
					w, h   int
					mobile bool
				}{
					{"1280", 1280, 900, false},
					{"390", 390, 844, true},
				} {
					setViewport(t, page, vp.w, vp.h, vp.mobile)
					// Action sheet open over item panel
					page.Navigate(t, h.srv.URL+"/#/work/"+handle)
					page.Wait(t, `document.querySelector(".action-bar .more-menu > summary") !== null`)
					page.Eval(t, `document.querySelector(".action-bar .more-menu > summary").click()`)
					page.Wait(t, `document.querySelector(".action-bar .more-menu").open`)
					page.Eval(t, `document.querySelector('.action-bar [data-action="cancel"]').click()`)
					page.Wait(t, `!document.getElementById("modal-root").classList.contains("hidden")`)
					time.Sleep(240 * time.Millisecond)
					_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("layer-sheet-%s-%s.png", vp.name, theme)), page.Screenshot(t), 0o644)
					page.Eval(t, `document.querySelector("#modal-root [data-cancel]")?.click()`)
					page.Wait(t, `document.getElementById("modal-root").classList.contains("hidden")`)
					// Account menu open on Work (no item panel covering top bar)
					page.Navigate(t, h.srv.URL+"/#/work")
					page.Wait(t, `document.querySelector(".item-panel") === null`)
					page.Eval(t, `(() => { const m = document.getElementById("account-menu"); if (!m.open) m.querySelector("summary").click(); })()`)
					page.Wait(t, `document.getElementById("account-menu").open`)
					time.Sleep(240 * time.Millisecond)
					_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("layer-account-%s-%s.png", vp.name, theme)), page.Screenshot(t), 0o644)
					page.Eval(t, `(() => { const m = document.getElementById("account-menu"); if (m.open) m.querySelector("summary").click(); })()`)
					page.Wait(t, `!document.getElementById("account-menu").open`)
				}
			}
		}

		page.AssertClean(t)
	})

	// --- 5. Sign-in dialog (signed-out): focus moves into input, Escape returns focus to opener ---
	t.Run("SignInDialog", func(t *testing.T) {
		signedIn = false
		defer func() { signedIn = true }()
		signOutPage, cancelSignOut := workBrowser(t)
		defer cancelSignOut()
		setViewport(t, signOutPage, 1280, 900, false)
		signOutPage.Navigate(t, h.srv.URL+"/#/work")
		signOutPage.Wait(t, `document.getElementById("login-token-input") !== null && document.getElementById("btn-sign-in-page") !== null`)
		signOutPage.Eval(t, exitHelper)
		if got := signOutPage.EvalString(t, `(async () => {
			const inp = document.getElementById("login-token-input");
			if (document.activeElement !== inp) return "initial-login-not-focused:" + (document.activeElement?.id || document.activeElement?.tagName);
			// Close initial dialog, focus page button, reopen, then Escape must return focus to page button.
			inp.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
			await new Promise((r) => setTimeout(r, 240));
			const btn = document.getElementById("btn-sign-in-page");
			btn.focus();
			btn.click();
			const inp2 = document.getElementById("login-token-input");
			if (!inp2 || document.activeElement !== inp2) return "reopened-login-not-focused";
			const exitRes = await window.__checkExit("#modal-root", () => {
				inp2.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
			}, () => document.getElementById("modal-root").classList.contains("hidden"));
			if (exitRes) return "login-exit:" + exitRes;
			if (document.activeElement !== btn) return "login-focus-not-returned:" + (document.activeElement?.id || document.activeElement?.tagName);
			return "";
		})()`); got != "" {
			t.Errorf("sign-in dialog: %s", got)
		}
	})

	cdp.RequireChromium(t)
}

// TestToastMessagesAreNotLayers verifies that toast messages share only the short exit
// (dismissMessage) and never act as floating layers: after an action the focus stays,
// clicking an empty place or pressing Escape sends nothing within the undo window,
// Undo still works, and typing in a field continues uninterrupted when a message arrives.
func TestToastMessagesAreNotLayers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	board := markFirst(workBoard([]wObj{
		{title: "Core goals", krs: []wKR{
			{title: "Ship smoothly", items: []wItem{
				{state: domain.DossierDelivered, needs: true, title: "Question item"},
				{state: domain.DossierDelivered, needs: true, title: "Rejectable item"},
				{state: domain.DossierDelivered, needs: true, title: "Approvable item"},
			}},
		}},
	}))
	fillOverview(&board)
	askCell := board.Lanes[0].KeyResults[0].Rows[0]
	rejCell := board.Lanes[0].KeyResults[0].Rows[1]
	appCell := board.Lanes[0].KeyResults[0].Rows[2]

	dossierOf := func(id domain.ID) map[string]any {
		return map[string]any{
			"allowed_actions":  deliveryActions,
			"contract_version": domain.ReadContractVersion,
			"as_of":            now.Format(time.RFC3339),
			"dossier": map[string]any{
				"id":    id,
				"owner": "alice",
				"state": "delivered",
				"rev":   3,
				"intent": map[string]any{
					"rev":  1,
					"goal": "Test non-layer toast messages.",
				},
				"delivery": map[string]any{
					"artifact_sha256": strings.Repeat("b", 64),
					"intent_rev":      1,
				},
			},
			"present": map[string]any{"delivery_current": true},
			"risk":    map[string]any{"class": "docs_mechanical", "why": "test"},
		}
	}

	var writePosts atomic.Int32
	var holdNextDossier atomic.Bool
	dossierHeld := make(chan struct{})
	releaseDossier := make(chan struct{})

	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/"):
				if holdNextDossier.CompareAndSwap(true, false) {
					close(dossierHeld)
					<-releaseDossier
				}
				id := domain.ID(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/"))
				writeTestJSON(w, http.StatusOK, dossierOf(id))
			case r.Method == http.MethodPost && (strings.HasPrefix(r.URL.Path, "/api/v1/asks/") || strings.HasPrefix(r.URL.Path, "/api/v1/verdicts") || strings.HasPrefix(r.URL.Path, "/api/v1/dossiers/")):
				writePosts.Add(1)
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
			default:
				next.ServeHTTP(w, r)
			}
		})
	}

	h := newWorkShellWith(t, board, false, wrap)
	h.attention = domain.AttentionView{
		Owner: []domain.StatusLine{
			{
				Group:     domain.StatusNeedsYou,
				Ref:       "ask-1",
				DossierID: askCell.DossierID,
				Handle:    askCell.Handle,
				Title:     "Choose next step",
				Why:       "ask",
				Next:      "answer",
				Question:  "Continue with the change?",
				Since:     now,
				Ask: &domain.Ask{
					ID:      "ask-1",
					Kind:    domain.AskProductTradeoff,
					Options: []string{"Continue", "Stop"},
				},
			},
			{
				Group:     domain.StatusNeedsYou,
				Ref:       rejCell.DossierID,
				DossierID: rejCell.DossierID,
				Handle:    rejCell.Handle,
				Title:     "Rejectable item",
				Why:       "delivery",
				Next:      "approve",
				Since:     now,
			},
			{
				Group:     domain.StatusNeedsYou,
				Ref:       appCell.DossierID,
				DossierID: appCell.DossierID,
				Handle:    appCell.Handle,
				Title:     "Approvable item",
				Why:       "delivery",
				Next:      "approve",
				Since:     now,
			},
		},
	}

	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/activity/decisions")
	page.WaitSelector(t, `[data-option="Continue"]`)

	// 1. After an action, focus stays on the page (the next entry), not in the toast; empty click and Escape send nothing within undo time; Undo still works.
	if got := page.EvalString(t, `(async () => {
		const errs = [];
		const btn = document.querySelector('[data-option="Continue"]');
		const nextFace = document.querySelectorAll('[data-attention-item]')[1];
		btn.focus();
		btn.click();
		const deadline = Date.now() + 2000;
		while (!document.querySelector("#toast-stack [data-undo]") && Date.now() < deadline) {
			await new Promise((r) => setTimeout(r, 15));
		}
		const toast = document.querySelector("#toast-stack .toast");
		const undoBtn = document.querySelector("#toast-stack [data-undo]");
		if (!toast || !undoBtn) return "toast-did-not-open";
		if (toast.contains(document.activeElement) || document.activeElement !== nextFace) {
			errs.push("focus-moved:" + (document.activeElement?.dataset?.undo !== undefined ? "undo" : document.activeElement?.tagName));
		}
		// Click an empty area and press Escape: toast must stay open and not leave.
		document.querySelector(".section-title").click();
		document.activeElement.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
		await new Promise((r) => setTimeout(r, 200));
		if (!toast.isConnected || toast.dataset.leaving === "true" || toast.inert) {
			errs.push("toast-dismissed-by-outside-or-escape");
		}
		return errs.join(", ");
	})()`); got != "" {
		t.Errorf("after action: %s", got)
	}
	if n := writePosts.Load(); n != 0 {
		t.Errorf("writes sent during undo window after empty click and Escape = %d, want 0", n)
	}

	// Undo still works and exits via dismissMessage() (leave()).
	if got := page.EvalString(t, `(async () => {
		const toast = document.querySelector("#toast-stack .toast");
		const undoBtn = document.querySelector("#toast-stack [data-undo]");
		if (!toast || !undoBtn) return "toast-missing-before-undo";
		undoBtn.click();
		const leaving = toast.dataset.leaving === "true" && toast.inert === true;
		const anim = toast.getAnimations().find((a) => a.playState === "running");
		if (!leaving) return "undo-did-not-mark-leaving";
		if (!anim) return "undo-missing-exit-anim";
		await anim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		await new Promise((r) => requestAnimationFrame(r));
		if (toast.isConnected) return "toast-still-connected-after-undo";
		return "";
	})()`); got != "" {
		t.Errorf("undo: %s", got)
	}
	if n := writePosts.Load(); n != 0 {
		t.Errorf("writes sent after Undo = %d, want 0", n)
	}

	// 2. Typing in a field goes on uninterrupted when a toast message arrives.
	typeText := func(s string) {
		for _, r := range s {
			k := string(r)
			page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": k, "text": k}, nil)
			page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": k}, nil)
		}
	}
	holdNextDossier.Store(true)
	page.Eval(t, `document.querySelector('[data-key="`+string(appCell.DossierID)+`"] [data-action="approve"]').click()`)
	<-dossierHeld
	page.Click(t, `[data-key="`+string(rejCell.DossierID)+`"] [data-action="reject"]`)
	page.Wait(t, `document.activeElement === document.querySelector('[data-key="`+string(rejCell.DossierID)+`"] .queue-reason-input')`)
	typeText("still ")
	close(releaseDossier)
	page.WaitSelector(t, `#toast-stack [data-undo]`)
	typeText("typing")
	if got := page.EvalString(t, `(() => {
		const inp = document.querySelector('[data-key="`+string(rejCell.DossierID)+`"] .queue-reason-input');
		if (document.activeElement !== inp) return "focus-stolen:" + (document.activeElement?.dataset?.undo !== undefined ? "undo" : document.activeElement?.tagName);
		if (inp.value !== "still typing") return "value=" + JSON.stringify(inp.value);
		return "";
	})()`); got != "" {
		t.Errorf("typing while toast arrives: %s", got)
	}
	// Clean up queued undo before leaving.
	page.Click(t, `#toast-stack [data-undo]`)
	page.Wait(t, `!document.querySelector("#toast-stack .toast")`)
	if n := writePosts.Load(); n != 0 {
		t.Errorf("writes sent after second Undo = %d, want 0", n)
	}
	page.AssertClean(t)
}
