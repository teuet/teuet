package webui_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func checkWorkPlanStyles(t *testing.T, browser *cdp.Page) {
	t.Helper()
	browser.Wait(t, `document.querySelectorAll(".w-early .w-mark").length === 2`)
	got := browser.EvalString(t, `(() => {
		const errors = [];
		const style = selector => getComputedStyle(document.querySelector(selector));
		const rate = document.querySelector('[data-key="kr:kr-1-3"] .planning').textContent;
		if (!rate.includes("Expected today 0.999 · Difference −0.001")) errors.push(rate);
		for (const selector of ['.map-summary .map-count[data-state="running"] .rail-glyph', '.map-legend .rail-glyph', '.w-row[data-landed="true"] .glyph']) {
			const el = document.querySelector(selector);
			if (el && getComputedStyle(el).animationIterationCount === "infinite") errors.push(selector + " pulses");
		}
		const hex = color => "#" + color.match(/\d+/g).map(n => Number(n).toString(16).padStart(2, "0")).join("");
		const colors = [hex(style(".o-head").backgroundColor),
			...[...document.querySelectorAll(".w-early .w-mark")].map(mark => {
				const css = getComputedStyle(mark);
				if (!["400", "500", "600"].includes(css.fontWeight)) errors.push(mark.textContent + " weight " + css.fontWeight);
				return hex(css.color);
			})];
		return [...colors, ...errors].join("|");
	})()`)
	parts := strings.Split(got, "|")
	if len(parts) < 3 {
		t.Fatalf("board styles %s", got)
	}
	for _, failure := range parts[3:] {
		t.Error(failure)
	}
	for _, mark := range parts[1:3] {
		if ratio := contrast(mark, parts[0]); ratio < 4.5 {
			t.Errorf("mark %s contrast %.2f", mark, ratio)
		}
	}
}

// planBoard gives every goal a plan: full expected values, with reached as the value of each key result.
func planBoard(board *domain.BoardView, reached float64) {
	points := make([]domain.ExpectedPoint, 12)
	for i := range points {
		points[i] = domain.ExpectedPoint{On: fmt.Sprintf("2026-%02d-15", i+1), Value: float64(i)}
	}
	reading := func(v float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &v} }
	expected := &domain.Expected{Points: points, Setting: domain.Setting{By: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, At: board.AsOf}}
	plan := &domain.GoalPlan{TimeShare: reading(0.75), Reached: reading(reached), Target: reading(11), Expected: reading(8), Difference: new(reached - 8)}
	for i := range board.Lanes {
		lane := &board.Lanes[i]
		o := &lane.Objective
		o.StartsOn, o.DueOn, o.Expected, o.Plan = "2026-01-15", "2026-12-31", expected, plan
		o.Deadline = &domain.Deadline{DueOn: o.DueOn}
		for j := range lane.KeyResults {
			kr := &lane.KeyResults[j].Progress.KeyResult
			kr.StartsOn, kr.DueOn, kr.Expected, kr.Plan = o.StartsOn, o.DueOn, expected, plan
			kr.Deadline, kr.CurrentValue, kr.TargetValue = o.Deadline, fmt.Sprint(reached), "11"
		}
	}
}

// TestWorkPlanUpdatesInPlace: the words alone say how far a goal is from what was expected, and an
// update changes them without replacing the line, moving the focus or scrolling the page.
func TestWorkPlanUpdatesInPlace(t *testing.T) {
	t.Parallel()
	for _, width := range []int{1280, 390} {
		for _, theme := range []string{"light", "dark"} {
			t.Run(fmt.Sprintf("%s-%d", theme, width), func(t *testing.T) {
				t.Parallel()
				before, after := portalFixture(), portalFixture()
				planBoard(&before, 5)
				planBoard(&after, 9)
				for _, board := range []*domain.BoardView{&before, &after} {
					kr := &board.Lanes[0].KeyResults[2]
					rate := &kr.Progress.KeyResult
					plan := *rate.Plan
					plan.Reached.Value, plan.Expected.Value, plan.Difference = new(0.998), new(0.999), new(-0.001)
					rate.CurrentValue, rate.Plan = "0.998", &plan
					row := &kr.Rows[len(kr.Rows)-1]
					row.Pipeline = append(row.Pipeline,
						domain.PipelineStep{Stage: domain.StageRequirement, Status: domain.PipelinePassed},
						domain.PipelineStep{Stage: domain.StageDesign, Status: domain.PipelineWaitingHuman})
				}
				before.Lanes[1].Objective.Expected = nil
				before.Lanes[1].Objective.Plan = &domain.GoalPlan{TimeShare: domain.Reading[float64]{Unavailable: "starts_on_missing"},
					Expected: domain.Reading[float64]{Unavailable: "expected_missing"}}
				before.Lanes[1].Objective.StartsOn = ""
				h := newWorkShell(t, before)
				browser, cancel := workBrowser(t)
				defer cancel()
				browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": theme}}}, nil)
				setViewport(t, browser, width, 900, width == 390)
				browser.Navigate(t, h.srv.URL+"/#/work")
				line := `document.querySelector('[data-key="kr:kr-1-2"] .kr-band-inner > .planning')`
				browser.Wait(t, line+`?.textContent.includes("75% of time passed · Current 5 · Target 11 · Expected today 8 · Difference −3 · Expected values set by alice (human) on 2026-12-15")`)
				browser.Wait(t, `document.querySelectorAll(".o-head > .planning")[1]?.textContent === "Start unknown · Due 2026-12-31 · No expected values given"`)
				checkWorkPlanStyles(t, browser)
				browser.Eval(t, `(() => { const band = document.querySelector('[data-key="kr:kr-1-2"] .kr-band'); band.focus(); band.scrollIntoView({ block: "center", behavior: "instant" });
					window.__line = `+line+`; })()`)
				// The header turns compact after a scroll; the place counts once two frames agree on it.
				browser.Wait(t, `new Promise((done) => { const top = () => Math.round(document.querySelector('[data-key="kr:kr-1-2"] .kr-band').getBoundingClientRect().top);
					const first = top(); setTimeout(() => done((window.__top = top()) === first && window.__top < innerHeight && window.__top > 0), 300); })`)
				if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
					if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("plan-%s-%d.png", theme, width)), browser.Screenshot(t), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				h.serve(after)
				h.push()
				browser.Wait(t, line+`.textContent.includes("Current 9 · Target 11 · Expected today 8 · Difference +1")`)
				if got := browser.EvalString(t, `(() => { const band = document.querySelector('[data-key="kr:kr-1-2"] .kr-band');
					return JSON.stringify([`+line+` === window.__line, document.activeElement === band, Math.round(band.getBoundingClientRect().top) - window.__top,
						[document.documentElement, ...document.querySelectorAll(".work-main, .o-head, .planning")].filter((e) => e.scrollWidth > e.clientWidth).map((e) => e.className + e.scrollWidth + ">" + e.clientWidth).join()]); })()`); got != `[true,true,0,""]` {
					t.Errorf("[same line, focus kept, pixels moved, overflow] = %s", got)
				}
				browser.AssertClean(t)
			})
		}
	}
}

