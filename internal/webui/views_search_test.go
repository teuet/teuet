package webui_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestSlashOpensSearch pins requirement 1: "/" opens the command palette outside of text input, the same way
// the topbar's "Search /" hint advertises, and does nothing while the user is typing in a field.
func TestSlashOpensSearch(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	key := func(k string) {
		browser.Eval(t, fmt.Sprintf(`document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: %q, bubbles: true, cancelable: true}))`, k))
	}

	// While a text field has focus, "/" types rather than opening search.
	browser.Eval(t, `(() => { const i = document.createElement("input"); i.id = "scratch-input"; document.body.append(i); i.focus(); })()`)
	key("/")
	if got := browser.EvalString(t, `String(Boolean(document.querySelector("#palette")))`); got != "false" {
		t.Fatalf(`"/" opened the palette while an input had focus, want it to type instead`)
	}
	browser.Eval(t, `document.getElementById("scratch-input").remove()`)

	// Outside of any field, "/" opens the palette exactly like the topbar's own ⌕/Search button.
	browser.Eval(t, `document.body.focus()`)
	key("/")
	if got := browser.EvalString(t, `String(Boolean(document.querySelector("#palette .palette-input")))`); got != "true" {
		t.Fatalf(`"/" did not open the palette, want it to`)
	}
	if got := browser.EvalString(t, `String(document.activeElement === document.querySelector("#palette .palette-input"))`); got != "true" {
		t.Fatalf("palette input was not focused after \"/\", want it focused")
	}
	browser.AssertClean(t)
}

// TestPhoneTopbarHasSearch pins requirement 2: at the 390px phone width the topbar keeps a visible, reachable
// search affordance (there is no "/" key on a touch keyboard) instead of silently hiding #btn-search, and it
// still opens the same palette, in the dark theme.
func TestPhoneTopbarHasSearch(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.Eval(t, `document.documentElement.dataset.theme = "dark"`)

	if got := browser.EvalString(t, `getComputedStyle(document.getElementById("btn-search")).display`); got == "none" {
		t.Fatalf("#btn-search is display:none on a 390px phone, want a visible search affordance")
	}
	if got := browser.EvalString(t, `(() => {
		const r = document.getElementById("btn-search").getBoundingClientRect();
		return String(r.width > 0 && r.height > 0 && r.right <= window.innerWidth);
	})()`); got != "true" {
		t.Fatalf("#btn-search has no on-screen box at 390px, want a tappable icon button")
	}

	browser.Click(t, "#btn-search")
	if got := browser.EvalString(t, `String(Boolean(document.querySelector("#palette .palette-input")))`); got != "true" {
		t.Fatalf("tapping the phone search icon did not open the palette")
	}
	browser.AssertClean(t)
}

