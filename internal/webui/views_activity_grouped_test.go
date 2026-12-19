package webui_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// boardWithTitle serves one dossier's title the way the Board read already does for the Work view (WP-3 loads the
// same read for Activity entries).
func boardWithTitle(dossierID, handle, title string) *domain.BoardView {
	return &domain.BoardView{
		ContractVersion: domain.ReadContractVersion,
		Lanes: []domain.BoardLane{{
			KeyResults: []domain.BoardKR{{
				Rows: []domain.BoardCell{{DossierID: domain.ID(dossierID), Handle: handle, Title: title}},
			}},
		}},
	}
}

// Three fixture decisions on one item within 30 minutes render one entry with the handle, the item's title and
// the three verbs in chronological order; a fourth decision on the same item three hours earlier is a separate
// entry; no entry (merged or not) carries an "evidence (" button any more.
func TestActivityMergesAdjacentEventsOfOneItemAndShowsTitle(t *testing.T) {
	chromeBin := cdp.RequireChromium(t)
	e3 := feedLine("e3", "approve", 3*time.Minute, "O1.KR1.W1")
	e2 := feedLine("e2", "modify", 15*time.Minute, "O1.KR1.W1")
	e1 := feedLine("e1", "finding_acted", 28*time.Minute, "O1.KR1.W1")
	e4 := feedLine("e4", "approve", 4*time.Hour, "O1.KR1.W1")
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(e3, e2, e1, e4))
	srv := activityShell(t, &served, boardWithTitle("d-O1.KR1.W1", "O1.KR1.W1", "Ship the thing"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "UTC"}, nil)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:e3"]`)

	got := browser.EvalString(t, `(() => {
  const merged = document.querySelector('[data-key="decision:e3"]');
  const solo = document.querySelector('[data-key="decision:e4"]');
  const noEvidence = ![...document.querySelectorAll('.feed-entry')].some((n) => n.textContent.includes('evidence ('));
  return JSON.stringify({ hasMerged: Boolean(merged), hasSolo: Boolean(solo), noEvidence });
})()`)
	for _, want := range []string{`"hasMerged":true`, `"hasSolo":true`, `"noEvidence":true`} {
		if !strings.Contains(got, want) {
			t.Errorf("want %s in %s", want, got)
		}
	}
	mergedText := browser.EvalString(t, `document.querySelector('[data-key="decision:e3"]').textContent`)
	if !strings.Contains(mergedText, "O1.KR1.W1") {
		t.Errorf("merged entry lacks the handle: %q", mergedText)
	}
	if !strings.Contains(mergedText, "Ship the thing") {
		t.Errorf("merged entry lacks the item title: %q", mergedText)
	}
	i1 := strings.Index(mergedText, "Finding acted on")
	i2 := strings.Index(mergedText, "Changes requested")
	i3 := strings.Index(mergedText, "Approved")
	if i1 < 0 || i2 < 0 || i3 < 0 || !(i1 < i2 && i2 < i3) {
		t.Errorf("merged entry verbs not in chronological order: %q (idx %d,%d,%d)", mergedText, i1, i2, i3)
	}
	browser.AssertClean(t)
}

// With the signed-in principal ("alice", per activityShell's /auth/me stub) as actor of every decision but one,
// the principal's name appears in no entry and the other actor's name appears once; the first day header
// contains "Today" and a summary line with the landed and rejected counts of that day's entries.
func TestActivityOmitsOwnNameAndSummarisesTheDay(t *testing.T) {
	chromeBin := cdp.RequireChromium(t)
	own1 := feedLine("own-1", "landed", 5*time.Minute, "O1.KR1.W1")
	own2 := feedLine("own-2", "landed", 10*time.Minute, "O2.KR1.W1")
	other := feedLine("other-1", "reject", 15*time.Minute, "O3.KR1.W1")
	other.Actor = "bob"
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(own1, own2, other))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "UTC"}, nil)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:own-1"]`)

	got := browser.EvalString(t, `(() => {
  const entries = [...document.querySelectorAll('.feed-entry')].map((n) => n.textContent).join('\n');
  const firstHeader = document.querySelector('.feed-day-label');
  const firstSummary = document.querySelector('.feed-day-summary');
  const bobCount = (entries.match(/bob/g) || []).length;
  return JSON.stringify({
    ownNameInEntries: entries.includes('alice'),
    bobCount,
    headerHasToday: firstHeader ? firstHeader.textContent.includes('Today') : false,
    summary: firstSummary ? firstSummary.textContent : '',
  });
})()`)
	for _, want := range []string{`"ownNameInEntries":false`, `"bobCount":1`, `"headerHasToday":true`} {
		if !strings.Contains(got, want) {
			t.Errorf("want %s in %s", want, got)
		}
	}
	if !strings.Contains(got, "2 landed") || !strings.Contains(got, "1 rejected") {
		t.Errorf("day summary missing landed/rejected counts: %s", got)
	}
	browser.AssertClean(t)
}

