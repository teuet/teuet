package webui_test

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// changedFixture has rows of each age and state, two Key Results with recent changes and one without.
func changedFixture() domain.BoardView {
	old := func(n int) []wItem {
		items := landed(n)
		for i := range items {
			items[i].ago = time.Duration(30+40*i) * time.Hour
		}
		return items
	}
	return workBoard([]wObj{
		{title: "A person looks in now and then and sees at once what moved", krs: []wKR{
			{title: "The board says what changed", items: append([]wItem{
				{state: domain.DossierRunning, title: "Running and changed a moment ago", ago: 12 * time.Minute},
				{state: domain.DossierRunning, title: "Running for a long time", ago: 50 * time.Hour},
				{state: domain.DossierRunning, verify: domain.PipelineFailed, title: "A check failed on the delivery", ago: 59 * time.Minute},
				{state: domain.DossierDelivered, needs: true, title: "Delivered and waiting for a decision", ago: 3 * time.Hour},
				{state: domain.DossierConfirmed, title: "Landed this morning", ago: 2 * time.Hour},
				{state: domain.DossierOpen, title: "Filed before the ledger kept a time"},
			}, old(6)...)},
			{title: "Nothing moved here", items: old(5)},
		}},
		{title: "Everything else goes on", krs: []wKR{
			{title: "Imports keep their order", items: append([]wItem{
				{state: domain.DossierParked, title: "Parked yesterday", ago: 20 * time.Hour},
				{state: domain.DossierConfirmed, title: "Landed a moment ago", ago: 5 * time.Minute},
			}, old(8)...)},
		}},
	})
}

func TestWorkCancelledRowAgesWithSnapshot(t *testing.T) {
	view := changedFixture()
	lane := &view.Lanes[0]
	kr := &lane.KeyResults[0]
	cancelled := workBoard([]wObj{{krs: []wKR{{cancelled: 1}}}}).Lanes[0].KeyResults[0].Rows[0]
	cancelled.ChangedAt = new(view.AsOf.Add(-59 * time.Minute))
	kr.Rows = append(kr.Rows, cancelled)
	kr.Tree.Cancelled++
	kr.Tree.Changed++
	lane.Progress.Cancelled++
	lane.Progress.Changed++

	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	const toggle = ".kr-cancel-toggle:not([hidden])"
	page.WaitSelector(t, toggle)
	page.Click(t, toggle)
	page.WaitSelector(t, ".kr-cancel-rows .w-row")
	page.Eval(t, `window.kept = document.querySelector(".kr-cancel-rows .w-row"); kept.focus(); true`)
	const state = `[kept.dataset.warm, kept.querySelector(".w-age").textContent, getComputedStyle(kept, "::before").opacity,
		kept === document.querySelector(".kr-cancel-rows .w-row"), kept === document.activeElement, kept.getAnimations().length].join(" ")`
	if got := page.EvalString(t, state); got != "fresh 59m 1 true true 0" {
		t.Fatalf("before refresh: %s", got)
	}
	view.AsOf = view.AsOf.Add(2 * time.Minute)
	h.serve(view)
	h.pushItem(string(cancelled.DossierID))
	page.Wait(t, `document.querySelector('.w-row[data-key="w:d-O1.KR1.W3"]').dataset.warm === "recent"`)
	if got := page.EvalString(t, state); got != "recent 1h 0.4 true true 0" {
		t.Errorf("after refresh: %s, want recent 1h 0.4 true true 0", got)
	}
	page.Click(t, toggle)
	page.Click(t, toggle)
	if got := page.EvalString(t, `document.querySelector(".kr-cancel-rows .w-age").textContent`); got != "1h" {
		t.Errorf("after reopening: %s, want 1h", got)
	}
	page.AssertClean(t)
}

