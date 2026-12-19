package dispatch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A merge run claims the paths its delivery changed, not the dossier's (possibly broad) hint.
func TestMergeClaimUsesDeliveredChangedPaths(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		changed []string
		leased  bool
	}{
		{"disjoint delivery", []string{"internal/webui/static/views/team.js"}, true},
		{"overlapping delivery", []string{"internal/kernel/okr.go"}, false},
		{"unknown changed paths fall back to the hint", nil, false},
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
			// Only another ACTIVE MERGE run's claim can block a queued merge (SPEC §4.9).
			tx.runs["other-run"] = domain.Run{
				ID: "other-run", DossierID: new(domain.ID("other")), Role: domain.RunMerge,
				IntentRev: 0, StartedAt: now.Add(-time.Minute),
			}
			tx.claims["held"] = domain.PathClaim{ID: "held", RepoID: "repo-1", DossierID: "other", RunID: "other-run",
				Paths: []string{"internal/kernel/okr.go"}, ClaimedAt: now}

			res, err := New(&seqIDs{prefix: "mc"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if res.Leased != tc.leased || (res.Leased && res.Run.ID != run.ID) {
				t.Fatalf("Leased = %v (run %v), want %v", res.Leased, res.Run.ID, tc.leased)
			}
			if res.Leased && (len(res.PathClaims) != 1 || len(res.PathClaims[0].Paths) != 1 || res.PathClaims[0].Paths[0] != tc.changed[0]) {
				t.Fatalf("merge claim = %+v, want %v", res.PathClaims, tc.changed)
			}
		})
	}
}
