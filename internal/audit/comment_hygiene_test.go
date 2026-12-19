package audit

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	handleRe        = regexp.MustCompile(`O\d+\.KR\d+\.W\d+`)
	handleExampleRe = regexp.MustCompile(`handle \(O\d+\.KR\d+\.W\d+\)`)
)

// repoRoot locates the module root from this test file's own path, independent of the
// working directory a particular `go test` invocation uses.
func repoRoot(t *testing.T) string {
	t.Helper()
	// go test runs in the package directory; walk up to go.mod from there (a
	// runtime.Caller path is module-relative under -trimpath).
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

// TestGoCommentsHaveNoWorkItemHandlesRepoWide guards the pre-public scrub across the whole
// repository (excluding testdata, which holds fixture content rather than production
// comments): no production comment may narrate a real internal work-item handle (format
// letter-O, digits, dot, "KR", digits, dot, "W", digits -- a FORMAT example like
// "handle (O1.KR2.W3)" is fine), cite an undocumented pseudo-section (the flagged word is
// spelled out in the check below so this description does not itself trip it), or reference a
// review round by handle, instead of describing the scenario or SPEC section in its own words.
func TestGoCommentsHaveNoWorkItemHandlesRepoWide(t *testing.T) {
	root := repoRoot(t)

	var files []string
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		files = append(files, path)
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	fset := token.NewFileSet()
	for _, path := range files {
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		for _, cg := range f.Comments {
			text := cg.Text()
			if strings.Contains(strings.ToLower(text), "addendum") {
				t.Errorf("%s: comment cites an undocumented \"addendum\": %q", rel, strings.TrimSpace(text))
			}
			stripped := handleExampleRe.ReplaceAllString(text, "")
			if m := handleRe.FindString(stripped); m != "" {
				t.Errorf("%s: comment narrates a real work-item handle %q outside a format example", rel, m)
			}
		}
	}
}
