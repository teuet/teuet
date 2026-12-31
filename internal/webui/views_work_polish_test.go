package webui_test

import (
	"bytes"
	"fmt"
	"image/png"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// An Objective with an empty Key Result still prints one honest measure (KRs achieved, never a percent); the
// empty KR itself says "No work yet" instead of folding into the Objective's own figure (SPEC §2.1, §2.3, §2.6).
func TestWorkOutlineSpacingAndConsistentObjectiveMeasure(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Hollow objective", krs: []wKR{{title: "Done", items: landed(3), cancelled: 10, closed: true}, {title: "Empty"}}},
		{title: "Full objective", krs: []wKR{{title: "Busy", items: append(landed(1), wItem{state: domain.DossierRunning})}}},
	})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 5`)

	// Rail: the handle pill and the mono KRs-achieved figure do not run together.
	if got := js(`const g = document.querySelector('.work-rail [data-target="o:o1"]'), h = g.querySelector(".rail-handle").getBoundingClientRect(), n = g.querySelector(".rail-num").getBoundingClientRect();
		return n.top - h.bottom >= 1 || Math.abs(n.left - h.left) >= 1`); got != "true" {
		t.Errorf("rail handle/figure do not overlap: %s", got)
	}

	// The hollow Objective's one empty KR says so, and never pulls the Objective's own KRs-achieved figure down
	// to item share: 1/2 KRs achieved regardless of which KR is empty.
	if got := js(`const o = document.querySelector('.work-tree [data-key="o:o1"]');
		return [o.querySelector(".o-num").textContent + o.querySelector(".o-unit").textContent, o.textContent.includes("%"),
			document.querySelector('[data-key="kr:kr-1-2"] .kr-nowork').hidden, document.querySelector('[data-key="kr:kr-1-2"] .kr-figure').hidden].join()`); got != "1/2KRs,false,false,true" {
		t.Errorf("hollow objective = %s", got)
	}
	if got := js(`const o = document.querySelector('.work-tree [data-key="o:o2"]');
		return o.querySelector(".o-num").textContent + o.querySelector(".o-unit").textContent`); got != "0/1KRs" {
		t.Errorf("full objective = %s, want 0/1KRs", got)
	}

	// Phone: the meta row wraps instead of clipping its chips. The Objective header never
	// advertises a cancelled count (SPEC §2.6, requirement 3): o-suffix stays empty even though
	// this Objective's "Done" KR holds 10 cancelled dossiers.
	setViewport(t, browser, 390, 844, true)
	browser.Wait(t, `getComputedStyle(document.querySelector(".work-rail")).display === "flex"`)
	if got := js(`const m = document.querySelector('.work-tree [data-key="o:o1"] .o-meta'), s = m.querySelector(".o-suffix");
		return [s.textContent, m.scrollWidth <= m.clientWidth, s.getBoundingClientRect().right <= m.getBoundingClientRect().right].join()`); got != ",true,true" {
		t.Errorf("phone meta row = %s", got)
	}
}

func TestWorkKeyboardSelectionDistinguishesFocus(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, workBoard([]wObj{{krs: []wKR{{items: landed(2)}}}}))
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)

	// j/k move through item rows only; step to the second row and back to the first.
	browser.Eval(t, `document.querySelector(".w-row").focus()`)
	key(t, browser, "j")
	key(t, browser, "j")
	key(t, browser, "k")
	browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "key": "Tab", "windowsVirtualKeyCode": 9}, nil)
	browser.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "windowsVirtualKeyCode": 9}, nil)
	if got := browser.EvalString(t, `(() => {
		const row = document.querySelector(".w-row");
		const title = row.querySelector(".w-title");
		const selected = getComputedStyle(row);
		const focused = getComputedStyle(title);
		if (!row.matches('.row-selected[aria-current="true"]') || getComputedStyle(row, "::after").width !== "3px") return "lost selection";
		if (document.activeElement !== title || focused.outlineStyle !== "solid") return "missing title focus";
		return selected.outlineStyle;
	})()`); got != "none" {
		t.Errorf("selected row after Tab = %s, want only the title outlined", got)
	}
}

// The j/k mark moves through item rows only and keeps both its visual mark and aria-current across a live update.
func TestWorkKeyboardSelectionStaysVisible(t *testing.T) {
	t.Parallel()
	board := func(title string) domain.BoardView {
		return workBoard([]wObj{{krs: []wKR{{title: title}, {items: landed(1)}}}})
	}
	h := newWorkShell(t, board("Empty"))
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 1`)
	marked := func(selector string) {
		t.Helper()
		if got := browser.EvalString(t, `(() => {
			const selected = document.querySelector(".work .row-selected");
			if (!selected?.matches(`+"`"+selector+"`"+`)) return "selected " + selected?.className;
			const cs = getComputedStyle(selected.querySelector(":scope > .blk-band") || selected);
			const marked = selected.matches(".w-row") ? getComputedStyle(selected, "::after").width === "3px" : cs.boxShadow.includes("inset");
			return cs.outlineStyle + " " + (marked ? "marked" : "unmarked");
		})()`); got != "none marked" {
			t.Errorf("%s = %q, want a flat mark without a ring", selector, got)
		}
	}
	key(t, browser, "j")
	marked(".w-row")
	h.serve(board("Renamed"))
	h.push()
	browser.Wait(t, `document.querySelector(".kr-title").textContent.includes("Renamed")`)
	if got := browser.EvalString(t, `document.querySelector(".w-row").getAttribute("aria-current") || ""`); got != "true" {
		t.Errorf("aria-current after live update = %q, want true", got)
	}
	marked(".w-row")
}

