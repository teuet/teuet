package kernel

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type sweepReadCounts struct{ dossiers, runs int }

type countedSweepStore struct {
	store.Store
	full sweepReadCounts
	rows int
}

func (s *countedSweepStore) Update(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.Update(ctx, func(tx store.Tx) error {
		return fn(countedSweepTx{Tx: tx, full: &s.full, rows: &s.rows})
	})
}

type countedSweepTx struct {
	store.Tx
	full *sweepReadCounts
	rows *int
}

func (tx countedSweepTx) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	tx.full.dossiers++
	return tx.Tx.Dossiers(ctx)
}

func (tx countedSweepTx) Runs(ctx context.Context, dossier *domain.ID) ([]domain.Run, error) {
	if dossier == nil {
		tx.full.runs++
	}
	return tx.Tx.Runs(ctx, dossier)
}

func (tx countedSweepTx) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	rows, err := tx.Tx.Audit(ctx, filter)
	*tx.rows += len(rows)
	return rows, err
}

func TestSweepAuditReadsStayFlatWithClosedItemHistory(t *testing.T) {
	run := func(history int) int {
		ctx := t.Context()
		db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
		defer db.Close()
		counted := &countedSweepStore{Store: db}
		f := &fixture{t: t, clock: &manualClock{at: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC)}, ids: &sequentialIDs{}}
		f.svc = New(counted, f.clock, f.ids, Config{}, nil, nil)
		o := unwrap(f.svc.CreateObjective(ctx, owner, "Objective", 2))(t)
		f.kr = unwrap(f.svc.CreateKeyResult(ctx, owner, o.ID, "Result"))(t)
		closed := f.create()
		f.steer(closed, domain.SteerCancel, domain.SteerPayload{})
		f.create()
		check(t, db.Update(ctx, func(tx store.Tx) error {
			for range history {
				ev := processorEvent(f.ids, domain.EventAttemptRecorded, domain.EntityDossier,
					closed.ID, &closed.ID, f.clock.at.Add(-60*24*time.Hour))
				if err := tx.AppendEvent(ctx, ev); err != nil {
					return err
				}
			}
			return nil
		}))
		f.svc.(*service).retentionHour.Store(f.clock.at.Unix() / 3600)
		counted.rows = 0
		check(t, f.svc.Sweep(ctx))
		return counted.rows
	}
	equal(t, "audit rows inside sweep with doubled closed history", run(128), run(64))
}

func TestSweepReadsLedgerOnce(t *testing.T) {
	t.Parallel()
	for _, backend := range []struct {
		name string
		open func(*testing.T) store.Database
	}{
		{"SQLite", func(t *testing.T) store.Database {
			return unwrap(store.OpenSQLite(t.Context(), ":memory:"))(t)
		}},
		{"Postgres", openSweepPostgres},
	} {
		t.Run(backend.name, func(t *testing.T) {
			for _, wakes := range []int{5, 50} {
				t.Run(fmt.Sprintf("%d_wakes", wakes), func(t *testing.T) {
					db := backend.open(t)
					t.Cleanup(func() { check(t, db.Close()) })
					testSweepReads(t, db, wakes)
				})
			}
		})
	}
}

func openSweepPostgres(t *testing.T) store.Database {
	t.Helper()
	dsn := os.Getenv("TEUET_PG_URL")
	if dsn == "" {
		t.Skip("TEUET_PG_URL is unset")
	}
	admin := unwrap(sql.Open("pgx", dsn))(t)
	t.Cleanup(func() { check(t, admin.Close()) })
	schema := "teuet_sweep_" + strings.ToLower(rand.Text())
	unwrap(admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema))(t)
	t.Cleanup(func() {
		unwrap(admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE"))(t)
	})
	u := unwrap(url.Parse(dsn))(t)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return unwrap(store.OpenPostgres(t.Context(), u.String()))(t)
}

