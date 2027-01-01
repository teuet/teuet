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
			if (all(".map-warning").length !== 3 || !document.querySelector('.map-warning[data-kind="holds"]')?.textContent.includes("holds 2")) bad.push("warnings");
			if (innerWidth > 640 && all('.map-warning[data-kind="waits"] .map-dep-fallback:not([hidden])').length !== 0) bad.push("desktop-dep-fallback");
			if (innerWidth < 640 && all('.map-warning[data-kind="waits"] .map-dep-fallback:not([hidden])').length !== 2) bad.push("phone-dep-fallback");
			if (all(".map-result").some(a => !a.getAttribute("aria-label").includes("items landed."))) bad.push("link name");
			if (!document.querySelector(".map-summary a[href='#/activity/decisions']")) bad.push("questions");
			const meters = all(".map-meter .plan-meter");
			if (meters[0].querySelector(".plan-meter-deficit").hidden || !meters[1].querySelector(".plan-meter-deficit").hidden || meters[1].querySelector(".plan-meter-tick").dataset.kind !== "time" || !meters[3].querySelector(".plan-meter-tick").hidden) bad.push("plan");
			if (document.documentElement.scrollWidth > innerWidth || first.getBoundingClientRect().top >= innerHeight) bad.push("first screen");
			if (innerWidth < 640 && (all(".map-arrow").length || !all(".map-results")[0].offsetHeight || all(".map-results")[3].offsetHeight)) bad.push("phone");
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

// realLedgerMapBoard mirrors the real ledger shape: 13 objectives, 73 key results,
// the first 8 objectives finished, O9 holding the open work with 14 quiet KRs ahead of
// an active 665-item KR, 12 running items across 3 KRs, an empty 0/0 KR, long titles,
// and a cross-KR dependency.
func realLedgerMapBoard() domain.BoardView {
	longTitle := "Keep every published artifact reproducible across linux, darwin and windows builds while verifying provenance, checksums and signing keys before rollout"
	var goals []wObj
	// O1..O8: 8 finished objectives (5 KRs each = 40 KRs).
	for i := range 8 {
		o := wObj{title: fmt.Sprintf("Finished milestone %d: %s", i+1, longTitle)}
		for j := range 5 {
			o.krs = append(o.krs, wKR{title: fmt.Sprintf("Shipped slice %d", j+1), items: landed(4), closed: true})
		}
		goals = append(goals, o)
	}
	// O9: open objective with 14 quiet KRs first, then 3 active KRs (12 running items total, one KR with 665 items), plus 1 empty 0/0 KR (= 18 KRs).
	o9 := wObj{title: "Active release train: " + longTitle}
	for j := range 14 {
		o9.krs = append(o9.krs, wKR{title: fmt.Sprintf("Completed prerequisite %d", j+1), items: landed(5), closed: true})
	}
	kr15Items := append(landed(658),
		wItem{state: domain.DossierRunning, ago: 2 * time.Minute, title: "Publish signed release manifest"},
		wItem{state: domain.DossierRunning, ago: 11 * time.Minute, title: "Build linux package"},
		wItem{state: domain.DossierRunning, ago: 23 * time.Minute, title: "Verify checksums", verify: domain.PipelineRunning},
		wItem{state: domain.DossierRunning, ago: 35 * time.Minute, title: "Audit release notes"},
		wItem{state: domain.DossierRunning, ago: 47 * time.Minute, title: "Verify package signatures", verify: domain.PipelineRunning},
		wItem{state: domain.DossierDelivered, needs: true, title: "Approve release window"},
		wItem{state: domain.DossierOpen, wait: domain.WaitDeps, title: "Promote release tag"},
	)
	o9.krs = append(o9.krs,
		wKR{title: "Parallel build pipeline: " + longTitle, items: kr15Items},
		wKR{title: "Cross-platform verification: " + longTitle, items: append(landed(2),
			wItem{state: domain.DossierRunning, ago: 4 * time.Minute, title: "Run darwin smoke suite"},
			wItem{state: domain.DossierRunning, ago: 14 * time.Minute, title: "Run windows smoke suite", verify: domain.PipelineRunning},
			wItem{state: domain.DossierRunning, ago: 29 * time.Minute, title: "Compare binary hashes"},
			wItem{state: domain.DossierRunning, ago: 41 * time.Minute, title: "Check upgrade migration"},
			wItem{state: domain.DossierDelivered, needs: true, title: "Sign verification report"},
		)},
		wKR{title: "Canary rollout checks: " + longTitle, items: append(landed(1),
			wItem{state: domain.DossierRunning, ago: 3 * time.Minute, title: "Watch canary error budget"},
			wItem{state: domain.DossierRunning, ago: 16 * time.Minute, title: "Drain old worker pool"},
			wItem{state: domain.DossierRunning, ago: 27 * time.Minute, title: "Verify rollback script", verify: domain.PipelineRunning},
			wItem{state: domain.DossierRunning, ago: 52 * time.Minute, title: "Record cold-start latency"},
			wItem{state: domain.DossierOpen, wait: domain.WaitDeps, title: "Open general rollout"},
		)},
		wKR{title: "Unplanned follow-up", items: nil},
	)
	goals = append(goals, o9)
	// O10: quiet open objective (queued only, no running/waiting/blocked -> low row), 3 KRs.
	goals = append(goals, wObj{title: "Queued next wave", krs: []wKR{
		{title: "Draft rollout checklist", items: []wItem{{state: domain.DossierOpen}}},
		{title: "Prepare benchmark corpus", items: []wItem{{state: domain.DossierOpen}}},
		{title: "Empty placeholder KR", items: nil},
	}})
	// O11..O13: 3 more finished objectives (4 KRs each = 12 KRs; total = 40 + 18 + 3 + 12 = 73 KRs).
	for i := 10; i < 13; i++ {
		o := wObj{title: fmt.Sprintf("Earlier foundation %d", i+1)}
		for j := range 4 {
			o.krs = append(o.krs, wKR{title: fmt.Sprintf("Baseline %d", j+1), items: landed(3), closed: true})
		}
		goals = append(goals, o)
	}

	view := markFirst(workBoard(goals))
	at := view.AsOf
	for i := range view.Lanes {
		lane := &view.Lanes[i]
		if i < 8 || i >= 10 {
			lane.Objective.Closed = true
			lane.Status = domain.ObjectiveArchived
		}
	}
	// Populate workers (with realistic opaque node IDs) and running_since on all 13 running items across O9's 3 active KRs (5 + 4 + 4).
	runIdx := 0
	for _, ki := range []int{14, 15, 16} {
		kr := &view.Lanes[8].KeyResults[ki]
		for ri := range kr.Rows {
			c := &kr.Rows[ri]
			if c.DisplayState != "running" {
				continue
			}
			runIdx++
			model := fmt.Sprintf("claude-fable-5-%02d", runIdx)
			c.Worker = &domain.BoardWorker{Runtime: "claude", Model: &model, NodeID: domain.ID(fmt.Sprintf("id-YDJMUTVWWM6ZH6GYYS4PMQ4Y%02d", runIdx))}
			if c.ChangedAt != nil {
				c.RunningSince = &domain.Reading[time.Time]{Value: c.ChangedAt}
			} else {
				since := at.Add(-time.Duration(runIdx*5) * time.Minute)
				c.RunningSince = &domain.Reading[time.Time]{Value: &since}
			}
		}
	}
	// Dependency: O9.KR16's waiting-for-person item blocks O9.KR15's blocked item and O9.KR17's blocked item.
	kr15 := &view.Lanes[8].KeyResults[14]
	kr16 := &view.Lanes[8].KeyResults[15]
	kr17 := &view.Lanes[8].KeyResults[16]
	item := func(kr *domain.BoardKR, idx int) domain.BoardItem {
		return domain.BoardItem{KRID: kr.Progress.KeyResult.ID, DossierID: kr.Rows[idx].DossierID}
	}
	view.Holds = []domain.BoardHold{{
		From:  item(kr16, len(kr16.Rows)-1),
		To:    []domain.BoardItem{item(kr15, len(kr15.Rows)-1), item(kr17, len(kr17.Rows)-1)},
		Count: 2,
	}}
	fillOverview(&view)
	return view
}