func overviewFixture(behind bool) domain.BoardView {
	board := portalFixture()
	reading := func(v float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &v} }
	expectedBy := domain.Setting{By: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, At: board.AsOf}
	// Objective 1: active expectation, behind or caught up depending on argument.
	reached := 1.0
	if !behind {
		reached = 2.0
	}
	o1 := &board.Lanes[0].Objective
	o1.StartsOn, o1.DueOn = "2026-01-15", "2026-12-31"
	o1.Expected = &domain.Expected{
		Points:  []domain.ExpectedPoint{{On: "2026-01-15", Value: 0}, {On: "2026-12-31", Value: 3}},
		Setting: expectedBy,
	}
	o1.Plan = &domain.GoalPlan{
		TimeShare:  reading(0.75),
		Reached:    reading(reached),
		Target:     reading(3),
		Expected:   reading(2),
		Difference: new(reached - 2),
		Behind:     &behind,
	}
	// Objective 2: neutral, start unknown, no expectation.
	o2 := &board.Lanes[1].Objective
	o2.StartsOn, o2.DueOn, o2.Expected = "", "2026-12-31", nil
	o2.Plan = &domain.GoalPlan{
		TimeShare: domain.Reading[float64]{Unavailable: "starts_on_missing"},
		Reached:   reading(0),
		Target:    reading(2),
		Expected:  domain.Reading[float64]{Unavailable: "expected_missing"},
	}
	// Objective 3: expired expectation (older than its last point -> Behind is nil -> no judgement).
	lane3 := board.Lanes[1]
	lane3.Objective.ID = "obj-3"
	lane3.Objective.Handle = domain.Handle{Handle: "O3"}
	lane3.Objective.Title = "Expired expectation stays neutral"
	lane3.Objective.StartsOn, lane3.Objective.DueOn = "2026-01-01", "2026-11-30"
	lane3.Objective.Expected = &domain.Expected{
		Points:  []domain.ExpectedPoint{{On: "2026-01-01", Value: 0}, {On: "2026-11-30", Value: 2}},
		Setting: expectedBy,
	}
	lane3.Objective.Plan = &domain.GoalPlan{
		TimeShare:  reading(1.0),
		Reached:    reading(1),
		Target:     reading(2),
		Expected:   reading(2),
		Difference: new(-1.0),
		Behind:     nil,
	}
	lane3.Outcome = domain.TreeOutcome{KRs: 2, Achieved: 1, InProgress: 1}
	lane3.KeyResults = nil
	board.Lanes = append(board.Lanes, lane3)
	// L0 averages only O1 and O3 because O2 has no expectation today.
	board.ExpectedObjectives = 2
	board.Plan = domain.GoalPlan{
		TimeShare: reading(0.875), Reached: reading(reached + 1), Target: reading(5),
		Expected: reading(4), Difference: new(reached - 3),
	}

	// Make Review the clear peak stage and add blocked_by + at-risk people.
	for i := range board.Lanes[0].KeyResults {
		for j := range board.Lanes[0].KeyResults[i].Rows {
			r := &board.Lanes[0].KeyResults[i].Rows[j]
			if r.State != domain.DossierConfirmed && r.State != domain.DossierCancelled && r.State != domain.DossierParked {
				r.Headline.Stage = domain.StageReview
				r.Headline.BlockedBy = []string{"O1.KR1.W1"}
			}
		}
	}
	board.People = []domain.PersonStatus{
		{Member: "alice", AtRisk: true, RiskReasons: []string{"overdue"}},
		{Member: "bob", AtRisk: false},
	}
	fillOverview(&board)
	return board
}

