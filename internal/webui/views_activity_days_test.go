package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// Every line sits under a header carrying its own local day (data-key="day:<ISO local day>"), each day has one
// header, the header for the viewer's local "today" (by the view's as_of) says "Today", and a live patch that
// inserts newer lines (a new day above, more lines in an old day) keeps all of that true. The viewer's zone is
// UTC+9, so UTC and local days differ for the late-evening lines.
func TestActivityDayHeadersMatchTheirLines(t *testing.T) {
	chromeBin := cdp.RequireChromium(t)
	tokyo := time.FixedZone("JST", 9*3600)
	at := func(day, hh, mm int) time.Time { return time.Date(2026, 12, day, hh, mm, 0, 0, time.UTC) }
	mk := func(id string, when time.Time) domain.TeamDecision {
		d := feedLine(id, "approve", 0, "O1.KR1.W1")
		d.At = when
		return d
	}
	base := []domain.TeamDecision{mk("a", at(14, 20, 0)), mk("b", at(14, 3, 0)), mk("c", at(13, 18, 0)), mk("d", at(13, 1, 0))}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(base...))
	srv := activityShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "Asia/Tokyo"}, nil)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:a"]`)

	all := append([]domain.TeamDecision{mk("n1", at(15, 4, 0)), mk("n2", at(14, 23, 0)), mk("n3", at(14, 16, 0))}, base...)
	served.Store(feedView(all...))
	browser.Eval(t, `(async () => { const m = await import('/views/activity.js'); await m.update(document.querySelector('#view-root').firstElementChild, {}); return 'ok'; })()`)
	browser.WaitSelector(t, `[data-key="decision:n1"]`)

	got := browser.EvalString(t, `JSON.stringify([...document.querySelectorAll('.feed > *')].map((n) => [
  n.dataset.key, n.classList.contains('feed-day') ? n.querySelector('.feed-day-label').textContent : '',
]))`)
	var rows [][2]string
	if err := json.Unmarshal([]byte(got), &rows); err != nil {
		t.Fatal(err)
	}
	local := map[string]string{}
	for _, d := range all {
		local["decision:"+string(d.ID)] = d.At.In(tokyo).Format("2006-01-02")
	}
	header, seen, byKey := "", map[string]int{}, map[string]string{}
	for _, r := range rows {
		if r[1] != "" {
			header = r[1]
			seen[header]++
			continue
		}
		byKey[r[0]] = header
	}
	for id, want := range local {
		got := byKey[id]
		if got == "" {
			t.Errorf("%s has no day header (rows %s)", id, got)
			continue
		}
		// Two lines sharing a local day must sit under the exact same header text.
		for otherID, otherWant := range local {
			if otherWant == want && byKey[otherID] != got {
				t.Errorf("%s and %s share local day %s but sit under different headers %q and %q", id, otherID, want, got, byKey[otherID])
			}
		}
	}
	for day, n := range seen {
		if n != 1 {
			t.Errorf("header %q appears %d times: %s", day, n, got)
		}
	}
	if len(seen) != 3 {
		t.Errorf("want 3 day headers, got %s", fmt.Sprint(seen))
	}
	// n1 (15 Dec 04:00 UTC = Tokyo 15 Dec 13:00) shares the view's as_of local day ("2026-12-15T09:00:00Z" in
	// Tokyo is 15 Dec 18:00), so its header must read "Today".
	if got := byKey["decision:n1"]; !strings.Contains(got, "Today") {
		t.Errorf("n1's header is %q, want it to contain %q", got, "Today")
	}
	browser.AssertClean(t)
}
