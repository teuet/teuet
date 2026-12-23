package domain

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MaxLearned is the number of facts one round may leave.
const MaxLearned = 5

// ApproachCloseout holds the structured close-out lines parsed from a worker's
// "Approach:" section. Missing fields stay empty (omitted in JSON), never invented (K7).
type ApproachCloseout struct {
	Changed  string `json:"changed,omitempty"`
	Decision string `json:"decision,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Risk     string `json:"risk,omitempty"`
	// Learned holds facts that will be useful again, one each with its place.
	Learned []string `json:"learned,omitempty"`
}

// FileStat is one file's line-change count reported with a worker delivery (git diff --numstat).
type FileStat struct {
	Path    string   `json:"path"`
	Added   int      `json:"added"`
	Deleted int      `json:"deleted"`
	Binary  bool     `json:"binary,omitempty"`
	Tests   []string `json:"tests,omitempty"`
}

// ChangeArea rolls up file and line churn for one component (top-level dir / Go package).
type ChangeArea struct {
	Component string `json:"component"`
	Files     int    `json:"files"`
	Added     int    `json:"added"`
	Deleted   int    `json:"deleted"`
}

// ChangeTotals is the aggregate file and line count for a delivery.
type ChangeTotals struct {
	Files   int `json:"files"`
	Added   int `json:"added"`
	Deleted int `json:"deleted"`
}

// PatchWithheldSecretScan records that a delivery patch was withheld because
// secret scanning returned ScanBlocked (no patch artifact was uploaded).
const PatchWithheldSecretScan = "secret_scan"

// ChangeSummary is the L0-derived summary of what a dossier's delivery actually changed (K4).
type ChangeSummary struct {
	Closeout      *ApproachCloseout `json:"closeout,omitempty"`
	Areas         []ChangeArea      `json:"areas,omitempty"`
	TestFiles     []string          `json:"test_files,omitempty"`
	TestsAdded    []string          `json:"tests_added,omitempty"`
	DocsChanged   []string          `json:"docs_changed,omitempty"`
	PatchRef      Hash              `json:"patch_ref,omitempty"`
	PatchURL      string            `json:"patch_url,omitempty"`
	PatchWithheld string            `json:"patch_withheld,omitempty"`
	Totals        *ChangeTotals     `json:"totals,omitempty"`
}

// ParseApproachCloseout extracts the structured close-out fields (Changed, Decision, Evidence, Risk,
// and Learned as repeated lines or a list) from a worker's approach text. Missing fields remain
// empty and are never invented (K7).
// Returns nil when none of the fields are present.
func ParseApproachCloseout(raw string) *ApproachCloseout {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == AttemptApproachNotReported {
		return nil
	}
	var out ApproachCloseout
	learning := false // unlabelled lines below Learned are facts too, up to a blank line
	learn := func(fact string) {
		if Said(fact) && len(out.Learned) < MaxLearned {
			out.Learned = append(out.Learned, fact)
		}
	}
	for line := range strings.SplitSeq(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			learning = learning && len(out.Learned) == 0
			continue
		}
		for _, bullet := range []string{"- ", "* ", "• "} {
			if strings.HasPrefix(line, bullet) {
				line = strings.TrimSpace(line[len(bullet):])
				break
			}
		}
		label, val, _ := strings.Cut(line, ":")
		label = strings.Trim(strings.TrimSpace(label), "*_`")
		val = strings.TrimSpace(val)
		val = strings.TrimPrefix(val, "**")
		val = strings.TrimSpace(val)
		var field *string
		switch strings.ToLower(label) {
		case "changed":
			field = &out.Changed
		case "decision":
			field = &out.Decision
		case "evidence":
			field = &out.Evidence
		case "risk":
			field = &out.Risk
		case "learned":
			learning = true
			learn(val)
			continue
		default:
			if learning {
				learn(line)
			}
			continue
		}
		learning = false
		if val != "" {
			*field = val
		}
	}
	if out.Changed == "" && out.Decision == "" && out.Evidence == "" && out.Risk == "" && len(out.Learned) == 0 {
		return nil
	}
	return &out
}

// Said reports whether a close-out line says something: it is neither empty nor "none".
func Said(line string) bool {
	line = strings.ToLower(strings.Trim(line, " .*_`"))
	return line != "" && line != "none" && line != "n/a"
}

// NormalizeChangePath returns a clean slash-separated relative path, or "" if empty.
func NormalizeChangePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	p = strings.TrimPrefix(p, "./")
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// ChangeComponent maps a repository-relative file path to its component (top-level dir / Go package).
func ChangeComponent(p string) string {
	cleaned := NormalizeChangePath(p)
	if cleaned == "" {
		return "."
	}
	return path.Dir(cleaned)
}

// IsTestFile reports whether p is a test source file.
func IsTestFile(p string) bool {
	cleaned := strings.ToLower(NormalizeChangePath(p))
	if cleaned == "" {
		return false
	}
	base := path.Base(cleaned)
	return strings.HasSuffix(base, "_test.go") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, "_test.py")
}

// IsDocFile reports whether p is a Markdown doc/design file under docs/, designs/, or the repo root.
func IsDocFile(p string) bool {
	cleaned := NormalizeChangePath(p)
	if cleaned == "" || !strings.HasSuffix(strings.ToLower(cleaned), ".md") {
		return false
	}
	if !strings.Contains(cleaned, "/") {
		return true
	}
	lower := strings.ToLower(cleaned)
	return strings.HasPrefix(lower, "docs/") || strings.HasPrefix(lower, "designs/")
}

