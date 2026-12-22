package webui_test

import "testing"

// TestPhoneTabsInHeaderAndNoStickyStack pins the phone (<=640px) Work page shell: the four destinations
// live inside the header as a segmented control (not a fixed bottom tab bar), nothing below the header
// stays pinned while scrolling, and an Objective chip's handle stays inside the pill.
func TestPhoneTabsInHeaderAndNoStickyStack(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 844, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	// The four destinations are inside the header, not a fixed element pinned to the bottom.
	if got := browser.EvalString(t, `(() => {
		const header = document.querySelector(".topbar");
		const navLinks = Array.from(header.querySelectorAll(".nav-tab"));
		return String(navLinks.length === 4 && navLinks.every((a) => header.contains(a)));
	})()`); got != "true" {
		t.Errorf("four nav links inside the header = %q, want true", got)
	}

	// No element is pinned to the bottom of the viewport with position: fixed.
	if got := browser.EvalString(t, `(() => {
		const bottomFixed = Array.from(document.querySelectorAll("body *")).filter((n) => {
			const s = getComputedStyle(n);
			if (s.position !== "fixed") return false;
			const r = n.getBoundingClientRect();
			return r.height > 0 && Math.round(r.bottom) >= window.innerHeight;
		});
		return String(bottomFixed.length === 0);
	})()`); got != "true" {
		t.Errorf("found a bottom-fixed element: %q, want none", got)
	}

	// The pinned header stays within the 96px budget.
	if got := browser.EvalInt(t, `Math.round(document.querySelector(".topbar").getBoundingClientRect().bottom)`); got > 96 {
		t.Errorf("header is %dpx tall, want <= 96", got)
	}

	// Scrolling the Work page: the Objective header moves with the content; only the page header (.topbar) and
	// the Objective rail's chip strip (SPEC §2.6: "the phone chip strip is sticky") keep a sticky position.
	if got := browser.EvalString(t, `(() => {
		const stickyEls = Array.from(document.querySelectorAll("body *")).filter((n) => getComputedStyle(n).position === "sticky");
		return stickyEls.map((n) => n.className).join("|");
	})()`); got != "topbar|work-rail" {
		t.Errorf("sticky elements on the Work page = %q, want only %q", got, "topbar|work-rail")
	}

	before := browser.EvalString(t, `document.querySelector(".o-block").getBoundingClientRect().top.toString()`)
	browser.Eval(t, `window.scrollTo(0, 400)`)
	browser.Wait(t, `window.scrollY === 400`)
	after := browser.EvalString(t, `document.querySelector(".o-block").getBoundingClientRect().top.toString()`)
	if before == after {
		t.Errorf("the Objective block did not move while scrolling: top stayed %q", before)
	}

	// Chip: the handle stays inside the pill bounds, on one line with the KRs-achieved figure.
	if got := browser.EvalString(t, `(() => {
		const chip = document.querySelector(".work-rail .rail-entry");
		const chipBox = chip.getBoundingClientRect();
		const handleBox = chip.querySelector(".rail-handle").getBoundingClientRect();
		const within = handleBox.left >= chipBox.left && handleBox.right <= chipBox.right &&
			handleBox.top >= chipBox.top && handleBox.bottom <= chipBox.bottom;
		return [within, Math.round(chipBox.height)].join(",");
	})()`); got != "true,36" {
		t.Errorf("chip handle bounds/height = %q, want %q", got, "true,36")
	}

	browser.AssertClean(t)
}
