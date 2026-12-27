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
		{&domain.Outcome{Kind: domain.OutcomeSeen}, "Outcome:    done, seen by the L3, no separate review\n"},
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

func TestDossierShowsReportSeenByL3(t *testing.T) {
	for _, seen := range []bool{true, false} {
		got := formatDossierView(encodeDossier(domain.DossierView{SeenByL3: seen}), time.Unix(0, 0))
		if strings.Contains(got, "Review:     seen by the L3, no separate review\n") != seen {
			t.Errorf("seen = %v: got %q", seen, got)
		}
	}
}

func TestDossierShowsRetainedReview(t *testing.T) {
	approved := domain.Hash("abcdef1234567890" + strings.Repeat("0", 48))
	got := formatDossierView(encodeDossier(domain.DossierView{ReviewRetainedFrom: approved}), time.Unix(0, 0))
	if !strings.Contains(got, "Review:     retained approval from abcdef123456 (same patch)\n") {
		t.Errorf("expected retained review line, got:\n%s", got)
	}
	empty := formatDossierView(encodeDossier(domain.DossierView{}), time.Unix(0, 0))
	if strings.Contains(empty, "retained approval") {
		t.Errorf("unexpected retained review line:\n%s", empty)
	}
}

func TestDossierShowsEachRepository(t *testing.T) {
	got := formatDossierView(encodeDossier(domain.DossierView{Repositories: []domain.RepositoryPublication{
		{RepoID: "repo-1", Name: "alice", State: "landed", Ref: "0123abcd"},
		{RepoID: "repo-2", Name: "bob", State: "closed", Ref: "change-2", Reason: "external_closed: needs a test"},
		{RepoID: "repo-3", Name: "site", State: "not_started"},
	}}), time.Unix(0, 0))
	for _, line := range []string{"- alice  landed  0123abcd\n", "- bob  closed  change-2  reason=\"external_closed: needs a test\"\n", "- site  not started\n"} {
		if !strings.Contains(got, line) {
			t.Errorf("view lacks %q:\n%s", line, got)
		}
	}
}

func TestDossierShowsRepeatedCheckCommits(t *testing.T) {
	mergeCommit := strings.Repeat("a", 40)
	branchHead := strings.Repeat("b", 40)
	view := domain.DossierView{
		ProbeResults: []domain.ProbeResult{
			{ID: "first", CheckID: "check-1", Result: domain.VerificationPass},
			{ID: "second", CheckID: "check-2", Result: domain.VerificationFail},
		},
		ProbeCommits: map[domain.ID]string{"first": branchHead, "second": mergeCommit},
		ProbeMerges: map[domain.ID]domain.ProbeMerge{
			"first":  {Commit: mergeCommit, BranchHead: branchHead},
			"second": {Commit: mergeCommit, BranchHead: branchHead},
		},
	}
	got := formatDossierView(encodeDossier(view), time.Unix(0, 0))
	for _, want := range []string{
		"tested=" + shortHash(domain.Hash(branchHead)) + "  merge=" + shortHash(domain.Hash(mergeCommit)) + "\n",
		"tested=" + shortHash(domain.Hash(mergeCommit)) + "  merge=" + shortHash(domain.Hash(mergeCommit)) +
			"  branch head " + shortHash(domain.Hash(branchHead)) + " no longer contains the merge",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("view lacks %q:\n%s", want, got)
		}
	}
}
