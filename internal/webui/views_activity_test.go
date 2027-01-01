package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// activityShell serves a canned Team view with item fields supplied by L0 in production.
func activityShell(t *testing.T, view *atomic.Pointer[domain.TeamView], board ...*domain.BoardView) *httptest.Server {
	cells := map[domain.ID]domain.BoardCell{}
	if len(board) > 0 && board[0] != nil {
		for _, lane := range board[0].Lanes {
			for _, kr := range lane.KeyResults {
				for _, cell := range kr.Rows {
					cells[cell.DossierID] = cell
				}
			}
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
		result := *view.Load()
		result.Decisions.Items = slices.Clone(result.Decisions.Items)
		for i := range result.Decisions.Items {
			d := &result.Decisions.Items[i]
			d.Items = slices.Clone(d.Items)
			for j := range d.Items {
				it := &d.Items[j]
				if cell, ok := cells[it.DossierID]; ok {
					if it.Title == "" {
						it.Title = cell.Title
					}
					it.State = cell.State
				}
			}
		}
		writeTestJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

var feedAt = time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

func feedLine(id, kind string, ago time.Duration, handles ...string) domain.TeamDecision {
	d := domain.TeamDecision{ID: domain.ID(id), Actor: "alice", Kind: kind, At: feedAt.Add(-ago), EventIDs: []domain.ID{}, Total: len(handles)}
	for _, h := range handles {
		d.Items = append(d.Items, domain.TeamDecisionItem{DossierID: domain.ID("d-" + h), Handle: h})
	}
	return d
}

func feedView(decisions ...domain.TeamDecision) *domain.TeamView {
	return &domain.TeamView{
		ContractVersion: domain.ReadContractVersion, AsOf: feedAt, Evidence: domain.Evidence{EventIDs: []domain.ID{}, ArtifactHashes: []domain.Hash{}},
		Members: []domain.TeamMemberStatus{}, Nodes: []domain.NodeStatus{},
		Steers:          domain.TeamPage[domain.TeamSteerRow]{Items: []domain.TeamSteerRow{}},
		RelayedVerdicts: domain.TeamPage[domain.TeamVerdictRow]{Items: []domain.TeamVerdictRow{}},
		Decisions:       domain.TeamPage[domain.TeamDecision]{Items: decisions, Total: len(decisions)},
	}
}

func TestActivityKeepsFeedAfterLateDecisions(t *testing.T) {
	var team atomic.Pointer[domain.TeamView]
	team.Store(feedView())
	srv := activityShell(t, &team)
	browser, cancel := workBrowser(t)
	defer cancel()
	const feed = `[data-view="activity-feed"]`
	const feedTab = `a[data-section-link="feed"]`
	const decisionsTab = `a[data-section-link="decisions"]`

	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, feed)
	browser.Click(t, decisionsTab)
	browser.WaitSelector(t, `[data-view="decisions"]`)
	browser.Click(t, feedTab)
	browser.WaitSelector(t, feed)
	browser.Eval(t, `(() => {
		const fetch = window.fetch.bind(window);
		window.fetch = (url, ...args) => {
			if (url !== "/api/v1/views/attention") return fetch(url, ...args);
			return new Promise(resolve => {
				window.releaseAttention = () => resolve(Response.json({ owner: [], l3: [] }));
			});
		};
	})()`)
	browser.Click(t, decisionsTab)
	browser.Wait(t, `typeof window.releaseAttention === "function"`)
	browser.Click(t, feedTab)
	browser.WaitSelector(t, feed)
	browser.Eval(t, `window.releaseAttention()`)
	browser.Eval(t, `new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))))`)
	if got := browser.EvalString(t, `document.querySelector(".activity-body").firstElementChild.dataset.view`); got != "activity-feed" {
		t.Fatalf("Activity body after the delayed Decisions response = %q, want activity-feed", got)
	}
}

// A 129-item line stacks its first three items (handle + title, one per line) and a "+126 more" line, at a
// bounded height regardless of viewport width, every handle links to the Work page, deliveries and decisions
// share one list newest first, and no "Working now" table exists.
func TestActivityFeedCapsBulkEntriesAndLinksToWork(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	var handles []string
	for i := 1; i <= 129; i++ {
		handles = append(handles, fmt.Sprintf("O4.KR2.W%d", i))
	}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(
		feedLine("landed-1", "landed", time.Minute, "O1.KR1.W1"),
		feedLine("bulk", "landed", 2*time.Minute, handles...),
		feedLine("approve-1", "approve", 3*time.Minute, "O2.KR1.W3"),
	))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	const probe = `(() => {
  const root = document.querySelector('#view-root [data-view="activity"]');
  const bulk = root.querySelector('[data-key="decision:bulk"]');
  const keys = [...root.querySelectorAll('[data-key^="decision:"]')].map((n) => n.dataset.key);
  return JSON.stringify({
    links: [...bulk.querySelectorAll('a.feed-handle')].map((a) => a.getAttribute('href')),
    more: bulk.querySelector('.feed-more')?.textContent,
    itemLines: bulk.querySelectorAll('.feed-item-line').length,
    height: Math.round(bulk.getBoundingClientRect().height),
    keys, working: root.querySelectorAll('[data-section="working-now"], table').length,
    loading: document.body.textContent.includes('Loading'),
  });
})()`
	// Four stacked sub-lines (3 items + "+N more") plus the verb/time line is a small, fixed height that does not
	// grow with the viewport width — unlike the old single flex-wrap line, nothing here reflows by width.
	const maxHeight = 160
	for _, width := range []int{1440, 390} {
		browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": width < 600}, nil)
		browser.Navigate(t, srv.URL+"/#/activity")
		browser.WaitSelector(t, `[data-view="activity"] [data-key="decision:bulk"]`)
		got := browser.EvalString(t, probe)
		for _, want := range []string{
			`"links":["#/work/O4.KR2.W1","#/work/O4.KR2.W2","#/work/O4.KR2.W3"]`, `"more":"+126 more"`, `"itemLines":3`,
			`"keys":["decision:landed-1","decision:bulk","decision:approve-1"]`, `"working":0`, `"loading":false`,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%dpx: feed lacks %s in %s", width, want, got)
			}
		}
		if height := browser.EvalInt(t, `JSON.parse(`+probe+`).height`); height > maxHeight {
			t.Errorf("%dpx: bulk entry is %dpx tall, want <= %d", width, height, maxHeight)
		}
	}
	browser.AssertClean(t)
}

