package domain

import (
	"slices"
	"testing"
)

func TestParseLearned(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []string
	}{
		"repeated lines": {"Learned: a.go:12: Run needs a lock\nLearned: TIMEOUT is in seconds\nRisk: none", []string{"a.go:12: Run needs a lock", "TIMEOUT is in seconds"}},
		"list":           {"Decision: keep it\n**Learned:**\n\n- a.go:12: Run needs a lock\n- TIMEOUT is in seconds\n\nThanks for reading.", []string{"a.go:12: Run needs a lock", "TIMEOUT is in seconds"}},
		"nothing":        {"Decision: keep it\nLearned: none.", nil},
		"at most five":   {"Learned:\n- 1\n- 2\n- 3\n- 4\n- 5\n- 6", []string{"1", "2", "3", "4", "5"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ParseApproachCloseout(tc.in); got == nil || !slices.Equal(got.Learned, tc.want) {
				t.Errorf("got %+v, want %q", got, tc.want)
			}
		})
	}
}
