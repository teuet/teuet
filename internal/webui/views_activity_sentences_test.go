package webui_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// Every verb line in the feed reads as one plain sentence: no entry ends in a dangling preposition ("of", "to",
// "for", "on" immediately before nothing) or a trailing colon, and both confirmation kinds say "Confirmed" (SPEC §4.1).
func TestActivityEntriesReadAsSentencesWithoutDanglingWords(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	goal := feedLine("goal-1", "goal_acceptance", 5*time.Minute, "O1.KR1.W1")
	findingActed := feedLine("finding-1", "finding_acted", 10*time.Minute, "O2.KR1.W1")
	landed := feedLine("landed-1", "landed", 15*time.Minute, "O3.KR1.W1")
	approveLanded := feedLine("approve-landed-1", "approve_landed", 20*time.Minute, "O4.KR1.W1")
	bulkFinding := feedLine("finding-bulk", "finding_acted", 25*time.Minute, "O5.KR1.W1", "O5.KR1.W2")
	bulkApprove := feedLine("approve-bulk", "approve", 30*time.Minute, "O6.KR1.W1", "O6.KR1.W2")
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(goal, findingActed, landed, approveLanded, bulkFinding, bulkApprove))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "UTC"}, nil)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:goal-1"]`)

	verbOf := func(key string) string {
		return browser.EvalString(t, `document.querySelector('[data-key="`+key+`"] .feed-verbs').textContent`)
	}
	cases := map[string]string{
		"decision:goal-1":           "Goal revised",
		"decision:finding-1":        "Finding acted on",
		"decision:landed-1":         "Confirmed",
		"decision:approve-landed-1": "Confirmed",
		"decision:finding-bulk":     "2 findings acted on",
		"decision:approve-bulk":     "2 deliveries approved",
	}
	for key, want := range cases {
		got := verbOf(key)
		if got != want {
			t.Errorf("%s verb text = %q, want %q", key, got, want)
		}
	}
	// No dangling preposition or trailing colon on any verb line in the feed.
	allVerbs := browser.EvalString(t, `[...document.querySelectorAll('.feed-verbs')].map((n) => n.textContent).join('\n')`)
	for _, line := range strings.Split(allVerbs, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasSuffix(line, ":") || strings.HasSuffix(line, " of") || strings.HasSuffix(line, " to") ||
			strings.HasSuffix(line, " for") {
			t.Errorf("verb line %q dangles (ends in a bare preposition or colon)", line)
		}
	}
	browser.AssertClean(t)
}