// A decision arriving over a live update lands at the top with its own node while every other line keeps its node;
// scrolled away from the top, nothing moves and a "1 new" pill brings the reader back up.
func TestActivityFeedInsertsLiveWithoutMovingScroll(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	var lines []domain.TeamDecision
	for i := range 60 {
		lines = append(lines, feedLine(fmt.Sprintf("old-%02d", i), "approve", time.Duration(i+2)*time.Minute, fmt.Sprintf("O1.KR1.W%d", i+1)))
	}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(lines...))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:old-00"]`)
	browser.Eval(t, `Promise.all([...document.fonts].map((f) => f.load())).then(() => document.fonts.ready).then(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))).then(() => 0)`)
	browser.Eval(t, `window.__first = document.querySelector('[data-key="decision:old-00"]'); window.scrollTo(0, 600); document.getElementById('view-root').scrollTop = 600; 0`)
	scrolled := browser.EvalInt(t, `Math.max(window.scrollY, document.getElementById('view-root').scrollTop)`)
	if scrolled < 300 {
		t.Fatalf("page did not scroll: %d", scrolled)
	}

	served.Store(feedView(append([]domain.TeamDecision{feedLine("fresh", "landed", 0, "O9.KR1.W1")}, lines...)...))
	refreshActivity(t, browser)
	browser.WaitSelector(t, `[data-key="decision:fresh"]`)
	got := browser.EvalString(t, `JSON.stringify({
  y: Math.max(window.scrollY, document.getElementById('view-root').scrollTop),
  same: window.__first === document.querySelector('[data-key="decision:old-00"]'),
  top: document.querySelector('[data-key^="decision:"]').dataset.key,
  pill: document.querySelector('.feed-pill').hidden ? '' : document.querySelector('.feed-pill').textContent,
})`)
	for _, want := range []string{fmt.Sprintf(`"y":%d`, scrolled), `"same":true`, `"top":"decision:fresh"`, `"pill":"1 new"`} {
		if !strings.Contains(got, want) {
			t.Errorf("live insert lacks %s in %s", want, got)
		}
	}
	browser.Click(t, `.feed-pill`)
	browser.Wait(t, `Math.max(window.scrollY, document.getElementById('view-root').scrollTop) === 0 && document.querySelector('.feed-pill').hidden`)
	browser.AssertClean(t)
}

