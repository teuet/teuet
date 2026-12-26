package dispatch

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestVerifierBriefNamesBranches covers what tells a verifier where to work: the branch of a batch
// run, and the protected branch of each repository of a delivery over several.
func TestVerifierBriefNamesBranches(t *testing.T) {
	type brief struct {
		RepoID   domain.ID            `json:"repo_id"`
		BaseRef  string               `json:"base_ref"`
		Replay   bool                 `json:"replay"`
		BaseRefs map[domain.ID]string `json:"base_refs"`
	}
	manifest := hashHex("manifest")
	raw, err := json.Marshal([]domain.RepositoryDelivery{{RepoID: "repo-1", CommitSHA256: hashHex("one")}, {RepoID: "repo-2", CommitSHA256: hashHex("two")}})
	if err != nil {
		t.Fatal(err)
	}
	tx := newFakeTx()
	tx.repos = map[domain.ID]domain.Repository{"repo-1": {ID: "repo-1"}, "repo-2": {ID: "repo-2"}}
	id := domain.ID("d-1")
	tx.audit = []domain.AuditRow{{EventID: "ev-1", Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun, EntityID: "worker", DossierID: &id,
		Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{manifest}, Changes: []domain.FieldChange{{Field: RepoDeliveriesField, After: raw}}}}}
	several := &domain.Dossier{ID: id, State: domain.DossierDelivered, Delivery: &domain.Delivery{ArtifactSHA256: manifest, IntentRev: 1},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2", Branch: "refs/heads/release"}},
		Intent:      domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Acceptance: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Required: true, Spec: "true"}}}}}
	release := domain.RepoBranch{RepoID: "repo-2", Branch: "refs/heads/release"}
	for _, tc := range []struct {
		name string
		d    *domain.Dossier
		run  domain.Run
		want brief
	}{
		{"batch run", nil, domain.Run{Role: domain.RunVerifier, TriggerKind: domain.BatchSuiteKind(release)}.Classified(), brief{RepoID: "repo-2", BaseRef: "refs/heads/release"}},
		{"several repositories", several, domain.Run{Role: domain.RunVerifier, DossierID: &id, IntentRev: 1}.Classified(),
			brief{Replay: true, BaseRefs: map[domain.ID]string{"repo-1": "refs/heads/main", "repo-2": "refs/heads/release"}}},
	} {
		text, err := (&scheduler{}).renderLeaseBrief(t.Context(), tx, tc.d, tc.run, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got brief
		if err := json.Unmarshal([]byte(text), &got); err != nil || got.RepoID != tc.want.RepoID || got.BaseRef != tc.want.BaseRef || got.Replay != tc.want.Replay || !maps.Equal(got.BaseRefs, tc.want.BaseRefs) {
			t.Fatalf("%s: brief = %s, %v", tc.name, text, err)
		}
	}
	nodes := servingNodes([]domain.Node{{ID: "node-1", Repos: []domain.ID{"repo-1"}}, {ID: "node-2", Repos: []domain.ID{"repo-2"}}},
		domain.Run{Role: domain.RunVerifier, TriggerKind: domain.BatchSuiteKind(release)}.Classified())
	if !slices.EqualFunc(nodes, []domain.ID{"node-2"}, func(n domain.Node, id domain.ID) bool { return n.ID == id }) {
		t.Fatalf("nodes = %+v, want the one with the repository", nodes)
	}
}