// TestWorkShowsWhatChanged: a row changed within an hour or a day carries an edge and its age,
// next to the sign of its state, and a folded Key Result and its Objective count such rows.
func TestWorkShowsWhatChanged(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, changedFixture())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, `.w-row[data-key="w:d-O2.KR1.W10"]`)
	page.Eval(t, `document.fonts.ready.then(() => true)`)
	page.Eval(t, `window.row = (id) => document.querySelector('.w-row[data-key="w:d-' + id + '"]'); true`)

	describe := func(id string) string {
		return page.EvalString(t, `(() => {
			const r = row("`+id+`"), edge = getComputedStyle(r, "::before"), age = r.querySelector(".w-age");
			return [r.dataset.warm, edge.content === "none" ? "no edge" : edge.width + " " + edge.opacity,
				age.textContent, age.checkVisibility({ visibilityProperty: true }) ? "shown" : "hidden"].join("|");
		})()`)
	}
	want := map[string]string{
		"O1.KR1.W1": "fresh|2px 1|12m|shown",
		"O1.KR1.W2": "settled|no edge|2d|shown",
		"O1.KR1.W3": "fresh|2px 1|59m|shown",
		"O1.KR1.W5": "recent|2px 0.4|2h|shown",
		"O1.KR1.W6": "|no edge|unknown|shown",
		"O2.KR1.W1": "recent|2px 0.4|20h|shown",
	}
	for _, size := range []struct{ width, height int }{{1280, 900}, {390, 844}} {
		setViewport(t, page, size.width, size.height, size.width < 640)
		for id, w := range want {
			if got := describe(id); got != w {
				t.Errorf("%d px: %s = %q, want %q", size.width, id, got, w)
			}
		}
		if n := page.EvalInt(t, `document.documentElement.scrollWidth - document.documentElement.clientWidth`); n > 0 {
			t.Errorf("%d px: the page is %d px too wide", size.width, n)
		}
		if got := page.EvalString(t, `[...document.querySelectorAll(".w-row")].filter((r) => {
			const age = r.querySelector(".w-age").getBoundingClientRect();
			return age.width && [...r.querySelectorAll(".w-title, .w-reruns:not([hidden]), .cell")].some((n) => {
				const b = n.getBoundingClientRect();
				return b.width && b.right > age.left + 0.5 && b.left < age.right && b.bottom > age.top && b.top < age.bottom;
			});
		}).map((r) => r.dataset.key).join(" ")`); got != "" {
			t.Errorf("%d px: the age overlaps the row in %s", size.width, got)
		}
		for _, theme := range []string{"light", "dark"} {
			page.Eval(t, `document.documentElement.dataset.theme = "`+theme+`"`)
			page.Wait(t, `!document.getAnimations().some((a) => a instanceof CSSTransition)`)
			checkRowContrast(t, page.EvalString(t, rowColors), theme)
			if got := page.EvalString(t, `[...document.querySelectorAll('.w-row:is([data-warm="fresh"],[data-warm="recent"])')]
				.filter(r => !r.matches(':hover, [aria-current="true"], .row-selected') && getComputedStyle(r).backgroundColor !== "rgba(0, 0, 0, 0)")
				.map(r => r.dataset.warm).join()`); got != "" {
				t.Errorf("%s %d px: tinted rows %s", theme, size.width, got)
			}
		}
	}
	setViewport(t, page, 1280, 900, false)

	// A running row that changed lately keeps the sign of the run, and a selected one its accent.
	if got := page.EvalString(t, `row("O1.KR1.W1").querySelector('.cell[data-status="running"] .glyph') && row("O1.KR1.W1").querySelector(".w-phrase").textContent`); !strings.HasPrefix(got, "Running") {
		t.Errorf("the running row says %q", got)
	}
	page.Click(t, `.w-row[data-key="w:d-O1.KR1.W1"] .w-handle`)
	page.Wait(t, `row("O1.KR1.W1").getAttribute("aria-current") === "true"`)
	if got := page.EvalString(t, `getComputedStyle(row("O1.KR1.W1"), "::before").left + " " + (getComputedStyle(row("O1.KR1.W1"), "::after").width === "3px")`); got != "3px true" {
		t.Errorf("edge of the selected row = %q, want it beside the accent", got)
	}
	// The keyboard's mark outlives aria-current; it too leaves the edge and the rail in sight.
	if got := page.EvalString(t, `(() => {
		const r = row("O1.KR1.W3");
		r.classList.add("row-selected");
		const seen = [getComputedStyle(r, "::before").left, getComputedStyle(r, "::after").width === "3px", getComputedStyle(r).backgroundClip].join(" ");
		r.classList.remove("row-selected");
		return seen;
	})()`); got != "3px true padding-box" {
		t.Errorf("row selected by key = %q, want the edge beside the accent and the rail in sight", got)
	}

	// The Objective always counts; a Key Result does while its rows are folded.
	counts := `[...document.querySelectorAll(".changed")].filter((n) => n.checkVisibility()).map((n) => n.textContent).join("|")`
	if got := page.EvalString(t, counts); got != "4 changed in 24h|2 changed in 24h" {
		t.Errorf("counts with open Key Results = %q", got)
	}
	bands := `document.querySelectorAll(".kr-band").forEach((b) => b.click())`
	page.Eval(t, bands)
	if got := page.EvalString(t, counts); got != "4 changed in 24h|4 changed in 24h|2 changed in 24h|2 changed in 24h" {
		t.Errorf("counts with folded Key Results = %q", got)
	}
	page.Eval(t, bands)

	// A later snapshot alone ages the rows: the nodes and the focus stay and nothing moves.
	page.Eval(t, `window.kept = row("O1.KR1.W3"); kept.focus(); true`)
	later := changedFixture()
	later.AsOf = later.AsOf.Add(2 * time.Minute)
	h.board.Store(&later)
	h.pushItem("d-O1.KR1.W3")
	page.Wait(t, `row("O1.KR1.W3").dataset.warm === "recent"`)
	if got := page.EvalString(t, `[row("O1.KR1.W3") === kept, document.activeElement === kept, kept.getAnimations().length, kept.querySelector(".w-age").textContent].join(" ")`); got != "true true 0 1h" {
		t.Errorf("after an hour: %q, want the same focused, still row", got)
	}
	page.AssertClean(t)
}