// A burst that merges a goal change into its later landing (or a plain approve the Board already shows
// confirmed) must count, and show, the same way under every filter chip as it does in the day header's own
// tally: the header's "N landed"/"N goals revised" counts are event counts, not burst counts, so a filter
// chip matches a burst the instant any one of its merged events is of that kind -- never only the burst's
// newest (displayed) kind, which is what the header never looked at either.
func TestActivityFiltersMatchDayHeader(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	board := &domain.BoardView{
		ContractVersion: domain.ReadContractVersion,
		Lanes: []domain.BoardLane{{
			KeyResults: []domain.BoardKR{{
				Rows: []domain.BoardCell{{
					DossierID: domain.ID("d-O1.KR1.W3"), Handle: "O1.KR1.W3", Title: "Confirmed item", State: domain.DossierConfirmed,
				}},
			}},
		}},
	}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(
		// l1 (landed) merges with g1 (goal_acceptance) into one burst, same item, 1 minute apart: the burst's
		// newest kind is "landed", but it still carries a goal change.
		feedLine("l1", "landed", 4*time.Minute, "O1.KR1.W1"),
		feedLine("g1", "goal_acceptance", 5*time.Minute, "O1.KR1.W1"),
		feedLine("l2", "landed", 10*time.Minute, "O1.KR1.W2"),
		// ap1 is an approval for an item that the Board now shows as confirmed.
		feedLine("ap1", "approve", 15*time.Minute, "O1.KR1.W3"),
		feedLine("rj1", "reject", 20*time.Minute, "O1.KR1.W4"),
	))
	srv := activityShell(t, &served, board)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:l1"]`)

	keysOf := `[...document.querySelectorAll('[data-key^="decision:"]:not([data-leaving])')].map((n) => n.dataset.key)`
	summary := browser.EvalString(t, `document.querySelector('.feed-day-summary').textContent`)
	for _, want := range []string{"2 confirmed", "1 rejected", "1 goals revised"} {
		if !strings.Contains(summary, want) {
			t.Errorf("day summary = %q, want it to contain %q", summary, want)
		}
	}

	clickFilter := func(kind string) []string {
		browser.Click(t, fmt.Sprintf(`.feed-filter-btn[data-filter=%q]`, kind))
		browser.Wait(t, fmt.Sprintf(`document.querySelector('.feed-filter-btn[data-filter=%q]').getAttribute('aria-pressed') === "true"`, kind))
		var out []string
		for _, k := range strings.Split(strings.Trim(browser.EvalString(t, "JSON.stringify("+keysOf+")"), "[]"), ",") {
			k = strings.Trim(k, `"`)
			if k != "" {
				out = append(out, k)
			}
		}
		return out
	}

	if got := clickFilter("landed"); strings.Join(got, ",") != "decision:l1,decision:l2" {
		t.Errorf("confirmed filter keys = %v, want the two recorded confirmations", got)
	}
	if got := clickFilter("goals"); strings.Join(got, ",") != "decision:l1" {
		t.Errorf("goals filter keys = %v, want the 1 burst the day header's \"1 goals revised\" counts", got)
	}
	if got := clickFilter("decisions"); strings.Join(got, ",") != "decision:ap1,decision:rj1" {
		t.Errorf("decisions filter keys = %v, want the approval and rejection", got)
	}
	browser.AssertClean(t)
}

// Expanding a bulk entry's "+N more" opens the rest of its items in place, below the verb/time line and at the
// same left edge as the shown items -- never as a second column beside the entry (which also squeezed the
// verb/time line) -- and the "+N more" link itself hides while open, so there is only ever one way to see it:
// open or folded back.
func TestActivityMoreExpandsInline(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(feedLine("bulk", "landed", time.Minute, "O1.KR1.W1", "O1.KR1.W2", "O1.KR1.W3", "O1.KR1.W4")))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:bulk"] .feed-more`)

	probe := `(() => {
  const entry = document.querySelector('[data-key="decision:bulk"]');
  const main = entry.querySelector('.feed-entry-main');
  const expand = entry.querySelector('.feed-expand');
  const more = entry.querySelector('.feed-more');
  const row1 = entry.querySelector('.feed-entry-line1').getBoundingClientRect();
  const row2 = entry.querySelector('.feed-entry-line2').getBoundingClientRect();
  return JSON.stringify({
    hasExpand: Boolean(expand),
    insideMain: expand ? main.contains(expand) : null,
    belowRow2: expand ? expand.getBoundingClientRect().top >= row2.bottom - 1 : null,
    leftAligned: expand ? Math.abs(expand.getBoundingClientRect().left - row1.left) < 2 : null,
    rightOfEntry: expand ? expand.getBoundingClientRect().left >= entry.getBoundingClientRect().right : null,
    moreVisible: more.getClientRects().length > 0,
  });
})()`

	if got := browser.EvalString(t, probe); !strings.Contains(got, `"hasExpand":false`) || !strings.Contains(got, `"moreVisible":true`) {
		t.Fatalf("before expanding: %s", got)
	}

	browser.Click(t, `[data-key="decision:bulk"] .feed-more`)
	browser.Wait(t, `document.querySelector('[data-key="decision:bulk"] .feed-expand') !== null`)
	got := browser.EvalString(t, probe)
	for _, want := range []string{`"insideMain":true`, `"belowRow2":true`, `"leftAligned":true`, `"rightOfEntry":false`, `"moreVisible":false`} {
		if !strings.Contains(got, want) {
			t.Errorf("after expanding: %s lacks %s", got, want)
		}
	}

	// Folding back (clicking the entry, since the "+N more" link itself is hidden) restores the link and removes
	// the expansion.
	browser.Click(t, `[data-key="decision:bulk"] .feed-entry-line2`)
	browser.Wait(t, `document.querySelector('[data-key="decision:bulk"] .feed-expand') === null`)
	if got := browser.EvalString(t, probe); !strings.Contains(got, `"hasExpand":false`) || !strings.Contains(got, `"moreVisible":true`) {
		t.Errorf("after folding back: %s", got)
	}
	browser.AssertClean(t)
}