func testSweepReads(t *testing.T, db store.Store, wakes int) {
	t.Helper()
	ctx := t.Context()
	counted := &countedSweepStore{Store: db}
	f := &fixture{t: t, clock: &manualClock{at: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC)}, ids: &sequentialIDs{}}
	f.svc = New(counted, f.clock, f.ids, Config{}, nil, nil)
	f.online()
	objective := unwrap(f.svc.CreateObjective(ctx, owner, "Objective", 2))(t)
	// Each shard has an active item and parked history with multiple runs.
	// The same full-read count must hold for both the sparse and dense wake sets.
	const items, shards, runsPerItem = 150, 50, 2
	krs := make([]domain.KeyResult, shards)
	for i := range krs {
		krs[i] = unwrap(f.svc.CreateKeyResult(ctx, owner, objective.ID, fmt.Sprintf("Result %d", i)))(t)
	}
	wakeAt := f.clock.at.Add(-coord.CoalesceWindow)
	past := f.clock.at.Add(-time.Hour)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		for i := range items {
			id := f.ids.NewID()
			kr := krs[i%shards]
			d := domain.Dossier{
				ID: id, KRID: kr.ID, Owner: owner.ID, Rev: 1,
				Intent: domain.Intent{Rev: 1, SHA256: domain.SHA256Hex([]byte("fixture intent")), IntentDraft: domain.IntentDraft{Goal: "Deliver the fixture"}},
				State:  domain.DossierParked, WaitingOn: domain.WaitNone,
				CreatedBy: owner, CreatedAt: past, LastEventAt: past,
				Handle: domain.Handle{Ordinal: 1 + i/shards, Handle: fmt.Sprintf("%s.W%d", kr.Handle.Handle, 1+i/shards)},
			}
			if i < shards {
				d.State = domain.DossierOpen
			} else {
				d.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "Parked for the fixture"}
			}
			ev := processorEvent(f.ids, domain.EventDossierCreated, domain.EntityDossier, id, &id, past)
			ev.DossierRev = &d.Rev
			if err := tx.InsertDossier(ctx, d, ev); err != nil {
				return err
			}
			for range runsPerItem {
				run := domain.Run{
					ID: f.ids.NewID(), DossierID: &id, Role: domain.RunWorker, IntentRev: 1,
					QueuedAt: past, EndedAt: &past, Outcome: ptr(domain.RunSucceeded),
					Cost: ptr(0.10), CostBasis: ptr(domain.BasisMeasured),
				}
				ev := processorEvent(f.ids, domain.EventRunQueued, domain.EntityRun, run.ID, &id, past)
				if err := tx.InsertRun(ctx, run, ev); err != nil {
					return err
				}
			}
			if i < wakes {
				trigger := domain.WakeTrigger{ID: f.ids.NewID(), DossierID: id, ShardKey: "KR:" + string(kr.ID), IntentRev: 1, Cause: domain.WakeReviewBlock, CreatedAt: wakeAt}
				ev := processorEvent(f.ids, domain.EventL2WakeRequested, domain.EntityWakeTrigger, trigger.ID, &id, wakeAt)
				if err := tx.InsertWakeTrigger(ctx, trigger, ev); err != nil {
					return err
				}
			}
		}
		return nil
	}))

	counted.full = sweepReadCounts{}
	check(t, f.svc.Sweep(ctx))
	equal(t, "full ledger reads", counted.full, sweepReadCounts{dossiers: 1})
	check(t, db.View(ctx, func(r store.Reader) error {
		triggers, err := r.WakeTriggers(ctx, "", false)
		if err != nil {
			return err
		}
		equal(t, "triggers", len(triggers), wakes)
		for _, trigger := range triggers {
			if trigger.ConsumedByRunID == nil {
				t.Fatalf("wake %s in %s stayed pending", trigger.ID, trigger.ShardKey)
			}
		}
		return nil
	}))
}

func TestSweepBudgetSeesRunSettlement(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	d.Budget.TokensCap = ptr(int64(10))
	ctx := t.Context()
	now := f.clock.at
	tx := &sweepTx{Tx: &f.db.tx, runs: sweepRows[domain.Run]{dirty: make(map[domain.ID]struct{})}}
	run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, QueuedAt: now}
	queued := processorEvent(f.ids, domain.EventRunQueued, domain.EntityRun, run.ID, &d.ID, now)
	check(t, tx.InsertRun(ctx, run, queued))

	before := unwrap(tx.EnqueueBudget(ctx, d, now))(t)
	equal(t, "cap before settlement", before.CapReached(d.Budget), "")
	run.EndedAt, run.Tokens = &now, new(int64(10))
	ended := processorEvent(f.ids, domain.EventRunCompleted, domain.EntityRun, run.ID, &d.ID, now)
	check(t, tx.UpdateRun(ctx, run.LeaseEpoch, run, ended))

	after := unwrap(tx.EnqueueBudget(ctx, d, now))(t)
	equal(t, "cap after settlement", after.CapReached(d.Budget), "dossier token cap reached (10 of 10 tokens reported). Remove it with teuet route "+d.Handle.Handle+" --tokens-cap none")
}

type writingSweepStore struct {
	store.Store
	reads int
}

func (s *writingSweepStore) View(ctx context.Context, fn func(store.Reader) error) error {
	s.reads++
	if s.reads > 4 {
		return fmt.Errorf("sweep repeatedly restarted its read")
	}
	if err := s.Store.View(ctx, fn); err != nil {
		return err
	}
	return s.Store.Update(ctx, func(tx store.Tx) error {
		return tx.AppendEvent(ctx, domain.AuditRow{
			EventID: domain.ID(fmt.Sprintf("intervening-%d", s.reads)),
			Kind:    domain.EventOKRPrioritySet, EntityKind: domain.EntityObjective, EntityID: "example",
			Actor: l0, At: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC),
		})
	})
}

func TestSweepCompletesWithAnEventAfterEveryRead(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	writing := &writingSweepStore{Store: db}
	clock := &manualClock{at: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC)}
	svc := New(writing, clock, &sequentialIDs{}, Config{}, nil, nil)
	check(t, svc.Sweep(ctx))
	equal(t, "snapshot and retention reads", writing.reads, 2)
}