func TestWorkMapObjectiveResults(t *testing.T) {
	h := newWorkShell(t, realLedgerMapBoard())
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		setViewport(t, page, width, 1100, width == 390)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelectorAll(".map-well").length === 13 && !document.querySelector(".kr-rows-tail .skeleton")`)
		page.Eval(t, `document.fonts.ready.then(() => true)`)
		if got := page.EvalString(t, `(() => {
			const well = document.querySelector('[data-objective="o1"].map-well');
			const button = well.querySelector("button");
			if (!button || button.getAttribute("aria-expanded") !== "false") return "missing collapsed objective button";
			const panel = document.getElementById(button.getAttribute("aria-controls"));
			if (!panel?.hidden || !well.contains(panel)) return "missing controlled panel";
			const cells = well.querySelector(".map-results");
			if (Boolean(cells.offsetHeight) !== (innerWidth > 640)) return "quiet cells";
			button.focus();
			return "";
		})()`); got != "" {
			t.Fatalf("%d: %s", width, got)
		}
		if width == 1280 {
			page.Wait(t, `document.querySelector(".map-arrow")`)
			page.Eval(t, `window.arrowTop = document.querySelector(".map-arrow").offsetTop`)
		}
		page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "text": "\r"}, nil)
		page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
		page.Wait(t, `document.querySelector(".map-well .map-line")?.offsetHeight > 0`)
		if width == 1280 {
			page.Wait(t, `(() => {
				const arrow = document.querySelector(".map-arrow");
				if (!arrow || arrow.offsetTop <= window.arrowTop) return false;
				const edge = id => document.querySelector('.map-result[data-kr="' + id + '"]').parentElement.getBoundingClientRect();
				const a = edge(arrow.dataset.from), b = edge(arrow.dataset.to);
				const x = arrow.offsetLeft + arrow.offsetParent.getBoundingClientRect().left;
				const y = arrow.offsetTop + arrow.offsetParent.getBoundingClientRect().top + 6;
				const matrix = new DOMMatrix(getComputedStyle(arrow).transform);
				const inside = (r,x,y) => x >= r.left-2 && x <= r.right+2 && y >= r.top-2 && y <= r.bottom+2;
				return inside(a,x,y) && inside(b,x+arrow.offsetWidth*matrix.a,y+arrow.offsetWidth*matrix.b);
			})()`)
		}
		if got := page.EvalString(t, `(() => {
			const well = document.querySelector(".map-well");
			const lines = [...well.querySelectorAll(".map-line")];
			if (lines.length !== 5 || well.querySelector(".kr-more")) return "short list";
			if (!lines[0].textContent.includes("Shipped slice 1") || !lines[0].textContent.includes("4/4")) return "missing title or count";
			if (innerWidth <= 640 && [well.querySelector("button"), ...lines].some(n => n.offsetHeight < 44)) return "short targets";
			return "";
		})()`); got != "" {
			t.Errorf("%d: %s", width, got)
		}
		page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": " ", "code": "Space", "windowsVirtualKeyCode": 32, "text": " "}, nil)
		page.Call(t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": " ", "code": "Space", "windowsVirtualKeyCode": 32}, nil)
		page.Wait(t, `document.querySelector(".map-well .map-lines").hidden`)
		page.Click(t, `.map-well[data-objective="o9"] .map-objective`)
		page.Wait(t, `document.querySelector(".map-lines:not([hidden])")?.getAnimations().length === 0`)
		if got := page.EvalString(t, `(() => {
			const well = document.querySelector('.map-well[data-objective="o9"]');
			const lines = [...well.querySelectorAll(".map-line")];
			const cells = [...well.querySelectorAll(".map-result")];
			if (lines.length !== 8 || well.querySelector(".kr-more").textContent !== "Show 10 more") return "first eight";
			if (lines.some((n,i) => n.href !== cells[i].href || !cells[i].offsetHeight)) return "order or cells";
			if (!lines[0].textContent.includes("O9.KR15") || !lines[0].textContent.includes("658/665") ||
				!lines[0].querySelector(".rail-glyph") || !lines[0].textContent.includes("Parallel build pipeline")) return "live result";
			if (lines[0].offsetWidth < well.clientWidth - 20 || well.scrollWidth > well.clientWidth) return "width";
			const title = lines[0].querySelector(".map-line-title");
			if (innerWidth <= 640 && (title.offsetHeight <= parseFloat(getComputedStyle(title).lineHeight) ||
				well.querySelector(".kr-more").offsetHeight < 44)) return "phone wrapping or button";
			return "";
		})()`); got != "" {
			t.Errorf("%d: %s", width, got)
		}
		if width == 1280 {
			// Resize the open list across both the phone and sidebar breakpoints.
			for _, w := range []int{641, 768, 900, 960, 1024, 1280} {
				setViewport(t, page, w, 1100, false)
				if got := page.EvalString(t, `(() => {
					const line = document.querySelector('.map-line[data-kr="kr-9-15"]');
					const title = line.querySelector(".map-line-title");
					const chips = line.querySelector(".kr-chips");
					if (title.offsetWidth < 10 * parseFloat(getComputedStyle(title).fontSize) ||
						chips.scrollWidth > chips.clientWidth || line.scrollWidth > line.clientWidth) {
						return "title " + title.offsetWidth + "x" + title.offsetHeight + ", chips " + chips.clientWidth + "/" + chips.scrollWidth;
					}
					return "";
				})()`); got != "" {
					t.Errorf("%dpx: %s", w, got)
				}
			}
		}
		page.Click(t, ".map-lines .kr-more")
		page.Wait(t, `document.querySelectorAll(".map-lines:not([hidden]) .map-line").length === 18 && !document.querySelector(".map-lines:not([hidden])").getAnimations({subtree:true}).length`)
		page.Eval(t, `(() => {
			const line = document.querySelector('.map-line[data-kr="kr-9-14"]');
			line.scrollIntoView({block:"center"});
			line.focus();
			window.before = line;
			window.position = scrollY;
		})()`)
		h.push()
		page.Wait(t, `!window.before.isConnected && !document.querySelector(".work[data-updating]")`)
		if got := page.EvalString(t, `(() => {
			if (!document.activeElement.matches('.map-line[data-kr="kr-9-14"]')) return "focus";
			if (scrollY !== window.position) return "scroll";
			const more = document.querySelector(".map-lines:not([hidden]) .kr-more");
			if (more?.textContent !== "Show fewer") return "all";
			more.focus();
			window.topBefore = more.getBoundingClientRect().top;
			more.click();
			return "";
		})()`); got != "" {
			t.Fatalf("%d after refresh: %s", width, got)
		}
		page.Wait(t, `document.querySelectorAll(".map-lines:not([hidden]) .map-line").length === 8`)
		if got := page.EvalString(t, `(() => {
			const more = document.querySelector(".map-lines:not([hidden]) .kr-more");
			if (document.activeElement !== more || Math.abs(more.getBoundingClientRect().top - window.topBefore) > 1) return "fewer position";
			return "";
		})()`); got != "" {
			t.Errorf("%d: %s", width, got)
		}
		page.Click(t, `.map-well[data-objective="o9"] .map-objective`)
		page.Wait(t, `document.querySelector('.map-well[data-objective="o9"] .map-lines').hidden`)
		page.Click(t, `.map-well[data-objective="o9"] .map-objective`)
		page.Wait(t, `document.querySelector(".map-lines:not([hidden])")?.getAnimations().length === 0`)
		page.Eval(t, `window.before = document.querySelector('.map-result[data-kr="kr-9-15"]'); window.before.focus({preventScroll:true})`)
		h.push()
		page.Wait(t, `!window.before.isConnected && document.activeElement.matches('.map-result[data-kr="kr-9-15"]')`)
		page.Click(t, `.map-line[data-kr="kr-9-15"]`)
		page.Wait(t, `document.querySelector('[data-key="kr:kr-9-15"] .kr-band').getBoundingClientRect().top < innerHeight`)
		page.AssertClean(t)
	}
}

func TestWorkGoalMapReviewRepairs(t *testing.T) {
	view := realLedgerMapBoard()
	kr := &view.Lanes[8].KeyResults[14]
	kr.Rows[663].Headline.BlockedBy = []string{kr.Rows[662].Handle}
	view.Holds = append(view.Holds, domain.BoardHold{
		From:  domain.BoardItem{KRID: kr.Progress.KeyResult.ID, DossierID: kr.Rows[662].DossierID},
		To:    []domain.BoardItem{{KRID: kr.Progress.KeyResult.ID, DossierID: kr.Rows[663].DossierID}},
		Count: 1,
	})
	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	for _, width := range []int{1280, 390} {
		height := 900
		if width == 390 {
			height = 844
		}
		setViewport(t, page, width, height, width == 390)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelectorAll(".map-block").length === 73 && document.querySelector(".w-row") !== null`)
		page.Eval(t, `document.fonts.ready.then(() => true)`)
		if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
			for _, theme := range []string{"light", "dark"} {
				page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("real-%d-%s.png", width, theme)), page.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			page.Eval(t, `document.documentElement.dataset.theme = "light"`)
		}
		o9Top := page.EvalString(t, `String(Math.round(document.querySelector('.map-well[data-objective="o9"]').getBoundingClientRect().top))`)
		t.Logf("width=%d: O9 top=%spx (viewport height=%d)", width, o9Top, height)
		got := page.EvalString(t, `(() => {
			const bad = [];
			const o9 = document.querySelector('.map-well[data-objective="o9"]');
			const o1 = document.querySelector('.map-well[data-objective="o1"]');
			const o10 = document.querySelector('.map-well[data-objective="o10"]');
			// 1. Desktop keeps quiet rows compact. Phone starts at the top and allows room for full titles.
			if (innerWidth >= 1280) {
				if (o9.getBoundingClientRect().top >= 900) bad.push("o9-below-fold:" + Math.round(o9.getBoundingClientRect().top));
				if (o1.getBoundingClientRect().height > 44) bad.push("o1-too-tall:" + Math.round(o1.getBoundingClientRect().height));
				if (o10.getBoundingClientRect().height > 44) bad.push("o10-too-tall:" + Math.round(o10.getBoundingClientRect().height));
			} else {
				if (window.scrollY !== 0) bad.push("phone-scrolled:" + Math.round(window.scrollY));
			}
			// 2. Active KRs come before quiet KRs in O9.
			const blocks = [...o9.querySelectorAll(".map-block")];
			const firstSmall = blocks.findIndex(b => b.dataset.large === "false");
			const lastLarge = blocks.map(b => b.dataset.large).lastIndexOf("true");
			if (firstSmall !== -1 && lastLarge > firstSmall) bad.push("large-after-small");
			// 3. No duplicate "A holds B" / "B waits for A" pairs.
			const warns = [...document.querySelectorAll(".map-warning")].map(w => w.innerText);
			const holds = warns.filter(w => /holds 2/.test(w));
			const waits = warns.filter(w => /waits for/.test(w));
			if (holds.length !== 1) bad.push("holds-count:" + holds.length);
			if (innerWidth >= 1280 && waits.length > 0) bad.push("duplicate-waits:" + waits.length);
			if (innerWidth >= 1280 && document.querySelectorAll(".map-arrow").length !== 2) bad.push("arrows:" + document.querySelectorAll(".map-arrow").length);
			if (innerWidth < 640 && waits.length !== 2) bad.push("phone-waits:" + waits.length);
			// 4. Desktop limits big cards to two lines and low rows to one. Phone wraps every title.
			if (innerWidth >= 1280) {
				for (const s of o9.querySelectorAll('.map-block[data-large="true"] .map-title strong')) {
					const lh = parseFloat(getComputedStyle(s).lineHeight);
					if (s.getBoundingClientRect().height > lh * 2.3) bad.push("big-title-lines:" + Math.round(s.getBoundingClientRect().height / lh));
				}
				const s1 = o1.querySelector(".map-objective .map-title strong");
				const lh1 = parseFloat(getComputedStyle(s1).lineHeight);
				if (s1.getBoundingClientRect().height > lh1 * 1.4) bad.push("low-title-lines:" + Math.round(s1.getBoundingClientRect().height / lh1));
			} else {
				for (const s of document.querySelectorAll(".map-title strong")) {
					if (s.scrollWidth > s.clientWidth || s.scrollHeight > s.clientHeight) bad.push("clipped-title:" + s.textContent);
				}
			}
			// 5. No zero counts in summary or objective tallies; 0/0 reads "no items yet".
			for (const c of document.querySelectorAll(".map-summary .map-count b, .map-tally .map-count b")) {
				if (c.textContent.trim() === "0") bad.push("zero-count");
			}
			const emptyKR = document.querySelector('.map-result[data-kr="kr-9-18"]');
			if (!emptyKR || emptyKR.textContent.includes("0/0") || !emptyKR.textContent.toLowerCase().includes("no items yet")) {
				bad.push("empty-kr:" + (emptyKR ? emptyKR.textContent : "missing"));
			}
			// 6. All 13 running items across 3 KRs (5 in KR15) show number, stage, model, time on one line each; no opaque node id in visible text.
			if (/\bid-[A-Z0-9]{10,}\b/.test(document.body.innerText)) bad.push("opaque-node-id-visible");
			for (const node of o9.querySelectorAll(".map-item, .map-recent")) {
				if (node.title.includes("id-YDJM")) bad.push("opaque-node-id-tooltip:" + node.className);
			}
			if (!warns.some(w => w.includes("O9.KR15.W663") && w.includes("O9.KR15.W664"))) bad.push("same-kr-target");
			const runLinks = [...o9.querySelectorAll('.map-items[data-state="running"] .map-item')];
			if (runLinks.length !== 13) bad.push("run-links:" + runLinks.length);
			for (const a of runLinks) {
				const txt = a.textContent;
				if (!/W\d+/.test(txt) || !/(Build|Verify|Review|Audit|Merge|Confirm)/.test(txt) || !/claude-fable-5-\d\d/.test(txt) || !/\d+[smhd]/.test(txt)) {
					bad.push("run-item-missing:" + txt);
					break;
				}
				const kids = [...a.children].map(k => k.getBoundingClientRect());
				const topMin = Math.min(...kids.map(r => r.top));
				const botMax = Math.max(...kids.map(r => r.bottom));
				const lh = parseFloat(getComputedStyle(a).lineHeight) || 16;
				if (botMax - topMin > lh * 1.6) {
					bad.push("run-item-wrapped:" + Math.round(botMax - topMin));
					break;
				}
			}
			const recents = [...o9.querySelectorAll(".map-recent")];
			if (recents.length !== 3) bad.push("recents:" + recents.length);
			const latestTitles = ["Publish signed release manifest", "Run darwin smoke suite", "Watch canary error budget"];
			for (let i = 0; i < recents.length; i++) {
				const txt = recents[i].textContent;
				if (!txt.includes(latestTitles[i]) || !/W\d+/.test(txt) || !/(Build|Verify|Review|Audit|Merge|Confirm)/.test(txt) || !/claude-fable-5-\d\d/.test(txt) || !/\d+[smhd]/.test(txt)) {
					bad.push("recent-missing:" + txt);
					break;
				}
			}
			if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow:" + document.documentElement.scrollWidth + ">" + innerWidth);
			return bad.join("; ");
		})()`)
		if got != "" {
			t.Errorf("width=%d: %s", width, got)
		}
		if got := page.EvalString(t, `(async () => {
			const bad = [];
			const low = document.querySelector('.map-well[data-objective="o10"]');
			for (const block of low.querySelectorAll('.map-block[data-empty="false"]')) {
				if (Boolean(block.querySelector(".map-cells i")?.getBoundingClientRect().width) !== (innerWidth > 640)) bad.push("low-bar");
			}
			const o1 = document.querySelector('.map-well[data-objective="o1"] .map-objective');
			const result = document.querySelector('.map-result[data-kr="kr-9-15"]');
			for (const target of [o1, result]) {
				target.focus();
				const title = target.querySelector("strong").textContent;
				const content = getComputedStyle(target, "::after").content;
				if (!target.matches(":focus-visible") || !content.includes(title)) bad.push("focus:" + target.tagName);
			}
			result.blur();
			if (innerWidth > 640) {
				const blocker = document.querySelector('.map-result[data-kr="kr-9-16"]').parentElement;
				const waiting = document.querySelector('.map-result[data-kr="kr-9-15"] .map-dep-fallback');
				window.scrollBy(0, blocker.getBoundingClientRect().bottom - 20);
				await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
				const rect = blocker.getBoundingClientRect();
				if (rect.bottom <= 0 || rect.top + rect.height / 2 >= 0) bad.push("scroll setup");
				if (waiting.hidden || !waiting.innerText.includes("O9.KR16.W7")) bad.push("clipped-blocker");
			}
			return bad.join("; ");
		})()`); got != "" {
			t.Errorf("width=%d: %s", width, got)
		}
		page.AssertClean(t)
	}
}

