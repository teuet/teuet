package domain

import (
	"strings"
	"unicode/utf8"
)

// TitleMax bounds a derived dossier title.
const TitleMax = 72

// DisplayTitle is the name every view shows: the explicit title, else the short title derived from the goal.
func (d Dossier) DisplayTitle() string {
	if d.Intent.Title != "" {
		return d.Intent.Title
	}
	return DerivedTitle(d.Intent.Goal)
}

// DerivedTitle names a dossier without an explicit title: the first markdown heading, else the first short line
// that does not open with a bracketed or parenthesised context prefix, else the first line; then its first clause.
func DerivedTitle(goal string) string {
	var lines []string
	for _, line := range strings.Split(goal, "\n") {
		if line = NormalizeGoal(line); line != "" {
			lines = append(lines, line)
		}
	}
	pick := ""
	for _, raw := range strings.Split(goal, "\n") {
		if t := strings.TrimSpace(raw); strings.HasPrefix(t, "#") {
			if pick = NormalizeGoal(t); pick != "" {
				break
			}
		}
	}
	for _, line := range lines {
		if pick != "" {
			break
		}
		if utf8.RuneCountInString(line) <= MaxTitleRunes && !strings.HasPrefix(line, "[") && !strings.HasPrefix(line, "(") {
			pick = line
		}
	}
	if pick == "" && len(lines) > 0 {
		pick = lines[0]
	}
	return Clip(firstClause(pick), TitleMax)
}

// NormalizeGoal collapses whitespace and strips leading markdown and "Goal:" boilerplate.
func NormalizeGoal(goal string) string {
	g := strings.TrimLeft(strings.Join(strings.Fields(goal), " "), "#*> -")
	if len(g) >= 5 && strings.EqualFold(g[:5], "goal:") {
		g = strings.TrimSpace(g[5:])
	}
	return g
}

func firstClause(g string) string {
	if i := strings.IndexAny(g, ".;:"); i >= 0 && i+1 < len(g) && g[i+1] == ' ' {
		g = g[:i]
	}
	return strings.TrimSpace(g)
}

func Clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
