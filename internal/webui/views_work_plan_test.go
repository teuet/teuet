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
		for (const selector of [".o-num", ".kr-figure", ".w-handle", ".rail-num"]) {
			if (style(selector).fontFamily !== style(".o-title").fontFamily) errors.push(selector + " font");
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