// TestWorkLeftColumnNavigationAndPlanBox verifies the ~220px left column across light/dark and 1280/390:
// compact plan summary at top with L0 values only ("unknown" when missing, red deficit only when L0 sets
// plan.behind, neutral time tick when only dates are known), all objectives in order with state dot/diff/meter,
// shortcuts (Needs you -> #/activity/decisions, What holds now -> .known-strip), no items in the left column,
// no old .plan-overview table, and below 900px a closed one-line plan summary above the row of chips with the
// first goal map link still inside the 390x844 phone screen.
func TestWorkLeftColumnNavigationAndPlanBox(t *testing.T) {
	t.Parallel()
	for _, width := range []int{1280, 390} {
		for _, theme := range []string{"light", "dark"} {
			t.Run(fmt.Sprintf("%s-%d", theme, width), func(t *testing.T) {
				t.Parallel()
				before := overviewFixture(true)
				before.Known = &domain.KnownPage{
					Version: 1,
					Entries: []domain.KnownEntry{{ID: "K1", Text: "Hold releases during freeze", Source: "person", Whose: "alice", Date: "2026-12-30"}},
				}
				after := overviewFixture(false)
				after.Known = before.Known
				h := newWorkShell(t, before)
				browser, cancel := workBrowser(t)
				defer cancel()
				browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": theme}}}, nil)
				setViewport(t, browser, width, 844, width == 390)
				browser.Navigate(t, h.srv.URL+"/#/work")
				browser.Wait(t, `document.querySelectorAll(".work-rail .rail-entry").length === 3 && document.querySelector('.w-row[data-landed="false"] .w-track') !== null`)

				if width == 390 {
					closed := browser.EvalString(t, `(() => {
						const box = document.querySelector(".plan-box");
						const det = box.querySelector("details.plan-box-details");
						const sum = box.querySelector(".plan-box-summary");
						const firstLinkTop = Math.round(document.querySelector(".map-item").getBoundingClientRect().top);
						return JSON.stringify([det.open, box.getBoundingClientRect().height <= 40, sum.textContent.includes("2/7"), sum.textContent.includes("1 objective behind"), firstLinkTop < 844, firstLinkTop]);
					})()`)
					if !strings.HasPrefix(closed, `[false,true,true,true,true,`) {
						t.Fatalf("phone closed plan summary = %s, want [false,true,true,true,true,<top>]", closed)
					}
					browser.Click(t, ".plan-box .plan-box-summary")
					browser.Wait(t, `document.querySelector(".plan-box details.plan-box-details").open === true`)
				} else if open := browser.EvalString(t, `String(document.querySelector(".plan-box details.plan-box-details").open)`); open != "true" {
					t.Fatalf("desktop plan summary open = %s, want true", open)
				}

				got := browser.EvalString(t, fmt.Sprintf(`(() => {
					const errors = [];
					const rail = document.querySelector(".work-rail");
					if (document.querySelector(".plan-overview")) errors.push("old plan-overview still present");
					if (rail.querySelector(".w-row")) errors.push("item row inside left column");
					const box = rail.querySelector(".plan-box");
					for (const title of box.querySelectorAll(".plan-title, .plan-sum-title")) {
						if (!title.checkVisibility()) continue;
						const css = getComputedStyle(title);
						if (css.fontWeight !== "600" || css.letterSpacing === "normal" || Math.abs(parseFloat(css.letterSpacing) + 0.012 * parseFloat(css.fontSize)) > 0.001)
							errors.push(title.className + " tracking " + css.letterSpacing);
					}
					for (const figure of document.querySelectorAll(".plan-time, .plan-kv, .changed, .chip-needs, .chip-running")) {
						if (!getComputedStyle(figure).fontFamily.includes("Mono")) errors.push(figure.className + " font");
					}
					const fill = getComputedStyle(rail.querySelector(".rail-meter-fill"));
					if (fill.boxShadow === "none" || !fill.backgroundImage.includes("gradient")) errors.push("flat objective meter");
					if (box.querySelector(".plan-fig").textContent !== "2/7") errors.push("plan fig: " + box.querySelector(".plan-fig").textContent);
					if (box.querySelector(".plan-verdict-val").textContent !== "unknown") errors.push("plan verdict: " + box.querySelector(".plan-verdict-val").textContent);
					if (box.querySelector(".plan-behind").textContent !== "1 objective behind") errors.push("plan behind: " + box.querySelector(".plan-behind").textContent);
					if (!box.querySelector(".plan-meter-deficit").hidden) errors.push("mixed plan should not draw red deficit");
					if (!box.querySelector(".plan-meter-tick").hidden) errors.push("partial time tick: " + box.querySelector(".plan-meter-tick").style.left);
					if (!box.querySelector(".plan-time").textContent.includes("unknown")) errors.push("plan time: " + box.querySelector(".plan-time").textContent);
					if (!box.querySelector(".plan-expected").textContent.includes("unknown")) errors.push("plan expected: " + box.querySelector(".plan-expected").textContent);
					const blocker = box.querySelector(".plan-blocker");
					if (blocker.hidden || !blocker.textContent.includes("O1.KR1.W1")) errors.push("plan blocker: " + blocker.textContent);

					const o1 = rail.querySelector('[data-target="o:%s"]');
					const o2 = rail.querySelector('[data-target="o:%s"]');
					const o3 = rail.querySelector('[data-target="o:%s"]');
					// O1: active expectation, behind -> diff −1, tick + red deficit.
					if (o1.querySelector(".rail-diff").textContent !== "−1") errors.push("o1 diff: " + o1.querySelector(".rail-diff").textContent);
					if (o1.querySelector(".rail-meter-tick").hidden) errors.push("o1 tick hidden");
					if (o1.querySelector(".rail-meter-deficit").hidden) errors.push("o1 deficit hidden");
					// O2: start unknown, no expectation -> unknown, no tick, no deficit.
					if (o2.querySelector(".rail-diff").textContent !== "unknown") errors.push("o2 diff: " + o2.querySelector(".rail-diff").textContent);
					if (!o2.querySelector(".rail-meter-tick").hidden) errors.push("o2 tick shown");
					if (!o2.querySelector(".rail-meter-deficit").hidden) errors.push("o2 deficit shown");
					// O3: expired expectation (Behind == nil) -> preserves measured difference in neutral ink, expected tick, no red deficit.
					if (o3.querySelector(".rail-diff").textContent !== "−1") errors.push("o3 diff: " + o3.querySelector(".rail-diff").textContent);
					if (o3.querySelector(".rail-diff").dataset.tone !== "neutral") errors.push("o3 tone: " + o3.querySelector(".rail-diff").dataset.tone);
					if (o3.querySelector(".rail-meter-tick").hidden) errors.push("o3 expected tick hidden");
					if (!o3.querySelector(".rail-meter-deficit").hidden) errors.push("o3 expired deficit shown");

					// Shortcuts: Waiting for a person links to #/activity/decisions, What holds now shows count 1.
					const needs = rail.querySelector('[data-shortcut="needs"]');
					const known = rail.querySelector('[data-shortcut="known"]');
					if (!needs || !needs.getAttribute("href").endsWith("#/activity/decisions")) errors.push("needs shortcut href");
					if (needs.querySelector(".rail-shortcut-label").textContent !== "Waiting for a person") errors.push("needs label: " + needs.querySelector(".rail-shortcut-label").textContent);
					if (!known || known.hidden || known.querySelector(".rail-shortcut-count").textContent !== "1") errors.push("known shortcut");

					if (%d === 1280) {
						const w = rail.getBoundingClientRect().width;
						if (w < 200 || w > 240) errors.push("rail width=" + w);
					}
					const overflow = [document.documentElement, box].filter((e) => e.scrollWidth > e.clientWidth);
					if (overflow.length) errors.push("overflow: " + overflow.map((e) => e.className).join(","));
					for (const node of rail.querySelectorAll(".plan-fig, .plan-verdict-val, .plan-time, .rail-diff, .rail-num")) {
						const fw = getComputedStyle(node).fontWeight;
						if (!["400", "500", "600"].includes(fw)) errors.push(node.className + " weight " + fw);
					}
					const hex = color => "#" + color.match(/\d+/g).slice(0, 3).map(n => Number(n).toString(16).padStart(2, "0")).join("");
					const surfaceNode = %d === 390 ? box.querySelector(".plan-box-body") : box;
					const bg = hex(getComputedStyle(surfaceNode).backgroundColor);
					const inks = [".plan-title", ".plan-fig", ".plan-verdict-val", ".plan-time", ".plan-behind", ".plan-blocker"].map((s) => hex(getComputedStyle(box.querySelector(s)).color));
					return JSON.stringify({ bg, inks, errors });
				})()`, before.Lanes[0].Objective.ID, before.Lanes[1].Objective.ID, before.Lanes[2].Objective.ID, width, width))
				if strings.Contains(got, `"errors":["`) {
					t.Fatalf("left column assertions failed: %s", got)
				}
				if parts := strings.Split(got, `"inks":[`); len(parts) == 2 {
					bgStart := strings.Index(got, `"bg":"#`)
					bgHex := got[bgStart+6 : bgStart+13]
					rawInks := strings.Split(strings.Split(parts[1], "]")[0], ",")
					for _, raw := range rawInks {
						ink := strings.Trim(raw, `"`)
						if ratio := contrast(ink, bgHex); ratio < 4.5 {
							t.Errorf("plan summary ink %s on %s contrast %.2f < 4.5", ink, bgHex, ratio)
						}
					}
				}

				// Live update: keyed objective node and details open state survive updates.
				o2Target := "o:" + string(before.Lanes[1].Objective.ID)
				o1Target := "o:" + string(before.Lanes[0].Objective.ID)
				browser.Eval(t, fmt.Sprintf(`(() => {
					const o2 = document.querySelector('.work-rail [data-target="%s"]');
					o2.focus();
					window.__railO2 = o2;
				})()`, o2Target))
				h.serve(after)
				h.push()
				browser.Wait(t, fmt.Sprintf(`document.querySelector('.work-rail [data-target="%s"] .rail-diff')?.textContent === "±0"`, o1Target))
				if kept := browser.EvalString(t, fmt.Sprintf(`(() => {
					const det = document.querySelector(".plan-box details.plan-box-details");
					const o2 = document.querySelector('.work-rail [data-target="%s"]');
					const o1 = document.querySelector('.work-rail [data-target="%s"]');
					return JSON.stringify([det.open, o2 === window.__railO2, document.activeElement === window.__railO2, o1.querySelector(".rail-meter-deficit").hidden]);
				})()`, o2Target, o1Target)); kept != `[true,true,true,true]` {
					t.Errorf("[details open kept, same entry, focus kept, deficit hidden] = %s", kept)
				}
				browser.AssertClean(t)
			})
		}
	}
}