// Grouped multi-item entries show each item as its own handle + title line, up to three, then a "+N more" line
// that expands the remaining items (handle + title) in place on click; a second click folds it back.
func TestActivityGroupedEntriesListTitles(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	handles := []string{"O1.KR1.W1", "O1.KR1.W2", "O1.KR1.W3", "O1.KR1.W4", "O1.KR1.W5"}
	bulk := feedLine("bulk-1", "landed", 5*time.Minute, handles...)
	board := &domain.BoardView{ContractVersion: domain.ReadContractVersion, Lanes: []domain.BoardLane{{
		KeyResults: []domain.BoardKR{{Rows: []domain.BoardCell{
			{DossierID: "d-O1.KR1.W1", Handle: "O1.KR1.W1", Title: "First delivery"},
			{DossierID: "d-O1.KR1.W2", Handle: "O1.KR1.W2", Title: "Second delivery"},
			{DossierID: "d-O1.KR1.W3", Handle: "O1.KR1.W3", Title: "Third delivery"},
			{DossierID: "d-O1.KR1.W4", Handle: "O1.KR1.W4", Title: "Fourth delivery"},
			{DossierID: "d-O1.KR1.W5", Handle: "O1.KR1.W5", Title: "Fifth delivery"},
		}}},
	}}}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(bulk))
	srv := activityShell(t, &served, board)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:bulk-1"]`)

	got := browser.EvalString(t, `(() => {
  const entry = document.querySelector('[data-key="decision:bulk-1"]');
  const lines = [...entry.querySelectorAll('.feed-item-line')].map((n) => n.textContent);
  const more = entry.querySelector('.feed-more')?.textContent || '';
  return JSON.stringify({ lines, more, expanded: Boolean(entry.querySelector('.feed-expand')) });
})()`)
	for _, want := range []string{
		`"lines":["✓ O1.KR1.W1 First delivery"," O1.KR1.W2 Second delivery"," O1.KR1.W3 Third delivery"]`,
		`"more":"+2 more"`, `"expanded":false`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("want %s in %s", want, got)
		}
	}

	browser.Click(t, `[data-key="decision:bulk-1"] .feed-more`)
	expanded := browser.EvalString(t, `(() => {
  const entry = document.querySelector('[data-key="decision:bulk-1"]');
  const expand = entry.querySelector('.feed-expand');
  return JSON.stringify({
    hasExpand: Boolean(expand),
    text: expand ? expand.textContent : '',
    linkCount: expand ? expand.querySelectorAll('a.feed-handle').length : 0,
  });
})()`)
	for _, want := range []string{`"hasExpand":true`, `"linkCount":2`} {
		if !strings.Contains(expanded, want) {
			t.Errorf("after expand: want %s in %s", want, expanded)
		}
	}
	if !strings.Contains(expanded, "Fourth delivery") || !strings.Contains(expanded, "Fifth delivery") {
		t.Errorf("expanded items lack their titles: %s", expanded)
	}
	if strings.Contains(expanded, "First delivery") {
		t.Errorf("expanded items repeat an already-shown item: %s", expanded)
	}

	browser.Click(t, `[data-key="decision:bulk-1"] .feed-more`)
	browser.Wait(t, `!document.querySelector('[data-key="decision:bulk-1"] .feed-expand')`)
	browser.AssertClean(t)
}

// Every kind maps to exactly one of the five design glyphs (landed ✓, goal revised ✎, finding ⚑, rejected ✕, or
// the catch-all ◆ for every other KR/objective or delivery change), the same kind always renders the same
// glyph, and no entry ever shows the old bare "•".
func TestActivityOneGlyphPerKind(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	var at time.Duration
	next := func(kind string, handles ...string) domain.TeamDecision {
		at += time.Minute
		return feedLine(kind+"-1", kind, at, handles...)
	}
	landed := next("landed", "O1.KR1.W1")
	approveLanded := next("approve_landed", "O2.KR1.W1")
	goalAcceptance := next("goal_acceptance", "O3.KR1.W1")
	approach := next("approach", "O4.KR1.W1")
	findingActed := next("finding_acted", "O5.KR1.W1")
	findingDismissed := next("finding_dismissed", "O6.KR1.W1")
	reject := next("reject", "O7.KR1.W1")
	approve := next("approve", "O8.KR1.W1")
	modify := next("modify", "O9.KR1.W1")
	park := next("park", "O10.KR1.W1")
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(landed, approveLanded, goalAcceptance, approach, findingActed, findingDismissed, reject, approve, modify, park))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:park-1"]`)

	glyphOf := func(id string) string {
		return browser.EvalString(t, `document.querySelector('[data-key="decision:`+id+`-1"] .feed-glyph').textContent`)
	}
	want := map[string]string{
		"landed": "✓", "approve_landed": "✓",
		"goal_acceptance": "✎", "approach": "✎",
		"finding_acted": "⚑", "finding_dismissed": "⚑",
		"reject":  "✕",
		"approve": "☑", "modify": "✏", "park": "⏸",
	}
	for kind, glyph := range want {
		if got := glyphOf(kind); got != glyph {
			t.Errorf("%s glyph = %q, want %q", kind, got, glyph)
		}
	}
	none := browser.EvalString(t, `JSON.stringify([...document.querySelectorAll('.feed-glyph')].some((n) => n.textContent === '•' || n.textContent === '◆'))`)
	if none != "false" {
		t.Error("a feed glyph is still the old bare \"•\" or the shared \"◆\" fallback")
	}
	browser.AssertClean(t)
}

