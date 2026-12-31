package runtime_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// runtimeParsers names, per out-of-process adapter package, the quota, usage, and
// stream-line parsers a real CLI capture must back (AGENTS.md: "Test runtime quota,
// usage, and stream parsers against sanitized captures from the real CLI"). The list is
// the same "for example" set the dossier that added this guard named; add a parser here
// when you add one, so a change to parsing logic stays checked against what the vendor's
// CLI really sends rather than against an invented shape.
var runtimeParsers = map[string][]string{
	"../../internal/nodeagent": {"scanAgyTranscript"},
	"agy":                      {"parseAgyLine", "parseAgyUsageText"},
	"claude":                   {"applyClaudeOAuthUsage"},
	"codex":                    {"extractCodexThreadID", "extractCodexUsage", "parseCodexQuota", "codexRunUsage"},
	"grok":                     {"parseGrokLine"},
}

// realFixtureExt is the set of extensions a real CLI capture is stored under in
// testdata/ (JSON lines or a single JSON document). The fake-*.sh replay scripts other
// tests use to drive the adapter's process plumbing are deliberately excluded: they are
// synthetic by design, never a capture, and do not satisfy this guard.
var realFixtureExt = map[string]bool{".json": true, ".jsonl": true, ".txt": true}

var testdataRef = regexp.MustCompile(`testdata/[\w./-]+`)

// TestRuntimeParsersHaveRealFixtures walks each adapter directory named above and fails
// unless some _test.go file in it both names every listed parser and references, by a
// go:embed directive or a literal "testdata/..." path, a .json or .jsonl fixture that
// exists on disk: a real, captured-and-sanitized CLI transcript, never an invented one.
func TestRuntimeParsersHaveRealFixtures(t *testing.T) {
	for adapter, parsers := range runtimeParsers {
		t.Run(adapter, func(t *testing.T) {
			text, err := concatTestFiles(adapter)
			if err != nil {
				t.Fatal(err)
			}
			if !hasRealFixture(adapter, text) {
				t.Fatalf("no _test.go file in %s references an existing testdata/*.json(l) capture", adapter)
			}
			for _, fn := range parsers {
				if !strings.Contains(text, fn) {
					t.Errorf("%s: no test references parser %s", adapter, fn)
				}
			}
		})
	}
}

// concatTestFiles returns the concatenated source of every _test.go file directly inside
// dir (package main for each adapter sits one level deep, so this does not recurse).
func concatTestFiles(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", err
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// hasRealFixture reports whether test source text references a testdata/ path, with a
// real-capture extension, that exists on disk under dir.
func hasRealFixture(dir, text string) bool {
	for _, ref := range testdataRef.FindAllString(text, -1) {
		if !realFixtureExt[strings.ToLower(filepath.Ext(ref))] {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, ref)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}
