package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func recordLanding(ff *fleetFixture, d domain.Dossier, branch, commit string) {
	target := "refs/heads/" + branch
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{
		OpID: op, DossierID: d.ID, IntentRev: d.Intent.Rev, Action: domain.ActionMerge,
		Target: target, State: domain.SideEffectCommitted, ResultRef: commit, UpdatedAt: ff.clock.at,
	})
}

func TestLandedCommitsFollowUnconfirmedRounds(t *testing.T) {
	for _, reopened := range []bool{false, true} {
		name := "first round"
		if reopened {
			name = "after reopen"
		}
		t.Run(name, func(t *testing.T) {
			var ff *fleetFixture
			var d domain.Dossier
			if reopened {
				ff, d, _ = confirmPostMergeItem(t)
				d = unwrap(ff.svc.ReopenDossier(t.Context(), owner, ReopenRequest{
					DossierID: d.ID, Reason: "Repair the output", Evidence: []string{"pkg/example.go:1"},
				}))(t)
			} else {
				ff = newFleetFixture(t)
				d = unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.repoDraft()))(t)
			}
			assertLandings := func(want ...domain.LandedCommit) {
				t.Helper()
				view := unwrap(ff.svc.DossierView(t.Context(), d.ID))(t)
				if !slices.Equal(view.LandedCommits, want) {
					t.Errorf("landed commits = %+v, want %+v", view.LandedCommits, want)
				}
			}
			assertLandings()
			first := domain.LandedCommit{Branch: "main", Commit: strings.Repeat("b", 40)}
			second := domain.LandedCommit{Branch: "integration", Commit: strings.Repeat("c", 40)}
			recordLanding(ff, d, first.Branch, first.Commit)
			ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revise the output"}})
			d = ff.dossier(d.ID)
			assertLandings(first)
			line := unwrap(ff.svc.DossierStatus(t.Context(), owner.ID, d.ID))(t)
			if line == nil || !line.Landed {
				t.Errorf("status = %+v, want landed", line)
			}
			ff.clock.at = ff.clock.at.AddDate(0, 0, 1)
			recordLanding(ff, d, second.Branch, second.Commit)
			assertLandings(first, second)
			ff.steer(d, domain.SteerCancel, domain.SteerPayload{})
			assertLandings(first, second)
		})
	}
}

func TestBudgetHoldQuestionsNameUnconfirmedLandings(t *testing.T) {
	for _, topic := range []domain.AskTopic{domain.AboutReworkCap, domain.AboutWakeBudget} {
		t.Run(string(topic), func(t *testing.T) {
			ff, d, _ := confirmPostMergeItem(t)
			d = unwrap(ff.svc.ReopenDossier(t.Context(), owner, ReopenRequest{
				DossierID: d.ID, Reason: "Repair the output", Evidence: []string{"pkg/example.go:1"},
			}))(t)
			commit := strings.Repeat("b", 40)
			recordLanding(ff, d, "integration", commit)
			ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revise the output"}})
			d = ff.dossier(d.ID)
			runCmd(t, ff, func(c command) error {
				if topic == domain.AboutReworkCap {
					return c.escalateReworkCap(d, "")
				}
				_, err := c.holdForSupervisor(d, topic, "L2 wake budget exhausted")
				return err
			})
			ask := openAskFor(t, ff.svc, t.Context(), d.ID)
			if want := "Unconfirmed work remains at " + commit + " on integration."; !strings.Contains(ask.Question, want) {
				t.Errorf("question = %q, want sentence %q", ask.Question, want)
			}
			if strings.Contains(ask.Question, strings.Repeat("a", 40)) {
				t.Errorf("question includes a previously confirmed commit: %q", ask.Question)
			}
		})
	}
}
