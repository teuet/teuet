package webui_test

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

// The read client stays write-free; the action module is the only writer and calls only the routes for
// operator actions 1-8 plus the token lookup read.
func TestActionModuleIsTheOnlyWriterAndCallsOnlyItsRoutes(t *testing.T) {
	src := func(name string) string {
		b, err := fs.ReadFile(webui.StaticFS(), name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	method := regexp.MustCompile(`method:\s*"(POST|PUT|PATCH|DELETE)"`)
	// The read client may only manage the session: ordinary token login/logout, plus demo mode's
	// anonymous entry (SPEC §14.4), which is itself nothing but session management.
	api := src("lib/api.js")
	if got := method.FindAllString(api, -1); len(got) != 3 || !strings.Contains(api, `"/api/v1/auth/session"`) ||
		!strings.Contains(api, `"/api/v1/auth/demo"`) {
		t.Errorf("lib/api.js writes beyond session management: %v", got)
	}
	// No other module may talk to the network at all.
	_ = fs.WalkDir(webui.StaticFS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(name, ".js") || name == "lib/api.js" || name == "lib/actions.js" {
			return err
		}
		if s := src(name); strings.Contains(s, "fetch(") || method.MatchString(s) {
			t.Errorf("%s issues network calls outside lib/api.js and lib/actions.js", name)
		}
		return nil
	})
	actions := src("lib/actions.js")
	if got := method.FindAllString(actions, -1); len(got) != 1 || !strings.Contains(got[0], "POST") {
		t.Errorf("lib/actions.js write verbs = %v, want exactly one POST", got)
	}
	allowed := map[string]bool{
		"/api/v1/asks/${enc(askId)}/answer": true, "/api/v1/verdicts": true,
		"/api/v1/dossiers/${enc(dossierId)}/steer": true, "/api/v1/actions/${enc(token)}": true,
		"/api/v1/findings/${enc(findingId)}/decide":  true,
		"/api/v1/okr/relayed/${enc(eventId)}/revert": true,
		"/api/v1/rules/${enc(ruleId)}/decide":        true,
	}
	routes := regexp.MustCompile("[\"`](/api/v1/[^\"`]*)[\"`]").FindAllStringSubmatch(actions, -1)
	if len(routes) != len(allowed) {
		t.Errorf("lib/actions.js names %d routes, want %d", len(routes), len(allowed))
	}
	for _, m := range routes {
		if !allowed[m[1]] {
			t.Errorf("lib/actions.js calls a route outside actions 1-8: %s", m[1])
		}
	}
}

// The four steer/finding actions added after the first five exist in the action module and sheet, and route to the
// scope and decision L0 expects. Node-free: the module source is the contract, the browser drill above exercises it.
func TestNewActionsRouteToTheirScopes(t *testing.T) {
	read := func(name string) string {
		b, err := fs.ReadFile(webui.StaticFS(), name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	actions, sheet, bar := read("lib/actions.js"), read("lib/action-sheet.js"), read("lib/action-bar.js")
	for _, want := range []string{
		`info" ? { kind: "append_only" }`, `priority: { priority: value }`, `info: { note: reason }`, // priority and info payloads
		"decideFinding: (findingId)", "findingRequest", `action_token`, // finding decision on its own route, with a token
	} {
		if !strings.Contains(actions, want) {
			t.Errorf("lib/actions.js lacks %q", want)
		}
	}
	for _, want := range []string{
		`scope === "cancel" ? "hold"`, `scope === "priority" ? { label`, `openFindingSheet`, `action === "dismissed" ? "reason" : "tap"`,
	} {
		if !strings.Contains(sheet, want) {
			t.Errorf("lib/action-sheet.js lacks %q", want)
		}
	}
	for _, name := range []string{`"park", "priority", "info", "cancel"`, `["approve", "reject"]`} {
		if !strings.Contains(bar, name) {
			t.Errorf("lib/action-bar.js lacks %s", name)
		}
	}
	if !strings.Contains(read("lib/item-detail.js"), "action-bar.js") {
		t.Error("lib/item-detail.js does not use the shared action bar")
	}
}
