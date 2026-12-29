package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestPublisherCheckCommand(t *testing.T) {
	dir := t.TempDir()
	fake, err := testcmd.Build(dir, "fake", "../../plugins/publisher/fake")
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(dir, "repo")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-q", "--allow-empty", "-m", "base"},
	} {
		if _, err := merge.RunGit(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TEUET_HOME", "")
	t.Chdir(dir)
	// Each publisher is a script around the fake, whose state directory is $S.
	const target = "example.invalid/alice/project:main"
	run := func(t *testing.T, script string, args ...string) (code int, stdout, stderr string, changes []string) {
		t.Helper()
		state := t.TempDir()
		command := filepath.Join(state, "publisher")
		body := fmt.Sprintf("#!/bin/sh\nexport TEUET_FAKE_PUBLISHER_DIR='%s' S='%s' FAKE='%s'\n%s\n", filepath.ToSlash(state), filepath.ToSlash(state), filepath.ToSlash(fake), script)
		if err := os.WriteFile(command, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		code = Run(t.Context(), append([]string{"publisher", "check", command, "--target", target}, args...), nil, &out, &errOut)
		if _, err := os.Stat(filepath.Join(home, ".teuet")); !os.IsNotExist(err) {
			t.Errorf("the check touched the ledger home: %v", err)
		}
		changes, _ = filepath.Glob(filepath.Join(state, "changes", "*"))
		return code, out.String(), errOut.String(), changes
	}
	publish := []string{"--publish", "--repository", repo}

	t.Run("all rules pass", func(t *testing.T) {
		code, out, errOut, changes := run(t, `exec "$FAKE"`, append(publish, "--json")...)
		var report plugin.PublisherReport
		if err := json.Unmarshal([]byte(out), &report); err != nil || code != 0 {
			t.Fatalf("exit %d, %v: %s%s", code, err, out, errOut)
		}
		passed := map[string]int{}
		for _, rule := range report.Rules {
			if rule.Status == plugin.RulePassed {
				passed[rule.Form]++
			} else if rule.Status != plugin.RuleNotChecked || rule.Detail == "" {
				t.Errorf("rule %+v", rule)
			}
		}
		if passed[""] != 2 || passed["commit"] != 9 || passed["files"] != 9 || len(report.Left) != 0 || len(changes) != 2 {
			t.Errorf("passed %v, left %q, changes %q: %s", passed, report.Left, changes, out)
		}
		if !strings.Contains(errOut, "creates changes at "+target) || !strings.Contains(errOut, report.OpID) {
			t.Errorf("announced %q", errOut)
		}
		if refs, err := merge.RunGit(t.Context(), repo, "rev-list", "--all", "--count"); err != nil || strings.TrimSpace(refs) != "1" {
			t.Errorf("the source checkout has %s commits, %v", refs, err)
		}
	})
	t.Run("submitted query with failed checks", func(t *testing.T) {
		script := `"$FAKE" </dev/null | head -n 1
read -r request || exit 0
case "$request" in
*'"op":"query"'*)
	printf '%s\n' "$request" | "$FAKE" | sed '1d;/"state":"submitted"/s/}$/,"failed_checks":[{"name":"build","commit":"0123456789abcdef0123456789abcdef01234567","summary":"failed twice"}]}/'
	;;
*) printf '%s\n' "$request" | "$FAKE" | sed '1d' ;;
esac`
		code, out, errOut, _ := run(t, script, append(publish, "--form", "commit")...)
		if code != 0 || !strings.Contains(out, "passed       publish creates a change (commit)") {
			t.Fatalf("exit %d: %s%s", code, out, errOut)
		}
	})

	t.Run("nothing is published without --publish", func(t *testing.T) {
		code, out, errOut, changes := run(t, `tee -a "$S/requests" | "$FAKE"; ! grep -q '"op":"[pw]' "$S/requests" || touch "$S/changes"`)
		if code != 0 || len(changes) != 0 || !strings.Contains(out, "not checked  publish creates a change (files): needs --publish\n") {
			t.Fatalf("exit %d, changes %q: %s%s", code, changes, out, errOut)
		}
	})

	t.Run("one form", func(t *testing.T) {
		code, out, errOut, changes := run(t, `exec "$FAKE"`, append(publish, "--form", "files")...)
		if code != 0 || len(changes) != 1 || !strings.Contains(out, "passed       publish creates a change (files)\n") {
			t.Fatalf("exit %d, changes %q: %s%s", code, changes, out, errOut)
		}
		for line := range strings.Lines(out) {
			if strings.Contains(line, "(commit)") && !strings.HasPrefix(line, "not checked  ") {
				t.Errorf("rule of the other form: %s", line)
			}
		}
		if !strings.Contains(out, "not checked  an empty target is refused with class invalid (commit): left out by --form files\n") {
			t.Errorf("the other form is not listed: %s", out)
		}
		if code, _, errOut, _ := run(t, `exec "$FAKE"`, "--form", "file"); code == 0 || !strings.Contains(errOut, `not "file"`) {
			t.Errorf("unknown form: exit %d: %s", code, errOut)
		}
	})

	const handshake = `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"],"deliveries":["files"]}`
	for _, tc := range []struct {
		name, script string
		args         []string
		code         int
		want         string
	}{
		{"reads first", `read -r line; printf '%s\n' "$line" | "$FAKE"`, nil, 1,
			"failed       the handshake comes before stdin is read: expected the handshake line before any input"},
		{"submitted for an unknown operation", `printf '%s\n' '` + handshake + `'; read -r line; printf '%s\n' '{"state":"submitted","external_ref":"change-1"}'`, nil, 1,
			"failed       an operation that was never published is unknown, with a reason (files): expected state unknown with a reason, got state submitted"},
		{"no deliveries", `printf '%s\n' '` + strings.Replace(handshake, `["files"]`, `[]`, 1) + `'; cat >"$S/changes"`, nil, 1,
			"failed       the handshake names kind, version, operations and deliveries: expected commit, files or both in deliveries, got []"},
		{"a form the publisher does not list", `printf '%s\n' '` + handshake + `'; cat >"$S/changes"`, []string{"--form", "commit"}, 1,
			"the publisher does not list the form commit"},
		{"too long an answer", `printf '%s\n' '` + handshake + `'; read -r line; printf '%070000d\n' 0`, nil, 1,
			"failed       answers stay within the limits (files): publisher query: invalid publisher reply: output exceeds 65536 bytes"},
		{"forgets a withdrawn change", `"$FAKE"; grep -ls withdrawn "$S"/changes/* | xargs rm -f`, publish, 0,
			"passed       a query after withdraw answers rejected or unknown (files)"},
		{"keeps the change without withdraw", `"$FAKE" | while read -r line; do printf '%s\n' "$line" | sed 's/,"withdraw"//'; done`, publish, 0,
			"not cleaned up: change change-"},
		{"commits need a repository", `exec "$FAKE"`, []string{"--publish"}, 0,
			"not checked  publish creates a change (commit): needs --repository"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut, _ := run(t, tc.script, tc.args...)
			if code != tc.code || !strings.Contains(out+errOut, tc.want) {
				t.Fatalf("exit %d, want %d and %q in:\n%s%s", code, tc.code, tc.want, out, errOut)
			}
		})
	}

	// This publisher ignores the op_id: every publish opens another change, a query answers with
	// the newest open one, and $S/changes holds the open ones.
	const ignoresOpID = `printf '%s\n' '{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query","withdraw"],"deliveries":["files"]}'
mkdir -p "$S/changes"
read -r line
ref=$(printf '%s' "$line" | sed -n 's/.*"external_ref":"\([^"]*\)".*/\1/p')
newest=$(ls "$S/changes" | tail -n 1)
submitted() { printf '{"state":"submitted","external_ref":"%s"}\n' "$1"; }
rejected() { rm -f "$S/changes/$1"; printf '{"state":"rejected","external_ref":"%s","reason":"withdrawn"}\n' "$1"; }
case "$line" in
*'"target":""'*) printf '%s\n' '{"error":{"class":"invalid","message":"no target"}}' ;;
*'"op":"publish"'*) echo >>"$S/count"; new="change-$(wc -l <"$S/count" | tr -d ' ')"; touch "$S/changes/$new"; PUBLISHED ;;
*'"op":"withdraw"'*) WITHDRAW ;;
*) if [ -n "$newest" ]; then submitted "$newest"; else printf '%s\n' '{"state":"unknown","reason":"no change"}'; fi ;;
esac`
	for _, tc := range []struct {
		name, published, withdraw string
		open, left                []string
	}{
		{"withdraws every change", `submitted "$new"`, `rejected "$ref"`, nil, nil},
		{"withdraws changes only a query names", `submitted change-1`, `rejected "$ref"`, nil, nil},
		{"names what the publisher keeps open", `submitted "$new"`, `if [ "$ref" = change-2 ]; then submitted "$ref"; else rejected "$ref"; fi`, []string{"change-2"}, []string{"change-2"}},
		{"does not count another change as withdrawn", `submitted "$new"`, `rejected change-3`, []string{"change-1", "change-2"}, []string{"change-1", "change-2"}},
		{"names a change that is open after its withdrawal", `submitted change-1; rm -f "$S/changes/change-2" "$S/changes/change-3"`,
			`printf '{"state":"rejected","external_ref":"%s"}\n' "$ref"`, []string{"change-1"}, []string{"change-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := strings.NewReplacer("PUBLISHED", tc.published, "WITHDRAW", tc.withdraw).Replace(ignoresOpID)
			code, out, errOut, changes := run(t, script, "--publish", "--json")
			var report plugin.PublisherReport
			if err := json.Unmarshal([]byte(out), &report); err != nil || code != 1 {
				t.Fatalf("exit %d, %v: %s%s", code, err, out, errOut)
			}
			if tc.published == `submitted "$new"` {
				if !slices.ContainsFunc(report.Rules, func(rule plugin.PublisherRuleResult) bool {
					return rule.Rule == "the same op_id and content keeps the change" &&
						rule.Status == plugin.RuleFailed && strings.Contains(rule.Detail, `expected external_ref "change-1", got "change-2"`)
				}) {
					t.Fatalf("the second publish did not report the changed reference: %s", out)
				}
			}
			var open, left []string
			for _, path := range changes {
				open = append(open, filepath.Base(path))
			}
			for _, line := range report.Left {
				left = append(left, strings.Fields(line)[1])
			}
			if !slices.Equal(open, tc.open) || !slices.Equal(left, tc.left) {
				t.Fatalf("open %q, want %q; left %q, want %q:\n%s", open, tc.open, left, tc.left, out)
			}
		})
	}
}
