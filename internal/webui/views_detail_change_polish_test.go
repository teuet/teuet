package webui_test

import (
	"strings"
	"testing"
)

// TestWhatItDidRendersInlineCode verifies Requirement 1: `backtick` spans in the worker's
// Changed/Decision closeout text render as <code> elements (escaped text, no other
// markdown, no HTML injection) instead of showing literal backticks in the "What it did" block.
func TestWhatItDidRendersInlineCode(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.changeByID["d-w8"] = map[string]any{
		"closeout": map[string]any{
			"changed":  "Uses `a<b` as the tiebreaker instead of `a>b`.",
			"decision": "Kept `matchCaps` deterministic rather than adding a `fallbackScore` knob.",
			"risk":     "Callers still passing `a<b` directly must switch to the matcher.",
		},
	}

	p := openChangePage(t, f, 1280, 900, false)
	p.open("O4.KR2.W8", "")
	p.WaitSelector(t, `[data-change="changed"]`)

	for _, field := range []string{"changed", "decision"} {
		sel := `[data-change="` + field + `"]`
		// String.fromCharCode(96) is a backtick, written this way so the Go source here never
		// needs to embed a literal backtick inside a backtick-quoted JS snippet.
		if got := p.EvalString(t, `String(document.querySelector('`+sel+`').textContent.includes(String.fromCharCode(96)))`); got != "false" {
			t.Errorf("%s visible text still has a literal backtick: %q", field, p.EvalString(t, `document.querySelector('`+sel+`').textContent`))
		}
		if got := p.EvalString(t, `String(Boolean(document.querySelector('`+sel+` code')))`); got != "true" {
			t.Errorf("%s has no <code> element", field)
		}
	}
	p.eq("changed's code span is escaped, unparsed text", `document.querySelector('[data-change="changed"] code').textContent`, "a<b")
	p.eq("changed keeps its second code span too", `[...document.querySelectorAll('[data-change="changed"] code')].map((c) => c.textContent).join(",")`, "a<b,a>b")
	p.eq("no HTML injection: a<b never became a tag", `String(document.querySelector('[data-change="changed"] b'))`, "null")
	p.eq("decision's code span", `document.querySelector('[data-change="decision"] code').textContent`, "matchCaps")
}

// multiHunkPatch is one file with two hunks far enough apart that git leaves an unchanged gap
// between them, used to exercise the git-style diff view's hunk headers, line numbers, +/−
// tinting, and collapsed "⋯ N unchanged lines" row for that gap.
const multiHunkPatch = `diff --git a/internal/dispatch/scheduler.go b/internal/dispatch/scheduler.go
--- a/internal/dispatch/scheduler.go
+++ b/internal/dispatch/scheduler.go
@@ -2,3 +2,4 @@
 line2
 line3
-line4
+line4 changed
+line4b
@@ -20,3 +21,3 @@
 line20
-line21
+line21 changed
 line22
`

