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
			// 1. O9 inside first screen at 1280x900 and 390x844; finished & quiet objectives are low rows; phone stays at scrollY=0.
			if (innerWidth >= 1280) {
				if (o9.getBoundingClientRect().top >= 900) bad.push("o9-below-fold:" + Math.round(o9.getBoundingClientRect().top));
				if (o1.getBoundingClientRect().height > 44) bad.push("o1-too-tall:" + Math.round(o1.getBoundingClientRect().height));
				if (o10.getBoundingClientRect().height > 44) bad.push("o10-too-tall:" + Math.round(o10.getBoundingClientRect().height));
			} else {
				if (window.scrollY !== 0) bad.push("phone-scrolled:" + Math.round(window.scrollY));
				if (o9.getBoundingClientRect().top >= 844) bad.push("phone-o9-below-fold:" + Math.round(o9.getBoundingClientRect().top));
				if (o1.getBoundingClientRect().height > 36) bad.push("phone-o1-too-tall:" + Math.round(o1.getBoundingClientRect().height));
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
			// 4. Titles: <= 2 lines for big cards, 1 line for low rows, full title in aria-label/title.
			for (const s of o9.querySelectorAll('.map-block[data-large="true"] .map-title strong')) {
				const lh = parseFloat(getComputedStyle(s).lineHeight);
				if (s.getBoundingClientRect().height > lh * 2.3) bad.push("big-title-lines:" + Math.round(s.getBoundingClientRect().height / lh));
			}
			if (innerWidth >= 1280) {
				const s1 = o1.querySelector("summary .map-title strong");
				const lh1 = parseFloat(getComputedStyle(s1).lineHeight);
				if (s1.getBoundingClientRect().height > lh1 * 1.4) bad.push("low-title-lines:" + Math.round(s1.getBoundingClientRect().height / lh1));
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
			const low = document.querySelector('.map-well[data-objective="o10"] details');
			low.open = true;
			for (const block of low.querySelectorAll('.map-block[data-empty="false"]')) {
				if (!block.querySelector(".map-cells i")?.getBoundingClientRect().width) bad.push("low-bar");
			}
			const o1 = document.querySelector('.map-well[data-objective="o1"] summary');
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