func refreshActivity(t *testing.T, browser *cdp.Page) {
	t.Helper()
	browser.Eval(t, fmt.Sprintf(`(async () => {
		const view = await import(%q);
		await view.update(document.querySelector('#view-root').firstElementChild, {});
	})()`, bundledModuleURL(t, browser, "/views/activity.js")))
}

func TestActivityFiltersBeforeFirstDecision(t *testing.T) {
	t.Parallel()
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView())
	srv := activityShell(t, &served)
	browser, cancel := workBrowser(t)
	defer cancel()

	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			setViewport(t, browser, width, 800, width == 390)
			browser.Navigate(t, srv.URL+"/#/activity")
			browser.WaitSelector(t, `[data-key="empty"]`)
			for _, filter := range []struct{ kind, label string }{
				{"landed", "Confirmed"},
				{"goals", "Goal changes"},
			} {
				browser.Click(t, fmt.Sprintf(`.feed-filter-btn[data-filter="%s"]`, filter.kind))
				got := browser.EvalString(t, `document.querySelector(".feed").textContent`)
				if !strings.Contains(got, "Nothing under "+filter.label+".") || !strings.Contains(got, "Show all") {
					t.Errorf("empty %s feed = %q, want the filter name and Show all", filter.label, got)
					continue
				}
				if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
					name := fmt.Sprintf("first-%s-%d.png", filter.kind, width)
					if err := os.WriteFile(filepath.Join(dir, name), browser.Screenshot(t), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				browser.Click(t, `.feed [data-action="show-all"]`)
				browser.Wait(t, `document.querySelector('[data-filter="all"]').getAttribute("aria-pressed") === "true" && document.querySelector('[data-key="empty"]')`)
			}
			browser.AssertClean(t)
		})
	}
}

// TestActivityFilteredEmptyAndDayTotals pins that a filter with no matching entries explains that
// nothing of that kind exists and offers "Show all", and a filter with matches shows day totals
// only for what is shown rather than the whole unfiltered day.
func TestActivityFilteredEmptyAndDayTotals(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(
		feedLine("l1", "landed", 5*time.Minute, "O1.KR1.W1"),
		feedLine("l2", "landed", 10*time.Minute, "O1.KR1.W2"),
		feedLine("rj1", "reject", 15*time.Minute, "O1.KR1.W3"),
	))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			setViewport(t, browser, width, 800, width == 390)
			browser.Navigate(t, srv.URL+"/#/activity")
			browser.WaitSelector(t, `[data-key="decision:l1"]`)

			// Empty filter: explains there is nothing of this kind and offers Show all.
			browser.Click(t, `.feed-filter-btn[data-filter="goals"]`)
			browser.WaitSelector(t, `[data-key="empty-filter"]`)
			emptyText := browser.EvalString(t, `document.querySelector('[data-key="empty-filter"]').textContent`)
			if !strings.Contains(emptyText, "Goal changes") {
				t.Errorf("empty filter text = %q, want it to name Goal changes", emptyText)
			}
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("feed-empty-filter-%d.png", width)), browser.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			browser.Click(t, `[data-key="empty-filter"] [data-action="show-all"]`)
			browser.Wait(t, `document.querySelector('.feed-filter-btn[data-filter="all"]').getAttribute('aria-pressed') === "true" && document.querySelectorAll('[data-key^="decision:"]').length === 3`)

			// Non-empty filter: day totals count only what is shown.
			browser.Click(t, `.feed-filter-btn[data-filter="decisions"]`)
			browser.Wait(t, `document.querySelectorAll('[data-key^="decision:"]').length === 1`)
			summary := browser.EvalString(t, `document.querySelector('.feed-day-summary').textContent`)
			if !strings.Contains(summary, "1 rejected") || strings.Contains(summary, "confirmed") {
				t.Errorf("filtered day summary = %q, want only \"1 rejected\" (no unfiltered confirmed count)", summary)
			}
			if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("feed-filtered-%d.png", width)), browser.Screenshot(t), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := browser.EvalString(t, `String(document.documentElement.scrollWidth <= innerWidth)`); got != "true" {
				t.Errorf("horizontal overflow at %dpx", width)
			}
			browser.AssertClean(t)
		})
	}
}
