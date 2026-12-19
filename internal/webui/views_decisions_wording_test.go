package webui_test

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

// TestDecisionsL3LinesUseL3Phrasing pins the wording split on Activity > Decisions (SPEC §2.5, K4): the "L3 is
// handling" lines must use L3 phrasing ("... · L3 ...ing"), never the owner's "waiting for you" phrase, which
// belongs only to the "Needs you" section. Before this change, views/activity.js's l3Row rendered the same
// attention.kind.* strings as the owner's Needs-you queue item, including "Audit finding waiting for you".
func TestDecisionsL3LinesUseL3Phrasing(t *testing.T) {
	src := func(file string) string {
		t.Helper()
		b, err := fs.ReadFile(webui.StaticFS(), file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	activity := src("views/activity.js")
	l3RowStart := strings.Index(activity, "function l3Row(")
	if l3RowStart < 0 {
		t.Fatal("views/activity.js has no l3Row function")
	}
	l3RowEnd := strings.Index(activity[l3RowStart:], "\nfunction ")
	if l3RowEnd < 0 {
		l3RowEnd = len(activity) - l3RowStart
	}
	l3Row := activity[l3RowStart : l3RowStart+l3RowEnd]

	if regexp.MustCompile(`t\(\x60attention\.kind\.\$\{it\.kind\}\x60\)`).MatchString(l3Row) {
		t.Error("l3Row still renders the owner's attention.kind.* phrasing instead of its own L3 phrasing")
	}
	if !regexp.MustCompile(`t\(\x60activity\.decisions\.l3Kind\.\$\{it\.kind\}\x60\)`).MatchString(l3Row) {
		t.Error("l3Row does not render the activity.decisions.l3Kind.* phrasing")
	}

	msgs := src("lib/messages/activity.js")
	wantKeys := map[string]string{
		"activity.decisions.l3Kind.finding": "L3 deciding",
		"activity.decisions.l3Kind.confirm": "L3 confirming",
		"activity.decisions.l3Kind.ask":     "L3 answering",
	}
	for key, want := range wantKeys {
		re := regexp.MustCompile(regexp.QuoteMeta(`"`+key+`"`) + `:\s*\{\s*en:\s*"([^"]*)"`)
		m := re.FindStringSubmatch(msgs)
		if m == nil {
			t.Fatalf("lib/messages/activity.js has no en string for %q", key)
		}
		if !strings.Contains(m[1], want) {
			t.Errorf("%q = %q, want it to contain %q", key, m[1], want)
		}
		if strings.Contains(strings.ToLower(m[1]), "waiting for you") {
			t.Errorf("%q = %q still says \"waiting for you\", which is reserved for owner items", key, m[1])
		}
	}

	// "waiting for you" stays reserved for the owner's Needs-you queue (lib/messages/attention.js), never for an
	// activity.decisions.l3Kind.* line.
	if regexp.MustCompile(`"activity\.decisions\.l3Kind\.[a-zA-Z]+":\s*\{[^}]*waiting for you`).MatchString(msgs) {
		t.Error("an activity.decisions.l3Kind.* message still says \"waiting for you\"")
	}
}