// TestWorkLeftColumnFullPlanAndEdgeCases covers a plan where every open objective has expected values
// (combined signed difference, expected tick, red deficit, shared time passed) and edge cases where
// expected > target (including 0 of 0).
func TestWorkLeftColumnFullPlanAndEdgeCases(t *testing.T) {
	t.Parallel()
	reading := func(v float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &v} }
	behind := true
	board := overviewFixture(true)
	board.Lanes = board.Lanes[:2]
	// O1: 0 of 0 met, expected 1 -> tick at 100%, deficit 0..100%.
	o1 := &board.Lanes[0].Objective
	o1.Plan = &domain.GoalPlan{
		TimeShare: reading(0.5), Reached: reading(0), Target: reading(0),
		Expected: reading(1), Difference: new(-1.0), Behind: &behind,
	}
	board.Lanes[0].Outcome = domain.TreeOutcome{}
	// O2: 1 of 1 met, expected 2 -> tick at 100%, deficit 50..100%.
	o2 := &board.Lanes[1].Objective
	o2.StartsOn = "2026-01-15"
	o2.Expected = o1.Expected
	o2.Plan = &domain.GoalPlan{
		TimeShare: reading(0.5), Reached: reading(1), Target: reading(1),
		Expected: reading(2), Difference: new(-1.0), Behind: &behind,
	}
	board.Lanes[1].Outcome = domain.TreeOutcome{KRs: 1, Achieved: 1}
	board.ExpectedObjectives = 2
	board.Plan = domain.GoalPlan{
		TimeShare:  reading(0.5),
		Reached:    reading(1),
		Target:     reading(1),
		Expected:   reading(3),
		Difference: new(-2.0),
	}
	fillOverview(&board)

	h := newWorkShell(t, board)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".work-rail .rail-entry").length === 2 && !document.querySelector(".plan-verdict-val[data-counting]")`)
	got := browser.EvalString(t, fmt.Sprintf(`(() => {
		const box = document.querySelector(".plan-box");
		const check = (target) => {
			const r = document.querySelector('.work-rail [data-target="' + target + '"]');
			const tick = r.querySelector(".rail-meter-tick");
			const def = r.querySelector(".rail-meter-deficit");
			return [!tick.hidden, tick.style.left, !def.hidden, def.style.left, def.style.width];
		};
		return JSON.stringify([
			box.querySelector(".plan-verdict-val").textContent,
			box.querySelector(".plan-verdict-val").dataset.tone,
			box.querySelector(".plan-behind").textContent,
			box.querySelector(".plan-time").textContent,
			box.querySelector(".plan-meter-deficit").hidden,
			check("o:%s"),
			check("o:%s"),
		]);
	})()`, board.Lanes[0].Objective.ID, board.Lanes[1].Objective.ID))
	if got != `["−2","neutral","2 objectives behind","Time passed 50%",true,[true,"100%",true,"0%","100%"],[true,"100%",true,"50%","50%"]]` {
		t.Errorf("full plan + edge meter marks = %s", got)
	}

	// With no expectations L0's time share covers every open objective.
	for i := range board.Lanes {
		o := &board.Lanes[i].Objective
		o.Expected = nil
		o.Plan = &domain.GoalPlan{TimeShare: reading(0.5), Reached: o.Plan.Reached, Target: o.Plan.Target}
	}
	board.ExpectedObjectives = 0
	board.Plan = domain.GoalPlan{TimeShare: reading(0.5)}
	fillOverview(&board)
	// Another member's approval counts on the board but appears as waiting for this reader.
	board.Counts = domain.BoardCounts{Person: 1}
	board.Status = []domain.StatusLine{
		{Group: "waiting", Member: "bob", DossierID: "d-O1.KR2.W8", Handle: "O1.KR2.W8", Why: "decision", Next: "approve", Since: board.AsOf},
	}
	h.serve(board)
	h.push()
	browser.Wait(t, `document.querySelector(".plan-verdict-val").textContent === "unknown"`)
	got = browser.EvalString(t, `(() => {
		const tick = document.querySelector(".plan-meter-tick");
		return JSON.stringify([document.querySelector(".plan-time").textContent, tick.hidden, tick.dataset.kind, tick.style.left,
			document.querySelector('[data-shortcut="needs"] .rail-shortcut-count').textContent]);
	})()`)
	if got != `["Time passed 50%",false,"time","50%","0"]` {
		t.Errorf("dates only and another member's approval = %s", got)
	}
	browser.AssertClean(t)
}

// TestWorkLeftColumnReviewFindings covers dependency-blocked vs overdue-done glyphs, non-colour
// running vs waiting-for-a-person distinction, K4 plan-wide difference/timeShare without browser
// synthesis, waiting-for-a-person shortcut scope, and phone jump + active marker below sticky nav.
func TestWorkLeftColumnReviewFindings(t *testing.T) {
	t.Parallel()
	reading := func(v float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &v} }
	behindTrue, behindFalse := true, false

	// Part 1: desktop glyphs, K4 plan summary (+1 and -1 => ±0 neutral + 1 objective behind, no invented timeShare),
	// and the reader's decisions, including reactivation of a parked item.
	board := workBoard([]wObj{
		{title: "Running objective", krs: []wKR{{title: "KR1", items: []wItem{
			{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Active run"},
			{state: domain.DossierParked, title: "Paused work"},
		}}}},
		{title: "Person objective", krs: []wKR{{title: "KR2", items: []wItem{{state: domain.DossierDelivered, needs: true, title: "Needs approval"}}}}},
		{title: "Blocked objective", krs: []wKR{{title: "KR3", items: []wItem{{state: domain.DossierOpen, title: "Waits on dep"}}}}},
		{title: "Done overdue objective", krs: []wKR{{title: "KR4", closed: true, items: landed(1)}}},
	})
	board.Lanes[0].Counts = domain.BoardCounts{Running: 1, Queued: 1}
	board.Lanes[1].Counts = domain.BoardCounts{Person: 1}
	board.Lanes[2].Counts = domain.BoardCounts{Blocked: 1}
	board.Lanes[2].KeyResults[0].Rows[0].Headline = domain.CellHeadline{Kind: "waitingOn", WaitingOn: domain.WaitDeps, BlockedBy: []string{"O1.KR1.W1"}}
	board.Lanes[3].Status = domain.ObjectiveDone
	board.Lanes[3].Counts = domain.BoardCounts{Landed: 1}
	board.Counts = domain.BoardCounts{Running: 1, Person: 1, Queued: 1, Blocked: 1, Landed: 1}
	board.Status = []domain.StatusLine{
		{Group: "needs_you", DossierID: "d-O1.KR1.W2", Handle: "O1.KR1.W2", Title: "Paused work", Why: "parked", Next: "reactivate", Since: board.AsOf},
		{Group: "supervisor", DossierID: "d-O2.KR1.W1", Handle: "O2.KR1.W1", Title: "With supervisor", Why: "decision", Since: board.AsOf},
	}

	// Give all 4 open objectives expectations: O1 is +1 (behind=false), O2 is -1 (behind=true), O3 is ±0, O4 is done+overdue.
	// Leave board.Plan.TimeShare unavailable even though individual objectives have 0.500 and 0.504.
	expectedBy := domain.Setting{By: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, At: board.AsOf}
	exp := &domain.Expected{Points: []domain.ExpectedPoint{{On: "2026-01-01", Value: 0}, {On: "2026-12-31", Value: 2}}, Setting: expectedBy}
	board.Lanes[0].Objective.Expected = exp
	board.Lanes[0].Objective.Plan = &domain.GoalPlan{TimeShare: reading(0.500), Reached: reading(2), Target: reading(2), Expected: reading(1), Difference: new(1.0), Behind: &behindFalse}
	board.Lanes[1].Objective.Expected = exp
	board.Lanes[1].Objective.Plan = &domain.GoalPlan{TimeShare: reading(0.504), Reached: reading(0), Target: reading(2), Expected: reading(1), Difference: new(-1.0), Behind: &behindTrue}
	board.Lanes[2].Objective.Expected = exp
	board.Lanes[2].Objective.Plan = &domain.GoalPlan{TimeShare: reading(0.500), Reached: reading(1), Target: reading(2), Expected: reading(1), Difference: new(0.0), Behind: &behindFalse}
	board.Lanes[3].Objective.Expected = exp
	board.Lanes[3].Objective.Plan = &domain.GoalPlan{TimeShare: reading(0.500), Reached: reading(1), Target: reading(1), Expected: reading(2), Difference: new(-1.0), Behind: &behindTrue}
	board.ExpectedObjectives = 4
	board.Plan = domain.GoalPlan{
		TimeShare:  domain.Reading[float64]{Unavailable: "starts_on_missing"},
		Reached:    reading(4),
		Target:     reading(7),
		Expected:   reading(4),
		Difference: new(0.0),
	}
	fillOverview(&board)
	board.Overview.BehindCount = 1

	h := newWorkShell(t, board)
	t.Run("desktop", func(t *testing.T) {
		browser, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, browser, 1280, 900, false)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".work-rail .rail-entry").length === 4`)

		got := browser.EvalString(t, fmt.Sprintf(`(() => {
		const rail = document.querySelector(".work-rail");
		const entry = (id) => rail.querySelector('[data-target="o:' + id + '"]');
		const e1 = entry(%q), e2 = entry(%q), e3 = entry(%q), e4 = entry(%q);
		const bg1 = getComputedStyle(e1.querySelector(".rail-glyph")).backgroundImage;
		const bg2 = getComputedStyle(e2.querySelector(".rail-glyph")).backgroundImage;
		const box = rail.querySelector(".plan-box");
		const needs = rail.querySelector('[data-shortcut="needs"]');
		return JSON.stringify({
			states: [e1, e2, e3, e4].map((e) => e.querySelector(".rail-glyph").dataset.state),
			labels: [e1.querySelector(".rail-state").textContent, e2.querySelector(".rail-state").textContent],
			titlesDistinct: e1.title.includes("running") && e2.title.includes("waiting for a person"),
			shapesDistinct: bg1 !== bg2 && bg2.includes("gradient"),
			verdict: box.querySelector(".plan-verdict-val").textContent,
			verdictTone: box.querySelector(".plan-verdict-val").dataset.tone,
			behind: box.querySelector(".plan-behind").textContent,
			timeText: box.querySelector(".plan-time").textContent,
			needsCount: needs.querySelector(".rail-shortcut-count").textContent,
		});
	})()`, board.Lanes[0].Objective.ID, board.Lanes[1].Objective.ID, board.Lanes[2].Objective.ID, board.Lanes[3].Objective.ID))
		want := `{"states":["running","needs","blocked","done"],"labels":["running","waiting for a person"],"titlesDistinct":true,"shapesDistinct":true,"verdict":"±0","verdictTone":"neutral","behind":"1 objective behind","timeText":"Time passed: unknown","needsCount":"2"}`
		if got != want {
			t.Errorf("desktop review checks =\n %s\nwant\n %s", got, want)
		}

		browser.AssertClean(t)
	})

	// Part 2: phone 390x844 — tapping O2 highlights O2 (closed plan), and opening plan + tapping O2
	// still places O2's heading below the sticky navigation and highlights O2.
	t.Run("phone-jump", func(t *testing.T) {
		phoneBoard := workBoard([]wObj{
			{title: "Objective One", krs: []wKR{{title: "KR 1.1", items: landed(6)}, {title: "KR 1.2", items: landed(6)}}},
			{title: "Objective Two", krs: []wKR{{title: "KR 2.1", items: landed(6)}, {title: "KR 2.2", items: landed(6)}}},
			{title: "Objective Three", krs: []wKR{{title: "KR 3.1", items: landed(6)}, {title: "KR 3.2", items: landed(6)}}},
		})
		fillOverview(&phoneBoard)
		h.serve(phoneBoard)
		phoneBrowser, cancelPhone := workBrowser(t)
		defer cancelPhone()
		setViewport(t, phoneBrowser, 390, 844, true)
		phoneBrowser.Navigate(t, h.srv.URL+"/#/work")
		phoneBrowser.Wait(t, `document.querySelectorAll(".work-rail .rail-entry").length === 3`)

		o2Target := "o:" + string(phoneBoard.Lanes[1].Objective.ID)
		phoneBrowser.Click(t, fmt.Sprintf(`.work-rail [data-target="%s"]`, o2Target))
		phoneBrowser.Wait(t, fmt.Sprintf(`document.querySelector('.work-rail [data-target="%s"]')?.getAttribute("aria-current") === "location"`, o2Target))
		closedCheck := phoneBrowser.EvalString(t, fmt.Sprintf(`(() => {
			const rail = document.querySelector(".work-rail").getBoundingClientRect();
			const head = document.querySelector('.o-block[data-key="%s"] > .o-head').getBoundingClientRect();
			return JSON.stringify([head.top >= rail.bottom - 1, Math.round(head.top), Math.round(rail.bottom)]);
		})()`, o2Target))
		if !strings.HasPrefix(closedCheck, `[true,`) {
			t.Errorf("phone closed tap O2 clearance = %s", closedCheck)
		}

		// Open the plan summary, scroll back to top, then tap O2 again.
		phoneBrowser.Eval(t, `window.scrollTo({ top: 0, behavior: "instant" })`)
		phoneBrowser.Click(t, ".plan-box .plan-box-summary")
		phoneBrowser.Wait(t, `document.querySelector(".plan-box details.plan-box-details").open === true`)
		phoneBrowser.Click(t, fmt.Sprintf(`.work-rail [data-target="%s"]`, o2Target))
		phoneBrowser.Wait(t, fmt.Sprintf(`document.querySelector('.work-rail [data-target="%s"]')?.getAttribute("aria-current") === "location"`, o2Target))
		openCheck := phoneBrowser.EvalString(t, fmt.Sprintf(`(() => {
			const rail = document.querySelector(".work-rail").getBoundingClientRect();
			const head = document.querySelector('.o-block[data-key="%s"] > .o-head').getBoundingClientRect();
			return JSON.stringify([head.top >= rail.bottom - 1, Math.round(head.top), Math.round(rail.bottom)]);
		})()`, o2Target))
		if !strings.HasPrefix(openCheck, `[true,`) {
			t.Errorf("phone open tap O2 clearance = %s", openCheck)
		}
		phoneBrowser.AssertClean(t)
	})
}

