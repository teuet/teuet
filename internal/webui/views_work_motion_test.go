package webui_test

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestWorkMotionKeyframesOnlyUseCompositedProperties verifies that Work's CSS keyframes animate only
// transform and opacity, plus stroke-dashoffset once for the dial entrance.
func TestWorkMotionKeyframesOnlyUseCompositedProperties(t *testing.T) {
	allowed := map[string]bool{
		"transform": true,
		"opacity":   true,
	}
	kfRe := regexp.MustCompile(`@keyframes\s+([a-z0-9-]+)\s*\{([^@]*?)\}\s*\}`)
	propRe := regexp.MustCompile(`([a-z-]+)\s*:`)
	for _, file := range []string{"css/goal-map.css", "css/tree.css"} {
		raw, err := fs.ReadFile(webui.StaticFS(), file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range kfRe.FindAllStringSubmatch(string(raw), -1) {
			name, body := m[1], m[2]
			for _, pm := range propRe.FindAllStringSubmatch(body, -1) {
				prop := pm[1]
				if allowed[prop] || (name == "map-arc-in" && prop == "stroke-dashoffset") {
					continue
				}
				t.Errorf("%s @keyframes %s animates disallowed property %q", file, name, prop)
			}
		}
	}
}

// TestWorkLastingAnimationsOnlyUseTransformAndOpacity loads Work in a real browser, inspects
// every infinite animation at the top (map + arrows) and scrolled to running rows, and fails if
// any lasting animation animates a property other than transform or opacity.
func TestWorkLastingAnimationsOnlyUseTransformAndOpacity(t *testing.T) {
	h := newWorkShell(t, realSizeLiveBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && document.querySelectorAll(".map-arrow").length === 2 && !document.querySelector(".kr-rows-tail .skeleton")`)
	page.Wait(t, `document.querySelectorAll('.map-block[data-live="true"][data-motion-live="on"]').length > 0`)

	const checkJS = `(() => {
		const meta = new Set(["offset", "computedOffset", "easing", "composite"]);
		const allowed = new Set(["transform", "opacity"]);
		const bad = [];
		let count = 0;
		for (const anim of document.getAnimations()) {
			const timing = anim.effect?.getTiming?.();
			if (timing?.iterations !== Infinity) continue;
			count++;
			const frames = anim.effect.getKeyframes?.() || [];
			const props = new Set();
			for (const f of frames) {
				for (const k of Object.keys(f)) {
					if (!meta.has(k)) props.add(k);
				}
			}
			for (const p of props) {
				if (!allowed.has(p)) {
					const target = anim.effect.target;
					const who = (target?.className || target?.tagName || "unknown") + (anim.effect.pseudoElement || "");
					bad.push((anim.animationName || "unnamed") + "@" + who + ":" + p);
				}
			}
		}
		if (count === 0) bad.push("no-lasting-animations");
		return bad.join("; ");
	})()`

	if got := page.EvalString(t, checkJS); got != "" {
		t.Errorf("top-of-page lasting animations: %s", got)
	}

	page.Eval(t, `document.querySelector('.w-row[data-hl="running"]').scrollIntoView({ behavior: "instant", block: "center" })`)
	page.Wait(t, `document.querySelector('.w-row[data-hl="running"] .w-track[data-motion-live="on"]') !== null`)
	if got := page.EvalString(t, checkJS); got != "" {
		t.Errorf("running-row lasting animations: %s", got)
	}
	page.AssertClean(t)
}

// realSizeLiveBoard builds a 13-objective, 100-KR board with one 665-item KR and 12 running items
// plus waiting-for-person, blocked, queued, and landed items and active dependency holds.
func realSizeLiveBoard() domain.BoardView {
	var goals []wObj
	for i := range 13 {
		o := wObj{title: fmt.Sprintf("Release %d", i+1)}
		for j := range 8 {
			if i == 12 && j >= 4 {
				break
			}
			o.krs = append(o.krs, wKR{title: "Ready for release", items: landed(4), closed: true})
		}
		goals = append(goals, o)
	}
	goals[0].title = "Reliable builds"
	goals[0].krs[0] = wKR{title: "Builds run in parallel", items: append(landed(659),
		wItem{state: domain.DossierRunning, ago: time.Minute, title: "Build package"},
		wItem{state: domain.DossierRunning, ago: 2 * time.Minute, title: "Check release"},
		wItem{state: domain.DossierRunning, ago: 3 * time.Minute, title: "Verify signatures"},
		wItem{state: domain.DossierRunning, ago: 4 * time.Minute, title: "Run integration"},
		wItem{state: domain.DossierDelivered, needs: true, title: "Approve release"},
		wItem{state: domain.DossierOpen, wait: domain.WaitDeps, title: "Publish package"})}
	goals[0].krs[1] = wKR{title: "Sign the release", items: []wItem{
		{state: domain.DossierRunning, ago: 5 * time.Minute, title: "Prepare key"},
		{state: domain.DossierRunning, ago: 6 * time.Minute, title: "Audit manifest"},
		{state: domain.DossierDelivered, needs: true, title: "Sign package"},
		{state: domain.DossierOpen, title: "Archive signature"},
	}}
	goals[1].title = "Fast verification"
	goals[1].krs[0] = wKR{title: "Check the release notes", items: append(landed(3),
		wItem{state: domain.DossierRunning, ago: 7 * time.Minute, title: "Lint notes"},
		wItem{state: domain.DossierRunning, ago: 8 * time.Minute, title: "Verify links"},
		wItem{state: domain.DossierRunning, ago: 9 * time.Minute, title: "Check links"})}
	goals[1].krs[1] = wKR{title: "Distribute the build", items: []wItem{
		{state: domain.DossierRunning, ago: 10 * time.Minute, title: "Stage bundle"},
		{state: domain.DossierRunning, ago: 11 * time.Minute, title: "Warm cache"},
		{state: domain.DossierRunning, ago: 12 * time.Minute, title: "Check mirrors"},
		{state: domain.DossierOpen, wait: domain.WaitDeps, title: "Publish mirrors"},
	}}
	goals[2].title = "Clean install"
	goals[2].krs[0] = wKR{title: "Check the installer", items: append(landed(4), wItem{state: domain.DossierOpen, title: "Test upgrade"})}

	view := markFirst(workBoard(goals))
	o := &view.Lanes[0].Objective
	o.Expected = &domain.Expected{}
	o.Plan = &domain.GoalPlan{
		TimeShare:  domain.Reading[float64]{Value: new(0.75)},
		Reached:    domain.Reading[float64]{Value: new(6.0)},
		Target:     domain.Reading[float64]{Value: new(8.0)},
		Expected:   domain.Reading[float64]{Value: new(7.0)},
		Difference: new(-1.0), Behind: new(true),
	}
	view.Plan, view.ExpectedObjectives, view.FurthestBehind = *o.Plan, 1, o.ID
	for i := 1; i < len(view.Lanes); i++ {
		goal := &view.Lanes[i].Objective
		goal.Plan = &domain.GoalPlan{TimeShare: o.Plan.TimeShare,
			Reached: domain.Reading[float64]{Value: new(float64(view.Lanes[i].Outcome.Achieved))}, Target: o.Plan.Target}
		if i > 2 {
			view.Counts.Landed -= view.Lanes[i].Counts.Landed
			goal.Closed = true
			goal.Plan = nil
			view.Lanes[i].Status = domain.ObjectiveArchived
		}
	}
	a := &view.Lanes[0].KeyResults[0]
	k := &a.Progress.KeyResult
	k.Expected = o.Expected
	k.Plan = &domain.GoalPlan{Reached: domain.Reading[float64]{Value: new(659.0)}, Target: domain.Reading[float64]{Value: new(665.0)},
		Expected: domain.Reading[float64]{Value: new(664.0)}, Difference: new(-5.0), Behind: new(true)}
	b := &view.Lanes[0].KeyResults[1]
	item := func(kr *domain.BoardKR, index int) domain.BoardItem {
		return domain.BoardItem{KRID: kr.Progress.KeyResult.ID, DossierID: kr.Rows[index].DossierID}
	}
	view.Holds = []domain.BoardHold{{From: item(b, 2), To: []domain.BoardItem{item(a, 664), item(&view.Lanes[1].KeyResults[1], 3)}, Count: 2}}
	fillOverview(&view)
	return view
}

func TestWorkLiveMotionBudgetReducedMotionAndRestPerf(t *testing.T) {
	h := newWorkShell(t, realSizeLiveBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1440, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && document.querySelectorAll(".map-arrow").length === 2 && !document.querySelector(".kr-rows-tail .skeleton") && !document.querySelector("[data-counting]")`)
	page.Wait(t, `document.querySelectorAll('.map-block[data-live="true"][data-motion-live="on"]').length > 0`)
	// Wait for one-shot entrance animations to finish so we inspect lasting motion cleanly.
	page.Wait(t, `document.getAnimations().every((a) => a.playState !== "running" || a.effect?.getTiming?.().iterations === Infinity)`)

	// 1. Verify lasting motion rules, 40-animation cap, non-live stillness, and hidden-page pause.
	if got := page.EvalString(t, `(() => {
		const bad = [];
		const runningAnims = document.getAnimations().filter((a) => a.playState === "running");
		if (runningAnims.length === 0) bad.push("no-running-anims");
		if (runningAnims.length > 40) bad.push("over-cap:" + runningAnims.length + "(" + runningAnims.map((a) => a.animationName).join(",") + ")");

		// Live map blocks animate via ::before and .map-sweep::after.
		const liveBlock = document.querySelector('.map-block[data-live="true"][data-motion-live="on"]');
		if (!liveBlock) bad.push("no-live-block");
		else {
			if (getComputedStyle(liveBlock, "::before").animationName === "none") bad.push("live-block-no-breathe");
			const sweep = liveBlock.querySelector(".map-sweep");
			if (!sweep || getComputedStyle(sweep, "::after").animationName === "none") bad.push("live-block-no-sweep");
		}
		// Dependency arrows animate dash and spark.
		const arrow = document.querySelector('.map-arrow[data-motion-live="on"]');
		if (!arrow) bad.push("no-live-arrow");
		else {
			if (getComputedStyle(arrow.querySelector(".map-arrow-dash")).animationName === "none") bad.push("arrow-no-march");
			if (getComputedStyle(arrow.querySelector(".map-arrow-spark")).animationName === "none") bad.push("arrow-no-spark");
		}
		// Non-live blocks, non-running cells, landed/waiting/queued items, legend and summary stay still.
		for (const sel of [
			'.map-block[data-live="false"]',
			'.map-cells i[data-state="landed"]',
			'.map-cells i[data-state="person"]',
			'.map-cells i[data-state="blocked"]',
			'.map-cells i[data-state="queued"]',
			'.map-legend .rail-glyph',
			'.map-summary .map-count[data-state="running"] .rail-glyph',
			'.w-row[data-landed="true"] .w-track',
		]) {
			const el = document.querySelector(sel);
			if (!el) continue;
			if (el.dataset.motionLive === "on") bad.push("non-live-marked:" + sel);
			for (const pseudo of [null, "::before", "::after"]) {
				const cs = pseudo ? getComputedStyle(el, pseudo) : getComputedStyle(el);
				if (cs.animationIterationCount === "infinite" && cs.animationName !== "none") {
					bad.push("non-live-moves:" + sel + (pseudo || ""));
				}
			}
		}
		for (const el of document.querySelectorAll(".map-count .rail-glyph")) {
			if (getComputedStyle(el, "::before").animationName !== "none") bad.push("pulsing total");
		}
		for (const el of [liveBlock, document.querySelector(".plan-box")]) {
			if (getComputedStyle(el).transitionProperty.includes("box-shadow")) bad.push("shadow transition: " + el.className);
		}
		// A tab switch must pause the same animation, preserving its phase.
		const sweep = liveBlock.querySelector(".map-sweep").getAnimations({subtree: true})[0];
		const visibility = state => {
			Object.defineProperty(document, "visibilityState", { configurable: true, value: state });
			document.dispatchEvent(new Event("visibilitychange"));
		};
		visibility("hidden");
		if (liveBlock && getComputedStyle(liveBlock, "::before").animationPlayState !== "paused") {
			bad.push("hidden-not-paused");
		}
		visibility("visible");
		delete document.visibilityState;
		if (!liveBlock.querySelector(".map-sweep").getAnimations({subtree: true}).includes(sweep)) bad.push("sweep restarted");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("live motion check failed: %s", got)
	}

	// 2. Scroll to running rows and confirm running row rail + dot animate while landed rows stay still.
	page.Eval(t, `document.querySelector('.w-row[data-hl="running"]').scrollIntoView({ behavior: "instant", block: "center" })`)
	page.Wait(t, `document.querySelector('.w-row[data-hl="running"] .w-track[data-motion-live="on"]') !== null`)
	if got := page.EvalString(t, `(() => {
		const bad = [];
		const runningAnims = document.getAnimations().filter((a) => a.playState === "running");
		if (runningAnims.length > 40) bad.push("scrolled-over-cap:" + runningAnims.length);
		const track = document.querySelector('.w-row[data-hl="running"] .w-track[data-motion-live="on"]');
		const light = track?.nextElementSibling;
		if (!track || !light?.classList.contains("w-track-light") || getComputedStyle(light, "::after").animationName === "none") bad.push("running-rail-still");
		const dot = document.querySelector('.w-row[data-hl="running"] .cell[data-status="running"] .glyph[data-motion-live="on"]');
		if (!dot || getComputedStyle(dot, "::after").animationName === "none") bad.push("running-dot-still");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("scrolled running row motion check failed: %s", got)
	}

	// 3. Measure main-thread rest cost and long tasks (>50ms) over 2 seconds at rest on the 12-running-item board (TEUET_PERF=1).
	page.Eval(t, `window.scrollTo(0, 0)`)
	page.Wait(t, `document.querySelectorAll('.map-block[data-live="true"][data-motion-live="on"]').length > 0`)
	if os.Getenv("TEUET_PERF") == "1" {
		// Let scroll + arrow redraw + IntersectionObserver settle so we measure steady state at rest.
		page.Eval(t, `new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(r, 250))))`)
		page.Call(t, "Performance.enable", nil, nil)
		page.Eval(t, `(() => {
			window.__perfT0 = performance.now();
			window.__longTasks = [];
			window.__po = new PerformanceObserver((list) => {
				for (const e of list.getEntries()) window.__longTasks.push({ t: Math.round(e.startTime - window.__perfT0), d: Math.round(e.duration) });
			});
			window.__po.observe({ type: "longtask", buffered: false });
		})()`)
		readMetrics := func() map[string]float64 {
			var res struct {
				Metrics []struct {
					Name  string  `json:"name"`
					Value float64 `json:"value"`
				} `json:"metrics"`
			}
			page.Call(t, "Performance.getMetrics", nil, &res)
			m := map[string]float64{}
			for _, x := range res.Metrics {
				m[x.Name] = x.Value
			}
			return m
		}
		t0 := time.Now()
		m0 := readMetrics()
		time.Sleep(2 * time.Second)
		m1 := readMetrics()
		elapsed := time.Since(t0).Seconds()
		longTasks := page.EvalString(t, `(() => { window.__po.disconnect(); return JSON.stringify(window.__longTasks); })()`)
		sharePct := (m1["TaskDuration"] - m0["TaskDuration"]) / elapsed * 100
		t.Logf("12-running-item board at rest (%.2fs): main-thread share=%.2f%% (task=%.4fs, script=%.4fs, style=%.4fs, layout=%.4fs), longTasks(>50ms)=%s",
			elapsed, sharePct,
			m1["TaskDuration"]-m0["TaskDuration"],
			m1["ScriptDuration"]-m0["ScriptDuration"],
			m1["RecalcStyleDuration"]-m0["RecalcStyleDuration"],
			m1["LayoutDuration"]-m0["LayoutDuration"],
			longTasks)
		if longTasks != "[]" {
			t.Errorf("unexpected long tasks > 50ms at rest: %s", longTasks)
		}
	}

	// 4. prefers-reduced-motion: reduce stops everything; meters and numbers stand at final values; arrows stay static.
	page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
	}, nil)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && document.querySelectorAll(".map-arrow").length === 2 && !document.querySelector(".kr-rows-tail .skeleton")`)
	if got := page.EvalString(t, `(() => {
		const bad = [];
		const runningAnims = document.getAnimations().filter((a) => a.playState === "running" && a instanceof CSSAnimation);
		if (runningAnims.length !== 0) bad.push("reduced-running:" + runningAnims.length + "(" + runningAnims.map((a) => a.animationName).join(",") + ")");
		const arrow = document.querySelector(".map-arrow");
		if (!arrow) bad.push("reduced-no-arrow");
		else {
			if (getComputedStyle(arrow.querySelector(".map-arrow-dash")).animationName !== "none") bad.push("reduced-arrow-moves");
			if (getComputedStyle(arrow.querySelector(".map-arrow-spark")).opacity !== "0") bad.push("reduced-spark-visible");
		}
		const dial = document.querySelector(".map-dial b").textContent;
		if (dial !== "19/24") bad.push("reduced-dial=" + dial);
		document.querySelector(".map-result").click();
		if (document.querySelector(".m-pulse")) bad.push("reduced jump used old ring");
		const mark = document.querySelector(".m-jump-glow");
		if (!mark) bad.push("reduced jump missing still mark");
		else if (getComputedStyle(mark).animationName !== "none") bad.push("reduced jump mark animated");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("reduced motion check failed: %s", got)
	}
	page.Wait(t, `document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
	if os.Getenv("TEUET_PERF") == "1" {
		page.Eval(t, `new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(r, 250))))`)
		readMetrics := func() map[string]float64 {
			var res struct {
				Metrics []struct {
					Name  string  `json:"name"`
					Value float64 `json:"value"`
				} `json:"metrics"`
			}
			page.Call(t, "Performance.getMetrics", nil, &res)
			m := map[string]float64{}
			for _, x := range res.Metrics {
				m[x.Name] = x.Value
			}
			return m
		}
		t0 := time.Now()
		m0 := readMetrics()
		time.Sleep(2 * time.Second)
		m1 := readMetrics()
		elapsed := time.Since(t0).Seconds()
		t.Logf("12-running-item board at rest under reduced-motion (%.2fs): main-thread share=%.2f%% (task=%.4fs, script=%.4fs, style=%.4fs, layout=%.4fs)",
			elapsed, (m1["TaskDuration"]-m0["TaskDuration"])/elapsed*100,
			m1["TaskDuration"]-m0["TaskDuration"],
			m1["ScriptDuration"]-m0["ScriptDuration"],
			m1["RecalcStyleDuration"]-m0["RecalcStyleDuration"],
			m1["LayoutDuration"]-m0["LayoutDuration"])
	}
	page.AssertClean(t)
}

func TestWorkExpandedRowCrossesFirstCutoff(t *testing.T) {
	board := func(state domain.DossierState) domain.BoardView {
		items := make([]wItem, 12)
		for i := range items {
			items[i].state = domain.DossierOpen
		}
		items[8].state = state
		return markFirst(workBoard([]wObj{{title: "Goal", krs: []wKR{
			{title: "First", items: items}, {title: "Next", items: landed(8)},
		}}}))
	}
	h := newWorkShell(t, board(domain.DossierOpen))
	listPages(t, h.srv.URL+"/#/work", func(t *testing.T, page *cdp.Page) {
		width := page.EvalInt(t, "innerWidth")
		setViewport(t, page, width, 600, width == 390)
		page.Wait(t, `document.querySelectorAll(".kr-rows .w-row").length === 16`)
		page.Eval(t, `document.querySelector(".kr-more").click()`)
		page.Wait(t, `document.querySelectorAll(".kr-rows .w-row").length === 20 && !document.querySelector(".kr-rows-extra").getAnimations().length`)
		page.Eval(t, `window.reader = document.querySelectorAll(".kr-rows .w-row")[7];
		reader.focus({preventScroll:true});
		reader.scrollIntoView({block:"start"})`)
		page.Wait(t, `scrollY > 0 && !document.getAnimations().length`)
		page.Eval(t, `scrollBy(0, reader.getBoundingClientRect().top - 136)`)
		page.Wait(t, `Math.abs(reader.getBoundingClientRect().top - 136) <= 1`)
		page.Eval(t, `window.readerTop = reader.getBoundingClientRect().top`)
		h.serve(board(domain.DossierRunning))
		h.push()
		page.Wait(t, `document.querySelector(".kr-rows .w-row").dataset.display === "running" && !document.querySelector("[data-leaving]")`)
		page.Wait(t, `!document.querySelector(".kr-rows").getAnimations({subtree: true}).length`)
		if got := page.EvalString(t, `(() => {
		const rows = [...document.querySelectorAll(".kr-rows .w-row")];
		const copies = rows.filter(row => row.dataset.key === reader.dataset.key);
		return [rows[8] === reader, document.activeElement === reader, copies.length,
			Math.abs(copies[0].getBoundingClientRect().top - readerTop) <= 1].join();
	})()`); got != "true,true,1,true" {
			t.Errorf("same ninth row, focused, one copy, offset 0: got %s", got)
		}
		// With the boundary in view and the reader above it, the returning row can slide.
		page.Eval(t, `reader.blur();
			scrollBy(0, reader.getBoundingClientRect().top - 380);
			window.__crossing = false;
			const animate = Element.prototype.animate;
			Element.prototype.animate = function(frames, options) {
				if (this === reader && frames[0].transform?.startsWith("translate(")) window.__crossing = true;
				return animate.call(this, frames, options);
			}`)
		page.Wait(t, `Math.abs(reader.getBoundingClientRect().top - 380) <= 1`)
		h.serve(board(domain.DossierOpen))
		h.push()
		page.Wait(t, `reader.parentElement.classList.contains("kr-rows-first")`)
		if page.Eval(t, `window.__crossing`) != true {
			t.Error("the row crossed the cutoff without sliding")
		}
	})
}

// TestWorkUnfoldMotion checks that every unfolding part in Work glides in height and opacity below 250ms,
// reaches the right end state, reverses cleanly on a quick second click, moves only in-view parts on
// Expand all, and finishes at once under prefers-reduced-motion.
func TestWorkUnfoldMotion(t *testing.T) {
	t.Parallel()
	makeBoard := func(withHistory bool, withKnown bool) domain.BoardView {
		items := append(landed(14), wItem{state: domain.DossierRunning, ago: time.Minute, title: "Active item"})
		v := markFirst(workBoard([]wObj{
			{title: "First goal", krs: []wKR{
				{title: "Main result", items: items, cancelled: 2},
				{title: "Second result", items: landed(12)},
			}},
			{title: "Quiet goal", krs: []wKR{
				{title: "Done result", items: landed(12), closed: true},
				{title: "Done two", items: landed(12), closed: true},
				{title: "Done three", items: landed(12), closed: true},
			}},
		}))
		if withHistory {
			v.Lanes[0].KeyResults[0].FoldedHandles = []string{"W3"}
		} else {
			v.Lanes[0].KeyResults[0].Tree.Cancelled = 0
			// Remove cancelled rows when withHistory is false.
			kept := v.Lanes[0].KeyResults[0].Rows[:0]
			for _, r := range v.Lanes[0].KeyResults[0].Rows {
				if r.State != domain.DossierCancelled {
					kept = append(kept, r)
				}
			}
			v.Lanes[0].KeyResults[0].Rows = kept
		}
		if withKnown {
			v.Known = &domain.KnownPage{
				Version: 1,
				Entries: []domain.KnownEntry{{ID: "K1", Source: domain.KnownSourcePerson, Whose: "alice", Date: "2026-12-31", Text: "Hold releases until green"}},
			}
		}
		fillOverview(&v)
		return v
	}

	h := newWorkShell(t, makeBoard(true, false))
	page, cancel := workBrowser(t)
	defer cancel()

	// Helper injected in page to check one toggleable fold:
	// opens/closes via trigger, verifies midpoint height & opacity & duration < 250ms,
	// verifies end state, and verifies two quick clicks reverse mid-flight to the original state.
	const probeHelper = `window.__checkFold = async (triggerSel, targetSel, isOpen, clickTwice = true) => {
		const trigger = document.querySelector(triggerSel);
		const target = document.querySelector(targetSel);
		if (!trigger || !target) return "missing:" + triggerSel + "|" + targetSel;
		const wasOpen = isOpen();
		// Measure full height if already open, else after opening.
		let fullH = wasOpen ? target.getBoundingClientRect().height : 0;
		trigger.click();
		const anim = target.getAnimations()[0];
		if (!anim) return "no-anim:" + targetSel;
		const dur = anim.effect.getTiming().duration;
		if (!(dur > 0 && dur < 250)) return "bad-dur:" + dur;
		anim.pause();
		anim.currentTime = dur / 2;
		const midH = target.getBoundingClientRect().height;
		const midO = parseFloat(getComputedStyle(target).opacity);
		const ov = getComputedStyle(target).overflow;
		anim.play();
		await anim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		if (isOpen() === wasOpen) return "wrong-end-1:" + targetSel;
		if (!wasOpen) fullH = target.getBoundingClientRect().height;
		if (!(midH > 0 && midH < fullH)) return "mid-height:" + midH + "/" + fullH;
		if (!(midO > 0 && midO < 1)) return "mid-opacity:" + midO;
		if (ov !== "hidden") return "not-clipped:" + ov;
		if (clickTwice) {
			const beforeTwo = isOpen();
			trigger.click();
			const a1 = target.getAnimations()[0];
			if (!a1) return "no-anim-rev1:" + targetSel;
			a1.pause();
			a1.currentTime = a1.effect.getTiming().duration / 2;
			const beforeReverse = target.getBoundingClientRect().height;
			trigger.click();
			if (target.matches(".map-lines") && Math.abs(target.getBoundingClientRect().height - beforeReverse) > 1) return "reversal jumped:" + targetSel;
			const a2 = target.getAnimations()[0];
			if (!a2) return "no-anim-rev2:" + targetSel;
			await a2.finished.catch(() => {});
			await new Promise((r) => requestAnimationFrame(r));
			if (isOpen() !== beforeTwo) return "wrong-end-after-two-clicks:" + targetSel;
		}
		return "";
	};`

	// 1. Desktop (1280px): KR rows fold, more/fewer rows, cancelled rows, live history line, and Expand all.
	setViewport(t, page, 1280, 900, false)
	// Hold the real progressive paint between slices so the tail is still present.
	page.Call(t, "Page.enable", nil, nil)
	page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
		const idle = window.requestIdleCallback;
		window.requestIdleCallback = callback => {
			if (!document.querySelector(".kr-rows-tail .skeleton")) return idle(callback);
			window.resumePaint = () => { window.requestIdleCallback = idle; idle(callback); };
			return 0;
		};
	`}, nil)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelector(".kr-rows .w-row")`)
	page.Wait(t, `typeof window.resumePaint === "function"`)
	page.Eval(t, probeHelper)
	for _, part := range []string{".kr-rows-tail", ".kr-more"} {
		if got := page.EvalString(t, fmt.Sprintf(`window.__checkFold(".kr-band", %q, () => !document.querySelector(%q).hidden)`, part, part)); got != "" {
			t.Errorf("KR fold with placeholders: %s", got)
		}
	}
	page.Eval(t, `if (document.querySelector(".kr-band").getAttribute("aria-expanded") === "false") document.querySelector(".kr-band").click();
		window.resumePaint()`)
	page.Wait(t, `!document.querySelector(".kr-rows-tail .skeleton") && !document.querySelector(".kr-rows").getAnimations().length`)

	// 1a. KR rows fold (.kr-band -> .kr-rows).
	if got := page.EvalString(t, `window.__checkFold('[data-key="kr:kr-1-1"] .kr-band', '[data-key="kr:kr-1-1"] .kr-rows', () => !document.querySelector('[data-key="kr:kr-1-1"] .kr-rows').hidden)`); got != "" {
		t.Errorf("kr-rows fold: %s", got)
	}
	// Re-open KR-1-1 so its children are visible for subsequent checks.
	page.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-band').click()`)
	page.Wait(t, `!document.querySelector('[data-key="kr:kr-1-1"] .kr-rows').hidden && document.querySelector('[data-key="kr:kr-1-1"] .kr-rows').getAnimations().length === 0`)

	// 1b. More/fewer rows (.kr-more -> .kr-rows-extra).
	if got := page.EvalString(t, `window.__checkFold('[data-key="kr:kr-1-1"] .kr-more', '[data-key="kr:kr-1-1"] .kr-rows-extra', () => !document.querySelector('[data-key="kr:kr-1-1"] .kr-rows-extra').hidden)`); got != "" {
		t.Errorf("kr-more fold: %s", got)
	}

	// 1c. Cancelled rows (.kr-cancel-toggle -> .kr-cancel-rows).
	page.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-toggle').scrollIntoView({ behavior: "instant", block: "center" })`)
	if got := page.EvalString(t, `window.__checkFold('[data-key="kr:kr-1-1"] .kr-cancel-toggle', '[data-key="kr:kr-1-1"] .kr-cancel-rows', () => !document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-rows').hidden)`); got != "" {
		t.Errorf("kr-cancel-rows fold: %s", got)
	}
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		for _, theme := range []string{"light", "dark"} {
			page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("work-unfold-1280-%s.png", theme)), page.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		page.Eval(t, `document.documentElement.dataset.theme = "light"`)
	}

	// 1d. Numbers below them (.kr-number-history and .kr-cancel-toggle) when they come/go on a live update.
	page.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-number-history').scrollIntoView({ behavior: "instant", block: "center" })`)
	h.serve(makeBoard(false, false))
	h.push()
	if got := page.EvalString(t, `(async () => {
		const hist = document.querySelector('[data-key="kr:kr-1-1"] .kr-number-history');
		const start = Date.now();
		while (!hist.getAnimations().length && !hist.hidden && Date.now() - start < 4000) await new Promise((r) => setTimeout(r, 10));
		const anim = hist.getAnimations()[0];
		if (!anim) return "no-anim-hide hidden=" + hist.hidden + " text=" + JSON.stringify(hist.textContent);
		const fullH = anim.effect.getKeyframes()[0].height;
		anim.pause();
		anim.currentTime = anim.effect.getTiming().duration / 2;
		const midH = hist.getBoundingClientRect().height;
		anim.play();
		await anim.finished.catch(() => {});
		await new Promise((r) => requestAnimationFrame(r));
		if (!hist.hidden) return "not-hidden-after-remove";
		if (!(midH > 0 && midH < parseFloat(fullH))) return "mid-height:" + midH + "/" + fullH;
		return "";
	})()`); got != "" {
		t.Errorf("kr-number-history live hide (boards=%d): %s", h.boards.Load(), got)
	}
	// Restore history + known strip on live update while scrolled into the tree:
	// content added above the reader must not push what the reader is looking at.
	page.Eval(t, `document.querySelector('[data-key="kr:kr-2-1"] .kr-band').scrollIntoView({ behavior: "instant", block: "start" })`)
	page.Eval(t, `new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))`)
	anchorTop := page.EvalInt(t, `Math.round(document.querySelector('[data-key="kr:kr-2-1"] .kr-band').getBoundingClientRect().top)`)
	h.serve(makeBoard(true, true))
	h.push()
	page.Wait(t, `!document.querySelector('[data-key="kr:kr-1-1"] .kr-number-history').hidden && !document.querySelector(".known-strip").hidden`)
	afterTop := page.EvalInt(t, `Math.round(document.querySelector('[data-key="kr:kr-2-1"] .kr-band').getBoundingClientRect().top)`)
	if d := afterTop - anchorTop; d < -2 || d > 2 {
		t.Errorf("refresh above reader moved anchor from %d to %d", anchorTop, afterTop)
	}

	// 1e. Expand all moves only in-view KRs (off-screen KRs get 0 animations).
	page.Eval(t, `window.scrollTo(0, 0)`)
	if got := page.EvalString(t, `(() => {
		document.querySelector(".work-expand").click();
		const offscreenAnimated = [...document.querySelectorAll(".kr .kr-rows-extra")].filter((el) => {
			const r = el.closest(".kr").getBoundingClientRect();
			return r.top >= innerHeight && el.getAnimations().length > 0;
		});
		return offscreenAnimated.length ? "offscreen-animated:" + offscreenAnimated.length : "";
	})()`); got != "" {
		t.Errorf("expandAll viewport gating: %s", got)
	}
	page.Wait(t, `document.querySelectorAll(".kr-rows-extra").length > 0 && [...document.querySelectorAll(".kr-rows-extra")].every((el) => el.getAnimations().length === 0)`)

	// 2. Phone (390px): goal map list and plan box.
	setViewport(t, page, 390, 844, true)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-well .map-objective").length === 2 && !document.querySelector(".kr-rows-tail .skeleton")`)
	page.Eval(t, probeHelper)

	// 2a. Goal map key results.
	if got := page.EvalString(t, `window.__checkFold('.map-well[data-objective="o2"] .map-objective', '.map-well[data-objective="o2"] .map-lines', () => !document.querySelector('.map-well[data-objective="o2"] .map-lines').hidden)`); got != "" {
		t.Errorf("map key results fold: %s", got)
	}

	// 2b. Plan box <details> (starts closed below 900px).
	if got := page.EvalString(t, `window.__checkFold('.plan-box-summary', '.plan-box-body', () => document.querySelector('.plan-box-details').open)`); got != "" {
		t.Errorf("plan box details fold: %s", got)
	}
	if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
		for _, theme := range []string{"light", "dark"} {
			page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("work-unfold-390-%s.png", theme)), page.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		page.Eval(t, `document.documentElement.dataset.theme = "light"`)
	}

	// 3. Reduced motion: every kind finishes at once with zero animations.
	page.Eval(t, `localStorage.clear()`)
	page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
	}, nil)
	page.Navigate(t, h.srv.URL+"/#/work?rm=1")
	page.Wait(t, `document.querySelectorAll(".map-well .map-objective").length === 2 && !document.querySelector(".kr-rows-tail .skeleton")`)
	if got := page.EvalString(t, `(() => {
		const bad = [];
		const checkInstant = (triggerSel, targetSel, checkFn) => {
			document.querySelector(triggerSel).click();
			const target = document.querySelector(targetSel);
			const active = target.getAnimations().filter((a) => (a.effect?.getTiming?.().duration || 0) > 1);
			if (active.length !== 0) bad.push("animated:" + targetSel);
			if (!checkFn()) bad.push("wrong-state:" + targetSel);
		};
		checkInstant('.plan-box-summary', '.plan-box-body', () => document.querySelector('.plan-box-details').open === true);
		const heading = '.map-well[data-objective="o2"] .map-objective';
		const panel = '.map-well[data-objective="o2"] .map-lines';
		checkInstant(heading, panel, () => !document.querySelector(panel).hidden);
		checkInstant(heading, panel, () => document.querySelector(panel).hidden);
		checkInstant('[data-key="kr:kr-1-1"] .kr-more', '[data-key="kr:kr-1-1"] .kr-rows-extra', () => !document.querySelector('[data-key="kr:kr-1-1"] .kr-rows-extra').hidden);
		checkInstant('[data-key="kr:kr-1-1"] .kr-cancel-toggle', '[data-key="kr:kr-1-1"] .kr-cancel-rows', () => !document.querySelector('[data-key="kr:kr-1-1"] .kr-cancel-rows').hidden);
		checkInstant('[data-key="kr:kr-1-1"] .kr-band', '[data-key="kr:kr-1-1"] .kr-rows', () => document.querySelector('[data-key="kr:kr-1-1"] .kr-rows').hidden === true);
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("reduced motion instant checks failed: %s", got)
	}
	for _, show := range []bool{false, true} {
		h.serve(makeBoard(show, false))
		h.push()
		page.Wait(t, fmt.Sprintf(`document.querySelector(".kr-number-history").hidden !== %t && document.querySelector(".kr-cancel-toggle").hidden !== %t`, show, show))
		if got := page.EvalString(t, `[...document.querySelectorAll(".kr-number-history,.kr-cancel-toggle")].filter(el => el.getAnimations().length).map(el => el.className).join()`); got != "" {
			t.Errorf("animated under reduced motion (show=%t): %s", show, got)
		}
	}
	page.AssertClean(t)
}

func TestWorkJumpDuringUnfold(t *testing.T) {
	h := newWorkShell(t, entryPointFixture())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 800, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".w-row").length === 5`)
	page.Click(t, `[data-key="kr:kr-1-2"] .kr-band`)
	page.Wait(t, `document.querySelector('[data-key="kr:kr-1-2"] .kr-rows').hidden`)
	// Choose the next item while the preceding KR is opening and its rows still take no space.
	page.Eval(t, `(() => {
		const kr = document.querySelector('[data-key="kr:kr-1-2"]');
		const row = document.querySelector('[data-key="w:d-O2.KR1.W1"]');
		kr.querySelector(".kr-band").click();
		const fold = kr.querySelector(".kr-rows").getAnimations()[0];
		fold.pause();
		fold.currentTime = 0;
		window.scrollTo({top: document.documentElement.scrollHeight, behavior: "instant"});
		row.click();
		if (fold.playState === "paused") fold.finish();
	})()`)
	const selected = `[data-key="w:d-O2.KR1.W1"][aria-current="true"].m-jump`
	page.WaitSelector(t, selected)
	if offset := page.EvalInt(t, `Math.ceil(document.querySelector('`+selected+`').getBoundingClientRect().bottom - innerHeight)`); offset > 0 {
		t.Errorf("selected row ends %d pixels below the viewport", offset)
	}
	page.AssertClean(t)
}