// legibilityBoard populates every stage status, early/late marks, needs-human, failed,
// landed, and cancelled rows so contrast, glyph shapes, alignment and focus can be verified together.
func legibilityBoard() domain.BoardView {
	view := workBoard([]wObj{
		{title: "Work view legibility and keyboard access", krs: []wKR{
			{title: "Achieved key result", items: landed(3), cancelled: 2, closed: true},
			{title: "Active key result with every state", items: []wItem{
				{state: domain.DossierConfirmed, title: "Landed item"},
				{state: domain.DossierDelivered, needs: true, title: "Waiting on owner decision"},
				{state: domain.DossierRunning, verify: domain.PipelineFailed, title: "Failed verification check"},
				{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Running verification with marks"},
			}},
		}},
		{title: "Second objective for rail navigation", krs: []wKR{
			{title: "Queued work", items: []wItem{{state: domain.DossierOpen, title: "Pending item"}}},
		}},
	})
	rows := view.Lanes[0].KeyResults[1].Rows
	// Row 3 (running): give it Requirement (passed), Design (waiting_human), Feedback (failed),
	// plus flagged Audit and skipped Merge so all 7 stage statuses and mark tones appear on live rows.
	rows[3].Pipeline = append([]domain.PipelineStep{
		{Stage: domain.StageRequirement, Status: domain.PipelinePassed, Attempts: 1, Artifacts: []domain.Hash{"aa11"}},
		{Stage: domain.StageDesign, Status: domain.PipelineWaitingHuman, Attempts: 1, Artifacts: []domain.Hash{"bb22"}},
	}, rows[3].Pipeline...)
	rows[3].Pipeline[5].Status = domain.PipelineFlagged
	rows[3].Pipeline[6].Status = domain.PipelineSkipped
	rows[3].Pipeline = append(rows[3].Pipeline, domain.PipelineStep{Stage: domain.StageFeedback, Status: domain.PipelineFailed, Attempts: 1})
	// Row 2 (failed): give it a failed Design mark so failed text mark contrast is tested too.
	rows[2].Pipeline = append([]domain.PipelineStep{
		{Stage: domain.StageDesign, Status: domain.PipelineFailed, Attempts: 1, Artifacts: []domain.Hash{"cc33"}},
	}, rows[2].Pipeline...)
	view.Lanes[0].Progress.Failed = 1
	view.Lanes[0].Counts.Person = 1
	return view
}

// TestWorkLegibilityAlignmentAndFocusRing pins:
//  1. Faint, danger, hold and mark text reach >= 4.5:1 on their real rendered backgrounds in light and dark themes.
//  2. Every stage glyph differs by shape (not colour alone) and every live stage cell is keyboard-accessible.
//  3. Segment labels stand directly over the six stage columns at 1280px and 390px.
//  4. One 2px accent focus ring with a 2px gap everywhere in the view, unclipped and distinct from the flat selected row.
func TestWorkLegibilityAlignmentAndFocusRing(t *testing.T) {
	t.Parallel()
	view := legibilityBoard()
	cancelled := &view.Lanes[0].KeyResults[0].Rows[3]
	cancelled.Pipeline[0].Status = domain.PipelinePassed
	blocked := &view.Lanes[1].KeyResults[0].Rows[0]
	blocked.WaitingOn, blocked.Headline.WaitingOn = domain.WaitDeps, domain.WaitDeps
	blocked.Headline.Kind, blocked.Headline.BlockedBy = "waitingOn", []string{"O1.KR2.W4"}
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 8 && Boolean(document.querySelector('.work-tree [data-key="o:o1"] .w-row[data-landed="false"]'))`)
	// Expand the cancelled fold so cancelled row text is also measured for real contrast.
	browser.Eval(t, `document.querySelector(".kr-cancel-toggle").click()`)
	browser.Wait(t, `document.querySelectorAll(".kr-cancel-rows .w-row").length === 2`)
	browser.AssertClean(t)

	for _, width := range []int{1280, 390} {
		setViewport(t, browser, width, 900, width == 390)
		if got := js(`
			const bad = [];
			const style = (s, pseudo) => getComputedStyle(document.querySelector(s), pseudo);
			const confirmed = style('.w-row[data-state="confirmed"] .cell[data-stage="confirm"] .glyph');
			if (confirmed.transform === "none" || confirmed.borderRightStyle !== "solid") bad.push("missing check");
			const cancelled = style('.kr-cancel-rows .cell[data-status="passed"] .glyph');
			if (cancelled.backgroundImage !== "none") bad.push("green cancellation");
			const blocked = style('.w-row[data-hl="waitingOn"] .cell[data-headline] .glyph');
			if (blocked.borderRadius === "50%" || blocked.borderTopColor !== "rgb(211, 59, 59)") bad.push("dependency ring");
			const track = '.w-row[data-hl="running"] .w-track';
			const base = style(track, "::before"), fill = style(track, "::after");
			if (base.content === "none" || !base.boxShadow.includes("inset")) bad.push("missing recess");
			if (fill.content === "none" || !fill.backgroundImage.includes("gradient") || !fill.boxShadow.includes("inset"))
				bad.push("missing lit fill");
			if (new DOMMatrix(fill.transform).a !== 0.2) bad.push("expected one of five links lit");
			if (base.maskImage === "none" && base.webkitMaskImage === "none") bad.push("unmasked track base");
			if (fill.maskImage === "none" && fill.webkitMaskImage === "none") bad.push("unmasked track fill");
			if (!style(".chip-stuck").fontFamily.includes("Mono")) bad.push("failed count font");
			return bad.join("; ");
		`); got != "" {
			t.Errorf("%d px: %s", width, got)
		}
	}
	setViewport(t, browser, 1280, 900, false)

	const contrastCheckJS = `
		const parseRGBA = (s) => {
			const m = s.match(/rgba?\(([^)]+)\)/);
			if (!m) return [0, 0, 0, 0];
			const p = m[1].split(",").map((x) => parseFloat(x.trim()));
			return [p[0], p[1], p[2], p.length > 3 ? p[3] : 1];
		};
		const over = (fg, bg) => {
			const a = fg[3];
			return [fg[0]*a + bg[0]*(1-a), fg[1]*a + bg[1]*(1-a), fg[2]*a + bg[2]*(1-a), 1];
		};
		const effectiveBg = (el) => {
			const layers = [];
			for (let n = el; n; n = n.parentElement) {
				const bg = parseRGBA(getComputedStyle(n).backgroundColor);
				if (bg[3] > 0) layers.push(bg);
			}
			let acc = [255, 255, 255, 1];
			for (let i = layers.length - 1; i >= 0; i--) acc = over(layers[i], acc);
			return acc;
		};
		const effectiveOpacity = (el) => {
			let op = 1;
			for (let n = el; n; n = n.parentElement) op *= parseFloat(getComputedStyle(n).opacity || "1");
			return op;
		};
		const lum = ([r, g, b]) => {
			const ch = [r, g, b].map((v) => { const f = v / 255; return f <= 0.03928 ? f / 12.92 : Math.pow((f + 0.055) / 1.055, 2.4); });
			return 0.2126*ch[0] + 0.7152*ch[1] + 0.0722*ch[2];
		};
		const ratio = (c1, c2) => {
			const l1 = lum(c1), l2 = lum(c2);
			return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
		};
		const selectors = [
			".w-handle", ".w-age", ".w-phrase", ".o-unit", ".o-items", ".rail-num",
			".map-title", ".map-summary", ".kr-cancel-toggle",
			".kr-cancel-rows .w-title", ".kr-cancel-rows .w-handle",
			'.w-row[data-hl="failed"] .w-phrase', ".chip-stuck",
			'.w-row[data-needs="true"] .w-phrase', ".chip-needs",
			'.map-count[data-state="person"]',
			'.w-mark[data-status="passed"]', '.w-mark[data-status="waiting_human"]', '.w-mark[data-status="failed"]'
		];
		const bad = [];
		for (const sel of selectors) {
			const el = document.querySelector(sel);
			if (!el) { bad.push("missing " + sel); continue; }
			const bg = effectiveBg(el);
			const fgRaw = parseRGBA(getComputedStyle(el).color);
			const op = effectiveOpacity(el);
			const fg = over([fgRaw[0], fgRaw[1], fgRaw[2], fgRaw[3] * op], bg);
			const r = ratio(fg, bg);
			if (r < 4.5) bad.push(sel + "=" + r.toFixed(2));
		}
		return bad.join("; ");
	`

	browser.Eval(t, `Promise.all(document.querySelector(".kr-cancel-rows").getAnimations({ subtree: true }).map((a) => a.finished)).then(() => true)`)
	for _, theme := range []string{"light", "dark"} {
		browser.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
		if got := js(contrastCheckJS); got != "" {
			t.Errorf("%s theme contrast < 4.5: %s", theme, got)
		}
	}

	// Stage glyphs: every live status differs by shape (dimensions, border, radius, transform, gradient, or pseudo-elements).
	if got := js(`
		const statuses = ["passed", "running", "waiting_human", "failed", "flagged", "pending", "skipped"];
		const sigs = new Map();
		const bad = [];
		for (const st of statuses) {
			const cell = document.querySelector('.w-row[data-landed="false"] .cell[data-status="' + st + '"]');
			if (!cell) { bad.push("missing " + st); continue; }
			if (cell.tagName !== "BUTTON" || cell.tabIndex < 0 || !cell.getAttribute("aria-label")) bad.push("not-kb " + st);
			const g = cell.querySelector(".glyph");
			const cs = getComputedStyle(g);
			const b = getComputedStyle(g, "::before").content;
			const a = getComputedStyle(g, "::after").content;
			const hasGrad = cs.backgroundImage !== "none";
			const hasBorder = parseFloat(cs.borderTopWidth) > 0 || parseFloat(cs.borderRightWidth) > 0 || parseFloat(cs.borderBottomWidth) > 0 || parseFloat(cs.borderLeftWidth) > 0;
			const sig = [cs.width, cs.height, cs.borderRadius, cs.transform !== "none", hasBorder, hasGrad, b !== "none", a !== "none"].join("|");
			if (sigs.has(sig)) bad.push("same-shape:" + sigs.get(sig) + "=" + st);
			sigs.set(sig, st);
		}
		return bad.join("; ");
	`); got != "" {
		t.Errorf("stage glyphs / keyboard access: %s", got)
	}

	// Segment labels stand exactly over the six stage columns at 1280px (live and landed rows).
	if got := js(`
		const obj = document.querySelector('.work-tree [data-key="o:o1"]');
		const heads = [...obj.querySelectorAll(".o-stages .w-head")];
		const center = (el) => { const r = el.getBoundingClientRect(); return r.left + r.width / 2; };
		const bad = [];
		for (const kind of ['[data-landed="false"]', '[data-landed="true"]']) {
			const row = obj.querySelector('.w-row' + kind);
			const cells = [...row.querySelectorAll(".w-track .cell")];
			cells.forEach((cell, i) => {
				const d = Math.abs(center(heads[i]) - center(cell));
				if (d > 0.5) bad.push(kind + "[" + i + "]=" + d.toFixed(2) + "px");
			});
		}
		return bad.join("; ");
	`); got != "" {
		t.Errorf("1280px stage header alignment: %s", got)
	}

	// One focus ring everywhere: 2px solid accent with 2px offset, unclipped, distinct from selected row mark.
	for _, theme := range []string{"light", "dark"} {
		browser.Eval(t, fmt.Sprintf(`window.scrollTo(0, 0); document.documentElement.dataset.theme = %q`, theme))
		browser.Wait(t, `!document.querySelector(".o-block").classList.contains("is-compact")`)
		if got := js(`
			const probe = document.createElement("span");
			probe.style.color = "var(--accent)";
			document.body.append(probe);
			const accent = getComputedStyle(probe).color;
			probe.remove();

			const targets = [
				".rail-entry", ".work-expand", ".map-item", ".o-meter-row .meter-seg",
				".kr-band", ".kr-cancel-toggle", ".w-row",
				'.w-row[data-landed="false"] .w-mark',
				'.w-row[data-landed="false"] .cell[data-stage="verify"]'
			];
			const bad = [];
			for (const sel of targets) {
				const el = document.querySelector(sel);
				if (!el) { bad.push("missing " + sel); continue; }
				el.focus();
				const cs = getComputedStyle(el);
				if (cs.outlineStyle !== "solid" || cs.outlineWidth !== "2px" || cs.outlineOffset !== "2px" || cs.outlineColor !== accent) {
					bad.push(sel + "=" + [cs.outlineStyle, cs.outlineWidth, cs.outlineOffset, cs.outlineColor].join("/"));
				}
			}
			const blkOverflow = getComputedStyle(document.querySelector(".kr.blk")).overflow;
			if (blkOverflow === "hidden" || blkOverflow === "clip") bad.push("blk-clips=" + blkOverflow);
			// Select a row and blur it: selected mark must be flat (no drop shadow blur) and have no focus outline.
			const row = document.querySelector('.w-row[data-needs="true"]');
			row.click();
			document.activeElement?.blur?.();
			const rs = getComputedStyle(row);
			if (rs.outlineStyle !== "none" && rs.outlineWidth !== "0px") bad.push("selected-has-outline=" + rs.outlineStyle + "/" + rs.outlineWidth);
			if (/\b\d+px\s+\d+px\s+[1-9]\d*px/.test(rs.boxShadow)) bad.push("selected-has-blur-shadow=" + rs.boxShadow);
			return bad.join("; ");
		`); got != "" {
			t.Errorf("%s theme focus ring / selected row: %s", theme, got)
		}
	}

	// At 390px, segment labels still stand directly over the six stage columns.
	setViewport(t, browser, 390, 844, true)
	browser.Wait(t, `getComputedStyle(document.querySelector(".work-rail")).display === "flex"`)
	// The compact dots are only 10px apart. Sample the painted link between the first two.
	for _, theme := range []string{"light", "dark"} {
		point := browser.Eval(t, fmt.Sprintf(`(() => {
			document.documentElement.dataset.theme = %q;
			const track = document.querySelector('.w-row[data-state="confirmed"] .w-track');
			track.scrollIntoView({block: "center", behavior: "instant"});
			const a = track.children[0].getBoundingClientRect();
			const b = track.children[1].getBoundingClientRect();
			return [Math.floor((a.right + b.left) / 2), Math.floor((a.top + a.bottom) / 2)];
		})()`, theme)).([]any)
		shot, err := png.Decode(bytes.NewReader(browser.Screenshot(t)))
		if err != nil {
			t.Fatal(err)
		}
		x, y := int(point[0].(float64)), int(point[1].(float64))
		red, green, _, _ := shot.At(x, y).RGBA()
		if green <= red+32*257 {
			t.Errorf("390px %s: missing green link between the first two confirmed stages at (%d, %d)", theme, x, y)
		}
	}
	if got := js(`
		const obj = document.querySelector('.work-tree [data-key="o:o1"]');
		const heads = [...obj.querySelectorAll(".o-stages .w-head")];
		const row = obj.querySelector('.w-row[data-landed="false"]');
		const cells = [...row.querySelectorAll(".w-track .cell")];
		const center = (el) => { const r = el.getBoundingClientRect(); return r.left + r.width / 2; };
		const bad = [];
		cells.forEach((cell, i) => {
			const d = Math.abs(center(heads[i]) - center(cell));
			if (d > 1) bad.push("col[" + i + "]=" + d.toFixed(2) + "px");
		});
		return bad.join("; ");
	`); got != "" {
		t.Errorf("390px stage header alignment: %s", got)
	}
}

// TestWorkCalmVisualSystem pins the single calm visual system on Work:
//  1. Exact type scale (18 / 13.5 / 13 / 20px mono tabular) and radii (10 / 8 / 6px).
//  2. Containment once, at the Key Result (Objective sits on ground, KR is the one bordered surface).
//  3. Green only for running (finished work goes quiet), one cobalt accent, nothing moves for ever.
//  4. One glow only on running dots and the rail mark; translucent blurred topbar only; data areas solid.
//  5. Under prefers-reduced-transparency: reduce, the topbar turns solid without blur and the glow disappears.
//  6. Objective rail accent mark tracks the objective in view as the page scrolls, and collapses to a strip on phone.
func TestWorkCalmVisualSystem(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Work view legibility and keyboard access", krs: []wKR{
			{title: "Achieved key result", items: landed(18), cancelled: 2, closed: true},
			{title: "Active key result with every state", items: []wItem{
				{state: domain.DossierConfirmed, title: "Landed item"},
				{state: domain.DossierDelivered, needs: true, title: "Waiting on owner decision"},
				{state: domain.DossierRunning, verify: domain.PipelineFailed, title: "Failed verification check"},
				{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Running verification with marks"},
			}},
		}},
		{title: "Second objective for rail navigation", krs: []wKR{
			{title: "Queued work", items: landed(26)},
		}},
	})
	view.Status = []domain.StatusLine{
		{Group: "running", Handle: "O1.KR2.W4", Title: "Running verification with marks", Why: "running", Stage: domain.StageVerify, DossierID: view.Lanes[0].KeyResults[1].Rows[3].DossierID},
		{Group: "needs_you", Handle: "O1.KR2.W2", Title: "Waiting on owner decision", Why: "needs", Stage: domain.StageConfirm, DossierID: view.Lanes[0].KeyResults[1].Rows[1].DossierID},
	}

	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".o-block").length === 2 && document.querySelectorAll(".map-item").length === 2 && document.querySelectorAll(".w-row").length === 48 && Boolean(document.querySelector('.cell[data-status="running"] .glyph')) && !document.querySelector(".rail-mark").hidden`)
	browser.AssertClean(t)

	for _, theme := range []string{"light", "dark"} {
		browser.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
		if got := js(`
			const bad = [];
			const cs = (sel) => getComputedStyle(document.querySelector(sel));
			// Type scale and equal-width mono figure.
			if (cs(".o-title").fontSize !== "18px") bad.push("o-title=" + cs(".o-title").fontSize);
			if (cs(".kr-title").fontSize !== "13.5px") bad.push("kr-title=" + cs(".kr-title").fontSize);
			if (cs(".w-title").fontSize !== "13px") bad.push("w-title=" + cs(".w-title").fontSize);
			if (cs(".o-num").fontSize !== "20px") bad.push("o-num=" + cs(".o-num").fontSize);
			if (!cs(".o-num").fontVariantNumeric.includes("tabular-nums")) bad.push("o-num-tabular=" + cs(".o-num").fontVariantNumeric);
			// Concentric radii: 14px block, 9px control, 6px tag.
			if (cs(".kr.blk").borderTopLeftRadius !== "14px") bad.push("r-block=" + cs(".kr.blk").borderTopLeftRadius);
			if (cs(".rail-entry").borderTopLeftRadius !== "9px") bad.push("r-ctl=" + cs(".rail-entry").borderTopLeftRadius);
			if (cs(".o-pill").borderTopLeftRadius !== "6px") bad.push("r-tag=" + cs(".o-pill").borderTopLeftRadius);
			// Containment once: Objective sits on ground; KR is a nested panel with light top edge, faint ring and ambient shadow instead of a border outline.
			if (cs(".o-block").borderTopWidth !== "0px") bad.push("o-block-border=" + cs(".o-block").borderTopWidth);
			if (cs(".o-block").backgroundColor !== "rgba(0, 0, 0, 0)") bad.push("o-block-bg=" + cs(".o-block").backgroundColor);
			if (cs(".kr.blk").borderTopWidth !== "0px") bad.push("kr-border=" + cs(".kr.blk").borderTopWidth);
			if (cs(".kr.blk").boxShadow === "none") bad.push("kr-no-shadow");
			// Running is bright green with glow; landed/passed are quiet green (--done), distinct from running and never grey.
			const runBg = cs('.cell[data-status="running"] .glyph').backgroundImage;
			const landedBg = cs('.w-row[data-landed="true"] .glyph').backgroundImage;
			if (!runBg.includes("radial-gradient")) bad.push("running-no-gradient=" + runBg);
			if (!landedBg.includes("radial-gradient") || landedBg === runBg) bad.push("landed-gradient=" + landedBg);
			if (cs('.w-row[data-landed="true"] .glyph').boxShadow !== "none") bad.push("landed-glows");
			// Non-live states stay still; summary/legend dots never animate.
			for (const sel of ['.w-row[data-landed="true"] .glyph', '.map-legend .rail-glyph', '.map-summary .map-count[data-state="running"] .rail-glyph']) {
				if (cs(sel).animationName !== "none") bad.push("infinite-anim:" + sel + "=" + cs(sel).animationName);
			}
			// Glow on running dots + rail mark; glass only on topbar; solid data areas.
			for (const sel of ['.cell[data-status="running"] .glyph', '.map-count[data-state="running"] .rail-glyph', '.rail-mark']) {
				if (cs(sel).boxShadow === "none") bad.push("missing-glow:" + sel);
			}
			if (cs('.map-count[data-state="person"] .rail-glyph').boxShadow !== "none") bad.push("non-running-dot-glows");
			if (!cs(".topbar").backdropFilter.includes("blur")) bad.push("topbar-no-blur=" + cs(".topbar").backdropFilter);
			for (const sel of [".o-head", ".kr.blk", ".kr-band", ".blk-rows"]) {
				const s = cs(sel);
				if (s.backdropFilter !== "none") bad.push("data-blur:" + sel);
				if (s.backgroundColor.startsWith("rgba(") && !s.backgroundColor.endsWith(", 1)")) bad.push("data-translucent:" + sel + "=" + s.backgroundColor);
			}
			return bad.join("; ");
		`); got != "" {
			t.Errorf("%s theme calm system: %s", theme, got)
		}
	}

	// Rail accent mark moves with the objective in view when scrolling.
	markTop1 := js(`return document.querySelector(".rail-mark").style.transform`)
	browser.Eval(t, `document.querySelector('.o-block[data-key="o:o2"]').scrollIntoView({ behavior: "instant" })`)
	browser.Wait(t, `document.querySelector('.rail-entry[data-target="o:o2"]')?.getAttribute("aria-current") === "location"`)
	markTop2 := js(`return document.querySelector(".rail-mark").style.transform`)
	if markTop1 == markTop2 {
		t.Errorf("rail mark did not move on scroll: before=%q after=%q", markTop1, markTop2)
	}

	// Without transparency: topbar becomes solid with no blur, and the glow is gone.
	browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-transparency", "value": "reduce"}},
	}, nil)
	if got := js(`
		const bad = [];
		const cs = (sel) => getComputedStyle(document.querySelector(sel));
		if (cs(".topbar").backdropFilter !== "none") bad.push("topbar-still-blurred=" + cs(".topbar").backdropFilter);
		if (cs(".topbar").backgroundColor.startsWith("rgba(")) bad.push("topbar-still-translucent=" + cs(".topbar").backgroundColor);
		for (const sel of ['.cell[data-status="running"] .glyph', '.map-count[data-state="running"] .rail-glyph', '.rail-mark']) {
			if (cs(sel).boxShadow !== "none") bad.push("glow-remained:" + sel + "=" + cs(sel).boxShadow);
		}
		return bad.join("; ");
	`); got != "" {
		t.Errorf("prefers-reduced-transparency: %s", got)
	}
	browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{}}, nil)

	// Phone: left column becomes a closed plan line above the horizontal chip bar.
	setViewport(t, browser, 390, 844, true)
	browser.Wait(t, `getComputedStyle(document.querySelector(".rail-list")).flexDirection === "row"`)
	if got := js(`return [getComputedStyle(document.querySelector(".rail-mark")).display, getComputedStyle(document.querySelector(".rail-list")).flexDirection, document.querySelector(".plan-box-details").open].join()`); got != "none,row,false" {
		t.Errorf("phone rail = %s, want none,row,false", got)
	}
}