func TestWorkHoldTogetherRealData(t *testing.T) {
	view := realLedgerMapBoard()
	// 1. Make O7 achieved (not closed) with KR3 achieved and empty (scope=0), to cover post-goal fixes 1 & 2.
	o7 := &view.Lanes[6]
	o7.Objective.Closed = false
	o7.Status = domain.ObjectiveDone
	o7.KeyResults[2].State = domain.KRAchieved
	o7.KeyResults[2].Rows = nil
	o7.KeyResults[2].Tree = domain.TreeProgress{Scope: 0, Landed: 0}
	o7.KeyResults[2].Counts = domain.BoardCounts{}
	// 2. Make one running item in O9.KR15 a check (verifier, no model/runtime) and one a worker with missing model (fix 3).
	kr15 := &view.Lanes[8].KeyResults[14]
	kr15.Rows[660].Worker = &domain.BoardWorker{Role: domain.RunVerifier, NodeID: "id-YDJMUTVWWM6ZH6GYYS4PMQ4Y03"}
	kr15.Rows[660].ModelUnavailable = "model_missing"
	kr15.Rows[661].Worker = &domain.BoardWorker{Role: domain.RunWorker, NodeID: "id-YDJMUTVWWM6ZH6GYYS4PMQ4Y04"}
	kr15.Rows[661].ModelUnavailable = "model_missing"
	checkID := string(kr15.Rows[660].DossierID)
	workerID := string(kr15.Rows[661].DossierID)
	// 3. Give O12 10 KRs in a low row so at 1280px it overflows a single nowrap line (fix 4).
	o12 := &view.Lanes[11]
	for len(o12.KeyResults) < 10 {
		j := len(o12.KeyResults) + 1
		id := domain.ID(fmt.Sprintf("kr-12-%d", j))
		h := fmt.Sprintf("O12.KR%d", j)
		o12.KeyResults = append(o12.KeyResults, domain.BoardKR{
			Progress: domain.KRProgress{KeyResult: domain.KeyResult{ID: id, ObjectiveID: o12.Objective.ID, Handle: domain.Handle{Handle: h}, Title: fmt.Sprintf("Extra baseline %d", j), Closed: true}},
			State:    domain.KRAchieved,
			Tree:     domain.TreeProgress{Scope: 2, Landed: 2},
			Counts:   domain.BoardCounts{Landed: 2},
		})
	}
	o12.Outcome.KRs = len(o12.KeyResults)
	o12.Outcome.Achieved = len(o12.KeyResults)
	fillOverview(&view)

	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()

	// Check 1440, 1280, 720 (200% zoom of 1440), and 390 px in both themes.
	for _, vp := range []struct {
		w, h   int
		mobile bool
	}{
		{1440, 900, false},
		{1280, 900, false},
		{720, 450, false},
		{390, 844, true},
	} {
		setViewport(t, page, vp.w, vp.h, vp.mobile)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelectorAll(".map-well").length === 13 && document.querySelector(".w-row") !== null`)
		page.Eval(t, `document.fonts.ready.then(() => true)`)
		if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" && (vp.w == 1440 || vp.w == 1280 || vp.w == 390) {
			for _, theme := range []string{"dark", "light"} {
				page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q`, theme))
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("hold-%d-%s.png", vp.w, theme)), page.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		got := page.EvalString(t, fmt.Sprintf(`(() => {
			const bad = [];
			// Horizontal overflow check across all viewports.
			if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow:" + document.documentElement.scrollWidth + ">" + innerWidth);

			// Fix 1: closed (O1) and achieved (O7) objectives must NOT show "unknown" for pace; open O9 without dates MUST show "unknown".
			for (const oid of ["o1", "o7"]) {
				const pace = document.querySelector('.map-well[data-objective="' + oid + '"] .map-objective .map-pace');
				if (pace && /unknown/i.test(pace.textContent)) bad.push("finished-map-pace-unknown:" + oid);
			}
			const o7Rail = document.querySelector('.rail-entry[data-target="o:o7"] .rail-diff');
			if (o7Rail && /unknown/i.test(o7Rail.textContent)) bad.push("achieved-rail-pace-unknown:o7");
			const o9Pace = document.querySelector('.map-well[data-objective="o9"] .map-objective .map-pace');
			if (!o9Pace || !/unknown/i.test(o9Pace.textContent)) bad.push("open-map-pace-missing-unknown");

			// Fix 2: achieved empty KR (O7.KR3) shows achieved mark, not "no items yet".
			const o7kr3 = document.querySelector('.map-result[data-kr="kr-7-3"]');
			if (!o7kr3) bad.push("o7kr3-missing");
			else {
				if (!o7kr3.querySelector('.rail-glyph[data-state="done"]')) bad.push("o7kr3-no-achieved-mark");
				if (/no items yet/i.test(o7kr3.textContent)) bad.push("o7kr3-says-no-items");
				if (!/achieved/i.test(o7kr3.getAttribute("aria-label") || "")) bad.push("o7kr3-aria-missing-achieved");
			}

			// Fix 3: running check (verifier, no model) names its role ("verifier") in map and row; missing-model worker stays unknown.
			const checkMap = document.querySelector('.map-item[data-item=%q]');
			if (!checkMap || !/verifier/i.test(checkMap.textContent) || /unknown/i.test(checkMap.textContent)) {
				bad.push("check-map:" + (checkMap ? checkMap.textContent : "missing"));
			}
			const workerMap = document.querySelector('.map-item[data-item=%q]');
			if (!workerMap || !/unknown/i.test(workerMap.textContent)) {
				bad.push("worker-map-not-unknown:" + (workerMap ? workerMap.textContent : "missing"));
			}

			// Fix 4: at 1280px, O12 low row wraps so its last chip (KR10) is not clipped past the right edge of .map-well.
			if (innerWidth >= 1280) {
				const o12 = document.querySelector('.map-well[data-objective="o12"]');
				const res = o12.querySelector(".map-results");
				const last = res.lastElementChild;
				if (last.getBoundingClientRect().right > o12.getBoundingClientRect().right + 1) {
					bad.push("o12-last-chip-clipped");
				}
				if (res.scrollWidth > res.clientWidth + 2) {
					bad.push("o12-results-scroll-overflow");
				}
			}

			// Fix 6: on phone (390px), objective chip row fades at the right edge when scrollable.
			if (innerWidth <= 640) {
				const rl = document.querySelector(".rail-list");
				const mask = getComputedStyle(rl).maskImage || getComputedStyle(rl).webkitMaskImage || "";
				if (rl.dataset.fade !== "right" || !mask || mask === "none") {
					bad.push("phone-rail-no-fade:fade=" + rl.dataset.fade + ",mask=" + mask);
				}
			}

			// Plan box .plan-kv must not clip horizontally on desktop.
			if (innerWidth >= 1280) {
				const pb = document.querySelector(".plan-box");
				const kv = pb.querySelector(".plan-kv");
				if (kv.scrollWidth > kv.clientWidth + 1) bad.push("plan-kv-clipped:" + kv.scrollWidth + ">" + kv.clientWidth);
			}

			return bad.join("; ");
		})()`, checkID, workerID))
		if got != "" {
			t.Errorf("viewport=%dx%d: %s", vp.w, vp.h, got)
		}
		page.AssertClean(t)
	}

	// Fix 3 (tree row) + Fix 5 (Chinese left column heading "关键结果" not "个关键结果").
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-well").length === 13 && document.querySelector(".w-row") !== null`)
	// Jump to O9.KR15 so its rows are painted in the tree.
	page.Eval(t, `document.querySelector('.map-result[data-kr="kr-9-15"]').click()`)
	page.Wait(t, fmt.Sprintf(`document.querySelector('.w-row[data-key="w:%s"]') !== null`, checkID))
	if got := page.EvalString(t, fmt.Sprintf(`(() => {
		const bad = [];
		const checkRow = document.querySelector('.w-row[data-key="w:%s"] .w-phrase');
		if (!checkRow || !/verifier/i.test(checkRow.textContent) || /unknown/i.test(checkRow.textContent)) {
			bad.push("check-row:" + (checkRow ? checkRow.textContent : "missing"));
		}
		const workerRow = document.querySelector('.w-row[data-key="w:%s"] .w-phrase');
		if (!workerRow || !/unknown/i.test(workerRow.textContent)) {
			bad.push("worker-row-not-unknown:" + (workerRow ? workerRow.textContent : "missing"));
		}
		return bad.join("; ");
	})()`, checkID, workerID)); got != "" {
		t.Errorf("tree row worker labels: %s", got)
	}

	// Switch to Chinese and verify Fix 5 ("关键结果", never "个关键结果" in rail heading).
	page.Eval(t, `localStorage.setItem("teuet.lang", "zh")`)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelector(".rail-section-label") !== null && document.querySelector(".map-well") !== null`)
	if got := page.EvalString(t, `(() => {
		const label = document.querySelector(".rail-section-label")?.textContent || "";
		if (label.includes("个关键结果")) return "zh-rail-has-measure-word:" + label;
		if (!label.includes("关键结果")) return "zh-rail-missing-kr-heading:" + label;
		// Verify landmarks and interactive elements carry screen-reader names.
		if (!document.querySelector(".work-rail")?.getAttribute("aria-label")) return "missing-rail-aria";
		if (!document.querySelector(".goal-map")?.getAttribute("aria-label")) return "missing-map-aria";
		if (!document.querySelector(".map-scope")?.getAttribute("aria-label")) return "missing-scope-aria";
		return "";
	})()`); got != "" {
		t.Errorf("zh rail heading and a11y: %s", got)
	}
	page.AssertClean(t)
}

func TestWorkEmptyStatesAndSingleObjectivePhone(t *testing.T) {
	// 1. Empty ledger (no goals): shows empty message, no crash, no overflow.
	t.Run("empty-ledger", func(t *testing.T) {
		h := newWorkShell(t, domain.BoardView{ContractVersion: domain.ReadContractVersion, AsOf: time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)})
		page, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, page, 1280, 900, false)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelector(".work-empty:not([hidden])") !== null`)
		if got := page.EvalString(t, `document.querySelector(".work-empty").textContent.trim()`); got == "" {
			t.Error("empty ledger showed blank empty state")
		}
		page.AssertClean(t)
	})
	// 2. Single objective + unfiled items + no running work on 390px phone: no phone rail fade, "Nothing in flight", unfiled rendered.
	t.Run("one-objective-unfiled-idle", func(t *testing.T) {
		v := workBoard([]wObj{{
			title: "Only objective with a very long title to verify wrapping and truncation without overflow",
			krs:   []wKR{{title: "Queued work only", items: []wItem{{state: domain.DossierOpen, title: "Waiting task"}}}},
		}})
		unfiled := workBoard([]wObj{{title: "Unfiled", krs: []wKR{{title: "Unfiled", items: []wItem{{state: domain.DossierOpen, title: "Loose item"}}}}}}).Lanes[0]
		unfiled.Objective.ID = "unfiled-objective"
		unfiled.Objective.Handle.Handle = ""
		v.Unfiled = &unfiled
		v.Status = nil
		fillOverview(&v)
		h := newWorkShell(t, v)
		page, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, page, 390, 844, true)
		page.Navigate(t, h.srv.URL+"/#/work")
		page.Wait(t, `document.querySelectorAll(".map-well").length === 2 && document.querySelector(".w-row") !== null`)
		if got := page.EvalString(t, `(() => {
			const bad = [];
			if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
			const rl = document.querySelector(".rail-list");
			if (rl.dataset.fade) bad.push("single-obj-has-fade:" + rl.dataset.fade);
			if (!/nothing in flight/i.test(document.querySelector(".map-summary")?.textContent || "")) bad.push("missing-idle-text");
			if (!/unfiled/i.test(document.body.innerText)) bad.push("missing-unfiled");
			return bad.join("; ");
		})()`); got != "" {
			t.Errorf("one-objective-unfiled-idle: %s", got)
		}
		page.AssertClean(t)
	})
}