func TestWorkJumpGlidePulseInterruptionAndPalette(t *testing.T) {
	h := newWorkShell(t, realSizeLiveBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && !document.querySelector(".kr-rows-tail .skeleton")`)

	// 1. Map jump glides through intermediate scroll positions, centers the target, pulses once with live-breathe, and leaves nothing behind.
	page.Eval(t, `(() => {
		window.scrollTo({ top: 0, behavior: "instant" });
		window.__ys = [];
		window.__pulses = 0;
		window.__pulseAnim = "";
		window.__onScroll = () => window.__ys.push(Math.round(window.scrollY));
		window.addEventListener("scroll", window.__onScroll, { passive: true });
		window.__mo = new MutationObserver((list) => {
			for (const m of list) {
				for (const n of m.addedNodes) {
					if (n.classList?.contains("m-jump-glow")) {
						window.__pulses++;
						window.__pulseAnim = getComputedStyle(n).animationName;
					}
				}
			}
		});
		window.__mo.observe(document.body, { childList: true, subtree: true });
		// Click a running item in O2 (well down the page) from the map.
		document.querySelector('.map-item[data-item="d-O2.KR1.W4"]').click();
	})()`)
	page.Wait(t, `window.__pulses === 1 && document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
	if got := page.EvalString(t, `(() => {
		window.removeEventListener("scroll", window.__onScroll);
		window.__mo.disconnect();
		const bad = [];
		const endY = Math.round(window.scrollY);
		const between = window.__ys.filter((y) => y > 0 && y < endY);
		if (between.length === 0) bad.push("no-intermediate-scroll:" + JSON.stringify(window.__ys.slice(0, 10)) + " end=" + endY);
		const row = document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"]');
		const r = row.getBoundingClientRect();
		const mid = (r.top + r.bottom) / 2;
		if (Math.abs(mid - window.innerHeight / 2) > 120) bad.push("not-centered:mid=" + Math.round(mid) + ",vh=" + window.innerHeight);
		if (window.__pulses !== 1) bad.push("pulses=" + window.__pulses);
		if (window.__pulseAnim !== "live-breathe") bad.push("pulseAnim=" + window.__pulseAnim);
		if (document.querySelectorAll(".m-jump, .m-jump-glow, .m-pulse").length !== 0) bad.push("leftover-mark");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("map jump glide failed: %s", got)
	}

	// 2. A row already fully in view is not scrolled, only pulsed once.
	page.Eval(t, `(() => {
		window.__beforeY = Math.round(window.scrollY);
		window.__pulses2 = 0;
		window.__mo2 = new MutationObserver((list) => {
			for (const m of list) for (const n of m.addedNodes) if (n.classList?.contains("m-jump-glow")) window.__pulses2++;
		});
		window.__mo2.observe(document.body, { childList: true, subtree: true });
		document.querySelector('.map-item[data-item="d-O2.KR1.W4"]').click();
	})()`)
	page.Wait(t, `window.__pulses2 === 1 && document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
	if got := page.EvalString(t, `(() => {
		window.__mo2.disconnect();
		const dy = Math.abs(Math.round(window.scrollY) - window.__beforeY);
		return dy > 1 ? "scrolled-in-view:dy=" + dy : "";
	})()`); got != "" {
		t.Errorf("in-view row check failed: %s", got)
	}

	// 3. Tall target (whole goal via rail) centers by its heading, visible below the bar.
	page.Eval(t, `window.scrollTo({ top: 0, behavior: "instant" })`)
	page.Click(t, `.work-rail [data-target="o:o2"]`)
	page.Wait(t, `document.querySelector('.o-block[data-key="o:o2"] > .o-head.m-jump') !== null`)
	if got := page.EvalString(t, `(() => {
		const head = document.querySelector('.o-block[data-key="o:o2"] > .o-head');
		const r = head.getBoundingClientRect();
		const topbar = document.querySelector(".topbar").getBoundingClientRect().bottom;
		if (r.top < topbar) return "heading-under-bar:top=" + Math.round(r.top) + ",bar=" + Math.round(topbar);
		if (r.bottom > window.innerHeight) return "heading-below-fold:bottom=" + Math.round(r.bottom);
		return "";
	})()`); got != "" {
		t.Errorf("tall goal heading check failed: %s", got)
	}
	page.Wait(t, `document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)

	// 4. Wheel or key during a glide ends it without pulsing the abandoned target.
	page.Eval(t, `(() => {
		window.scrollTo({ top: 0, behavior: "instant" });
		window.__abortedPulse = 0;
		window.__mo3 = new MutationObserver((list) => {
			for (const m of list) for (const n of m.addedNodes) if (n.classList?.contains("m-jump-glow")) window.__abortedPulse++;
		});
		window.__mo3.observe(document.body, { childList: true, subtree: true });
		document.querySelector('.map-item[data-item="d-O2.KR1.W4"]').click();
		window.dispatchEvent(new WheelEvent("wheel", { deltaY: 10 }));
		// Stop the synthetic smooth scroll so it does not keep coasting into later steps.
		window.scrollTo({ top: window.scrollY, behavior: "instant" });
	})()`)
	page.Eval(t, `new Promise((r) => setTimeout(r, 250))`)
	if got := page.EvalString(t, `(() => {
		window.__mo3.disconnect();
		return window.__abortedPulse === 0 ? "" : "pulsed-after-wheel:" + window.__abortedPulse;
	})()`); got != "" {
		t.Errorf("wheel abort check failed: %s", got)
	}

	// 5. Command palette follows active entry smoothly on single key press and at once on held key.
	page.Eval(t, `(() => {
		window.__palCalls = [];
		const orig = Element.prototype.scrollIntoView;
		window.__origSIV = orig;
		Element.prototype.scrollIntoView = function(opts) {
			if (this.classList?.contains("palette-item")) window.__palCalls.push(opts);
			return orig.apply(this, arguments);
		};
	})()`)
	page.Click(t, "#btn-search")
	page.Wait(t, `document.querySelector("#palette") !== null`)
	page.Eval(t, `(() => {
		const inp = document.querySelector(".palette-input");
		window.__palCalls.length = 0;
		inp.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", repeat: false, bubbles: true }));
		inp.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", repeat: true, bubbles: true }));
		inp.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
		Element.prototype.scrollIntoView = window.__origSIV;
	})()`)
	if got := page.EvalString(t, `(() => {
		const [single, held] = window.__palCalls;
		const bad = [];
		if (!single || single.block !== "nearest" || single.behavior !== "smooth") bad.push("single=" + JSON.stringify(single));
		if (!held || held.block !== "nearest" || held.behavior !== "auto") bad.push("held=" + JSON.stringify(held));
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("palette scroll check failed: %s", got)
	}

	// 6. Reduced motion: map jump lands at once with no intermediate scroll, still mark, then clears.
	page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
	}, nil)
	if got := page.EvalString(t, `(() => {
		window.scrollTo({ top: 0, behavior: "instant" });
		document.querySelector('.map-item[data-item="d-O2.KR1.W4"]').click();
		const bad = [];
		const row = document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"]');
		const r = row.getBoundingClientRect();
		const mid = (r.top + r.bottom) / 2;
		if (Math.abs(mid - window.innerHeight / 2) > 150) bad.push("reduced-not-centered:mid=" + Math.round(mid) + ",scrollY=" + Math.round(window.scrollY) + ",top=" + Math.round(r.top));
		const glow = row.querySelector(".m-jump-glow");
		if (!glow) bad.push("reduced-no-still-mark");
		else if (getComputedStyle(glow).animationName !== "none") bad.push("reduced-mark-animated");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("reduced motion map jump failed: %s", got)
	}
	page.Wait(t, `document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)

	// 7. Cold URL load stands at the target at once and still pulses once.
	page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "no-preference"}},
	}, nil)
	page.Navigate(t, h.srv.URL+"/#/work/O2.KR1.W4")
	page.Wait(t, `(() => {
		const row = document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"]');
		if (!row) return false;
		const r = row.getBoundingClientRect();
		return r.top >= 0 && r.bottom <= window.innerHeight && row.classList.contains("m-jump");
	})()`)
	page.Wait(t, `document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
	if dir := os.Getenv("TEUET_SHOTS_DIR"); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, vp := range []struct {
			w, h  int
			touch bool
		}{{1280, 900, false}, {390, 844, true}} {
			setViewport(t, page, vp.w, vp.h, vp.touch)
			for _, theme := range []string{"light", "dark"} {
				page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q; window.scrollTo({ top: 0, behavior: "instant" });`, theme))
				page.Eval(t, `document.querySelector('.map-item[data-item="d-O2.KR1.W4"]').click()`)
				page.Wait(t, `document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"].m-jump .m-jump-glow') !== null`)
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("jump-%d-%s.png", vp.w, theme)), page.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
				page.Wait(t, `document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
			}
		}
	}
	page.AssertClean(t)
}

func TestWorkJumpTargets(t *testing.T) {
	items := append(landed(34), wItem{state: domain.DossierRunning, title: "Running check"})
	h := newWorkShell(t, workBoard([]wObj{
		{title: "First", krs: []wKR{{items: items}}},
		{title: "Second", krs: []wKR{{items: landed(5)}}},
		{title: "Third", krs: []wKR{{items: landed(35)}}},
	}))
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".w-row").length === 75 && document.documentElement.hasAttribute("data-portal-ready") && !document.querySelector("[data-updating]")`)
	page.Eval(t, `window.place = (node, top) => window.scrollBy({top: node.getBoundingClientRect().top - top, behavior: "instant"})`)
	setViewport(t, page, 1280, 600, false)
	for _, tc := range []struct{ name, target, button string }{
		{"heading", ".o-block:last-child .o-head", ".rail-entry[data-target='o:o3']"},
		{"meter", ".o-block:last-child .kr-band", ".o-block:last-child .o-meter-row .meter-seg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page.Eval(t, fmt.Sprintf(`place(document.querySelector(%q), 530)`, tc.target))
			page.Wait(t, fmt.Sprintf(`!document.querySelector(%q).closest(".o-block").classList.contains("is-compact")`, tc.target))
			page.Eval(t, fmt.Sprintf(`document.querySelector(%q).click()`, tc.button))
			page.Wait(t, fmt.Sprintf(`document.querySelector(%q).classList.contains("m-jump")`, tc.target))
			if got := page.EvalString(t, fmt.Sprintf(`(() => {
				const r = document.querySelector(%q).getBoundingClientRect();
				return r.bottom <= innerHeight && Math.abs((r.top + r.bottom - innerHeight) / 2) <= 120 ? "" : String(r.top);
			})()`, tc.target)); got != "" {
				t.Errorf("jump left %s at %s instead of centering it", tc.name, got)
			}
		})
	}
	t.Run("next goal", func(t *testing.T) {
		setViewport(t, page, 1280, 900, false)
		page.Eval(t, `place(document.querySelector('.o-block[data-key="o:o2"]'), 400)`)
		page.Wait(t, `document.querySelector(".o-block").classList.contains("is-compact")`)
		key(t, page, "]")
		page.Wait(t, `document.querySelector(".o-block.m-jump, .o-head.m-jump")`)
		if got := page.EvalString(t, `document.querySelector(".o-block.m-jump, .o-head.m-jump").closest(".o-block").dataset.key`); got != "o:o2" {
			t.Errorf("next goal = %s, want o:o2", got)
		}
	})
	t.Run("compact header", func(t *testing.T) {
		page.Eval(t, `place(document.querySelector('.w-row[data-display="running"]'), 110)`)
		page.Wait(t, `document.querySelector(".o-block").classList.contains("is-compact")`)
		if got := page.EvalString(t, `(() => {
			const row = document.querySelector('.w-row[data-display="running"]');
			const head = row.closest(".o-block").querySelector(".o-head");
			if (row.getBoundingClientRect().top < head.getBoundingClientRect().bottom) return "covered";
			document.querySelector(".map-item").click();
			return row.classList.contains("m-jump") ? "marked" : "scrolled";
		})()`); got != "marked" {
			t.Errorf("visible row below compact header = %s, want immediate mark", got)
		}
	})
	t.Run("keyboard", func(t *testing.T) {
		if got := page.EvalString(t, `(() => {
			window.scrollTo(0, 0);
			document.body.dispatchEvent(new KeyboardEvent("keydown", {key: "k", bubbles: true}));
			return String(scrollY);
		})()`); got != "0" {
			t.Errorf("keyboard jumped immediately to %s", got)
			return
		}
		page.Wait(t, `document.querySelector(".w-row.row-selected.m-jump")`)
	})
	t.Run("palette", func(t *testing.T) {
		page.Wait(t, `!document.querySelector(".m-jump")`)
		page.Eval(t, `place(document.querySelector('.w-row[data-display="running"]'), 400)`)
		page.Eval(t, `document.querySelector("#btn-search").click()`)
		page.SetInput(t, ".palette-input", "Running check")
		page.Eval(t, `document.querySelector(".palette-item").click()`)
		page.Wait(t, `document.querySelector('.w-row[data-display="running"][aria-current="true"]')`)
		if !page.Eval(t, `!!document.querySelector('.w-row[data-display="running"].m-jump')`).(bool) {
			t.Error("palette selection missed the visible row's glow")
		}
	})
	t.Run("cached address", func(t *testing.T) {
		release := h.holdBoard()
		page.Navigate(t, h.srv.URL+"/?cached#/work/O1.KR1")
		page.Wait(t, `document.querySelector(".kr-band.m-jump")`)
		page.Eval(t, `window.marks = 0;
			new MutationObserver(records => {
				for (const record of records) for (const node of record.addedNodes)
					if (node.classList?.contains("m-jump-glow")) window.marks++;
			}).observe(document.body, {childList: true, subtree: true})`)
		release()
		page.Wait(t, `!document.querySelector("[data-updating]")`)
		if got := page.EvalString(t, `String(window.marks)`); got != "0" {
			t.Errorf("fresh board added %s more marks", got)
		}
	})
}