func TestWorkRailAndStatusTones(t *testing.T) {
	t.Parallel()
	objects := []wObj{
		{title: "Queued", krs: []wKR{{title: "Waiting", items: append(landed(1), wItem{state: domain.DossierOpen})}}},
		{title: "Running", krs: []wKR{{title: "Active", items: []wItem{{state: domain.DossierRunning}}}}},
	}
	for len(objects) < 14 {
		objects = append(objects, wObj{title: "Finished", krs: []wKR{{title: "Done", items: landed(1)}}})
	}
	objects = append(objects, wObj{title: "Long", krs: []wKR{{title: "Main", items: landed(25)}}},
		wObj{title: "Short", krs: []wKR{{title: "Tail", items: landed(2)}}})
	view := workBoard(objects)
	view.People = []domain.PersonStatus{{Member: "alice", OnCriticalPath: true}}
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 42 && document.querySelector(".rail-entry[aria-current]")`)

	for _, theme := range []string{"light", "dark"} {
		browser.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
		if got := browser.EvalString(t, `(() => {
			const bg = n => getComputedStyle(n).backgroundColor;
			const green = bg(document.querySelector('.cell[data-status="running"] .glyph'));
			const queued = document.querySelectorAll('[data-target="o:o1"] :is(.rail-glyph,.meter-fill), [data-key="o:o1"] :is(.blk-rail,.kr-bar-fill,.meter-fill)');
			const active = document.querySelectorAll('[data-target="o:o2"] .rail-glyph');
			return [...queued].filter(n => bg(n) === green).map(n => n.className)
				.concat([...active].filter(n => bg(n) !== green).map(n => "missing " + n.className)).join();
		})()`); got != "" {
			t.Errorf("%s running colours: %s", theme, got)
		}
	}
	for _, selector := range []string{".rail-entry", ".o-meter-row .meter-seg"} {
		if got := browser.EvalString(t, fmt.Sprintf(`(() => {
			const button = document.querySelector(%q);
			button.click();
			const target = document.querySelector(button.matches(".rail-entry") ? ".o-block" : ".kr-band");
			const tint = getComputedStyle(target, "::before").backgroundColor;
			target.style.backgroundColor = "var(--hold-bg)";
			const amber = getComputedStyle(target).backgroundColor;
			target.style.removeProperty("background-color");
			return tint === amber ? "amber" : "ok";
		})()`, selector)); got != "ok" {
			t.Errorf("%s navigation highlight: %s", selector, got)
		}
	}
	browser.Wait(t, `!document.querySelector(".m-new")`)
	browser.Eval(t, `window.scrollTo(0, document.documentElement.scrollHeight)`)
	browser.Wait(t, `document.querySelector(".rail-entry[aria-current]").dataset.target !== "o:o1" &&
		!document.querySelector(".rail-mark").getAnimations().length`)
	if got := browser.EvalString(t, `String(document.querySelector('[data-key="o:o15"] .o-head').getBoundingClientRect().top)`); got != "48" {
		t.Errorf("expected the long objective under the top bar, got top %s", got)
	}
	if got := browser.EvalString(t, `document.querySelector(".rail-entry[aria-current]").dataset.target`); got != "o:o15" {
		t.Errorf("at bottom, sticky objective is o:o15 but rail marks %s", got)
	}
	if got := browser.EvalString(t, `(() => {
		const rail = document.querySelector(".work-rail").getBoundingClientRect();
		const mark = document.querySelector(".rail-mark").getBoundingClientRect();
		return String(mark.top >= rail.top && mark.bottom <= rail.bottom);
	})()`); got != "true" {
		t.Error("active mark is outside the visible rail")
	}
	browser.Eval(t, `document.querySelector('[data-view-mode="people"]').click()`)
	browser.Wait(t, `!document.querySelector(".work-people").hidden`)
	if got := browser.EvalString(t, `(() => {
		const tag = getComputedStyle(document.querySelector(".people-critical"));
		const button = getComputedStyle(document.querySelector(".work-expand"));
		return String(tag.color === button.color || tag.borderColor === button.borderColor || tag.backgroundColor === button.backgroundColor);
	})()`); got != "false" {
		t.Error("critical path label uses the interaction accent")
	}
}

func TestWorkPhoneRailFollowsReader(t *testing.T) {
	t.Parallel()

	t.Run("follows-current-goal-and-yields-to-hold", func(t *testing.T) {
		var objs []wObj
		for i := range 13 {
			items := landed(4)
			if i == 12 {
				items = landed(30)
			}
			objs = append(objs, wObj{title: fmt.Sprintf("Release %d", i+1), krs: []wKR{{title: "Ready", items: items}}})
		}
		h := newWorkShell(t, workBoard(objs))
		page, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, page, 390, 844, true)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelectorAll(".rail-entry").length === 13 && !document.querySelector(".kr-rows-tail .skeleton") && document.querySelector('.rail-entry[data-target="o:o1"]')?.getAttribute("aria-current") === "location"`)

		// Verify O13 starts off-screen to the right of the horizontal rail.
		if got := page.EvalString(t, `(() => {
			const box = document.querySelector(".rail-list").getBoundingClientRect();
			const last = document.querySelector('.rail-entry[data-target="o:o13"]').getBoundingClientRect();
			return String(last.right > box.right + 100);
		})()`); got != "true" {
			t.Fatalf("expected O13 chip to start off-screen right, got %s", got)
		}

		// Record scrollTo calls on .rail-list so we can verify smooth vs instant behavior.
		page.Eval(t, `(() => {
			const list = document.querySelector(".rail-list");
			window.__railScrolls = [];
			const orig = list.scrollTo.bind(list);
			list.scrollTo = (opts) => {
				window.__railScrolls.push(opts && typeof opts === "object" ? opts.behavior || "" : "");
				return orig(opts);
			};
		})()`)

		// Jump to O13: the rail scrolls sideways smoothly to bring O13 into view, never scrolling the page sideways.
		page.Eval(t, `document.querySelector('.o-block[data-key="o:o13"]').scrollIntoView({ behavior: "instant", block: "start" })`)
		page.Wait(t, `(() => {
			const cur = document.querySelector('.rail-entry[data-target="o:o13"]');
			if (cur?.getAttribute("aria-current") !== "location") return false;
			const box = document.querySelector(".rail-list").getBoundingClientRect();
			const r = cur.getBoundingClientRect();
			return r.left >= box.left - 1 && r.right <= box.right + 1;
		})()`)
		if got := page.EvalString(t, `JSON.stringify([window.scrollX, window.__railScrolls])`); !strings.HasPrefix(got, `[0,[`) || !strings.Contains(got, `"smooth"`) {
			t.Errorf("narrow rail scroll to O13 = %s, want scrollX=0 and smooth behavior", got)
		}

		waitRailRest := func() {
			t.Helper()
			page.Eval(t, `(() => {
				const list = document.querySelector(".rail-list");
				window.__railRest = false;
				let last = list.scrollLeft, stable = 0;
				const tick = () => {
					const now = list.scrollLeft;
					stable = now === last ? stable + 1 : 0;
					last = now;
					if (stable >= 4) { window.__railRest = true; return; }
					requestAnimationFrame(tick);
				};
				requestAnimationFrame(tick);
			})()`)
			page.Wait(t, `window.__railRest === true`)
		}

		// While a pointer or finger is held on the bar (even after pointercancel during a touch drag),
		// changing the current goal updates aria-current without scrolling the bar.
		waitRailRest()
		page.Eval(t, `(() => {
			const list = document.querySelector(".rail-list");
			window.__railScrolls = [];
			window.__heldLeft = list.scrollLeft;
			list.dispatchEvent(new PointerEvent("pointerdown", { bubbles: true, pointerType: "mouse" }));
			document.querySelector('.o-block[data-key="o:o1"]').scrollIntoView({ behavior: "instant", block: "start" });
		})()`)
		page.Wait(t, `document.querySelector('.rail-entry[data-target="o:o1"]')?.getAttribute("aria-current") === "location"`)
		if got := page.EvalString(t, `JSON.stringify([Math.round(document.querySelector(".rail-list").scrollLeft - window.__heldLeft), window.__railScrolls.length])`); got != `[0,0]` {
			t.Errorf("rail moved while pointer held: [delta, calls] = %s, want [0,0]", got)
		}
		page.Eval(t, `window.dispatchEvent(new PointerEvent("pointerup", { bubbles: true, pointerType: "mouse" }))`)
		waitRailRest()
		page.Eval(t, `(() => {
			const list = document.querySelector(".rail-list");
			window.__railScrolls = [];
			window.__heldLeft = list.scrollLeft;
			list.dispatchEvent(new Event("touchstart", { bubbles: true }));
			window.dispatchEvent(new PointerEvent("pointercancel", { bubbles: true, pointerType: "touch" }));
			document.querySelector('.o-block[data-key="o:o13"]').scrollIntoView({ behavior: "instant", block: "start" });
		})()`)
		page.Wait(t, `document.querySelector('.rail-entry[data-target="o:o13"]')?.getAttribute("aria-current") === "location"`)
		if got := page.EvalString(t, `JSON.stringify([Math.round(document.querySelector(".rail-list").scrollLeft - window.__heldLeft), window.__railScrolls.length])`); got != `[0,0]` {
			t.Errorf("rail moved while touch held after pointercancel: [delta, calls] = %s, want [0,0]", got)
		}
		page.Eval(t, `window.dispatchEvent(new Event("touchend", { bubbles: true }))`)

		// Under reduced motion, jumping to another off-screen goal moves the bar at once.
		page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
			"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
		}, nil)
		page.Eval(t, `(() => {
			const list = document.querySelector(".rail-list");
			list.scrollTo({ left: list.scrollWidth, behavior: "instant" });
			window.__railScrolls = [];
			document.querySelector('.o-block[data-key="o:o13"]').scrollIntoView({ behavior: "instant", block: "start" });
		})()`)
		page.Wait(t, `document.querySelector('.rail-entry[data-target="o:o13"]')?.getAttribute("aria-current") === "location"`)
		page.Eval(t, `(() => {
			window.__railScrolls = [];
			document.querySelector('.o-block[data-key="o:o1"]').scrollIntoView({ behavior: "instant", block: "start" });
		})()`)
		page.Wait(t, `(() => {
			const cur = document.querySelector('.rail-entry[data-target="o:o1"]');
			if (cur?.getAttribute("aria-current") !== "location") return false;
			const box = document.querySelector(".rail-list").getBoundingClientRect();
			const r = cur.getBoundingClientRect();
			return r.left >= box.left - 1 && r.right <= box.right + 1;
		})()`)
		if got := page.EvalString(t, `JSON.stringify([window.scrollX, window.__railScrolls])`); !strings.HasPrefix(got, `[0,[`) || !strings.Contains(got, `"instant"`) {
			t.Errorf("reduced-motion rail scroll to O1 = %s, want scrollX=0 and instant behavior", got)
		}
		page.AssertClean(t)
	})

	t.Run("fade-updates-when-count-widens", func(t *testing.T) {
		mk := func(achieved, krs int) domain.BoardView {
			var objs []wObj
			for i := range 4 {
				objs = append(objs, wObj{title: fmt.Sprintf("Goal %d", i+1), krs: []wKR{{title: "KR", items: landed(1)}}})
			}
			v := workBoard(objs)
			for i := range v.Lanes {
				v.Lanes[i].Outcome.Achieved = achieved
				v.Lanes[i].Outcome.KRs = krs
			}
			return v
		}
		h := newWorkShell(t, mk(0, 1))
		page, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, page, 390, 844, true)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelectorAll(".rail-entry").length === 4 && document.querySelector(".rail-list").scrollWidth <= document.querySelector(".rail-list").clientWidth + 2`)
		if got := page.EvalString(t, `document.querySelector(".rail-list").dataset.fade || ""`); got != "" {
			t.Fatalf("initial non-overflowing rail fade = %q, want empty", got)
		}

		// Widen counts on the same 4 goals so the bar overflows and needs a right fade.
		h.serve(mk(1200, 2400))
		h.push()
		page.Wait(t, `document.querySelector(".rail-entry .rail-num")?.textContent === "1200/2400"`)
		page.Wait(t, `document.querySelector(".rail-list").scrollWidth > document.querySelector(".rail-list").clientWidth + 2`)
		page.Wait(t, `document.querySelector(".rail-list").dataset.fade === "right"`)
		page.AssertClean(t)
	})

	t.Run("first-goal-leaves-marks-next", func(t *testing.T) {
		var objs []wObj
		for i := range 4 {
			objs = append(objs, wObj{title: fmt.Sprintf("Goal %d", i+1), krs: []wKR{{title: "KR", items: landed(2)}}})
		}
		before := workBoard(objs)
		after := before
		after.Lanes = append([]domain.BoardLane(nil), before.Lanes[1:]...)

		h := newWorkShell(t, before)
		page, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, page, 390, 844, true)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelector('.rail-entry[data-target="o:o1"]')?.getAttribute("aria-current") === "location"`)

		h.serve(after)
		h.push()
		page.Wait(t, `document.querySelectorAll(".rail-entry").length === 3`)
		page.Wait(t, `document.querySelector('.rail-entry[data-target="o:o2"]')?.getAttribute("aria-current") === "location"`)
		page.AssertClean(t)
	})
}