// TestDiffViewShowsGitStyleHunksWithLineNumbers verifies the owner decision: the unified diff
// view renders git-style hunks with old/new line numbers, +/− tinted rows, hunk headers, and a
// collapsed "⋯ N unchanged lines" row for the gap between two hunks of the same file.
func TestDiffViewShowsGitStyleHunksWithLineNumbers(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.patchBody = multiHunkPatch
	f.changeByID["d-w8"] = map[string]any{
		"closeout":  map[string]any{"changed": "Reworked the two tiebreaker branches."},
		"areas":     []any{map[string]any{"component": "internal/dispatch", "files": 1, "added": 3, "deleted": 2}},
		"patch_ref": changePatchHash,
		"patch_url": "/api/v1/cas/objects/" + changePatchHash + "?exp=9999999999&sig=ok",
		"totals":    map[string]any{"files": 1, "added": 3, "deleted": 2},
	}

	p := openChangePage(t, f, 1280, 900, false)
	p.open("O4.KR2.W8", "")
	p.Click(t, `[data-change-action="diff"]`)
	p.WaitSelector(t, `[data-diff-file="internal/dispatch/scheduler.go"]`)

	sel := `[data-diff-file="internal/dispatch/scheduler.go"]`
	p.eq("first hunk header shown", `String([...document.querySelectorAll('`+sel+` .ip-diff-hunk .ip-diff-code')].some((c) => c.textContent.includes("@@ -2,3 +2,4 @@")))`, "true")
	p.eq("gap between hunks collapses to one row", `String(document.querySelectorAll('`+sel+` .ip-diff-skip').length)`, "1")
	p.eq("skip row names the unchanged line count", `document.querySelector('`+sel+` .ip-diff-skip .ip-diff-code').textContent`, "⋯ 15 unchanged lines")
	p.eq("added lines carry green styling", `String(document.querySelectorAll('`+sel+` .ip-diff-add').length)`, "3")
	p.eq("deleted lines carry red styling", `String(document.querySelectorAll('`+sel+` .ip-diff-del').length)`, "2")
	p.eq("deleted line keeps its old line number", `document.querySelector('`+sel+` .ip-diff-del .ip-diff-ln').textContent`, "4")
	p.eq("added line after the gap carries its new line number", `[...document.querySelectorAll('`+sel+` .ip-diff-add')].at(-1).querySelectorAll('.ip-diff-ln')[1].textContent`, "22")
}

// addedMarkdownPatch adds one new markdown document in full.
const addedMarkdownPatch = `diff --git a/docs/design.md b/docs/design.md
--- /dev/null
+++ b/docs/design.md
@@ -0,0 +1,3 @@
+# Routing Design
+
+We route by ` + "`matchCaps`" + `.
`

// TestDiffViewRendersAddedMarkdown verifies the owner decision: a markdown file added in the
// change (its diff is the whole file) renders formatted inside the one diff view by default,
// with a toggle back to its raw diff — not a second, separate document reader.
func TestDiffViewRendersAddedMarkdown(t *testing.T) {
	t.Parallel()
	f := newChangeDetailFixture()
	f.patchBody = addedMarkdownPatch
	f.changeByID["d-w8"] = map[string]any{
		"closeout":     map[string]any{"changed": "Added a design note."},
		"docs_changed": []string{"docs/design.md"},
		"patch_ref":    changePatchHash,
		"patch_url":    "/api/v1/cas/objects/" + changePatchHash + "?exp=9999999999&sig=ok",
		"totals":       map[string]any{"files": 1, "added": 3, "deleted": 0},
	}

	p := openChangePage(t, f, 1280, 900, false)
	p.open("O4.KR2.W8", "")
	p.Click(t, `[data-change-action="design"]`)
	p.WaitSelector(t, `[data-diff-file="docs/design.md"] [data-doc-path] h1`)

	sel := `[data-diff-file="docs/design.md"]`
	p.eq("heading renders formatted", `document.querySelector('`+sel+` h1').textContent`, "Routing Design")
	p.eq("inline code renders formatted", `document.querySelector('`+sel+` code').textContent`, "matchCaps")
	p.eq("raw diff table starts hidden", `document.querySelector('`+sel+` .ip-diff-table').hidden`, "true")
	p.eq("a toggle to the raw diff exists", `String(Boolean(document.querySelector('[data-diff-toggle="docs/design.md"]')))`, "true")

	p.Click(t, `[data-diff-toggle="docs/design.md"]`)
	p.eq("raw diff appears on toggle", `document.querySelector('`+sel+` .ip-diff-table').hidden`, "false")
	p.eq("raw diff shows the added lines", `String(document.querySelectorAll('`+sel+` .ip-diff-add').length)`, "3")
	p.eq("formatted view hides once raw diff is shown", `document.querySelector('`+sel+` [data-doc-path]').hidden`, "true")
	if strings.Contains(p.EvalString(t, `document.querySelector('.item-panel').innerText`), changePatchHash) {
		t.Fatal("raw patch hash leaked into panel text")
	}
}
