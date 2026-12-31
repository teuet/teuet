package webui_test

import (
	"io/fs"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

// staticFiles returns every text asset under static/ (fonts excluded) by path.
func staticFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(webui.StaticFS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(p, "fonts/") {
			return err
		}
		raw, err := fs.ReadFile(webui.StaticFS(), p)
		files[p] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

var (
	messageLine = regexp.MustCompile(`(?m)^\s*"([^"]+)":\s*\{(.*)\},?\s*$`)
	importPath  = regexp.MustCompile(`(?:from\s+|import\s*\(\s*)["'](\.{1,2}/[^"']+)["']`)
	cssRule     = regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`)
	cssComment  = regexp.MustCompile(`(?s)/\*.*?\*/`)
	amberUse    = regexp.MustCompile(`var\(--(?:hold|warn)`)
	needsYou    = regexp.MustCompile(`needs|queue|attention|waiting_human|flagged|m-new|flash|data-warm|changed|data-state="person"`)
	tokenDef    = regexp.MustCompile(`--[\w-]+:[^;]*;?`) // a token definition names amber; only a use counts
	jargon      = regexp.MustCompile(`(?i)dossier|SPEC\s*§|\bK[0-9]\b`)
)

// TestPortalVocabularyAndAmberMeanOneThing pins the cleanup: no message the reader can see names the ledger's internals, nothing imports
// or styles what the four destinations replaced, and amber appears only where something waits on a person.
func TestPortalVocabularyAndAmberMeanOneThing(t *testing.T) {
	files := staticFiles(t)

	t.Run("visible messages use the reader's words in en and zh", func(t *testing.T) {
		seen := 0
		for name, src := range files {
			if !strings.HasPrefix(name, "lib/messages/") {
				continue
			}
			for _, m := range messageLine.FindAllStringSubmatch(src, -1) {
				seen++
				if w := jargon.FindString(m[2]); w != "" { // the key (m[1]) may keep the word; the value may not
					t.Errorf("%s: message %s shows %q to the reader: %s", name, m[1], w, m[2])
				}
			}
		}
		if seen < 200 {
			t.Fatalf("parsed only %d messages; the pattern no longer matches the catalog", seen)
		}
	})

	t.Run("nothing imports or styles what the new pages replaced", func(t *testing.T) {
		for _, gone := range []string{"views/board.js", "views/goals.js", "lib/messages/board.js", "lib/messages/goals.js"} {
			if _, ok := files[gone]; ok {
				t.Errorf("%s still exists", gone)
			}
		}
		for name, src := range files {
			if !strings.HasSuffix(name, ".js") {
				continue
			}
			for _, m := range importPath.FindAllStringSubmatch(src, -1) {
				if target := path.Join(path.Dir(name), m[1]); files[target] == "" {
					t.Errorf("%s imports %s, which does not exist", name, target)
				}
			}
		}
		dead := regexp.MustCompile(`\.(?:board|mine|dag)-[a-z]|\.goal-(?:group|kr|line)|\.view-(?:board|goals)\b`)
		for name, src := range files {
			if strings.HasSuffix(name, ".css") && dead.MatchString(cssComment.ReplaceAllString(src, "")) {
				t.Errorf("%s still styles %q", name, dead.FindString(src))
			}
		}
		for name, src := range files {
			if strings.HasSuffix(name, ".js") && (strings.Contains(src, ".board-") || strings.Contains(src, "GoalsView")) {
				t.Errorf("%s still refers to the old Board or Goals page", name)
			}
		}
	})

	t.Run("amber is referenced only by needs-you and lately-changed selectors", func(t *testing.T) {
		for name, src := range files {
			switch {
			case strings.HasSuffix(name, ".js"):
				if amberUse.MatchString(src) || strings.Contains(src, "--hold") || strings.Contains(src, "--warn") {
					t.Errorf("%s reaches for an amber token", name)
				}
			case strings.HasSuffix(name, ".css"):
				for _, r := range cssRule.FindAllStringSubmatch(cssComment.ReplaceAllString(src, ""), -1) {
					if amberUse.MatchString(tokenDef.ReplaceAllString(r[2], "")) && !needsYou.MatchString(r[1]) {
						t.Errorf("%s: %q uses amber but is not a needs-you or lately-changed selector", name, strings.TrimSpace(r[1]))
					}
				}
			}
		}
	})
}

func TestWebuiQueueFaceVocabulary(t *testing.T) {
	pattern := regexp.MustCompile(`(?i)\b` + "ca" + "rd" + `\b`)
	for name, src := range staticFiles(t) {
		if loc := pattern.FindStringIndex(src); loc != nil {
			t.Errorf("%s:%d uses prohibited queue vocabulary", name, strings.Count(src[:loc[0]], "\n")+1)
		}
	}
}
