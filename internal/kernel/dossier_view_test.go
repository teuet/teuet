package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestStageArtifactGroupNamesItsRun checks that L0 names the run of each group by role, round among the
// runs of that role, and time, so the item page needs no number of its own.
func TestStageArtifactGroupNamesItsRun(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC)
	ended := t0.Add(5 * time.Minute)
	leased := t0.Add(21 * time.Minute)
	runs := []domain.Run{
		{ID: "r1", Role: domain.RunWorker, QueuedAt: t0, EndedAt: &ended},
		{ID: "r2", Role: domain.RunReviewer, QueuedAt: t0.Add(10 * time.Minute)},
		{ID: "r3", Role: domain.RunWorker, QueuedAt: t0.Add(20 * time.Minute), LeasedAt: &leased},
	}
	var links []domain.ArtifactLink
	var artifacts []domain.Artifact
	for _, r := range runs {
		id, sha := r.ID, domain.Hash("sha-"+string(r.ID))
		links = append(links, domain.ArtifactLink{ArtifactSHA256: sha, RunID: &id})
		artifacts = append(artifacts, domain.Artifact{SHA256: sha})
	}
	want := []domain.StageArtifactGroup{
		{Stage: domain.StageWork, RunID: "r1", Role: domain.RunWorker, Attempt: 1, At: ended},
		{Stage: domain.StageWork, RunID: "r3", Role: domain.RunWorker, Attempt: 2, At: leased},
		{Stage: domain.StageReview, RunID: "r2", Role: domain.RunReviewer, Attempt: 1, At: t0.Add(10 * time.Minute)},
	}
	got := groupStageArtifacts(runs, links, artifacts)
	if len(got) != len(want) {
		t.Fatalf("groups = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.Stage != w.Stage || g.RunID != w.RunID || g.Role != w.Role || g.Attempt != w.Attempt || !g.At.Equal(w.At) {
			t.Errorf("group %d = %s %s %s attempt %d at %s, want %s %s %s attempt %d at %s",
				i, g.Stage, g.RunID, g.Role, g.Attempt, g.At, w.Stage, w.RunID, w.Role, w.Attempt, w.At)
		}
	}
}