// TestSearchFindsWorkItemsByTitleAndHandle pins the owner report that typing a work item's own title into the
// palette ("Truncated lists") answered "No matching command": the palette resolved a typed handle/id by
// exact match only, never searched the board by title at all. Search must find a work item by its title (a
// fuzzy match, not an exact one) and by its handle alike.
func TestSearchFindsWorkItemsByTitleAndHandle(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Objective", krs: []wKR{
			{title: "KR", items: []wItem{
				{state: domain.DossierRunning, title: "Truncated lists"},
				{state: domain.DossierOpen, title: "Other item"},
				{state: domain.DossierOpen, title: "Third item"},
			}},
		}},
	})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 3`)

	openPalette := func() {
		browser.Eval(t, `document.body.focus()`)
		browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "k", ctrlKey: true, bubbles: true, cancelable: true}))`)
		browser.WaitSelector(t, "#palette .palette-input")
	}
	typeQuery := func(q string) { browser.SetInput(t, "#palette .palette-input", q) }
	items := func() string {
		return browser.EvalString(t, `Array.from(document.querySelectorAll("#palette .palette-item")).map((n) => n.textContent.replace(/\s+/g, " ").trim()).join("|")`)
	}

	// A word straight out of the item's own title, nowhere in its handle: an "Open" command for it, not the
	// empty state the owner actually saw.
	openPalette()
	typeQuery("Truncated lists")
	browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
	if got := items(); !strings.Contains(got, "Truncated lists") || !strings.Contains(got, "O1.KR1.W1") {
		t.Fatalf("searching by title %q, want an Open command for \"Truncated lists\" (O1.KR1.W1)", got)
	}
	if got := browser.EvalString(t, `String(Boolean(document.querySelector("#palette .palette-empty")))`); got != "false" {
		t.Fatalf("searching by title %q rendered the empty state, want a match", "Truncated lists")
	}

	// The item's handle still resolves it, same as before.
	typeQuery("O1.KR1.W3")
	browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
	if got := items(); !strings.Contains(got, "Third item") || !strings.Contains(got, "O1.KR1.W3") {
		t.Fatalf("searching by handle %q, want an Open command for \"Third item\" (O1.KR1.W3)", got)
	}

	// Running the "Open" command for the title match lands on that item.
	typeQuery("Truncated lists")
	browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
	browser.Eval(t, `[...document.querySelectorAll("#palette .palette-item")].find((n) => n.textContent.includes("Truncated lists")).click()`)
	browser.Wait(t, `location.hash === "#/work/O1.KR1.W1"`)
	browser.AssertClean(t)
}

// TestPaletteOffersOnlyResolvableItems pins requirement 3: the palette's "Open X" command only appears when X
// resolves to a real Objective, Key Result or work item on the board (with that node's title and handle shown),
// never for arbitrary typed text, and an empty state renders when nothing matches at all.
func TestPaletteOffersOnlyResolvableItems(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	openPalette := func() {
		browser.Eval(t, `document.body.focus()`)
		browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "k", ctrlKey: true, bubbles: true, cancelable: true}))`)
		browser.WaitSelector(t, "#palette .palette-input")
	}
	typeQuery := func(q string) {
		browser.SetInput(t, "#palette .palette-input", q)
	}
	items := func() string {
		return browser.EvalString(t, `Array.from(document.querySelectorAll("#palette .palette-item")).map((n) => n.textContent.replace(/\s+/g, " ").trim()).join("|")`)
	}

	// A handle that names a real item on the board: "Open" shows that item's title and its handle.
	openPalette()
	typeQuery("O1.KR1.W1")
	browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
	if got := items(); !strings.Contains(got, "Item W1") || !strings.Contains(got, "O1.KR1.W1") {
		t.Fatalf("resolvable handle offered %q, want an Open command with its title Item W1 and handle O1.KR1.W1", got)
	}

	// A handle shaped like a real one, but that resolves to nothing on this board: no "Open" command at all.
	typeQuery("W58")
	if got := items(); strings.Contains(got, "Open") {
		t.Fatalf(`unresolvable handle "W58" still offered an Open command: %q`, got)
	}

	// A view name is still offered as its own "Go to" command, but never as a bogus "Open <name>".
	typeQuery("fleet")
	browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
	if got := items(); !strings.Contains(got, "Fleet") || strings.Contains(got, "Open fleet") {
		t.Fatalf(`typing "fleet" = %q, want the Fleet view command and no "Open fleet"`, got)
	}

	// Nothing on the board or among the commands matches at all: the empty state renders, not a fabricated "Open".
	typeQuery("zzzzqq")
	browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length === 0`)
	if got := browser.EvalString(t, `String(Boolean(document.querySelector("#palette .palette-empty")))`); got != "true" {
		t.Fatalf("no match for \"zzzzqq\" did not render the empty state")
	}

	browser.AssertClean(t)
}

