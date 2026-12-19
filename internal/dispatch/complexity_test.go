package dispatch

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestDeriveComplexity(t *testing.T) {
	targets := []domain.RepoTarget{{RepoID: "a"}, {RepoID: "b"}, {RepoID: "c"}}
	hinted := []domain.RepoTarget{{PathsHint: []string{"a", "b", "c", "d", "e", "f"}}}
	longGoal := strings.Repeat("界", 500)
	for _, tc := range []struct {
		name    string
		targets []domain.RepoTarget
		depth   int
		checks  int
		goal    string
		want    domain.ComplexityTier
	}{
		{name: "absent signals", want: domain.ComplexityS},
		{name: "one repo without hints", targets: targets[:1], want: domain.ComplexityS},
		{name: "two repos", targets: targets[:2], want: domain.ComplexityM},
		{name: "three repos", targets: targets, want: domain.ComplexityL},
		{name: "six paths", targets: hinted, want: domain.ComplexityM},
		{name: "deduplicated hints", targets: []domain.RepoTarget{{PathsHint: []string{"a", "./a", "b", "c", "d", "e"}}}, want: domain.ComplexityS},
		{name: "explicit whole repo", targets: []domain.RepoTarget{{PathsHint: []string{"**"}}}, want: domain.ComplexityM},
		{name: "one edge", depth: 1, want: domain.ComplexityM},
		{name: "two edges", depth: 2, want: domain.ComplexityL},
		{name: "five checks", checks: 5, want: domain.ComplexityS},
		{name: "six checks", checks: 6, want: domain.ComplexityM},
		{name: "long goal alone", goal: longGoal, want: domain.ComplexityS},
		{name: "goal just below threshold", checks: 3, goal: " " + strings.Repeat("界", 499) + " ", want: domain.ComplexityS},
		{name: "long goal with checks", checks: 3, goal: longGoal, want: domain.ComplexityM},
		{name: "combined signals", targets: hinted, depth: 1, want: domain.ComplexityL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			intent := domain.IntentDraft{Goal: tc.goal, Acceptance: make([]domain.Check, tc.checks)}
			if got := DeriveComplexity(tc.targets, tc.depth, intent); got != tc.want {
				t.Errorf("tier = %q, want %q", got, tc.want)
			}
		})
	}
}