// At 390px a single-item entry is always exactly two lines (the title line ellipsises instead of wrapping) and
// no taller than 64px, even with real live-length titles.
func TestActivityPhoneEntryTwoLinesWithLongTitles(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	d1 := feedLine("d1", "landed", 5*time.Minute, "O4.KR2.W11")
	d2 := feedLine("d2", "approve", 10*time.Minute, "O4.KR2.W12")
	board := &domain.BoardView{ContractVersion: domain.ReadContractVersion, Lanes: []domain.BoardLane{{
		KeyResults: []domain.BoardKR{{Rows: []domain.BoardCell{
			{DossierID: "d-O4.KR2.W11", Handle: "O4.KR2.W11", Title: "Board: everything expanded by default, no collapsed rows anywhere on first load"},
			{DossierID: "d-O4.KR2.W12", Handle: "O4.KR2.W12", Title: "Detail panel: pipeline rail, context lines, and single-step stepping through a run's history"},
		}}},
	}}}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(d1, d2))
	srv := activityShell(t, &served, board)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": true}, nil)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:d1"]`)

	type probe struct {
		Height, Line1Lines, Line2Lines, ScrollWidth, ClientWidth int
		Truncated                                                bool
	}
	for _, id := range []string{"d1", "d2"} {
		got := browser.EvalString(t, `(() => {
  const entry = document.querySelector('[data-key="decision:`+id+`"]');
  const title = entry.querySelector('.feed-title');
  const line1 = entry.querySelector('.feed-entry-line1');
  const line2 = entry.querySelector('.feed-entry-line2');
  return JSON.stringify({
    Height: Math.round(entry.getBoundingClientRect().height),
    Line1Lines: Math.round(line1.getBoundingClientRect().height / (parseFloat(getComputedStyle(line1).lineHeight) || 20)),
    Line2Lines: Math.round(line2.getBoundingClientRect().height / (parseFloat(getComputedStyle(line2).lineHeight) || 20)),
    Truncated: title.scrollWidth > title.clientWidth,
    ScrollWidth: entry.scrollWidth,
    ClientWidth: entry.clientWidth,
  });
})()`)
		var p probe
		if err := json.Unmarshal([]byte(got), &p); err != nil {
			t.Fatalf("%s: %v (%s)", id, err, got)
		}
		if !p.Truncated {
			t.Errorf("%s: title is not truncated (%s)", id, got)
		}
		if p.Line1Lines != 1 {
			t.Errorf("%s: title line is %d lines, want 1 (%s)", id, p.Line1Lines, got)
		}
		if p.Line2Lines != 1 {
			t.Errorf("%s: verb+time line is %d lines, want 1 (%s)", id, p.Line2Lines, got)
		}
		if p.Height > 64 {
			t.Errorf("%s: entry is %dpx tall, want <= 64 (%s)", id, p.Height, got)
		}
		if p.ScrollWidth > p.ClientWidth {
			t.Errorf("%s: entry forces horizontal scroll (%s)", id, got)
		}
	}
	browser.AssertClean(t)
}

func TestActivityShowsSupervisorCloseReason(t *testing.T) {
	close := feedLine("close-1", "close", time.Minute, "O1.KR1")
	close.Actor = "l3:alice"
	close.Items[0] = domain.TeamDecisionItem{Handle: "O1.KR1", Text: "Both imports run."}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(close))
	srv := activityShell(t, &served)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, srv.URL+"/#/activity")
	page.WaitSelector(t, `[data-key="decision:close-1"]`)
	if got := page.EvalString(t, `document.querySelector('[data-key="decision:close-1"]').innerText`); !strings.Contains(got, close.Items[0].Text) {
		t.Errorf("missing reason in %q", got)
	}
}