func TestWorkKRContainment(t *testing.T) {
	h := newWorkShell(t, realSizeLiveBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && !document.querySelector(".kr-rows-tail .skeleton")`)

	// 1. Key result blocks carry layout + style containment without paint clipping or content-visibility.
	if got := page.EvalString(t, `(() => {
		const krs = [...document.querySelectorAll(".kr")];
		if (!krs.length) return "no-krs";
		const bad = [];
		for (const kr of krs.slice(0, 5)) {
			const cs = getComputedStyle(kr);
			if (cs.contain !== "layout style") bad.push("contain=" + cs.contain);
			if (cs.contentVisibility !== "visible") bad.push("cv=" + cs.contentVisibility);
			if (cs.overflow !== "visible") bad.push("overflow=" + cs.overflow);
			if (cs.marginTop !== "0px" || cs.marginBottom !== "0px") bad.push("margin=" + cs.marginTop + "/" + cs.marginBottom);
		}
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("key result containment style check failed: %s", got)
	}

	// 2. Folding a key result above still lets a jump to a row below land cleanly and pulse once.
	page.Eval(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-band').click()`)
	page.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-rows').hidden === true && document.querySelector('[data-key="kr:kr-1-1"]').getAnimations({ subtree: true }).length === 0`)

	page.Eval(t, `(() => {
		window.scrollTo({ top: 0, behavior: "instant" });
		window.__containPulses = 0;
		window.__containMO = new MutationObserver((list) => {
			for (const m of list) for (const n of m.addedNodes) if (n.classList?.contains("m-jump-glow")) window.__containPulses++;
		});
		window.__containMO.observe(document.body, { childList: true, subtree: true });
		document.querySelector('.map-item[data-item="d-O2.KR1.W4"]').click();
	})()`)
	page.Wait(t, `window.__containPulses === 1 && document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
	if got := page.EvalString(t, `(() => {
		window.__containMO.disconnect();
		const row = document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"]');
		const head = row.closest(".o-block").querySelector(".o-head");
		const r = row.getBoundingClientRect();
		const hr = head.getBoundingClientRect();
		const mid = (r.top + r.bottom) / 2;
		const bad = [];
		if (r.top < hr.bottom) bad.push("covered-by-head:top=" + Math.round(r.top) + ",head=" + Math.round(hr.bottom));
		if (r.bottom > window.innerHeight) bad.push("below-fold:bottom=" + Math.round(r.bottom));
		if (Math.abs(mid - window.innerHeight / 2) > 120) bad.push("not-centered:mid=" + Math.round(mid) + ",vh=" + window.innerHeight);
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("jump below folded key result failed: %s", got)
	}

	// 3. Stage tooltip opened from inside a contained key result mounts on body and stays in viewport.
	page.Eval(t, `document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"] .cell').focus()`)
	page.Wait(t, `document.querySelector(".w-tip") !== null`)
	if got := page.EvalString(t, `(() => {
		const tip = document.querySelector(".w-tip");
		const r = tip.getBoundingClientRect();
		const bad = [];
		if (tip.parentElement !== document.body) bad.push("parent=" + tip.parentElement?.className);
		if (r.width <= 0 || r.height <= 0) bad.push("empty");
		if (r.left < 0 || r.top < 0 || r.right > window.innerWidth || r.bottom > window.innerHeight) bad.push("offscreen");
		document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"] .cell').blur();
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("tooltip containment check failed: %s", got)
	}

	// 4. Sticky goal head still stacks above scrolled key results.
	if got := page.EvalString(t, `(() => {
		const block = document.querySelector('.o-block[data-key="o:o2"]');
		const head = block.querySelector(":scope > .o-head");
		const kr = block.querySelector(".kr");
		window.scrollBy({ top: kr.getBoundingClientRect().top - head.getBoundingClientRect().top + 10, behavior: "instant" });
		const hr = head.getBoundingClientRect();
		const hit = document.elementFromPoint(Math.round(hr.left + hr.width / 2), Math.round(hr.top + hr.height / 2));
		return hit && head.contains(hit) ? "" : "head-covered-by:" + (hit ? hit.className : "null");
	})()`); got != "" {
		t.Errorf("sticky goal head stacking check failed: %s", got)
	}

	page.AssertClean(t)
}

func TestWorkJumpFollowsGrowingContentAbove(t *testing.T) {
	h := newWorkShell(t, realSizeLiveBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && !document.querySelector(".kr-rows-tail .skeleton")`)

	page.Eval(t, `(() => {
		window.scrollTo({ top: 0, behavior: "instant" });
		const grower = document.createElement("div");
		grower.id = "test-grower";
		grower.style.height = "0px";
		const tree = document.querySelector(".work-tree");
		tree.parentElement.insertBefore(grower, tree);

		const band = tree.querySelector('[data-key="kr:kr-2-1"] .kr-band');
		const scrollIntoView = band.scrollIntoView;
		window.__glides = [];
		band.scrollIntoView = function(opts) {
			window.__glides.push(opts);
			return scrollIntoView.call(this, opts);
		};

		window.__growPulses = 0;
		window.__glowRect = null;
		window.__growMO = new MutationObserver((list) => {
			for (const m of list) {
				for (const n of m.addedNodes) {
					if (n.classList?.contains("m-jump-glow")) {
						window.__growPulses++;
						const r = n.parentElement.getBoundingClientRect();
						window.__glowRect = { top: Math.round(r.top), bottom: Math.round(r.bottom) };
					}
				}
			}
		});
		window.__growMO.observe(document.body, { childList: true, subtree: true });

		// Grow content above the target by a full viewport height once the glide begins.
		window.addEventListener("scroll", () => {
			grower.style.height = "900px";
		}, { once: true, passive: true });

		document.querySelector('.map-result[data-kr="kr-2-1"]').click();
	})()`)
	page.Wait(t, `window.__growPulses >= 1 && document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
	if got := page.EvalString(t, `(() => {
		window.__growMO.disconnect();
		const band = document.querySelector('[data-key="kr:kr-2-1"] .kr-band');
		const r = band.getBoundingClientRect();
		const mid = (r.top + r.bottom) / 2;
		const bad = [];
		if (window.__glides.length < 2 || window.__glides.some(o => o.block !== "center" || o.behavior !== "smooth")) {
			bad.push("expected native centered glides before and after growth, got " + JSON.stringify(window.__glides));
		}
		if (window.__growPulses !== 1) bad.push("pulses=" + window.__growPulses);
		if (!window.__glowRect || window.__glowRect.top < 0 || window.__glowRect.bottom > window.innerHeight) {
			bad.push("glow-offscreen=" + JSON.stringify(window.__glowRect));
		}
		if (r.top < 0 || r.bottom > window.innerHeight) bad.push("end-offscreen=" + Math.round(r.top) + ".." + Math.round(r.bottom));
		if (Math.abs(mid - window.innerHeight / 2) > 120) bad.push("not-centered:mid=" + Math.round(mid));
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("jump with growing content above failed: %s", got)
	}
	page.AssertClean(t)
}

func TestWorkRowJumpGlowOutsideList(t *testing.T) {
	h := newWorkShell(t, workBoard([]wObj{{krs: []wKR{{items: landed(8)}}}}))
	page, cancel := workBrowser(t)
	defer cancel()
	page.Call(t, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}},
	}, nil)
	shot := func(t *testing.T) image.Image {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(page.Screenshot(t)))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	for _, vp := range []struct{ width, height int }{{1280, 900}, {390, 844}} {
		setViewport(t, page, vp.width, vp.height, vp.width == 390)
		for _, theme := range []string{"light", "dark"} {
			t.Run(fmt.Sprintf("%d-%s", vp.width, theme), func(t *testing.T) {
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelector('.work-tree[data-settled="true"] .kr-rows') && document.documentElement.hasAttribute("data-portal-ready")`)
				page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q;
					window.list = document.querySelector(".kr-rows");
					list.scrollIntoView({block: "center", behavior: "instant"})`, theme))
				before := shot(t)
				key(t, page, "k")
				page.Wait(t, `list.querySelector(".w-row:last-child .m-jump-glow") !== null`)
				after := shot(t)
				r := "list.getBoundingClientRect()."
				left := page.EvalInt(t, r+"left")
				right := page.EvalInt(t, r+"right")
				bottom := page.EvalInt(t, r+"bottom")
				// Sample the shadow outside the old 6px clip, away from the selected row itself.
				for edge, p := range map[string]image.Point{
					"left":   image.Pt(left-9, bottom-16),
					"right":  image.Pt(right+9, bottom-16),
					"bottom": image.Pt((left+right)/2, bottom+12),
				} {
					if !p.In(after.Bounds()) || before.At(p.X, p.Y) == after.At(p.X, p.Y) {
						t.Errorf("no glow beyond %s edge at %v", edge, p)
					}
				}
			})
		}
	}
	page.AssertClean(t)
}

func TestWorkLongBoardContainmentAndJumps(t *testing.T) {
	objs := make([]wObj, 13)
	runningTargets := map[int]bool{0: true, 3: true, 6: true, 9: true, 12: true}
	for oi := range objs {
		krs := make([]wKR, 3)
		for ki := range krs {
			items := make([]wItem, 0, 29)
			if ki == 0 && runningTargets[oi] {
				items = append(items, wItem{state: domain.DossierRunning, title: fmt.Sprintf("Active work O%d.KR%d", oi+1, ki+1)})
			}
			for j := 0; j < 28; j++ {
				items = append(items, wItem{state: domain.DossierConfirmed, title: fmt.Sprintf("Item %d of O%d.KR%d: verify long wrapped title layout on narrow screens", j+1, oi+1, ki+1)})
			}
			krs[ki] = wKR{title: fmt.Sprintf("Key result %d.%d", oi+1, ki+1), items: items}
		}
		objs[oi] = wObj{title: fmt.Sprintf("Objective %d", oi+1), krs: krs}
	}
	h := newWorkShell(t, workBoard(objs))

	for _, vp := range []struct {
		name      string
		w, h      int
		mobile    bool
		wantLandH int
	}{
		{"desktop", 1280, 900, false, 32},
		{"phone", 390, 844, true, 44},
	} {
		t.Run(vp.name, func(t *testing.T) {
			page, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, page, vp.w, vp.h, vp.mobile)
			page.Navigate(t, h.srv.URL+"/#/work")
			page.Wait(t, `document.querySelectorAll(".w-row").length === 1097 && !document.querySelector(".kr-rows-tail .skeleton") && document.querySelector('.work-tree[data-settled="true"]') !== null`)

			// 1. Off-screen .kr-rows uses content-visibility: auto once laid out, and offscreen text stays in the DOM for Find-in-Page.
			if got := page.EvalString(t, fmt.Sprintf(`(() => {
				const lastKR = document.querySelector('[data-key="kr:kr-13-3"]');
				const rows = lastKR.querySelector('.kr-rows');
				const cs = getComputedStyle(rows);
				const bad = [];
				if (cs.contentVisibility !== "auto") bad.push("cv=" + cs.contentVisibility);
				if (Math.round(rows.getBoundingClientRect().height) < 28 * %d) bad.push("h=" + Math.round(rows.getBoundingClientRect().height));
				if (!lastKR.textContent.includes("Item 28 of O13.KR3")) bad.push("missing-offscreen-text");
				const firstRow = document.querySelector('.w-row[data-landed="true"]');
				if (%t && firstRow.getBoundingClientRect().height <= %d) bad.push("phone-title-not-wrapped:h=" + Math.round(firstRow.getBoundingClientRect().height));
				return bad.join("; ");
			})()`, vp.wantLandH, vp.mobile, vp.wantLandH)); got != "" {
				t.Errorf("%s containment check failed: %s", vp.name, got)
			}

			// 1b. Page height right after loading matches page height after showing every list,
			//     and turning the wheel upwards by 240px from 80% moves a visible row by 240px.
			initialH := page.EvalInt(t, `document.documentElement.scrollHeight`)
			page.Eval(t, `(() => {
				window.scrollTo({ top: Math.round(document.documentElement.scrollHeight * 0.8), behavior: "instant" });
				return new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
			})()`)
			var maxDrift int
			for turn := 0; turn < 12; turn++ {
				key := page.EvalString(t, `(() => {
					const row = [...document.querySelectorAll('.w-row')].find((el) => {
						const r = el.getBoundingClientRect();
						return r.top >= 120 && r.bottom <= window.innerHeight - 280;
					});
					if (!row) return "";
					window.__trackRow = row;
					window.__trackTop = row.getBoundingClientRect().top;
					window.__wheelDone = false;
					window.addEventListener("scrollend", () => { window.__wheelDone = true; }, { once: true });
					return row.dataset.key;
				})()`)
				if key == "" {
					t.Fatalf("%s turn %d: no trackable visible row", vp.name, turn)
				}
				page.Call(t, "Input.dispatchMouseEvent", map[string]any{
					"type":   "mouseWheel",
					"x":      vp.w / 2,
					"y":      vp.h / 2,
					"deltaX": 0,
					"deltaY": -240,
				}, nil)
				page.Wait(t, `window.__wheelDone === true`)
				drift := page.EvalInt(t, `Math.round(Math.abs((window.__trackRow.getBoundingClientRect().top - window.__trackTop) - 240))`)
				if drift > maxDrift {
					maxDrift = drift
				}
			}
			if maxDrift > 1 {
				t.Errorf("%s wheel upwards drifted visible row by up to %dpx (want <=1px)", vp.name, maxDrift)
			}
			afterShowAllH := page.EvalInt(t, `(async () => {
				const step = Math.max(200, window.innerHeight - 100);
				for (let y = 0; y <= document.documentElement.scrollHeight; y += step) {
					window.scrollTo({ top: y, behavior: "instant" });
					await new Promise((r) => requestAnimationFrame(r));
				}
				for (let y = document.documentElement.scrollHeight; y >= 0; y -= step) {
					window.scrollTo({ top: y, behavior: "instant" });
					await new Promise((r) => requestAnimationFrame(r));
				}
				window.scrollTo({ top: 0, behavior: "instant" });
				await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
				return document.documentElement.scrollHeight;
			})()`)
			if d := afterShowAllH - initialH; d < -1 || d > 1 {
				t.Errorf("%s page height changed after showing everything: initial=%d after=%d (delta=%d)", vp.name, initialH, afterShowAllH, d)
			}

			// 2. Smooth jump from top to O13 lands its heading in view and pulses once.
			page.Eval(t, `(() => {
				window.scrollTo({ top: 0, behavior: "instant" });
				window.__deepPulses = 0;
				window.__deepMO = new MutationObserver((list) => {
					for (const m of list) for (const n of m.addedNodes) if (n.classList?.contains("m-jump-glow")) window.__deepPulses++;
				});
				window.__deepMO.observe(document.body, { childList: true, subtree: true });
				document.querySelector('.rail-entry[data-target="o:o13"]').click();
			})()`)
			page.Wait(t, `window.__deepPulses === 1 && document.querySelectorAll(".m-jump, .m-jump-glow").length === 0`)
			if got := page.EvalString(t, `(() => {
				window.__deepMO.disconnect();
				const head = document.querySelector('[data-key="o:o13"] > .o-head');
				const r = head.getBoundingClientRect();
				return r.top >= 0 && r.bottom <= window.innerHeight ? "" : "head=" + Math.round(r.top) + ".." + Math.round(r.bottom);
			})()`); got != "" {
				t.Errorf("%s jump to O13 failed: %s", vp.name, got)
			}

			// 3. Cold deep-link URL jump to a row inside O3.KR2 lands centered across skipped blocks above.
			page.Navigate(t, "about:blank")
			page.Navigate(t, h.srv.URL+"/#/work/O3.KR2.W10")
			page.Wait(t, `document.querySelector('.w-row[data-key="w:d-O3.KR2.W10"][aria-current="true"]') !== null && document.querySelectorAll(".w-row").length === 1097 && !document.querySelector(".m-jump")`)
			if got := page.EvalString(t, `(() => {
				const row = document.querySelector('.w-row[data-key="w:d-O3.KR2.W10"]');
				const r = row.getBoundingClientRect();
				const mid = (r.top + r.bottom) / 2;
				return r.top >= 0 && r.bottom <= window.innerHeight && Math.abs(mid - window.innerHeight / 2) <= 120
					? "" : "row=" + Math.round(r.top) + ".." + Math.round(r.bottom) + ",vh=" + window.innerHeight;
			})()`); got != "" {
				t.Errorf("%s deep-link jump to O3.KR2.W10 failed: %s", vp.name, got)
			}
			page.AssertClean(t)
		})
	}
}

func TestWorkJumpYieldsToScrollTo(t *testing.T) {
	h := newWorkShell(t, realSizeLiveBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && !document.querySelector(".kr-rows-tail .skeleton")`)

	page.Eval(t, `(() => {
		window.scrollTo({ top: 0, behavior: "instant" });
		const row = document.querySelector('.w-row[data-key="w:d-O2.KR1.W4"]');
		const scrollIntoView = row.scrollIntoView;
		window.__glides = [];
		row.scrollIntoView = function(opts) {
			window.__glides.push(opts);
			return scrollIntoView.call(this, opts);
		};

		window.__pulses = 0;
		window.__mo = new MutationObserver((list) => {
			for (const m of list) {
				for (const n of m.addedNodes) {
					if (n.classList?.contains("m-jump-glow")) window.__pulses++;
				}
			}
		});
		window.__mo.observe(document.body, { childList: true, subtree: true });

		window.__readerScrollY = -1;
		window.__scrollEnded = false;
		document.querySelector('.map-item[data-item="d-O2.KR1.W4"]').click();
		window.addEventListener("scroll", () => {
			window.scrollTo(0, document.documentElement.scrollHeight);
			window.__readerScrollY = Math.round(window.scrollY);
			window.addEventListener("scrollend", () => { window.__scrollEnded = true; }, { once: true });
		}, { once: true, passive: true });
	})()`)
	page.Wait(t, `window.__scrollEnded === true`)
	page.Eval(t, `new Promise((r) => setTimeout(r, 250))`)
	if got := page.EvalString(t, `(() => {
		window.__mo.disconnect();
		const bad = [];
		const curY = Math.round(window.scrollY);
		if (window.__readerScrollY <= 0) bad.push("reader-did-not-scroll:" + window.__readerScrollY);
		if (Math.abs(curY - window.__readerScrollY) > 2) bad.push("pulled-away:cur=" + curY + ",want=" + window.__readerScrollY);
		if (window.__glides.length !== 1) bad.push("glides=" + window.__glides.length);
		if (window.__pulses !== 0) bad.push("pulses=" + window.__pulses);
		if (document.querySelectorAll(".m-jump, .m-jump-glow").length !== 0) bad.push("leftover-mark");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("jump did not yield to window.scrollTo: %s", got)
	}
	page.AssertClean(t)
}
