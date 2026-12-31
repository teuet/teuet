package webui_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func mapBoard() domain.BoardView {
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
	goals[0].krs[0] = wKR{title: "Builds run in parallel", items: append(landed(661),
		wItem{state: domain.DossierRunning, ago: time.Minute, title: "Build package"},
		wItem{state: domain.DossierRunning, ago: time.Hour, title: "Check release"},
		wItem{state: domain.DossierDelivered, needs: true, title: "Approve release"},
		wItem{state: domain.DossierOpen, wait: domain.WaitDeps, title: "Publish package"})}
	goals[0].krs[1] = wKR{title: "Sign the release", items: []wItem{{state: domain.DossierDelivered, needs: true, title: "Sign package"}}}
	goals[1].krs[0] = wKR{title: "Check the release notes", items: append(landed(3), wItem{state: domain.DossierRunning, ago: time.Hour})}
	goals[1].krs[1] = wKR{title: "Distribute the build", items: []wItem{{state: domain.DossierOpen, wait: domain.WaitDeps}}}
	goals[2].krs[0] = wKR{title: "Check the installer", items: append(landed(4), wItem{state: domain.DossierOpen})}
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
	k.Plan = &domain.GoalPlan{Reached: domain.Reading[float64]{Value: new(661.0)}, Target: domain.Reading[float64]{Value: new(665.0)},
		Expected: domain.Reading[float64]{Value: new(664.0)}, Difference: new(-3.0), Behind: new(true)}
	a.Rows[661].Worker = &domain.BoardWorker{Runtime: "codex", Model: new("model-a"), NodeID: "node-a"}
	a.Rows[662].Worker = &domain.BoardWorker{Runtime: "agy", Model: new("model-b"), NodeID: "node-b"}
	b := &view.Lanes[0].KeyResults[1]
	item := func(kr *domain.BoardKR, index int) domain.BoardItem {
		return domain.BoardItem{KRID: kr.Progress.KeyResult.ID, DossierID: kr.Rows[index].DossierID}
	}
	view.Holds = []domain.BoardHold{{From: item(b, 0), To: []domain.BoardItem{item(a, 664), item(&view.Lanes[1].KeyResults[1], 0)}, Count: 2}}
	fillOverview(&view)
	view.Status = append(view.Status, domain.StatusLine{Group: domain.StatusNeedsYou, Why: "ask", Ref: "question"})
	return view
}

func TestWorkGoalMap(t *testing.T) {
	h := newWorkShell(t, mapBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1440, 1280, 390} {
		setViewport(t, page, width, 900, width == 390)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelectorAll(".map-block").length === 100 && !document.querySelector(".kr-rows-tail .skeleton") && document.querySelector(".w-row") !== null`)
		page.Wait(t, `document.querySelectorAll(".w-row").length === 399`)
		page.Eval(t, `document.fonts.ready.then(() => true)`)
		for _, theme := range []string{"light", "dark"} {
			page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("map-%d-%s.png", width, theme)), page.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := page.EvalString(t, `(() => {
			const bad = [];
			const first = document.querySelector(".map-block");
			const all = s => [...document.querySelectorAll(s)];
			const bar = first.querySelector(".map-cells");
			if (/\b(false|null|undefined)\b/.test(document.querySelector(".goal-map").textContent)) bad.push("stray boolean");
			if (bar.querySelectorAll("i").length !== 4) bad.push("oversize bar");
			for (const cell of bar.querySelectorAll('i:not([data-state="landed"])')) {
				if (cell.getBoundingClientRect().width < 3) bad.push(cell.dataset.state);
			}
			if (first.querySelectorAll(".map-item").length !== 4 || !first.textContent.includes("model-b") || !first.textContent.includes("model-a") || !first.querySelector(".map-recent").textContent.includes("W662")) bad.push("workers");
			if (innerWidth > 640 && (all(".map-arrow").length !== 2 || !document.querySelector('.map-arrow[data-from="kr-1-2"][data-to="kr-1-1"]'))) bad.push("arrows");
			if (all(".map-warning").length !== 4) bad.push("warnings");
			if (all(".map-result").some(a => !a.getAttribute("aria-label").includes("items landed."))) bad.push("link name");
			if (!document.querySelector(".map-summary a[href='#/activity/decisions']")) bad.push("questions");
			const meters = all(".map-meter .plan-meter");
			if (meters[0].querySelector(".plan-meter-deficit").hidden || !meters[1].querySelector(".plan-meter-deficit").hidden || meters[1].querySelector(".plan-meter-tick").dataset.kind !== "time" || !meters[3].querySelector(".plan-meter-tick").hidden) bad.push("plan");
			if (document.documentElement.scrollWidth > innerWidth || first.getBoundingClientRect().top >= innerHeight) bad.push("first screen");
			if (innerWidth < 640 && (all(".map-arrow").length || !all(".map-well details")[0].open || all(".map-well details")[3].open)) bad.push("phone");
			return bad.join();
		})()`); got != "" {
			t.Errorf("%d: %s", width, got)
		}
		page.Eval(t, `const scope = document.querySelector(".map-scope"); scope.value = "o2"; scope.dispatchEvent(new Event("change"))`)
		page.Wait(t, `document.querySelectorAll(".map-well:not([hidden])").length === 1`)
		page.Click(t, ".map-choice button")
		page.Wait(t, `document.querySelectorAll(".map-well:not([hidden])").length === 13`)
		if width == 390 {
			page.Click(t, `.map-item[data-item="d-O1.KR1.W665"]`)
			page.Wait(t, `document.activeElement.dataset.key === "w:d-O1.KR1.W665" && document.activeElement.getBoundingClientRect().top < innerHeight`)
		} else {
			page.Click(t, `.map-result[data-kr="kr-1-1"]`)
			page.Wait(t, `document.querySelector('[data-key="kr:kr-1-1"] .kr-band').getBoundingClientRect().top < innerHeight`)
		}
		page.AssertClean(t)
	}
}