// TestSearchFindsUnfiledItemAndKeyResult pins that Search uses the same lane list as Work (including
// view.unfiled), so an item or key result without an objective is found and opened from the palette.
func TestSearchFindsUnfiledItemAndKeyResult(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Objective", krs: []wKR{
			{title: "KR", items: []wItem{{state: domain.DossierOpen, title: "Regular item"}}},
		}},
	})
	view.Unfiled = &domain.BoardLane{
		Objective: domain.Objective{ID: "unfiled-objective", Title: "Unfiled"},
		KeyResults: []domain.BoardKR{
			{
				Progress: domain.KRProgress{KeyResult: domain.KeyResult{ID: domain.UnfiledKR, Title: "Unfiled"}},
				Rows: []domain.BoardCell{{
					DossierID: "d-unfiled-1", Handle: "U1", Title: "Orphan fix", State: domain.DossierOpen,
				}},
			},
			{
				Progress: domain.KRProgress{KeyResult: domain.KeyResult{ID: "kr-solo", Handle: domain.Handle{Handle: "KR9"}, Title: "Standalone KR"}},
				Rows: []domain.BoardCell{{
					DossierID: "d-solo-1", Handle: "KR9.W1", Title: "Solo KR item", State: domain.DossierOpen,
				}},
			},
		},
	}
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			setViewport(t, browser, width, 800, width == 390)
			browser.Navigate(t, h.srv.URL+"/#/work")
			browser.Wait(t, `document.querySelectorAll(".w-row").length === 3`)

			openPalette := func() {
				browser.Eval(t, `document.body.focus()`)
				browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "k", ctrlKey: true, bubbles: true, cancelable: true}))`)
				browser.WaitSelector(t, "#palette .palette-input")
			}
			items := func() string {
				return browser.EvalString(t, `Array.from(document.querySelectorAll("#palette .palette-item")).map((n) => n.textContent.replace(/\s+/g, " ").trim()).join("|")`)
			}

			openPalette()
			browser.SetInput(t, "#palette .palette-input", "Orphan fix")
			browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
			if got := items(); !strings.Contains(got, "Orphan fix") || !strings.Contains(got, "U1") {
				t.Fatalf("searching unfiled item = %q, want Orphan fix (U1)", got)
			}
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("search-unfiled-%d.png", width)), browser.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			browser.Eval(t, `[...document.querySelectorAll("#palette .palette-item")].find((n) => n.textContent.includes("Orphan fix")).click()`)
			browser.Wait(t, `location.hash === "#/work/U1"`)

			openPalette()
			browser.SetInput(t, "#palette .palette-input", "Standalone KR")
			browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
			if got := items(); !strings.Contains(got, "Standalone KR") || !strings.Contains(got, "KR9") {
				t.Fatalf("searching standalone KR = %q, want Standalone KR (KR9)", got)
			}
			browser.Eval(t, `[...document.querySelectorAll("#palette .palette-item")].find((n) => n.textContent.includes("Standalone KR")).click()`)
			browser.Wait(t, `location.hash === "#/work/KR9"`)
			browser.AssertClean(t)
		})
	}
}

func TestWorkPaletteNavigationAndKeys(t *testing.T) {
	t.Parallel()
	view := portalFixture()
	view.Archived = view.Lanes[1:]
	view.Lanes = view.Lanes[:1]
	h := newWorkShell(t, view)
	b, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, b, 1280, 800, false)
	b.Navigate(t, h.srv.URL+"/#/work")
	b.Wait(t, `document.querySelectorAll(".w-row").length === 37`)
	press := func(t *testing.T, key string, modifiers int) {
		t.Helper()
		for _, kind := range []string{"rawKeyDown", "keyUp"} {
			b.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": kind, "key": key, "modifiers": modifiers}, nil)
		}
	}
	open := func(t *testing.T, query string) {
		t.Helper()
		b.Eval(t, `document.getElementById("btn-search").focus()`)
		press(t, "k", 2)
		b.WaitSelector(t, ".palette-input")
		b.SetInput(t, ".palette-input", query)
	}
	command := func(t *testing.T, query, label string) {
		t.Helper()
		open(t, query)
		if !b.Eval(t, fmt.Sprintf(`[...document.querySelectorAll(".palette-item")].find(n => n.firstElementChild.textContent === %q)?.click() === undefined && !document.querySelector("#palette")`, label)).(bool) {
			press(t, "Escape", 0)
			t.Fatalf("missing command %q", label)
		}
	}
	t.Run("scope", func(t *testing.T) {
		for _, jump := range []struct{ query, label, handle, scope, key string }{
			{"O2", "teuet develops itself through teuet", "O2", "archived", "o:o2"},
			{"O1.KR1", "All views share one calm instrument panel", "O1.KR1", "open", "kr:kr-1-1"},
			{"Self review", "Self review", "O2.KR1", "archived", "kr:kr-2-1"},
			{"polished product", "The portal reads as a polished product where each view answers one question", "O1", "open", "o:o1"},
		} {
			command(t, jump.query, jump.label)
			b.Wait(t, fmt.Sprintf(`location.hash === "#/work/%s"`, jump.handle))
			b.Eval(t, `new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))`)
			if !b.Eval(t, fmt.Sprintf(`document.querySelector('[data-scope="%s"]').ariaPressed === "true" && !!document.querySelector('[data-key="%s"]')?.getClientRects().length`, jump.scope, jump.key)).(bool) {
				t.Errorf("%s did not reveal %s in %s", jump.query, jump.key, jump.scope)
				b.Eval(t, fmt.Sprintf(`document.querySelector('[data-scope="%s"]').click()`, jump.scope))
			}
		}
	})
	t.Run("view", func(t *testing.T) {
		for _, mode := range []string{"person", "goal"} {
			command(t, "By "+mode, "By "+mode)
			if b.Eval(t, `document.querySelector(".work-tree").hidden`) != (mode == "person") {
				t.Errorf("By %s did not switch the Work view", mode)
			}
		}
	})
	t.Run("typing", func(t *testing.T) {
		for _, mod := range []int{2, 4} {
			open(t, "O2")
			press(t, "k", mod)
			if got := b.EvalString(t, `document.querySelector(".palette-input")?.value || ""`); got != "O2" {
				t.Errorf("modifier %d cleared the query", mod)
			} else {
				press(t, "Escape", 0)
			}
		}
	})
	t.Run("nested escape", func(t *testing.T) {
		open(t, "Jump to")
		press(t, "Enter", 0)
		b.Wait(t, `document.querySelector(".palette-input").value === ""`)
		press(t, "Escape", 0)
		if !b.Eval(t, `!document.querySelector("#palette") && document.activeElement.id === "btn-search"`).(bool) {
			t.Error("Escape did not close the nested palette and restore focus")
			press(t, "Escape", 0)
		}
	})
	t.Run("sheet", func(t *testing.T) {
		command(t, "Collapse all", "Collapse all")
		press(t, "?", 0)
		b.WaitSelector(t, "#shortcuts")
		for _, key := range []string{"h / l", "z"} {
			if !b.Eval(t, fmt.Sprintf(`[...document.querySelectorAll("#shortcuts kbd")].some(k => k.textContent === %q)`, key)).(bool) {
				t.Errorf("sheet missing %s", key)
			}
		}
		press(t, "e", 0)
		if b.Eval(t, `!!document.querySelector('.kr[aria-expanded="true"]')`).(bool) {
			t.Error("e expanded the board behind the sheet")
		}
		press(t, "/", 0)
		if b.Eval(t, `!!document.querySelector("#palette")`).(bool) {
			t.Error("slash opened the palette over the sheet")
			press(t, "Escape", 0)
		}
		for _, mod := range []int{0, 8} {
			b.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "key": "Tab", "windowsVirtualKeyCode": 9, "modifiers": mod}, nil)
			if !b.Eval(t, `document.activeElement === document.querySelector("#shortcuts button")`).(bool) {
				t.Errorf("Tab with modifier %d left the sheet", mod)
			}
		}
		press(t, "Escape", 0)
	})
}

// TestPaletteTopbarKeyAndTouch pins that the application bar shows ⌘K on Mac, Ctrl K elsewhere,
// and only the search symbol on touch devices (both narrow phones and wider touch screens).
func TestPaletteTopbarKeyAndTouch(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())

	t.Run("mac", func(t *testing.T) {
		t.Parallel()
		browser, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, browser, 1280, 800, false)
		browser.Call(t, "Emulation.setUserAgentOverride", map[string]any{
			"userAgent": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)",
			"platform":  "MacIntel",
		}, nil)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
		if got := browser.EvalString(t, `document.querySelector("#btn-search kbd")?.textContent || ""`); got != "⌘K" {
			t.Fatalf("Mac topbar search key = %q, want ⌘K", got)
		}
		if got := browser.EvalString(t, `getComputedStyle(document.querySelector("#btn-search .btn-search-icon")).display`); got != "none" {
			t.Fatalf("Mac desktop search icon display = %q, want none", got)
		}
		browser.AssertClean(t)
	})

	t.Run("non-mac", func(t *testing.T) {
		t.Parallel()
		browser, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, browser, 1280, 800, false)
		browser.Call(t, "Emulation.setUserAgentOverride", map[string]any{
			"userAgent": "Mozilla/5.0 (X11; Linux x86_64)",
			"platform":  "Linux x86_64",
		}, nil)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
		if got := browser.EvalString(t, `document.querySelector("#btn-search kbd")?.textContent || ""`); got != "Ctrl K" {
			t.Fatalf("non-Mac topbar search key = %q, want Ctrl K", got)
		}
		browser.AssertClean(t)
	})

	t.Run("touch", func(t *testing.T) {
		t.Parallel()
		browser, cancel := workBrowser(t)
		defer cancel()
		// A tablet-width touch viewport (1024px) with touch emulation exposes (hover: none) and (pointer: coarse).
		setViewport(t, browser, 1024, 768, true)
		browser.Call(t, "Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true}, nil)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
		if got := browser.EvalString(t, `(() => {
			const icon = getComputedStyle(document.querySelector("#btn-search .btn-search-icon")).display;
			const label = getComputedStyle(document.querySelector("#btn-search .btn-search-label")).display;
			const kbd = getComputedStyle(document.querySelector("#btn-search kbd")).display;
			return [icon, label, kbd].join(",");
		})()`); got != "block,none,none" {
			t.Fatalf("touch topbar search parts (icon,label,kbd) = %q, want block,none,none", got)
		}
		browser.AssertClean(t)
	})
}

// TestPaletteReachesWorkAndShortcuts pins that the palette opens at once from page data (no extra board
// fetch), exposes a labelled modal combobox dialog, restores focus on Escape, reaches objectives, key results,
// items, view switches, fold open/close and theme toggle, and displays each command's shortcut where one exists.
func TestPaletteReachesWorkAndShortcuts(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	boardsBefore := h.boards.Load()

	// Focus a known control before opening so Escape can prove focus restoration.
	browser.Eval(t, `document.getElementById("btn-search").focus()`)
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "k", ctrlKey: true, bubbles: true, cancelable: true}))`)
	browser.WaitSelector(t, "#palette .palette-input")

	// Opens at once from the board data already on the page: zero extra /api/v1/views/board fetches.
	if after := h.boards.Load(); after != boardsBefore {
		t.Fatalf("opening palette triggered %d extra board fetch(es), want 0", after-boardsBefore)
	}

	// Accessible labelled dialog + combobox + listbox.
	if got := browser.EvalString(t, `(() => {
		const dlg = document.querySelector('#palette [role="dialog"]');
		const inp = document.querySelector("#palette .palette-input");
		const list = document.getElementById("palette-list");
		return [
			Boolean(dlg && dlg.getAttribute("aria-modal") === "true" && (dlg.getAttribute("aria-label") || "").trim().length > 0),
			Boolean(inp && inp.getAttribute("role") === "combobox" && inp.getAttribute("aria-controls") === "palette-list" && inp.getAttribute("aria-expanded") === "true" && inp.getAttribute("aria-autocomplete") === "list"),
			Boolean(list && list.getAttribute("role") === "listbox" && (list.getAttribute("aria-label") || "").trim().length > 0),
		].join(",");
	})()`); got != "true,true,true" {
		t.Fatalf("palette ARIA (dialog,combobox,listbox) = %q, want true,true,true", got)
	}

	// Shortcuts shown on entries that have one.
	if got := browser.EvalString(t, `(() => {
		const map = Object.fromEntries([...document.querySelectorAll("#palette .palette-item")].map((li) => [
			li.firstElementChild.textContent.trim(),
			li.lastElementChild.textContent.trim(),
		]));
		return [map["Go to Work"], map["Go to Activity"], map["Go to Fleet"], map["Go to Insights"], map["Expand all"]].join("|");
	})()`); got != "g w|g a|g f|g i|e" {
		t.Fatalf("palette entry shortcuts = %q, want %q", got, "g w|g a|g f|g i|e")
	}

	// Optional visual capture at 1280px light/dark and 390px light/dark when TEUET_SCREENSHOT_DIR is set.
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		capture := func(name string) {
			if err := os.WriteFile(filepath.Join(dir, name), browser.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		browser.Eval(t, `document.documentElement.dataset.theme = "light"`)
		capture("palette-1280-light.png")
		browser.Eval(t, `document.documentElement.dataset.theme = "dark"`)
		capture("palette-1280-dark.png")
		setViewport(t, browser, 390, 844, true)
		browser.Eval(t, `document.documentElement.dataset.theme = "light"`)
		capture("palette-390-light.png")
		browser.Eval(t, `document.documentElement.dataset.theme = "dark"`)
		capture("palette-390-dark.png")
		setViewport(t, browser, 1280, 800, false)
		browser.Eval(t, `document.documentElement.dataset.theme = "light"`)
	}

	// Escape closes the palette and restores focus to where it was (#btn-search).
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "Escape", bubbles: true, cancelable: true}))`)
	browser.Wait(t, `!document.querySelector("#palette")`)
	if got := browser.EvalString(t, `document.activeElement?.id || ""`); got != "btn-search" {
		t.Fatalf("focus after Escape = %q, want btn-search", got)
	}

	openPalette := func() {
		browser.Eval(t, `document.body.focus()`)
		browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "k", ctrlKey: true, bubbles: true, cancelable: true}))`)
		browser.WaitSelector(t, "#palette .palette-input")
	}
	runCommand := func(query, match string) {
		openPalette()
		browser.SetInput(t, "#palette .palette-input", query)
		browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
		browser.Eval(t, fmt.Sprintf(`[...document.querySelectorAll("#palette .palette-item")].find((n) => n.textContent.includes(%q)).click()`, match))
		browser.Wait(t, `!document.querySelector("#palette")`)
	}

	// Collapse all folds and expand all folds from the palette.
	runCommand("Collapse all", "Collapse all")
	browser.Wait(t, `[...document.querySelectorAll(".kr")].every((k) => k.getAttribute("aria-expanded") === "false")`)
	runCommand("Expand all", "Expand all")
	browser.Wait(t, `[...document.querySelectorAll(".kr")].every((k) => k.getAttribute("aria-expanded") === "true")`)

	// Change theme from the palette.
	themeBefore := browser.EvalString(t, `document.documentElement.dataset.theme || ""`)
	runCommand("Toggle theme", "Toggle theme")
	themeAfter := browser.EvalString(t, `document.documentElement.dataset.theme || ""`)
	if themeAfter == "" || themeAfter == themeBefore {
		t.Fatalf("theme did not toggle: before=%q after=%q", themeBefore, themeAfter)
	}

	// Go to an objective by its number and by words, and to a key result by its number and by words.
	runCommand("O2", "teuet develops itself")
	browser.Wait(t, `location.hash === "#/work/O2"`)
	runCommand("polished product", "polished product")
	browser.Wait(t, `location.hash === "#/work/O1"`)
	runCommand("O2.KR1", "Self review")
	browser.Wait(t, `location.hash === "#/work/O2.KR1"`)
	runCommand("Self review", "Self review")
	browser.Wait(t, `location.hash === "#/work/O2.KR1"`)
	runCommand("Queued follow-up", "Queued follow-up")
	browser.Wait(t, `location.hash === "#/work/O2.KR1.W3"`)

	browser.AssertClean(t)
}

