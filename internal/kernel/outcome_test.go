package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestOutcomeNamesTheEnd: the item view and the board name the same end of a confirmed item, and
// none before it. Only a merged item was landed before a stage it skipped.
func TestOutcomeNamesTheEnd(t *testing.T) {
	place := domain.RepoTarget{RepoID: "place", Place: "example.invalid/notes"}
	publishes := place
	publishes.Publishes = true
	for _, tc := range []struct {
		name     string
		targets  []domain.RepoTarget
		versions []string // of the committed publications, oldest first
		want     domain.Outcome
		skip     string
	}{
		{"no target", nil, nil, domain.Outcome{Kind: domain.OutcomeReviewed}, "done_before_stage"},
		{"published", []domain.RepoTarget{publishes}, []string{"version-1", "version-2"}, domain.Outcome{Kind: domain.OutcomePublished, Version: "version-2"}, "done_before_stage"},
		{"published, version unknown", []domain.RepoTarget{publishes}, nil, domain.Outcome{Kind: domain.OutcomePublished}, "done_before_stage"},
		{"operation", []domain.RepoTarget{place}, nil, domain.Outcome{Kind: domain.OutcomeOperated}, "done_before_stage"},
		{"merge", []domain.RepoTarget{{RepoID: "repo-1"}}, []string{"0123456"}, domain.Outcome{Kind: domain.OutcomeMerged}, "landed_before_stage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			d := f.create()
			d.RepoTargets = tc.targets
			for i, version := range tc.versions {
				op := domain.Hash(version)
				put(&f.db.tx.sideEffects, op, domain.SideEffect{
					OpID: op, DossierID: d.ID, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, State: domain.SideEffectCommitted,
					ResultRef: version, UpdatedAt: f.clock.at.Add(time.Duration(i) * time.Minute),
				})
			}
			read := func() (*domain.Outcome, domain.BoardCell) {
				t.Helper()
				put(&f.db.tx.dossiers, d.ID, d)
				board := unwrap(f.svc.BoardView(t.Context(), owner.ID))(t)
				return unwrap(f.svc.DossierView(t.Context(), d.ID))(t).Outcome, board.Lanes[0].KeyResults[0].Rows[0]
			}
			view, cell := read()
			if view != nil || cell.Outcome != nil {
				t.Fatalf("outcome of an open item: view %+v, board %+v", view, cell.Outcome)
			}
			d.State, d.ConfirmedAt = domain.DossierConfirmed, &f.clock.at
			view, cell = read()
			if view == nil || cell.Outcome == nil {
				t.Fatalf("no outcome: view %+v, board %+v", view, cell.Outcome)
			}
			equal(t, "item view", *view, tc.want)
			equal(t, "board", *cell.Outcome, tc.want)
			audit := slices.IndexFunc(cell.Pipeline, func(s domain.PipelineStep) bool { return s.Stage == domain.StageAudit })
			equal(t, "skipped stage", cell.Pipeline[audit].SkipReason, tc.skip)
		})
	}
}
