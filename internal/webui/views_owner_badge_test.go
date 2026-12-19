package webui_test

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

// TestWorkHasNoQueueAndBadgeCountsOwnerOnly pins the owner/L3 split on the UI side (SPEC §2.5, K4): the Work page
// carries no Needs-you queue at all — that is L3's job, not the owner's, and belongs on Activity > Decisions — and
// the header badge counts only the owner items the attention view returns, going quiet (and routing to the
// Decisions page) exactly where L0 says nothing needs the owner.
func TestWorkHasNoQueueAndBadgeCountsOwnerOnly(t *testing.T) {
	src := func(file string) string {
		t.Helper()
		b, err := fs.ReadFile(webui.StaticFS(), file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	work := src("views/work.js")
	if bad := regexp.MustCompile(`renderQueue|loadQueue|lib/attention\.js|work-queue`).FindString(work); bad != "" {
		t.Errorf("views/work.js still wires up the Needs-you queue: found %q", bad)
	}

	app := src("app.js")
	if !strings.Contains(app, "view?.owner") && !strings.Contains(app, "view.owner") {
		t.Error("app.js no longer reads the attention view's owner list for the badge")
	}
	if regexp.MustCompile(`state\.attention\s*=\s*Array\.isArray\(view\?\.items\)`).MatchString(app) {
		t.Error("app.js still counts the merged items list, not the owner-only split, for the badge")
	}
	if !strings.Contains(app, `href: "#/activity/decisions"`) {
		t.Error("the needs-you badge no longer links to #/activity/decisions")
	}
	if !regexp.MustCompile(`if\s*\(state\.attention > 0\)`).MatchString(app) {
		t.Error("the badge is no longer hidden when nothing needs the owner")
	}

	activity := src("views/activity.js")
	if !strings.Contains(activity, "decisions") {
		t.Error("views/activity.js has no Decisions section")
	}
	if !strings.Contains(activity, "view.owner") || !strings.Contains(activity, "view.l3") {
		t.Error("views/activity.js's Decisions section does not read the attention view's owner/l3 split")
	}
}
