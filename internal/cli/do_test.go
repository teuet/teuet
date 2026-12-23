package cli

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// L0 adds the check of a rule, so it must not take the place of the default check.
func TestDoChecksKeepTheDefaultBesideACheckOfARule(t *testing.T) {
	rule := domain.ID("rule-1")
	found := domain.VerifierScript{ID: "found", Spec: "grep -q x", RuleID: &rule}
	team := domain.VerifierScript{ID: "team", Spec: "true"}
	for _, tc := range []struct {
		scripts []domain.VerifierScript
		want    []domain.ID
	}{
		{[]domain.VerifierScript{found}, []domain.ID{"delivery-review"}},
		{[]domain.VerifierScript{team, found}, []domain.ID{"team"}},
	} {
		got := mapList(doChecks(t.Context(), t.TempDir(), "", nil, tc.scripts), func(c domain.Check) domain.ID { return c.ID })
		if !slices.Equal(got, tc.want) {
			t.Errorf("checks = %v, want %v", got, tc.want)
		}
	}
}
