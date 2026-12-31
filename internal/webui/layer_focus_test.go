package webui_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func layerFocusShell(t *testing.T) *workHarness {
	t.Helper()
	view := workBoard([]wObj{
		{title: "Objective One", krs: []wKR{
			{title: "KR One", items: []wItem{
				{state: domain.DossierDelivered, needs: true, title: "First delivered item"},
				{state: domain.DossierDelivered, needs: true, title: "Second delivered item"},
			}},
		}},
	})
	return newWorkShellWith(t, view, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/") {
				id := strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")
				d := boardDossier(id)
				dos := d["dossier"].(map[string]any)
				dos["owner"] = "alice"
				dos["delivery"] = map[string]any{
					"artifact_sha256": strings.Repeat("ab", 32),
					"intent_rev":      1,
					"delivered_at":    "2026-12-11T08:00:00Z",
				}
				d["risk"] = map[string]any{"class": "code_config"}
				d["artifacts"] = []any{map[string]any{"sha256": strings.Repeat("cd", 32), "type": "report", "size": 123, "secret_scan": "clean"}}
				d["runs"] = []any{map[string]any{"id": "run-1", "role": "worker", "runtime": "claude", "model": "opus", "node_id": "node-1", "outcome": "succeeded", "queued_at": "2026-12-11T07:00:00Z", "ended_at": "2026-12-11T07:30:00Z"}}
				writeTestJSON(w, http.StatusOK, d)
				return
			}
			if r.URL.Path == "/api/v1/auth/session" && r.Method == http.MethodDelete {
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/dossiers/") || strings.HasPrefix(r.URL.Path, "/api/v1/verdicts") {
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			next.ServeHTTP(w, r)
		})
	})
}

func pressKey(t *testing.T, browser *cdp.Page, key string, code int) {
	t.Helper()
	ev := map[string]any{"type": "rawKeyDown", "key": key}
	if code != 0 {
		ev["windowsVirtualKeyCode"] = code
	} else if len(key) == 1 {
		ev["text"] = key
	}
	browser.Call(t, "Input.dispatchKeyEvent", ev, nil)
	browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key}, nil)
}

