package dispatch

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestReworkBriefCarriesBaseBrokenNote(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ctx := t.Context()

	setup := func(failureText string, alertState domain.AlertState) (*fakeTx, domain.Dossier, domain.Node, domain.PoolSnapshot, domain.Alert) {
		tx, d, node, pool := seedBasicFixture(now)
		pool.Models = []string{"model-a"}
		tx.pools[pool.ID] = pool
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		d.Intent.Acceptance = []domain.Check{{ID: "go-test", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}}
		delivery := domain.Hash(strings.Repeat("a", 64))
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivery, IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.dossiers[d.ID] = d

		probeID := domain.ID("probe-1")
		tx.probes = append(tx.probes, domain.ProbeResult{
			ID: probeID, DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: delivery,
			CheckID: "go-test", RunID: "v-1", EvidenceSHA256: domain.Hash(strings.Repeat("b", 64)),
			Result: domain.VerificationFail, RecordedAt: now.Add(time.Minute),
		})
		rawFailure, _ := json.Marshal(failureText)
		tx.audit = append(tx.audit, domain.AuditRow{
			EventID: "ev-probe-1", Kind: domain.EventProbeRecorded, EntityKind: domain.EntityProbe,
			EntityID: probeID, DossierID: &d.ID, At: now.Add(time.Minute),
			Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: domain.ProbeFailureField, After: rawFailure}}},
		})
		alert := domain.Alert{
			ID:           "alert-bb-1",
			Kind:         domain.AlertBaseBroken,
			RootCauseKey: domain.BaseBrokenRootCauseKey("repo-1", "TestAlice (example.invalid/broken)"),
			Addressee:    d.Owner,
			Tier:         domain.InboxFYI,
			State:        alertState,
			OpenedAt:     now,
			Message:      "TestAlice (example.invalid/broken) failed required checks of 3 items on repo-1",
		}
		tx.alerts = append(tx.alerts, alert)
		return tx, d, node, pool, alert
	}

	t.Run("rework brief notes known broken test while alert is open", func(t *testing.T) {
		tx, d, node, pool, alert := setup(
			"TestAlice (example.invalid/broken)\n    alice_test.go:12: got 1, want 2",
			domain.AlertOpen,
		)
		s := New(&seqIDs{prefix: "bb"})
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework,
			Pools: []domain.PoolSnapshot{pool}, Now: now.Add(2 * time.Minute),
		})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now.Add(3 * time.Minute)})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull = %+v, %v", pull, err)
		}
		delta, err := buildResumeDelta(ctx, tx, d, domain.Run{IntentRev: d.Intent.Rev}, *pull.Run, tx.audit, runEnd{})
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"go-test", "alice_test.go:12: got 1, want 2"} {
			if !strings.Contains(delta, want) {
				t.Fatalf("resume delta missing %q:\n%s", want, delta)
			}
		}
		for _, want := range []string{
			"TestAlice (example.invalid/broken)",
			"fails in other items too",
			string(alert.ID),
			"repair it here only when the change of this item causes it",
		} {
			if !strings.Contains(pull.Brief, want) {
				t.Fatalf("rework brief missing %q:\n%s", want, pull.Brief)
			}
		}
	})

	t.Run("omits note when item also failed another test", func(t *testing.T) {
		tx, d, node, pool, _ := setup(
			"TestAlice (example.invalid/broken)\n    alice_test.go:12: got 1, want 2\nTestOther (example.invalid/other)\n    other_test.go:5: boom",
			domain.AlertOpen,
		)
		s := New(&seqIDs{prefix: "bb-mix"})
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework,
			Pools: []domain.PoolSnapshot{pool}, Now: now.Add(2 * time.Minute),
		})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now.Add(3 * time.Minute)})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull = %+v, %v", pull, err)
		}
		if strings.Contains(pull.Brief, "fails in other items too") {
			t.Fatalf("rework brief unexpectedly carried base_broken note:\n%s", pull.Brief)
		}
	})

	t.Run("omits note after alert resolves", func(t *testing.T) {
		tx, d, node, pool, _ := setup(
			"TestAlice (example.invalid/broken)\n    alice_test.go:12: got 1, want 2",
			domain.AlertResolved,
		)
		s := New(&seqIDs{prefix: "bb-closed"})
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework,
			Pools: []domain.PoolSnapshot{pool}, Now: now.Add(2 * time.Minute),
		})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now.Add(3 * time.Minute)})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull = %+v, %v", pull, err)
		}
		if strings.Contains(pull.Brief, "fails in other items too") {
			t.Fatalf("rework brief carried note after alert closed:\n%s", pull.Brief)
		}
	})

	t.Run("keeps note when sole failed test is a Go example with unindented output", func(t *testing.T) {
		tx, d, node, pool, _ := setup(
			"ExampleAlice (example.invalid/broken)\ngot:\nwrong\nwant:\nright",
			domain.AlertOpen,
		)
		tx.alerts[0].RootCauseKey = domain.BaseBrokenRootCauseKey("repo-1", "ExampleAlice (example.invalid/broken)")
		s := New(&seqIDs{prefix: "bb-ex"})
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework,
			Pools: []domain.PoolSnapshot{pool}, Now: now.Add(2 * time.Minute),
		})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now.Add(3 * time.Minute)})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull = %+v, %v", pull, err)
		}
		for _, want := range []string{"ExampleAlice (example.invalid/broken)", "fails in other items too", "alert-bb-1"} {
			if !strings.Contains(pull.Brief, want) {
				t.Fatalf("example rework brief missing %q:\n%s", want, pull.Brief)
			}
		}
	})

	t.Run("names the shared multi-owner alert", func(t *testing.T) {
		tx, d, node, pool, _ := setup(
			"TestAlice (example.invalid/broken)\n    alice_test.go:12: got 1, want 2",
			domain.AlertOpen,
		)
		tx.alerts[0].Addressee = "operator"
		tx.alerts[0].DossierIDs = []domain.ID{d.ID, "d-other-1", "d-other-2"}
		s := New(&seqIDs{prefix: "bb-shared"})
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework,
			Pools: []domain.PoolSnapshot{pool}, Now: now.Add(2 * time.Minute),
		})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now.Add(3 * time.Minute)})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull = %+v, %v", pull, err)
		}
		if !strings.Contains(pull.Brief, "alert-bb-1") {
			t.Fatalf("rework brief should name shared alert alert-bb-1:\n%s", pull.Brief)
		}
	})

	t.Run("omits note for multi-repo item", func(t *testing.T) {
		tx, d, node, pool, _ := setup(
			"TestAlice (example.invalid/broken)\n    alice_test.go:12: got 1, want 2",
			domain.AlertOpen,
		)
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-other"}, {RepoID: "repo-1"}}
		tx.dossiers[d.ID] = d
		tx.repos["repo-other"] = domain.Repository{ID: "repo-other", Root: "/tmp/repo-other"}
		node.Repos = append(node.Repos, "repo-other")
		tx.nodes[node.ID] = node
		if len(pool.AllowedRepos) > 0 {
			pool.AllowedRepos = append(pool.AllowedRepos, "repo-other")
			tx.pools[pool.ID] = pool
		}
		s := New(&seqIDs{prefix: "bb-multi"})
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework,
			Pools: []domain.PoolSnapshot{pool}, Now: now.Add(2 * time.Minute),
		})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now.Add(3 * time.Minute)})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull = %+v, %v", pull, err)
		}
		if strings.Contains(pull.Brief, "fails in other items too") {
			t.Fatalf("multi-repo rework brief unexpectedly carried note:\n%s", pull.Brief)
		}
	})
}