// rowColors lists each piece of text of the marked rows and counts with its colour and its real ground.
const rowColors = `(() => {
	const ctx = document.createElement("canvas").getContext("2d", { willReadFrequently: true });
	const out = [];
	for (const n of document.querySelectorAll('.w-row:is([data-warm="fresh"], [data-warm="recent"]) :is(.w-handle, .w-title, .w-phrase, .w-age, .w-reruns), .changed')) {
		if (!n.textContent || !n.checkVisibility({ visibilityProperty: true })) continue;
		const layers = [];
		for (let up = n; up; up = up.parentElement) layers.unshift(getComputedStyle(up).backgroundColor);
		const paint = (c) => {
			ctx.fillStyle = c;
			ctx.fillRect(0, 0, 1, 1);
			return "#" + [...ctx.getImageData(0, 0, 1, 1).data].slice(0, 3).map((v) => v.toString(16).padStart(2, "0")).join("");
		};
		layers.forEach(paint);
		const ground = paint("transparent");
		out.push([n.className.replaceAll(" ", "."), ground, paint(getComputedStyle(n).color)].join(" "));
	}
	return [...new Set(out)].join("\n");
})()`

func checkRowContrast(t *testing.T, colors, theme string) {
	t.Helper()
	for line := range strings.Lines(colors) {
		f := strings.Fields(line)
		if ratio := contrast(f[1], f[2]); ratio < 4.5 {
			t.Errorf("%s: %s has contrast %.2f:1 (%s on %s), want at least 4.5:1", theme, f[0], ratio, f[2], f[1])
		}
	}
}