func TestAccountMenuAboveItemPanelAt1280(t *testing.T) {
	t.Parallel()
	h := layerFocusShell(t)
	browser, cancel := workBrowser(t)
	defer cancel()

	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector(".item-panel .action-bar [data-action=approve]"))`)

	browser.Click(t, `#account-menu > summary`)
	browser.Wait(t, `document.getElementById("account-menu").open && document.querySelector(".account-panel").getAnimations().length === 0`)
	blocked := browser.EvalString(t, `["#btn-sign-out", "#btn-lang", "#btn-theme", "#btn-refresh"].filter(sel => {
		const el = document.querySelector(sel);
		const r = el.getBoundingClientRect();
		const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
		return !el.contains(hit);
	}).join(",")`)
	if blocked != "" {
		t.Fatalf("account menu controls blocked by item panel at 1280px: %s", blocked)
	}

	// Phone sheet still covers the top bar at 390x844.
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector('.item-panel[data-mode="sheet"]'))`)
	if z := browser.EvalString(t, `String(Number(getComputedStyle(document.querySelector(".item-panel")).zIndex) > Number(getComputedStyle(document.querySelector(".topbar")).zIndex))`); z != "true" {
		t.Fatalf("phone item sheet should stack above topbar")
	}
}

func TestModalLayersBlockBackgroundKeys(t *testing.T) {
	t.Parallel()
	h := layerFocusShell(t)
	browser, cancel := workBrowser(t)
	defer cancel()

	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector(".item-panel .action-bar [data-action=approve]"))`)

	// Hold the 5s undo clock so the toast stays live across all three layer checks.
	browser.Eval(t, holdClock)
	browser.Click(t, `.action-bar [data-action=approve]`)
	browser.Wait(t, `document.querySelectorAll("#toast-stack [data-undo]").length === 1`)

	assertBlocked := func(layerName string) {
		t.Helper()
		beforeHandle := browser.EvalString(t, `document.querySelector(".item-panel").dataset.handle`)
		beforeStage := browser.EvalString(t, `document.querySelector('.ip-stage[data-current="true"]')?.dataset.stage || ""`)
		// Blur so events reach document listeners directly rather than only the modal's bubble guard.
		browser.Eval(t, `document.activeElement?.blur?.()`)
		for _, k := range []string{"j", "k", "h", "l", "r", "a", "z"} {
			pressKey(t, browser, k, 0)
		}
		if got := browser.EvalString(t, `document.querySelector(".item-panel").dataset.handle`); got != beforeHandle {
			t.Errorf("%s: j/k changed item panel from %s to %s", layerName, beforeHandle, got)
		}
		if got := browser.EvalString(t, `document.querySelector('.ip-stage[data-current="true"]')?.dataset.stage || ""`); got != beforeStage {
			t.Errorf("%s: h/l changed stage from %s to %s", layerName, beforeStage, got)
		}
		if got := browser.EvalString(t, `String(document.querySelectorAll("[data-reason-form], .w-reason").length)`); got != "0" {
			t.Errorf("%s: r opened %s reason form(s)", layerName, got)
		}
		if got := browser.EvalString(t, `String(document.querySelectorAll("#toast-stack [data-undo]").length)`); got != "1" {
			t.Errorf("%s: z dismissed the undo toast behind the layer", layerName)
		}
	}

	// 1. Command palette
	browser.Click(t, `#btn-search`)
	browser.Wait(t, `Boolean(document.getElementById("palette"))`)
	assertBlocked("palette")
	pressKey(t, browser, "Escape", 27)
	browser.Wait(t, `!document.getElementById("palette")`)

	// 2. Evidence drawer
	browser.Click(t, `.ip-records-line button`)
	browser.Wait(t, `!document.getElementById("evidence-drawer").classList.contains("hidden")`)
	assertBlocked("evidence drawer")
	browser.Click(t, `#drawer-close`)
	browser.Wait(t, `document.getElementById("evidence-drawer").classList.contains("hidden")`)

	// 3. Confirm sheet (step to item 2 so item 1's undo toast stays queued while item 2's sheet is open)
	oldBar := browser.EvalString(t, `document.querySelector(".item-panel [data-action-bar]").dataset.actionBar`)
	browser.Click(t, `.item-panel [data-step="next"]`)
	browser.Wait(t, `document.querySelector(".item-panel").dataset.handle === "O1.KR1.W2" && document.querySelector(".item-panel [data-action-bar]")?.dataset.actionBar !== `+`"`+oldBar+`"`)
	browser.Click(t, `.item-panel [data-more] summary`)
	browser.Wait(t, `document.querySelector(".item-panel [data-more]").open`)
	browser.Click(t, `.item-panel [data-action=cancel]`)
	browser.Wait(t, `!document.getElementById("modal-root").classList.contains("hidden")`)
	assertBlocked("confirm sheet")
	browser.Click(t, `#modal-root [data-cancel]`)
	browser.Wait(t, `document.getElementById("modal-root").classList.contains("hidden")`)
}