// Selecting "Landed" leaves only landed entries, sets ?kind=landed in the hash and survives a live update; at
// 390px no single-item entry is taller than 64px and the feed never forces horizontal scroll; clicking an entry
// sets the hash to #/work/<handle> and the feed's first node is the same node afterwards.
func TestActivityFilterAndPhoneEntryHeight(t *testing.T) {
	chromeBin := cdp.RequireChromium(t)
	landed := feedLine("landed-1", "landed", 5*time.Minute, "O1.KR1.W1")
	approve := feedLine("approve-1", "approve", 10*time.Minute, "O2.KR1.W1")
	goal := feedLine("goal-1", "goal_acceptance", 15*time.Minute, "O3.KR1.W1")
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(landed, approve, goal))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": true}, nil)
	browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "UTC"}, nil)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:landed-1"]`)

	browser.Click(t, `[data-filter="landed"]`)
	browser.Wait(t, `document.querySelectorAll('.feed-entry').length === 1`)
	got := browser.EvalString(t, `JSON.stringify({
  hash: window.location.hash,
  only: document.querySelector('.feed-entry').dataset.key,
})`)
	for _, want := range []string{`"hash":"#/activity?kind=landed"`, `"only":"decision:landed-1"`} {
		if !strings.Contains(got, want) {
			t.Errorf("after filter: want %s in %s", want, got)
		}
	}

	// A live update (same content) must keep the filter applied.
	served.Store(feedView(landed, approve, goal))
	browser.Eval(t, `(async () => { const m = await import('/views/activity.js'); await m.update(document.querySelector('#view-root').firstElementChild, {}); return 'ok'; })()`)
	got = browser.EvalString(t, `JSON.stringify({ hash: window.location.hash, n: document.querySelectorAll('.feed-entry').length })`)
	for _, want := range []string{`"hash":"#/activity?kind=landed"`, `"n":1`} {
		if !strings.Contains(got, want) {
			t.Errorf("after live update: want %s in %s", want, got)
		}
	}

	height := browser.EvalInt(t, `Math.round(document.querySelector('.feed-entry').getBoundingClientRect().height)`)
	if height > 64 {
		t.Errorf("entry is %dpx tall, want <= 64", height)
	}
	scrollWidth := browser.EvalInt(t, `document.getElementById('view-root').scrollWidth`)
	if scrollWidth > 390 {
		t.Errorf("view-root scrollWidth is %d, want <= 390", scrollWidth)
	}

	browser.Eval(t, `window.__firstNode = document.querySelector('.feed').firstElementChild; 0`)
	browser.Click(t, `[data-key="decision:landed-1"]`)
	browser.Wait(t, `window.location.hash === '#/work/O1.KR1.W1'`)
	same := browser.EvalString(t, `JSON.stringify({
  hash: window.location.hash,
  same: window.__firstNode === document.querySelector('.feed').firstElementChild,
})`)
	for _, want := range []string{`"hash":"#/work/O1.KR1.W1"`, `"same":true`} {
		if !strings.Contains(same, want) {
			t.Errorf("after click: want %s in %s", want, same)
		}
	}
	browser.AssertClean(t)
}
