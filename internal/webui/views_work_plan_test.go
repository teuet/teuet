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
		for (const selector of ['.now-row[data-group="running"] .now-dot', '.cell[data-status="running"] .glyph']) {
			if (style(selector).animationIterationCount === "infinite") errors.push(selector + " pulses");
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

// TestWorkPlanOverview verifies the top-of-Work plan overview across light/dark and 1280/390:
// neutral by default, expectation mark/hatch/difference only when L0 sets plan.behind, expired
// expectations give no judgement, six stage totals align with the rows below, peak stage is
// underlined and named in text, top blocker sentence renders, and keyed rows/focus survive updates.
func TestWorkPlanOverview(t *testing.T) {
	t.Parallel()
	for _, width := range []int{1280, 390} {
		for _, theme := range []string{"light", "dark"} {
			t.Run(fmt.Sprintf("%s-%d", theme, width), func(t *testing.T) {
				t.Parallel()
				before := overviewFixture(true)
				after := overviewFixture(false)
				h := newWorkShell(t, before)
				browser, cancel := workBrowser(t)
				defer cancel()
				browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": theme}}}, nil)
				setViewport(t, browser, width, 900, width == 390)
				browser.Navigate(t, h.srv.URL+"/#/work")
				browser.Wait(t, `document.querySelectorAll(".plan-overview .ov-row").length === 4 && document.querySelector('.w-row[data-landed="false"] .w-track') !== null`)

				if width == 390 {
					// Phone starts closed as one short summary line so the first work row stays inside the first screen.
					closed := browser.EvalString(t, `(() => {
						const ov = document.querySelector(".plan-overview");
						const det = ov.querySelector("details.ov-details");
						const sum = ov.querySelector(".ov-summary");
						const firstRowTop = document.querySelector(".w-row a.w-title").getBoundingClientRect().top;
						return JSON.stringify([det.open, ov.getBoundingClientRect().height <= 44, sum.textContent.includes("2 of 7 met"), sum.textContent.includes("1 behind"), sum.textContent.includes("Most open work is in Review"), firstRowTop < 844]);
					})()`)
					if closed != `[false,true,true,true,true,true]` {
						t.Fatalf("phone closed overview = %s, want [false,true,true,true,true,true]", closed)
					}
					browser.Click(t, ".plan-overview .ov-summary")
					browser.Wait(t, `document.querySelector(".plan-overview details.ov-details").open === true`)
				} else if open := browser.EvalString(t, `String(document.querySelector(".plan-overview details.ov-details").open)`); open != "true" {
					t.Fatalf("desktop overview open = %s, want true", open)
				}

				got := browser.EvalString(t, fmt.Sprintf(`(() => {
					const errors = [];
					const ov = document.querySelector(".plan-overview");
					const all = ov.querySelector('[data-ov-key="ov:all"]');
					const o1 = ov.querySelector('[data-ov-key="ov:%s"]');
					const o2 = ov.querySelector('[data-ov-key="ov:%s"]');
					const o3 = ov.querySelector('[data-ov-key="ov:%s"]');
					if (!all.querySelector(".ov-num").textContent.includes("2 of 7 met")) errors.push("all num: " + all.querySelector(".ov-num").textContent);
					if (!ov.querySelector(".ov-peak").textContent.includes("Most open work is in Review")) errors.push("peak: " + ov.querySelector(".ov-peak").textContent);
					const peakCell = all.querySelector('.ov-stage[data-stage="review"]');
					if (peakCell.dataset.peak !== "true") errors.push("review not peak");
					if (!getComputedStyle(peakCell.querySelector(".ov-stage-val")).textDecorationLine.includes("underline")) errors.push("peak not underlined");
					for (const sel of [".ov-num", ".ov-diff", ".ov-stage-val"]) {
						const ff = getComputedStyle(o1.querySelector(sel)).fontFamily;
						if (!/IBM Plex Mono|mono/i.test(ff)) errors.push(sel + " fontFamily: " + ff);
					}

					// O1: active expectation, behind -> expected line, hatch, signed diff, estimate, author/date.
					if (o1.querySelector(".ov-diff").hidden || o1.querySelector(".ov-diff").textContent !== "−1") errors.push("o1 diff: " + o1.querySelector(".ov-diff").textContent);
					if (o1.querySelector(".ov-meter-expected").hidden) errors.push("o1 expected line hidden");
					if (o1.querySelector(".ov-meter-hatch").hidden) errors.push("o1 hatch hidden");
					const o1Pace = o1.querySelector(".ov-pace").textContent;
					for (const want of ["75%% of the time passed", "Estimate", "behind expected", "Expected today 2", "expected set by alice (human) on 2026-12-15"]) {
						if (!o1Pace.includes(want)) errors.push("o1 pace missing " + want + ": " + o1Pace);
					}

					// O2: neutral, start unknown, no expectation -> no line, no hatch, no diff, no "late".
					if (!o2.querySelector(".ov-diff").hidden) errors.push("o2 diff shown");
					if (!o2.querySelector(".ov-meter-expected").hidden) errors.push("o2 expected shown");
					if (!o2.querySelector(".ov-meter-hatch").hidden) errors.push("o2 hatch shown");
					if (!o2.querySelector(".ov-pace").textContent.includes("Start unknown")) errors.push("o2 pace: " + o2.querySelector(".ov-pace").textContent);
					if (/late/i.test(ov.textContent)) errors.push("word late present");

					// O3: expired expectation -> no judgement (no line, no hatch, no diff, no estimate).
					if (!o3.querySelector(".ov-diff").hidden) errors.push("o3 expired diff shown");
					if (!o3.querySelector(".ov-meter-expected").hidden) errors.push("o3 expired expected shown");
					if (!o3.querySelector(".ov-meter-hatch").hidden) errors.push("o3 expired hatch shown");
					if (o3.querySelector(".ov-pace").textContent.includes("Estimate")) errors.push("o3 expired marked estimate");

					// Top blocker sentence.
					const blocker = ov.querySelector(".ov-blocker").textContent;
					if (!blocker.includes("O1.KR1.W1 blocks") || !blocker.includes("alice")) errors.push("blocker: " + blocker);

					// Desktop and phone six-column alignment + phone stacking.
					const ovCols = [...all.querySelectorAll(".ov-stage")].map((n) => n.getBoundingClientRect().left + n.getBoundingClientRect().width / 2);
					const liveTrack = document.querySelector('.w-row[data-landed="false"] .w-track');
					const rowCols = [...liveTrack.querySelectorAll(".cell")].map((n) => n.getBoundingClientRect().left + n.getBoundingClientRect().width / 2);
					for (let i = 0; i < 6; i++) {
						if (Math.abs(ovCols[i] - rowCols[i]) > 1.5) errors.push("col " + i + " drift " + (ovCols[i] - rowCols[i]).toFixed(1));
					}
					if (%d === 390) {
						const fig = o1.querySelector(".ov-figure").getBoundingClientRect();
						const meter = o1.querySelector(".ov-meter").getBoundingClientRect();
						const pace = o1.querySelector(".ov-pace").getBoundingClientRect();
						if (fig.bottom > meter.top + 1 || meter.bottom > pace.top + 1) errors.push("phone not stacked");
						const tops = [...o1.querySelectorAll(".ov-stage")].map((n) => Math.round(n.getBoundingClientRect().top));
						if (new Set(tops).size !== 1) errors.push("phone stages not one row: " + tops.join(","));
					}

					// No horizontal overflow and weights stay in 400/500/600.
					const overflow = [document.documentElement, ov, ...ov.querySelectorAll(".ov-row")].filter((e) => e.scrollWidth > e.clientWidth);
					if (overflow.length) errors.push("overflow: " + overflow.map((e) => e.className).join(","));
					for (const node of ov.querySelectorAll(".ov-num, .ov-diff, .ov-pace, .ov-peak, .ov-blocker, .ov-stage-val")) {
						const w = getComputedStyle(node).fontWeight;
						if (!["400", "500", "600"].includes(w)) errors.push(node.className + " weight " + w);
					}
					const hex = color => "#" + color.match(/\d+/g).map(n => Number(n).toString(16).padStart(2, "0")).join("");
					const bg = hex(getComputedStyle(document.body).backgroundColor);
					const inks = [".ov-num", ".ov-pace", ".ov-peak", ".ov-blocker"].map((s) => hex(getComputedStyle(ov.querySelector(s)).color));
					return JSON.stringify({ bg, inks, errors });
				})()`, before.Lanes[0].Objective.ID, before.Lanes[1].Objective.ID, before.Lanes[2].Objective.ID, width))
				if strings.Contains(got, `"errors":["`) {
					t.Fatalf("overview assertions failed: %s", got)
				}
				// Verify >= 4.5:1 contrast on real background.
				if parts := strings.Split(got, `"inks":[`); len(parts) == 2 {
					bgStart := strings.Index(got, `"bg":"#`)
					bgHex := got[bgStart+6 : bgStart+13]
					rawInks := strings.Split(strings.Split(parts[1], "]")[0], ",")
					for _, raw := range rawInks {
						ink := strings.Trim(raw, `"`)
						if ratio := contrast(ink, bgHex); ratio < 4.5 {
							t.Errorf("overview ink %s on %s contrast %.2f < 4.5", ink, bgHex, ratio)
						}
					}
				}

				if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
					if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("overview-%s-%d.png", theme, width)), browser.Screenshot(t), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				// Live update: keyed node and keyboard focus survive even when a focused objective moves earlier in the list.
				o2Key := "ov:" + string(before.Lanes[1].Objective.ID)
				o1Key := "ov:" + string(before.Lanes[0].Objective.ID)
				after.Lanes[0], after.Lanes[1] = after.Lanes[1], after.Lanes[0]
				fillOverview(&after)
				browser.Eval(t, fmt.Sprintf(`(() => {
					const o2 = document.querySelector('.plan-overview [data-ov-key="%s"]');
					const link = o2.querySelector(".ov-link");
					link.focus();
					window.__ovRow = o2;
					window.__ovLink = link;
				})()`, o2Key))
				h.serve(after)
				h.push()
				browser.Wait(t, fmt.Sprintf(`document.querySelector('.plan-overview [data-ov-key="%s"] .ov-diff')?.textContent === "±0"`, o1Key))
				if kept := browser.EvalString(t, fmt.Sprintf(`(() => {
					const det = document.querySelector(".plan-overview details.ov-details");
					const o2 = document.querySelector('.plan-overview [data-ov-key="%s"]');
					const o1 = document.querySelector('.plan-overview [data-ov-key="%s"]');
					const rows = [...document.querySelectorAll(".plan-overview .ov-row")].map((n) => n.dataset.ovKey);
					return JSON.stringify([det.open, o2 === window.__ovRow, document.activeElement === window.__ovLink, rows[1] === "%s", o1.querySelector(".ov-meter-hatch").hidden]);
				})()`, o2Key, o1Key, o2Key)); kept != `[true,true,true,true,true]` {
					t.Errorf("[details open kept, same row, focus kept across move earlier, moved first, hatch hidden] = %s", kept)
				}
				browser.AssertClean(t)
			})
		}
	}
}