func TestItemPanelOwnsApproveAndRejectKeys(t *testing.T) {
	t.Parallel()
	h := layerFocusShell(t)
	browser, cancel := workBrowser(t)
	defer cancel()

	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector(".item-panel .action-bar [data-action=reject]"))`)

	browser.Eval(t, `document.querySelector(".item-panel").focus()`)
	pressKey(t, browser, "r", 0)
	browser.Wait(t, `Boolean(document.querySelector("[data-reason-form]"))`)
	if got := browser.EvalString(t, `String(document.querySelectorAll(".w-reason").length)`); got != "0" {
		t.Fatalf("r with item panel open also opened %s Work reason form(s)", got)
	}
	pressKey(t, browser, "Escape", 27)
	browser.Wait(t, `!document.querySelector("[data-reason-form]")`)

	browser.Eval(t, `document.querySelector(".item-panel").focus()`)
	pressKey(t, browser, "a", 0)
	browser.Wait(t, `document.querySelectorAll("#toast-stack [data-undo]").length === 1`)
	if got := browser.EvalString(t, `String(document.querySelectorAll(".w-pending").length)`); got != "0" {
		t.Fatalf("a with item panel open also ran Work's handler (%s .w-pending mark)", got)
	}
}

func TestReasonFormEscapeClosesFormOnly(t *testing.T) {
	t.Parallel()
	h := layerFocusShell(t)
	browser, cancel := workBrowser(t)
	defer cancel()

	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Eval(t, `localStorage.setItem("teuet.reasons", JSON.stringify(["needs another pass"]))`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector(".item-panel .action-bar [data-action=reject]"))`)

	for _, target := range []struct {
		name  string
		setup string
	}{
		{"cancel", `document.querySelector('[data-reason-form] button[type="button"]:not(.reason-chip)').focus()`},
		{"chip", `document.querySelector('[data-reason-form] .reason-chip').focus()`},
		{"send", `const i = document.querySelector("[data-reason-input]"); i.value = "missing test"; i.dispatchEvent(new Event("input", {bubbles: true})); document.querySelector("[data-reason-send]").focus()`},
	} {
		browser.Click(t, `.action-bar [data-action=reject]`)
		browser.Wait(t, `Boolean(document.querySelector("[data-reason-form]"))`)
		browser.Eval(t, target.setup)
		pressKey(t, browser, "Escape", 27)
		browser.Wait(t, `!document.querySelector("[data-reason-form]")`)
		if leaving := browser.EvalString(t, `document.querySelector(".item-panel")?.dataset.leaving || ""`); leaving != "" {
			t.Fatalf("Escape on %s closed the item panel", target.name)
		}
		if got := browser.EvalString(t, `document.activeElement?.dataset?.action || ""`); got != "reject" {
			t.Fatalf("Escape on %s returned focus to %q, want reject button", target.name, got)
		}
	}
}

func TestReasonFormAndUndoRestoreFocus(t *testing.T) {
	t.Parallel()
	h := layerFocusShell(t)
	browser, cancel := workBrowser(t)
	defer cancel()

	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector(".item-panel .action-bar [data-action=reject]"))`)

	// Cancel reason form -> returns focus to Reject button.
	browser.Click(t, `.action-bar [data-action=reject]`)
	browser.Wait(t, `Boolean(document.querySelector("[data-reason-form]"))`)
	browser.Click(t, `[data-reason-form] button[type="button"]`)
	browser.Wait(t, `!document.querySelector("[data-reason-form]")`)
	if got := browser.EvalString(t, `document.activeElement?.dataset?.action || document.activeElement?.tagName`); got != "reject" {
		t.Fatalf("after Cancel reason form, focus is %q, want reject button", got)
	}

	// Send reason form -> returns focus to Reject button, and Undo keeps it there.
	browser.Click(t, `.action-bar [data-action=reject]`)
	browser.Wait(t, `Boolean(document.querySelector("[data-reason-form]"))`)
	browser.Eval(t, `const i = document.querySelector("[data-reason-input]"); i.value = "wrong scope"; i.dispatchEvent(new Event("input", {bubbles: true}))`)
	browser.Click(t, `[data-reason-send]`)
	browser.Wait(t, `Boolean(document.querySelector("#toast-stack [data-undo]"))`)
	if got := browser.EvalString(t, `document.activeElement?.dataset?.action || document.activeElement?.tagName`); got != "reject" {
		t.Fatalf("after Send reason form, focus is %q, want reject button", got)
	}
	browser.Click(t, `#toast-stack [data-undo]`)
	browser.Wait(t, `!document.querySelector("#toast-stack [data-undo]")`)
	if got := browser.EvalString(t, `document.activeElement?.dataset?.action || document.activeElement?.tagName`); got != "reject" {
		t.Fatalf("after Undo, focus is %q, want reject button", got)
	}
}

