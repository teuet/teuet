package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestHeartbeatReadsOnlyPendingMerges(t *testing.T) {
	f := newFleet(t)
	g, _, _ := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("node-1", []domain.ID{repo.ID})
	d := f.openDossier("Land a change", nil, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
	ctx := f.ctx()
	event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
		return domain.AuditRow{EventID: f.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id,
			DossierID: &d.ID, Actor: kernelActor, At: f.clock.Now()}
	}
	run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge",
		NodeID: node.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev, QueuedAt: f.clock.Now()}
	pending := domain.SideEffect{DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted,
		RequestedAt: f.clock.Now(), UpdatedAt: f.clock.Now()}
	pending.OpID = domain.SideEffectOpID(d.ID, d.Intent.Rev, pending.Action, pending.Target)
	insert := func(tx store.Tx, effect domain.SideEffect) error {
		return tx.InsertSideEffect(ctx, effect, event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(effect.OpID)))
	}
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		check(t, tx.InsertRun(ctx, run, event(domain.EventRunLeased, domain.EntityRun, run.ID)))
		return insert(tx, pending)
	}))

	db := &heartbeatMergeStore{Store: f.db}
	l0 := service(db, f.clock, f.ids)
	heartbeat := func() {
		t.Helper()
		res, err := l0.Heartbeat(ctx, nodePrincipal(node.ID), kernel.HeartbeatRequest{NodeID: node.ID})
		check(t, err)
		if len(res.External) != 1 || res.External[0].OpID != pending.OpID {
			t.Fatalf("heartbeat changes = %+v, want %s", res.External, pending.OpID)
		}
	}
	heartbeat()
	equal(t, "rows read before history", db.rows, 1)
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		for i := range 1000 {
			finished := pending
			finished.Target = fmt.Sprintf("refs/heads/finished-%d", i)
			finished.OpID = domain.SideEffectOpID(d.ID, d.Intent.Rev, finished.Action, finished.Target)
			finished.ResultRef = strings.Repeat("a", 40)
			if err := insert(tx, finished); err != nil {
				return err
			}
		}
		return nil
	}))
	db.rows = 0
	for range 3 {
		heartbeat()
	}
	equal(t, "rows read by three heartbeats after history", db.rows, 3)
}

type heartbeatMergeStore struct {
	store.Store
	rows int
}

func (s *heartbeatMergeStore) View(ctx context.Context, read func(store.Reader) error) error {
	return s.Store.View(ctx, func(r store.Reader) error {
		return read(heartbeatMergeReader{Reader: r, rows: &s.rows})
	})
}

type heartbeatMergeReader struct {
	store.Reader
	rows *int
}

func (r heartbeatMergeReader) SideEffects(ctx context.Context, filter store.SideEffectFilter) ([]domain.SideEffect, error) {
	effects, err := r.Reader.SideEffects(ctx, filter)
	*r.rows += len(effects)
	return effects, err
}