// TestWorkPlanOverviewEdgeCases covers drafting objectives where expected > target (including 0 of 0)
// and an unfiled-only board whose blocker sentence still renders.
func TestWorkPlanOverviewEdgeCases(t *testing.T) {
	t.Parallel()
	reading := func(v float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &v} }
	behind := true
	board := overviewFixture(true)
	// O1: 0 of 0 met, expected 1 -> line at 100%, hatch 0..100%.
	o1 := &board.Lanes[0].Objective
	o1.Plan = &domain.GoalPlan{
		TimeShare: reading(0.5), Reached: reading(0), Target: reading(0),
		Expected: reading(1), Difference: new(-1.0), Behind: &behind,
	}
	board.Lanes[0].Outcome = domain.TreeOutcome{}
	// O2: 1 of 1 met, expected 2 -> line at 100%, hatch 50..100%.
	o2 := &board.Lanes[1].Objective
	o2.StartsOn = "2026-01-15"
	o2.Expected = o1.Expected
	o2.Plan = &domain.GoalPlan{
		TimeShare: reading(0.5), Reached: reading(1), Target: reading(1),
		Expected: reading(2), Difference: new(-1.0), Behind: &behind,
	}
	board.Lanes[1].Outcome = domain.TreeOutcome{KRs: 1, Achieved: 1}
	fillOverview(&board)

	h := newWorkShell(t, board)
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".plan-overview .ov-row").length === 4`)
	got := browser.EvalString(t, fmt.Sprintf(`(() => {
		const check = (key) => {
			const r = document.querySelector('.plan-overview [data-ov-key="' + key + '"]');
			const mark = r.querySelector(".ov-meter-expected");
			const hatch = r.querySelector(".ov-meter-hatch");
			return [!mark.hidden, mark.style.left, !hatch.hidden, hatch.style.left, hatch.style.width];
		};
		return JSON.stringify([check("ov:%s"), check("ov:%s")]);
	})()`, board.Lanes[0].Objective.ID, board.Lanes[1].Objective.ID))
	if got != `[[true,"100%",true,"0%","100%"],[true,"100%",true,"50%","50%"]]` {
		t.Errorf("edge meter marks = %s", got)
	}

	// Unfiled-only board with a blocker still renders the blocker sentence.
	unfiledOnly := domain.BoardView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            board.AsOf,
		Unfiled: &domain.BoardLane{
			Objective: domain.Objective{ID: "unfiled", Title: "Unfiled"},
			KeyResults: []domain.BoardKR{{
				Progress: domain.KRProgress{KeyResult: domain.KeyResult{ID: "unfiled-kr", Title: "Unfiled"}},
				Rows: []domain.BoardCell{{
					DossierID: "d-u1", Handle: "W1", Label: "W1", Title: "Blocked unfiled",
					State:    domain.DossierOpen,
					Headline: domain.CellHeadline{Stage: domain.StageWork, BlockedBy: []string{"W0"}},
				}},
			}},
		},
	}
	fillOverview(&unfiledOnly)
	h.serve(unfiledOnly)
	h.push()
	browser.Wait(t, `document.querySelector(".plan-overview .ov-blocker")?.textContent.includes("W0 blocks 1 item")`)
	if got := browser.EvalString(t, `(() => {
		const ov = document.querySelector(".plan-overview");
		return JSON.stringify([!ov.hidden, ov.querySelector(".ov-head").hidden, ov.querySelector(".ov-rows").hidden, !ov.querySelector(".ov-blocker").hidden]);
	})()`); got != `[true,true,true,true]` {
		t.Errorf("unfiled-only overview visibility = %s", got)
	}
	browser.AssertClean(t)
}