// ParseGitNumstat parses NUL-delimited output from `git diff --numstat -z --no-renames`.
func ParseGitNumstat(raw string) []FileStat {
	var stats []FileStat
	for entry := range strings.SplitSeq(raw, "\x00") {
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		filePath := NormalizeChangePath(parts[2])
		if filePath == "" {
			continue
		}
		if parts[0] == "-" || parts[1] == "-" {
			stats = append(stats, FileStat{Path: filePath, Binary: true})
			continue
		}
		added, errA := strconv.Atoi(parts[0])
		deleted, errD := strconv.Atoi(parts[1])
		if errA != nil || errD != nil || added < 0 || deleted < 0 {
			continue
		}
		stats = append(stats, FileStat{Path: filePath, Added: added, Deleted: deleted})
	}
	slices.SortFunc(stats, func(a, b FileStat) int { return strings.Compare(a.Path, b.Path) })
	return stats
}

var (
	goTestFuncRe = regexp.MustCompile(`\bfunc\s+((?:Test|Benchmark|Fuzz|Example)[A-Za-z0-9_]+)\s*\(`)
	jsTestFuncRe = regexp.MustCompile(`^\+\s*(?:test|it)\s*\(\s*["']([^"']+)["']`)
	pyTestFuncRe = regexp.MustCompile(`\bdef\s+(test_[A-Za-z0-9_]+)\s*\(`)
)

// ExtractDiffTests parses a unified git diff and returns sorted, deduplicated test names
// added or modified per test file path.
func ExtractDiffTests(patch []byte) map[string][]string {
	if len(patch) == 0 {
		return nil
	}
	byFile := make(map[string]map[string]bool)
	var curFile string
	addTest := func(name string) {
		if curFile == "" || name == "" {
			return
		}
		set := byFile[curFile]
		if set == nil {
			set = make(map[string]bool)
			byFile[curFile] = set
		}
		set[name] = true
	}

	for line := range strings.SplitSeq(string(patch), "\n") {
		if strings.HasPrefix(line, "+++ ") {
			p := strings.TrimPrefix(line, "+++ ")
			p = strings.TrimPrefix(p, "b/")
			p = NormalizeChangePath(p)
			if p != "" && p != "/dev/null" && IsTestFile(p) {
				curFile = p
			} else {
				curFile = ""
			}
			continue
		}
		if curFile == "" {
			continue
		}
		isAdded := strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++")
		isHunk := strings.HasPrefix(line, "@@ ")
		if !isAdded && !isHunk {
			continue
		}
		lower := strings.ToLower(curFile)
		switch {
		case strings.HasSuffix(lower, "_test.go"):
			if m := goTestFuncRe.FindStringSubmatch(line); len(m) == 2 {
				addTest(m[1])
			}
		case strings.HasSuffix(lower, ".py"):
			if m := pyTestFuncRe.FindStringSubmatch(line); len(m) == 2 {
				addTest(m[1])
			}
		case isAdded:
			if m := jsTestFuncRe.FindStringSubmatch(line); len(m) == 2 {
				addTest(m[1])
			}
		}
	}
	if len(byFile) == 0 {
		return nil
	}
	out := make(map[string][]string, len(byFile))
	for file, set := range byFile {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		slices.Sort(names)
		out[file] = names
	}
	return out
}

// DeriveChangeSummary computes the deterministic L0 change summary from a parsed closeout,
// per-file numstat entries, and optional patch artifact digest or withheld reason (K2, K4).
func DeriveChangeSummary(closeout *ApproachCloseout, stats []FileStat, patchRef Hash, patchWithheld string) *ChangeSummary {
	patchWithheld = strings.TrimSpace(patchWithheld)
	if patchRef != "" {
		patchWithheld = ""
	}
	if closeout == nil && len(stats) == 0 && patchRef == "" && patchWithheld == "" {
		return nil
	}
	summary := &ChangeSummary{
		Closeout:      closeout,
		PatchRef:      patchRef,
		PatchWithheld: patchWithheld,
	}
	if len(stats) == 0 {
		return summary
	}

	areaByComp := make(map[string]*ChangeArea)
	testFiles := make(map[string]bool)
	testNames := make(map[string]bool)
	docFiles := make(map[string]bool)
	var totals ChangeTotals

	for _, st := range stats {
		p := NormalizeChangePath(st.Path)
		if p == "" {
			continue
		}
		totals.Files++
		totals.Added += st.Added
		totals.Deleted += st.Deleted

		comp := ChangeComponent(p)
		area := areaByComp[comp]
		if area == nil {
			area = &ChangeArea{Component: comp}
			areaByComp[comp] = area
		}
		area.Files++
		area.Added += st.Added
		area.Deleted += st.Deleted

		if IsTestFile(p) {
			testFiles[p] = true
			for _, name := range st.Tests {
				if trimmed := strings.TrimSpace(name); trimmed != "" {
					testNames[trimmed] = true
				}
			}
		}
		if IsDocFile(p) {
			docFiles[p] = true
		}
	}

	if totals.Files > 0 {
		summary.Totals = &totals
		areas := make([]ChangeArea, 0, len(areaByComp))
		for _, area := range areaByComp {
			areas = append(areas, *area)
		}
		slices.SortFunc(areas, func(a, b ChangeArea) int {
			ca, cb := a.Added+a.Deleted, b.Added+b.Deleted
			if ca != cb {
				if ca > cb {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Component, b.Component)
		})
		summary.Areas = areas
	}
	if len(testFiles) > 0 {
		summary.TestFiles = sortedKeys(testFiles)
	}
	if len(testNames) > 0 {
		summary.TestsAdded = sortedKeys(testNames)
	}
	if len(docFiles) > 0 {
		summary.DocsChanged = sortedKeys(docFiles)
	}
	return summary
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