// TestSingleShortcutSheetAndFieldGuard pins that pressing "?" on Work opens exactly one shortcut sheet
// (never a second list), that the sheet lists the same shortcuts from the same source as the topbar and
// palette, and that shortcuts do not act while typing in a form field.
func TestSingleShortcutSheetAndFieldGuard(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	// While typing in an input, textarea, or contenteditable field, shortcuts do not act.
	for _, field := range []struct{ id, html string }{
		{"guard-input", `<input id="guard-input" type="text">`},
		{"guard-textarea", `<textarea id="guard-textarea"></textarea>`},
		{"guard-editable", `<div id="guard-editable" contenteditable="true"></div>`},
	} {
		browser.Eval(t, fmt.Sprintf(`(() => { const w = document.createElement("div"); w.innerHTML = %q; document.body.append(w.firstElementChild); document.getElementById(%q).focus(); })()`, field.html, field.id))
		for _, ev := range []string{
			`{key: "/", bubbles: true, cancelable: true}`,
			`{key: "?", bubbles: true, cancelable: true}`,
			`{key: "k", ctrlKey: true, bubbles: true, cancelable: true}`,
			`{key: "j", bubbles: true, cancelable: true}`,
		} {
			browser.Eval(t, fmt.Sprintf(`document.activeElement.dispatchEvent(new KeyboardEvent("keydown", %s))`, ev))
		}
		if got := browser.EvalString(t, `String(Boolean(document.querySelector("#palette") || document.querySelector("#shortcuts") || document.querySelector(".w-keys") || document.querySelector(".row-selected")))`); got != "false" {
			t.Fatalf("shortcuts acted while typing in %s", field.id)
		}
		browser.Eval(t, fmt.Sprintf(`document.getElementById(%q).remove()`, field.id))
	}

	// Pressing "?" on Work opens exactly one shortcut dialog (#shortcuts, never .w-keys).
	browser.Eval(t, `document.getElementById("btn-search").focus()`)
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "?", bubbles: true, cancelable: true}))`)
	browser.WaitSelector(t, "#shortcuts")

	if n := browser.EvalInt(t, `[...document.querySelectorAll('[role="dialog"]')].filter((d) => d.getClientRects().length > 0).length`); n != 1 {
		t.Fatalf("visible dialog count after '?' on Work = %d, want 1 (no second shortcut list)", n)
	}
	if got := browser.EvalString(t, `String(Boolean(document.querySelector(".w-keys")))`); got != "false" {
		t.Fatal("duplicate .w-keys shortcut sheet appeared on Work")
	}

	// The shortcut sheet lists the same shortcuts as the topbar and the palette (same source).
	topbarKey := browser.EvalString(t, `document.querySelector("#btn-search kbd").textContent.trim()`)
	sheetKeys := browser.EvalString(t, `Array.from(document.querySelectorAll("#shortcuts dt")).map((n) => n.textContent.trim()).join("|")`)
	for _, want := range []string{topbarKey, "g w · g a · g f · g i", "e"} {
		if !strings.Contains(sheetKeys, want) {
			t.Fatalf("shortcut sheet keys %q missing %q", sheetKeys, want)
		}
	}

	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "shortcuts-1280-light.png"), browser.Screenshot(t), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Escape closes the shortcut sheet and restores focus.
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "Escape", bubbles: true, cancelable: true}))`)
	browser.Wait(t, `!document.querySelector("#shortcuts")`)
	if got := browser.EvalString(t, `document.activeElement?.id || ""`); got != "btn-search" {
		t.Fatalf("focus after closing shortcuts = %q, want btn-search", got)
	}

	browser.AssertClean(t)
}