func TestWorkMapDialWithoutExpectation(t *testing.T) {
	view := workBoard([]wObj{{title: "Release", krs: []wKR{
		{title: "Build", closed: true, items: landed(1)},
		{title: "Ship", items: []wItem{{state: domain.DossierOpen}}},
	}}})
	o := &view.Lanes[0].Objective
	o.StartsOn, o.DueOn = "2026-12-01", "2026-12-29"
	view.Plan.TimeShare.Value = new(0.5)
	o.Plan = &domain.GoalPlan{
		TimeShare: view.Plan.TimeShare,
		Reached:   domain.Reading[float64]{Value: new(1.0)},
		Target:    domain.Reading[float64]{Value: new(2.0)},
	}
	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelector(".map-dial b")?.textContent === "1/2"`)
	if got := page.EvalString(t, `(() => {
		const gauge = document.querySelector(".map-gauge");
		if (gauge.querySelector(".map-pace")) return gauge.textContent;
		if (!gauge.querySelector(".map-dial-tick")) return "missing time tick";
		if (document.querySelector(".map-well .map-pace")) return "unexpected objective pace";
		const tick = document.querySelector('.map-well .plan-meter-tick[data-kind="time"]');
		if (!tick || tick.hidden) return "missing objective time tick";
		return "";
	})()`); got != "" {
		t.Errorf("dated plan without expectation: %s", got)
	}
}

func TestWorkMapRefreshDialFocusAndCheckTip(t *testing.T) {
	view := realLedgerMapBoard()
	kr15 := &view.Lanes[8].KeyResults[14]
	kr15.Rows[660].Worker = &domain.BoardWorker{Role: domain.RunVerifier, NodeID: "id-YDJMUTVWWM6ZH6GYYS4PMQ4Y03"}
	kr15.Rows[660].ModelUnavailable = "model_missing"
	checkID := string(kr15.Rows[660].DossierID)

	h := newWorkShell(t, view)
	page, cancel := workBrowser(t)
	defer cancel()

	// 1. Desktop (1280x900): dial fallback without expectation, arrow identity across refresh, arrow removal when holds clear, and check tooltip.
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".map-block").length === 73 && document.querySelectorAll(".map-arrow").length === 2 && !document.querySelector(".kr-rows-tail .skeleton") && document.querySelector(".w-row") !== null`)
	page.Eval(t, `document.fonts.ready.then(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))))`)

	// Dial without expectations shows L0's plan-box KR count (62/73) as a neutral arc with no pace word and no red.
	if got := page.EvalString(t, `(() => {
		const bad = [];
		const planFig = document.querySelector(".plan-fig")?.textContent?.trim();
		const dialFig = document.querySelector(".map-dial b")?.textContent?.trim();
		if (dialFig !== planFig || dialFig !== "14/21") bad.push("dial-fig:" + dialFig + "!=plan:" + planFig);
		const gauge = document.querySelector(".map-gauge");
		if (/unknown/i.test(gauge.textContent)) bad.push("dial-unknown:" + gauge.textContent.trim());
		if (gauge.querySelector(".map-pace")) bad.push("dial-has-pace:" + gauge.querySelector(".map-pace").textContent);
		const arc = gauge.querySelector(".map-dial-arc");
		if (!arc || arc.dataset.behind === "true") bad.push("dial-arc-behind");
		if (parseFloat(arc?.getAttribute("stroke-dashoffset") || "100") >= 100) bad.push("dial-arc-empty");
		if (gauge.querySelector(".map-dial-deficit")) bad.push("dial-has-deficit");
		if (gauge.querySelector(".map-dial-tick")) bad.push("dial-has-tick");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("dial without expectation: %s", got)
	}

	// Arrow stability across a live refresh with identical dependencies: same DOM elements, never 0 arrows.
	page.Eval(t, `(() => {
		const map = document.querySelector(".goal-map");
		window.__beforeBlock = map.querySelector(".map-block");
		window.__beforeArrows = [...map.querySelectorAll(".map-arrow")];
		window.__minArrows = window.__beforeArrows.length;
		window.__arrowObs = new MutationObserver(() => {
			const n = map.querySelectorAll(".map-arrow").length;
			if (n < window.__minArrows) window.__minArrows = n;
		});
		window.__arrowObs.observe(map, { childList: true });
	})()`)
	h.push()
	page.Wait(t, `!window.__beforeBlock.isConnected && !document.querySelector('.work[data-updating="true"]')`)
	if got := page.EvalString(t, `(async () => {
		await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
		window.__arrowObs.disconnect();
		const bad = [];
		const after = [...document.querySelectorAll(".map-arrow")];
		if (window.__minArrows < 2) bad.push("dropped-to:" + window.__minArrows);
		if (after.length !== 2) bad.push("after-count:" + after.length);
		else if (after[0] !== window.__beforeArrows[0] || after[1] !== window.__beforeArrows[1]) bad.push("arrow-replaced");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("arrow refresh stability: %s", got)
	}

	// Clearing all dependencies removes old arrows even though edges is now empty.
	cleared := view
	cleared.Holds = nil
	cleared.Overview = nil
	h.serve(cleared)
	h.push()
	page.Wait(t, `!document.querySelector('.work[data-updating="true"]') && document.querySelectorAll(".map-arrow").length === 0`)
	// With neither expectations nor overview counts from L0, the dial stays "unknown".
	if got := page.EvalString(t, `document.querySelector(".map-dial b")?.textContent?.trim() || ""`); got != "unknown" {
		t.Errorf("dial without L0 overview figure = %q, want unknown", got)
	}

	// Running check tooltip says "verifier" once, never "verifier · verifier".
	page.Eval(t, `document.querySelector('.map-result[data-kr="kr-9-15"]').click()`)
	page.Wait(t, fmt.Sprintf(`document.querySelector('.w-row[data-key="w:%s"] .cell[data-status="running"]') !== null`, checkID))
	page.Eval(t, fmt.Sprintf(`(() => {
		const cell = document.querySelector('.w-row[data-key="w:%s"] .cell[data-status="running"]');
		cell.dispatchEvent(new PointerEvent("pointerenter", { bubbles: false, pointerType: "mouse" }));
	})()`, checkID))
	page.Wait(t, `document.querySelector(".w-tip") !== null`)
	if got := page.EvalString(t, `(() => {
		const text = document.querySelector(".w-tip")?.textContent || "";
		if (/verifier\s*·\s*verifier/i.test(text)) return "duplicate-role:" + text;
		if (!/verifier/i.test(text)) return "missing-role:" + text;
		return "";
	})()`); got != "" {
		t.Errorf("running check tooltip: %s", got)
	}

	// 2. Phone (390x844): focusing an objective chip inside .rail-list clears the 28px fade so contrast stays >= 4.5:1.
	h.serve(view)
	setViewport(t, page, 390, 844, true)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.Wait(t, `document.querySelectorAll(".rail-entry").length === 13 && document.querySelector(".rail-list").dataset.fade === "right"`)
	if got := page.EvalString(t, `(() => {
		const bad = [];
		const rl = document.querySelector(".rail-list");
		const maskOf = () => {
			const cs = getComputedStyle(rl);
			return cs.maskImage !== "none" ? cs.maskImage : cs.webkitMaskImage;
		};
		if (maskOf() === "none") bad.push("no-initial-fade");
		const chip = rl.querySelector(".rail-entry");
		chip.focus();
		if (maskOf() !== "none") bad.push("fade-active-while-focused:" + maskOf());
		chip.blur();
		if (maskOf() === "none") bad.push("fade-did-not-return");
		return bad.join("; ");
	})()`); got != "" {
		t.Errorf("phone rail focus fade: %s", got)
	}
	page.AssertClean(t)
}

func TestWorkFewOrNoGoalsTruthfulness(t *testing.T) {
	reading := func(v float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &v} }
	asOf := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	viewports := []struct {
		name   string
		w, h   int
		mobile bool
	}{
		{"1280", 1280, 900, false},
		{"390", 390, 844, true},
	}
	saveShot := func(t *testing.T, page interface{ Screenshot(testing.TB) []byte }, name string) {
		t.Helper()
		dir := os.Getenv("TEUET_SCREENSHOT_DIR")
		if dir == "" {
			return
		}
		if err := os.WriteFile(filepath.Join(dir, name+".png"), page.Screenshot(t), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Items without a goal: "Unfiled" once, no "0/1 KRs", clicking its map block scrolls to the Unfiled block.
	t.Run("unfiled", func(t *testing.T) {
		v := workBoard([]wObj{
			{title: "First objective", krs: []wKR{
				{title: "KR 1.1", items: landed(6)},
				{title: "KR 1.2", items: landed(6)},
			}},
		})
		unfiled := workBoard([]wObj{{title: "Unfiled", krs: []wKR{{title: "Unfiled", items: []wItem{
			{state: domain.DossierRunning, title: "Loose running item"},
			{state: domain.DossierOpen, title: "Loose queued item"},
		}}}}}).Lanes[0]
		unfiled.Objective.ID = "unfiled-objective"
		unfiled.Objective.Handle.Handle = ""
		unfiled.KeyResults[0].Progress.KeyResult.ID = domain.UnfiledKR
		unfiled.KeyResults[0].Progress.KeyResult.Handle.Handle = ""
		unfiled.KeyResults[0].Counts = domain.BoardCounts{Running: 1, Queued: 1}
		unfiled.Counts = domain.BoardCounts{Running: 1, Queued: 1}
		v.Unfiled = &unfiled
		v.Counts.Running++
		v.Counts.Queued++
		fillOverview(&v)
		h := newWorkShell(t, v)
		for _, vp := range viewports {
			t.Run(vp.name, func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, vp.w, vp.h, vp.mobile)
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelector('.map-well[data-objective="unfiled-objective"]') !== null && document.querySelector('.o-block[data-key="o:unfiled-objective"]') !== null`)
				saveShot(t, page, "unfiled-"+vp.name)
				if got := page.EvalString(t, `(() => {
					const bad = [];
					if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
					const well = document.querySelector('.map-well[data-objective="unfiled-objective"]');
					const sumText = well.querySelector(".map-objective").textContent.replace(/\s+/g, " ").trim();
					if (well.innerText.match(/unfiled/gi)?.length !== 1) bad.push("well:" + well.innerText);
					if (/\d+\/\d+\s*krs/i.test(sumText)) bad.push("summary-krs:" + sumText);
					if (/unknown/i.test(sumText)) bad.push("summary-unknown:" + sumText);
					const block = well.querySelector('.map-result[data-kr="unfiled-kr"]');
					if (!block?.getAttribute("aria-label").includes("Unfiled") || !block.innerText.includes("0/2")) bad.push("block label or count");
					return bad.join("; ");
				})()`); got != "" {
					t.Errorf("unfiled map text: %s", got)
				}
				page.Eval(t, `window.scrollTo({ top: 0, behavior: "instant" })`)
				page.Click(t, `.map-result[data-kr="unfiled-kr"]`)
				page.Wait(t, `(() => {
					const blk = document.querySelector('.o-block[data-key="o:unfiled-objective"]');
					if (!blk) return false;
					const r = blk.getBoundingClientRect();
					return r.top < innerHeight && r.bottom > 0 && (blk.classList.contains("m-jump") || blk.querySelector(".m-jump") !== null || window.scrollY > 0);
				})()`)
				page.AssertClean(t)
			})
		}
	})

	// 2a. Empty space: no map, no view bar, "No objectives recorded yet."
	t.Run("empty-space", func(t *testing.T) {
		h := newWorkShell(t, domain.BoardView{ContractVersion: domain.ReadContractVersion, AsOf: asOf})
		for _, vp := range viewports {
			t.Run(vp.name, func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, vp.w, vp.h, vp.mobile)
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelector(".work-empty:not([hidden])") !== null`)
				saveShot(t, page, "empty-space-"+vp.name)
				if got := page.EvalString(t, `(() => {
					const bad = [];
					if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
					if (!document.querySelector(".goal-map").hidden) bad.push("map-visible");
					if (!document.querySelector(".work-view-bar").hidden) bad.push("viewbar-visible");
					const txt = document.querySelector(".work-empty").textContent.trim();
					if (txt !== "No objectives recorded yet.") bad.push("empty-text:" + txt);
					return bad.join("; ");
				})()`); got != "" {
					t.Errorf("empty space: %s", got)
				}
				page.AssertClean(t)
			})
		}
	})

	// 2b. All goals closed without dossiers: no map, no view bar, says all are finished (never "No objectives recorded yet.").
	t.Run("all-closed-no-dossiers", func(t *testing.T) {
		h := newWorkShell(t, domain.BoardView{ContractVersion: domain.ReadContractVersion, AsOf: asOf, ClosedObjectives: 2})
		for _, vp := range viewports {
			t.Run(vp.name, func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, vp.w, vp.h, vp.mobile)
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelector(".work-empty:not([hidden])") !== null`)
				saveShot(t, page, "all-closed-empty-"+vp.name)
				if got := page.EvalString(t, `(() => {
					const bad = [];
					if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
					if (!document.querySelector(".goal-map").hidden) bad.push("map-visible");
					if (!document.querySelector(".work-view-bar").hidden) bad.push("viewbar-visible");
					const txt = document.querySelector(".work-empty").textContent.trim();
					if (/no objectives recorded/i.test(txt)) bad.push("false-empty-text:" + txt);
					if (!/2/.test(txt) || !/finished|closed/i.test(txt)) bad.push("unexpected-text:" + txt);
					return bad.join("; ");
				})()`); got != "" {
					t.Errorf("all closed no dossiers: %s", got)
				}
				page.AssertClean(t)
			})
		}
	})

	// 2c. All goals closed with dossiers: map shows 0/0 (never "unknown" twice).
	t.Run("all-closed-with-dossiers", func(t *testing.T) {
		v := workBoard([]wObj{{title: "Finished goal", krs: []wKR{{title: "Done KR", closed: true, items: landed(1)}}}})
		v.Lanes[0].Objective.Closed = true
		v.Lanes[0].Status = domain.ObjectiveArchived
		v.ClosedObjectives = 1
		v.Overview = nil
		h := newWorkShell(t, v)
		for _, vp := range viewports {
			t.Run(vp.name, func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, vp.w, vp.h, vp.mobile)
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelector(".map-well") !== null`)
				saveShot(t, page, "all-closed-dossiers-"+vp.name)
				if got := page.EvalString(t, `(() => {
					const bad = [];
					if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
					const total = document.querySelector(".map-total b")?.textContent.trim();
					const dial = document.querySelector(".map-dial b")?.textContent.trim();
					if (total !== "0/0") bad.push("summary-total:" + total);
					if (dial !== "0/0") bad.push("dial-fig:" + dial);
					if (/unknown/i.test(document.querySelector(".map-top")?.textContent || "")) bad.push("top-unknown:" + document.querySelector(".map-top").textContent);
					return bad.join("; ");
				})()`); got != "" {
					t.Errorf("all closed with dossiers: %s", got)
				}
				page.AssertClean(t)
			})
		}
	})

	// 3. Only some goals have expectations: dial matches sidebar total (0/3) and shows no pace.
	t.Run("partial-expectations", func(t *testing.T) {
		behind := true
		exp := &domain.Expected{
			Points:  []domain.ExpectedPoint{{On: "2026-04-01", Value: 0}, {On: "2026-05-01", Value: 1}},
			Setting: domain.Setting{By: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, At: asOf},
		}
		v := workBoard([]wObj{
			{title: "Expected one", krs: []wKR{{title: "K1", items: []wItem{{state: domain.DossierOpen}}}}},
			{title: "Expected two", krs: []wKR{{title: "K2", items: []wItem{{state: domain.DossierOpen}}}}},
			{title: "Unplanned three", krs: []wKR{{title: "K3", items: []wItem{{state: domain.DossierOpen}}}}},
		})
		for i := 0; i < 2; i++ {
			v.Lanes[i].Objective.Expected = exp
			v.Lanes[i].Objective.Plan = &domain.GoalPlan{
				TimeShare: reading(0.5), Reached: reading(0), Target: reading(1),
				Expected: reading(1), Difference: new(-1.0), Behind: &behind,
			}
		}
		v.ExpectedObjectives = 2
		v.Plan = domain.GoalPlan{
			TimeShare: reading(0.5), Reached: reading(0), Target: reading(2),
			Expected: reading(2), Difference: new(-2.0), Behind: &behind,
		}
		fillOverview(&v)
		h := newWorkShell(t, v)
		for _, vp := range viewports {
			t.Run(vp.name, func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, vp.w, vp.h, vp.mobile)
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelectorAll(".map-well").length === 3`)
				saveShot(t, page, "partial-expectations-"+vp.name)
				if got := page.EvalString(t, `(() => {
					const bad = [];
					if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
					const dial = document.querySelector(".map-dial b")?.textContent.trim();
					const total = document.querySelector(".map-total b")?.textContent.trim();
					const planFig = document.querySelector(".plan-fig")?.textContent.trim();
					if (dial !== "0/3") bad.push("dial:" + dial);
					if (total !== "0/3") bad.push("total:" + total);
					if (planFig !== "0/3") bad.push("planFig:" + planFig);
					const gauge = document.querySelector(".map-gauge");
					if (gauge.querySelector(".map-pace")) bad.push("dial-pace:" + gauge.querySelector(".map-pace").textContent);
					if (gauge.querySelector(".map-dial-tick")) bad.push("dial-has-tick");
					if (gauge.querySelector(".map-dial-deficit")) bad.push("dial-has-deficit");
					return bad.join("; ");
				})()`); got != "" {
					t.Errorf("partial expectations: %s", got)
				}
				page.AssertClean(t)
			})
		}
	})

	// 4. Key result without work until a date: no bare handle link in summary, "Nothing in flight" stays.
	t.Run("waiting-kr-idle", func(t *testing.T) {
		v := workBoard([]wObj{{title: "Roadmap", krs: []wKR{
			{title: "Queued KR", items: []wItem{{state: domain.DossierOpen, title: "Ready work"}}},
			{title: "Future KR"},
		}}})
		v.Status = []domain.StatusLine{
			{Group: "waiting", Ref: v.Lanes[0].KeyResults[1].Progress.KeyResult.ID, Handle: "O1.KR2", Why: "kr_idle", Since: asOf},
		}
		fillOverview(&v)
		h := newWorkShell(t, v)
		for _, vp := range viewports {
			t.Run(vp.name, func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, vp.w, vp.h, vp.mobile)
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelector(".map-summary") !== null`)
				saveShot(t, page, "waiting-kr-"+vp.name)
				if got := page.EvalString(t, `(() => {
					const bad = [];
					if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
					const sum = document.querySelector(".map-summary");
					const links = [...sum.querySelectorAll("a")].map((a) => a.textContent.trim());
					if (links.includes("O1.KR2")) bad.push("bare-kr-link:" + links.join(","));
					if (!/nothing in flight/i.test(sum.textContent)) bad.push("missing-nothing-in-flight:" + sum.textContent);
					return bad.join("; ");
				})()`); got != "" {
					t.Errorf("waiting kr idle: %s", got)
				}
				page.AssertClean(t)
			})
		}
	})

	// 5. Goal with dates and no expectation: no "49%" in rail or map block, time tick stays on both meters.
	t.Run("dated-no-expectation", func(t *testing.T) {
		v := workBoard([]wObj{{title: "Release", krs: []wKR{
			{title: "Build", items: []wItem{{state: domain.DossierOpen}}},
			{title: "Ship", items: []wItem{{state: domain.DossierOpen}}},
		}}})
		o := &v.Lanes[0].Objective
		o.StartsOn, o.DueOn = "2026-04-01", "2026-05-01"
		v.Plan.TimeShare = reading(0.49)
		o.Plan = &domain.GoalPlan{
			TimeShare: reading(0.49),
			Reached:   reading(0),
			Target:    reading(2),
		}
		fillOverview(&v)
		h := newWorkShell(t, v)
		for _, vp := range viewports {
			t.Run(vp.name, func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, vp.w, vp.h, vp.mobile)
				page.Navigate(t, h.srv.URL+"/#/work")
				page.Wait(t, `document.querySelector(".rail-entry") !== null && document.querySelector(".map-well") !== null`)
				saveShot(t, page, "dated-no-exp-"+vp.name)
				if got := page.EvalString(t, `(() => {
					const bad = [];
					if (document.documentElement.scrollWidth > innerWidth) bad.push("overflow");
					const railDiff = document.querySelector(".rail-entry .rail-diff")?.textContent.trim() || "";
					if (railDiff.includes("49%")) bad.push("rail-diff-has-pct:" + railDiff);
					const railTick = document.querySelector('.rail-entry .rail-meter-tick[data-kind="time"]');
					if (!railTick || railTick.hidden) bad.push("rail-tick-missing");
					const mapPace = document.querySelector(".map-well .map-objective .map-pace");
					if (mapPace) bad.push("map-pace-present:" + mapPace.textContent);
					const mapTick = document.querySelector('.map-well .map-objective .plan-meter-tick[data-kind="time"]');
					if (!mapTick || mapTick.hidden) bad.push("map-tick-missing");
					const sumState = document.querySelector(".plan-sum-state")?.textContent.trim() || "";
					if (sumState.includes("49%")) bad.push("plan-sum-state-has-pct:" + sumState);
					return bad.join("; ");
				})()`); got != "" {
					t.Errorf("dated no expectation: %s", got)
				}
				page.AssertClean(t)
			})
		}
	})
}
