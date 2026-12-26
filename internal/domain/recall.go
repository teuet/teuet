package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode"
)

// RecallTokens normalizes the words and paths used by recall and its search index.
func RecallTokens(s string) []string {
	s = strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(s))
	var out []string
	for _, t := range strings.FieldsFunc(s, func(r rune) bool {
		return r != '.' && r != '/' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if t = strings.Trim(t, "."); strings.Trim(t, "/") != "" {
			out = append(out, t)
		}
	}
	return out
}

const ChangedPathsField = "changed_paths"

// RecallPaths extracts the normalized paths of a completed delivery.
func RecallPaths(event AuditRow) []string {
	for _, change := range event.Detail.Changes {
		if change.Field == ChangedPathsField {
			var paths []string
			_ = json.Unmarshal(change.After, &paths)
			return RecallTokens(strings.Join(paths, "\n"))
		}
	}
	return nil
}

// RecallTouches reports whether a delivery changed one of the normalized file names.
func RecallTouches(event AuditRow, files []string) bool {
	return slices.ContainsFunc(RecallPaths(event), func(path string) bool {
		return slices.ContainsFunc(files, func(file string) bool {
			return path == file || strings.HasSuffix(path, "/"+file)
		})
	})
}
