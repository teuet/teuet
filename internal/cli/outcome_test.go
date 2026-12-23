package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestDossierShowWordsTheOutcome(t *testing.T) {
	for _, tc := range []struct {
		outcome *domain.Outcome
		want    string
	}{
		{nil, ""},
		{&domain.Outcome{Kind: domain.OutcomeMerged}, ""},
		{&domain.Outcome{Kind: domain.OutcomeReviewed}, "Outcome:    done after review, no outside target\n"},
		{&domain.Outcome{Kind: domain.OutcomeOperated}, "Outcome:    done\n"},
		{&domain.Outcome{Kind: domain.OutcomePublished}, "Outcome:    published\n"},
		{&domain.Outcome{Kind: domain.OutcomePublished, Version: "version-2"}, "Outcome:    published · version-2\n"},
	} {
		got := formatDossierView(encodeDossier(domain.DossierView{Outcome: tc.outcome}), time.Unix(0, 0))
		if !strings.Contains(got, tc.want) || strings.Contains(got, "Outcome:") != (tc.want != "") {
			t.Errorf("%+v: got %q, want %q", tc.outcome, got, tc.want)
		}
	}
}
