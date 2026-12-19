package webui_test

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

func readStatic(t *testing.T, file string) string {
	t.Helper()
	b, err := fs.ReadFile(webui.StaticFS(), file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestFleetShowsL3PresenceOncePerMember pins the fix-forward Team-view screenshot review: L3
// presence lives in views/fleet.js, where supervision/runtime health lives, as one compact row
// per member -- handle, the presence said exactly once (active/idle/not connected), and the
// member's own last activity when known -- never a duplicated title and badge both saying the
// same presence, and never an explanatory subtitle. Members with no L3 ever seen and no node
// collapse into one muted "No L3: ..." line instead of a row each.
func TestFleetShowsL3PresenceOncePerMember(t *testing.T) {
	fleet := readStatic(t, "views/fleet.js")

	start := strings.Index(fleet, "function l3RowUpdate(")
	if start < 0 {
		t.Fatal("views/fleet.js has no l3RowUpdate function")
	}
	end := strings.Index(fleet[start:], "\nfunction ")
	if end < 0 {
		end = len(fleet) - start
	}
	l3RowUpdate := fleet[start : start+end]

	// The presence text is set on exactly one node (no second pill/badge call in the same row).
	if n := strings.Count(l3RowUpdate, "l3PresenceText("); n != 1 {
		t.Errorf("l3RowUpdate calls l3PresenceText %d times, want exactly 1 (no duplicate label/badge)", n)
	}
	if strings.Contains(l3RowUpdate, "renderTonePill") {
		t.Error("views/fleet.js's L3 presence row uses renderTonePill (a second badge), want the presence text alone")
	}

	for _, key := range []string{"fleet.l3.active", "fleet.l3.idle", "fleet.l3.notConnected"} {
		if !strings.Contains(fleet, key) {
			t.Errorf("views/fleet.js does not reference %q", key)
		}
	}
	if !strings.Contains(fleet, "fleet.l3.collapsed") {
		t.Error("views/fleet.js has no collapsed-members line for members never seen with no node")
	}
	if !strings.Contains(fleet, "section(\"l3\", \"fleet.l3.title\")") {
		t.Error("views/fleet.js does not render an l3 section on the Fleet page")
	}
	// No subtitle: fleet.js's section() helper takes only a name and a title, never a subtitle param.
	if strings.Contains(fleet, "fleet.l3.subtitle") {
		t.Error("views/fleet.js's L3 section carries an explanatory subtitle, want none")
	}

	now := readStatic(t, "lib/messages/now.js")
	for _, key := range []string{"fleet.l3.title", "fleet.l3.active", "fleet.l3.idle", "fleet.l3.notConnected", "fleet.l3.collapsed"} {
		re := regexp.MustCompile(regexp.QuoteMeta(`"`+key+`"`) + `:\s*\{\s*en:\s*"([^"]*)"`)
		if !re.MatchString(now) {
			t.Errorf("lib/messages/now.js has no en string for %q", key)
		}
	}
}

// TestActivityHasNoMembersBlock pins the fix-forward removal: the Team view's Activity feed no
// longer renders a Members block (it carried almost no information at the very bottom of
// Activity, under "Earlier (189)", one tall block per member saying "L3 never seen" twice).
// L3 presence now lives only in Fleet (TestFleetShowsL3PresenceOncePerMember).
func TestActivityHasNoMembersBlock(t *testing.T) {
	activity := readStatic(t, "views/activity.js")
	if strings.Contains(activity, "membersSection") {
		t.Error("views/activity.js still defines or calls membersSection; the Members block should be removed")
	}
	if strings.Contains(activity, `data-section": 'members'`) || strings.Contains(activity, `data-section: 'members'`) {
		t.Error("views/activity.js still renders a members section element")
	}
	msgs := readStatic(t, "lib/messages/activity.js")
	if strings.Contains(msgs, "team.members.") {
		t.Error("lib/messages/activity.js still carries team.members.* strings for the removed Activity block")
	}
}
