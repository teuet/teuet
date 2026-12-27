package kernel

import (
	"maps"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestShortcutsOfReviewsAreCounted: a repair counts as tried, and as failed with its cause when the
// reviewer did not deliver it or L0 did not take it.
func TestShortcutsOfReviewsAreCounted(t *testing.T) {
	source, test := changed("pkg/example.go", 2), changed("pkg/example_test.go", 9)
	for _, tc := range []struct {
		name, reported string
		files          []domain.FileStat // of the commit, none when the reviewer made none
		final          bool              // the item cannot be undone
		cause          string
	}{
		{name: "it works", files: []domain.FileStat{source, test}},
		{name: "the session is lost", reported: "thread/resume\nfailed", cause: "thread/resume failed"},
		{name: "no test", files: []domain.FileStat{source}, cause: "the repair adds no test for a wrong behaviour"},
		{name: "too many lines", files: []domain.FileStat{changed("pkg/example.go", 51), test}, cause: "the repair changes more than 50 lines outside tests"},
		{name: "no repair allowed", files: []domain.FileStat{source, test}, final: true, cause: "the item allows no repair by the reviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
			passReviewProbe(t, ff, commit.SHA256)
			run := pullReviewFixtureRole(t, ff, domain.RunReviewer).Run
			if tc.final {
				put(&ff.db.tx.sideEffects, "op", domain.SideEffect{OpID: "op", DossierID: d.ID, Action: "deploy", State: domain.SideEffectCommitted})
			}
			req := repairReceipt(t, *run, commit, artifact(domain.ArtifactCommit, "repair"), findings("alice gets an error"), tc.files...)
			if tc.files == nil {
				req.DeliverySHA256, req.Artifacts = nil, req.Artifacts[:1]
			}
			req.Shortcuts = map[domain.Shortcut]string{domain.ShortcutRepair: tc.reported}
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)

			var want map[domain.Shortcut]domain.ShortcutCount
			if tc.cause != "" {
				want = map[domain.Shortcut]domain.ShortcutCount{domain.ShortcutRepair: {Failed: 1, Tried: 1}}
			}
			if got := unwrap(ff.svc.Now(t.Context(), owner.ID))(t).Shortcuts; !maps.Equal(got, want) {
				t.Errorf("counts = %v, want %v", got, want)
			}
			for _, r := range unwrap(ff.svc.DossierView(t.Context(), d.ID))(t).Runs {
				if cause, tried := r.Shortcuts[domain.ShortcutRepair]; tried != (r.ID == run.ID) || cause != tc.cause && tried {
					t.Errorf("run %s: tried %v, cause %q, want %q", r.ID, tried, cause, tc.cause)
				}
			}
			ff.clock.at = ff.clock.at.Add(24*time.Hour + time.Second)
			equal(t, "counts a day later", len(unwrap(ff.svc.Now(t.Context(), owner.ID))(t).Shortcuts), 0)
		})
	}
}

func TestFailedResumeOfAWorkerIsCounted(t *testing.T) {
	ff := newFleetFixture(t)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
	}))(t)
	unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.repoDraft()))(t)
	check(t, ff.svc.Sweep(t.Context()))
	req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, artifact(domain.ArtifactCommit, "work"))
	req.Shortcuts = map[domain.Shortcut]string{domain.ShortcutResume: "unknown session", "other": "x"}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	want := map[domain.Shortcut]domain.ShortcutCount{domain.ShortcutResume: {Failed: 1, Tried: 1}}
	if got := unwrap(ff.svc.Now(t.Context(), owner.ID))(t).Shortcuts; !maps.Equal(got, want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
}
