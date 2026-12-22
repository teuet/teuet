package dispatch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A merge run records a path claim for the paths its delivery changed, falling back to the
// item's hint when changed paths are absent.
func TestMergeClaimUsesDeliveredChangedPaths(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		changed []string
		want    string
	}{
		{"delivered changed paths", []string{"internal/webui/static/views/team.js"}, "internal/webui/static/views/team.js"},
		{"unknown changed paths fall back to the hint", nil, "internal/kernel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, node, pool, run := queueDeliveredRun(t, now, domain.RunMerge)
			d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/kernel"}}}
			tx.dossiers[d.ID] = d
			if tc.changed != nil {
				raw, _ := json.Marshal(tc.changed)
				tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventRunCompleted, EntityID: "worker-1", DossierID: &d.ID,
					Detail: domain.EventDetail{
						ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256},
						Changes:        []domain.FieldChange{{Field: ChangedPathsField, After: raw}},
					}})
			}

			res, err := New(&seqIDs{prefix: "mc"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Leased || res.Run.ID != run.ID {
				t.Fatalf("Leased = %v (run %v), want true (%s)", res.Leased, res.Run, run.ID)
			}
			if len(res.PathClaims) != 1 || len(res.PathClaims[0].Paths) != 1 || res.PathClaims[0].Paths[0] != tc.want {
				t.Fatalf("merge claim = %+v, want [%s]", res.PathClaims, tc.want)
			}
		})
	}
}