func TestLanguageSwitchUpdatesOpenPanelAndSignedOutPage(t *testing.T) {
	t.Parallel()
	h := layerFocusShell(t)
	browser, cancel := workBrowser(t)
	defer cancel()

	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector(".item-panel .action-bar [data-action=approve]"))`)

	if got := browser.EvalString(t, `document.querySelector(".action-bar [data-action=approve]").textContent`); got != "Approve" {
		t.Fatalf("initial panel approve label = %q, want Approve", got)
	}
	browser.Eval(t, `document.getElementById("btn-lang").click()`)
	browser.Wait(t, `document.documentElement.lang === "zh"`)
	if got := browser.EvalString(t, `document.querySelector(".action-bar [data-action=approve]").textContent`); got == "Approve" {
		t.Fatalf("item panel stayed in English after switching language to zh")
	}

	// Sign out, dismiss login dialog, and switch language on the signed-out page.
	browser.Eval(t, `document.getElementById("btn-sign-out").click()`)
	browser.Wait(t, `Boolean(document.getElementById("signed-out-page"))`)
	pressKey(t, browser, "Escape", 27)
	browser.Wait(t, `document.getElementById("modal-root").classList.contains("hidden")`)
	zhTitle := browser.EvalString(t, `document.querySelector("#signed-out-page h1").textContent`)
	browser.Eval(t, `document.getElementById("btn-lang").click()`)
	browser.Wait(t, `document.documentElement.lang === "en"`)
	enTitle := browser.EvalString(t, `document.querySelector("#signed-out-page h1").textContent`)
	if zhTitle == enTitle {
		t.Fatalf("signed-out page stayed in %q after switching language", zhTitle)
	}
}

func TestPhoneSheetTabTrapAndAccountMenuSignOut(t *testing.T) {
	t.Parallel()
	h := layerFocusShell(t)
	browser, cancel := workBrowser(t)
	defer cancel()

	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.Click(t, `.w-row`)
	browser.Wait(t, `Boolean(document.querySelector('.item-panel[data-mode="sheet"] .action-bar [data-more] summary'))`)

	// Tab stays inside the phone item sheet even with closed <details> menus.
	for range 25 {
		pressKey(t, browser, "Tab", 9)
		if browser.EvalString(t, `String(document.querySelector(".item-panel").contains(document.activeElement))`) != "true" {
			t.Fatalf("Tab escaped phone item sheet to %s", browser.EvalString(t, `document.activeElement?.tagName + "." + document.activeElement?.className`))
		}
	}

	// Confirm sheet takes focus, traps Tab across closed <details>, and returns focus on close.
	browser.Click(t, `.item-panel [data-more] summary`)
	browser.Wait(t, `document.querySelector(".item-panel [data-more]").open`)
	browser.Click(t, `.item-panel [data-action=cancel]`)
	browser.Wait(t, `!document.getElementById("modal-root").classList.contains("hidden")`)
	if browser.EvalString(t, `String(document.getElementById("modal-root").contains(document.activeElement))`) != "true" {
		t.Fatalf("confirm sheet did not take focus")
	}
	for range 15 {
		pressKey(t, browser, "Tab", 9)
		if browser.EvalString(t, `String(document.getElementById("modal-root").contains(document.activeElement))`) != "true" {
			t.Fatalf("Tab escaped confirm sheet to %s", browser.EvalString(t, `document.activeElement?.tagName + "." + document.activeElement?.className`))
		}
	}
	browser.Click(t, `#modal-root [data-cancel]`)
	browser.Wait(t, `document.getElementById("modal-root").classList.contains("hidden")`)
	if browser.EvalString(t, `String(document.querySelector(".item-panel").contains(document.activeElement))`) != "true" {
		t.Fatalf("confirm sheet did not return focus to item panel")
	}

	// Evidence drawer at 390x844 traps Tab as well.
	browser.Click(t, `.ip-records-line button`)
	browser.Wait(t, `!document.getElementById("evidence-drawer").classList.contains("hidden")`)
	for range 10 {
		pressKey(t, browser, "Tab", 9)
		if browser.EvalString(t, `String(document.getElementById("evidence-drawer").contains(document.activeElement))`) != "true" {
			t.Fatalf("Tab escaped evidence drawer to %s", browser.EvalString(t, `document.activeElement?.tagName + "." + document.activeElement?.className`))
		}
	}
	browser.Click(t, `#drawer-close`)
	browser.Wait(t, `document.getElementById("evidence-drawer").classList.contains("hidden")`)

	// Account menu closes after Sign out.
	browser.Click(t, `.item-panel [data-close]`)
	browser.Wait(t, `!document.querySelector(".item-panel")`)
	browser.Click(t, `#account-menu > summary`)
	browser.Wait(t, `document.getElementById("account-menu").open`)
	browser.Click(t, `#btn-sign-out`)
	browser.Wait(t, `Boolean(document.getElementById("signed-out-page"))`)
	if browser.EvalString(t, `String(document.getElementById("account-menu").open)`) != "false" {
		t.Fatalf("account menu stayed open after Sign out")
	}
}
