package webui_test

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

// reviewHandlePattern catches a review-round citation ("L3 rev4 #2", "rev2 fix #1") or an internal
// planning handle (an "O<n>.KR<n>.W<n>"-shaped Objective/KeyResult/Work reference) left behind in shipped
// code: pre-public static assets should read as plain behavior statements, never as review history.
var reviewHandlePattern = regexp.MustCompile(`\b(L3 )?rev\d+ #\d+|O\d+\.KR\d+\.W\d+`)

// commentsIn extracts the text of every // line comment and /* */ block comment in src, skipping
// characters inside single/double-quoted or backtick strings so a URL like "https://..." or a
// "// " inside a string is never mistaken for a comment.
func commentsIn(src string) string {
	var out strings.Builder
	runes := []rune(src)
	n := len(runes)
	for i := 0; i < n; i++ {
		c := runes[i]
		switch c {
		case '\'', '"', '`':
			quote := c
			i++
			for i < n && runes[i] != quote {
				if runes[i] == '\\' && i+1 < n {
					i++
				}
				i++
			}
		case '/':
			if i+1 < n && runes[i+1] == '/' {
				j := i + 2
				for j < n && runes[j] != '\n' {
					j++
				}
				out.WriteString(string(runes[i+2 : j]))
				out.WriteByte('\n')
				i = j
			} else if i+1 < n && runes[i+1] == '*' {
				j := i + 2
				for j+1 < n && !(runes[j] == '*' && runes[j+1] == '/') {
					j++
				}
				end := j
				if j+1 < n {
					end = j + 2
				}
				out.WriteString(string(runes[i+2 : j]))
				out.WriteByte('\n')
				i = end - 1
			}
		}
	}
	return out.String()
}

// TestWebStaticHasNoReviewHandles fails if any shipped file under internal/webui/static carries a
// review-round handle or an internal planning handle in a comment: those belong to the review
// process, not to the product the comment is documenting.
func TestWebStaticHasNoReviewHandles(t *testing.T) {
	root := webui.StaticFS()
	err := fs.WalkDir(root, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := filepath.Ext(path)
		if ext != ".js" && ext != ".css" {
			return nil
		}
		raw, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}
		comments := commentsIn(string(raw))
		if m := reviewHandlePattern.FindString(comments); m != "" {
			t.Errorf("%s: comment contains review handle %q", path, m)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk static assets: %v", err)
	}
}
