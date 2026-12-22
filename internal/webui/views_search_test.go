package webui_test

import (
	"fmt"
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
// palette ("Truncated lists") answered "No matching command": the palette resolved a typed handle/alias/id by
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