// TestWorkLeftColumnLargeLedger exercises the left column with real-scale data (13 objectives,
// 100 key results, one KR with 665 items) across 1440, 1280 and 390 px in both themes.
func TestWorkLeftColumnLargeLedger(t *testing.T) {
	t.Parallel()
	reading := func(v float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &v} }
	objs := make([]wObj, 13)
	for i := range objs {
		nKRs := 8
		if i == 12 {
			nKRs = 4 // 12*8 + 4 = 100 KRs
		}
		krs := make([]wKR, nKRs)
		for j := range krs {
			title := fmt.Sprintf("Key result %d.%d", i+1, j+1)
			switch {
			case i == 0 && j == 0:
				items := make([]wItem, 665)
				for k := range items {
					items[k] = wItem{state: domain.DossierConfirmed, title: fmt.Sprintf("Landed item %d", k+1)}
				}
				items[0] = wItem{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Active verifier run"}
				items[1] = wItem{state: domain.DossierDelivered, needs: true, title: "Awaiting human approval"}
				krs[j] = wKR{title: "Large scale delivery (665 items)", items: items}
			case j < 2 && i < 6:
				krs[j] = wKR{title: title, items: landed(3), closed: true}
			case i == 1 && j == 2:
				krs[j] = wKR{title: title, items: []wItem{{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Running check"}}}
			case i == 2 && j == 2:
				krs[j] = wKR{title: title, items: []wItem{{state: domain.DossierDelivered, needs: true, title: "Needs decision"}}}
			default:
				krs[j] = wKR{title: title, items: landed(2)}
			}
		}
		objs[i] = wObj{title: fmt.Sprintf("Objective %d milestone delivery", i+1), krs: krs}
	}
	board := closeObjective(workBoard(objs), 12)
	expectedBy := domain.Setting{By: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, At: board.AsOf}
	behindTrue, behindFalse := true, false
	// O1: on pace; O2: behind expected; O3: dates only (neutral tick); O4..O12: unknown.
	board.Lanes[0].Objective.StartsOn, board.Lanes[0].Objective.DueOn = "2026-01-01", "2026-12-31"
	board.Lanes[0].Objective.Expected = &domain.Expected{Points: []domain.ExpectedPoint{{On: "2026-01-01", Value: 0}, {On: "2026-12-31", Value: 8}}, Setting: expectedBy}
	board.Lanes[0].Objective.Plan = &domain.GoalPlan{TimeShare: reading(0.5), Reached: reading(4), Target: reading(8), Expected: reading(4), Difference: new(0.0), Behind: &behindFalse}

	board.Lanes[1].Objective.StartsOn, board.Lanes[1].Objective.DueOn = "2026-01-01", "2026-12-31"
	board.Lanes[1].Objective.Expected = board.Lanes[0].Objective.Expected
	board.Lanes[1].Objective.Plan = &domain.GoalPlan{TimeShare: reading(0.5), Reached: reading(2), Target: reading(8), Expected: reading(5), Difference: new(-3.0), Behind: &behindTrue}

	board.Lanes[2].Objective.StartsOn, board.Lanes[2].Objective.DueOn = "2026-01-01", "2026-12-31"
	board.Lanes[2].Objective.Plan = &domain.GoalPlan{TimeShare: reading(0.6), Reached: reading(2), Target: reading(8), Expected: domain.Reading[float64]{Unavailable: "expected_missing"}}

	// Mark first 8 rows of the 665-item KR so the first-items budget works as L0 sends it.
	for idx := range board.Lanes[0].KeyResults[0].Rows {
		board.Lanes[0].KeyResults[0].Rows[idx].First = idx < 8
	}
	board.Status = []domain.StatusLine{
		{Group: "needs_you", Handle: "O1.KR1.W2", Title: "Awaiting human approval", Why: "decision", Since: board.AsOf},
		{Group: "running", Handle: "O1.KR1.W1", Title: "Active verifier run", Why: "running", Stage: domain.StageVerify, Since: board.AsOf},
	}
	board.Known = &domain.KnownPage{
		Version: 2,
		Entries: []domain.KnownEntry{{ID: "K1", Text: "Main branch stays green ahead of throughput", Source: "person", Whose: "alice", Date: "2026-12-30"}},
	}
	fillOverview(&board)

	h := newWorkShell(t, board)
	browser, cancel := workBrowser(t)
	defer cancel()
	for _, vp := range []struct {
		w, h   int
		mobile bool
	}{{1440, 900, false}, {1280, 900, false}, {390, 844, true}} {
		for _, theme := range []string{"light", "dark"} {
			browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": theme}}}, nil)
			setViewport(t, browser, vp.w, vp.h, vp.mobile)
			browser.Navigate(t, "about:blank")
			browser.Navigate(t, h.srv.URL+"/#/work")
			browser.Wait(t, `document.querySelectorAll(".work-rail .rail-entry").length === 13 && document.querySelector(".w-row a.w-title") !== null`)
			got := browser.EvalString(t, fmt.Sprintf(`(() => {
				const rail = document.querySelector(".work-rail");
				const overflow = document.documentElement.scrollWidth > document.documentElement.clientWidth;
				const firstTop = Math.round(document.querySelector(".map-item").getBoundingClientRect().top);
				return JSON.stringify([rail.querySelectorAll(".rail-entry").length, rail.querySelectorAll(".w-row").length, overflow, %d === 390 ? firstTop < 844 : true, firstTop]);
			})()`, vp.w))
			if !strings.HasPrefix(got, `[13,0,false,true,`) {
				t.Errorf("%s-%d large ledger = %s", theme, vp.w, got)
			}
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("work-left-%s-%d.png", theme, vp.w)), browser.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	browser.AssertClean(t)
}
