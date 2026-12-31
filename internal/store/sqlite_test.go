package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var (
	testTime  = time.Date(2025, time.February, 3, 10, 15, 20, 123456000, time.UTC)
	testActor = domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}
)

func ptr[T any](v T) *T { return &v }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal[T any](t *testing.T, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestAuditPagesAcrossAppends(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		ctx := t.Context()
		appendEvent := func(id domain.ID) {
			t.Helper()
			must(t, db.Update(ctx, func(tx Tx) error {
				return tx.AppendEvent(ctx, event(id, domain.EventRunCompleted, domain.EntityRun, "run"))
			}))
		}
		for _, id := range []domain.ID{"ignored", "z", "skip", "a", "b"} {
			appendEvent(id)
		}
		filter := AuditFilter{EventIDs: []domain.ID{"a", "z", "b", "c", "z"}, Limit: 2}
		page := func() []domain.AuditRow {
			return readValue(t, db, func(r Reader) ([]domain.AuditRow, error) { return r.Audit(ctx, filter) })
		}
		first := page()
		equal(t, len(first), 2)
		equal(t, first[0].EventID, domain.ID("z"))
		equal(t, first[1].EventID, domain.ID("a"))
		filter.AfterPosition = first[1].Position
		must(t, PruneOutbox(ctx, db, testTime.Add(time.Hour)))
		appendEvent("c")
		last := page()
		equal(t, len(last), 2)
		equal(t, last[0].EventID, domain.ID("b"))
		equal(t, last[1].EventID, domain.ID("c"))
		filter.AfterPosition = last[1].Position
		equal(t, len(page()), 0)
	})
}

func TestMetricAuditSelection(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		ctx := t.Context()
		rows := []domain.AuditRow{
			event("history", domain.EventRunCompleted, domain.EntityRun, "a"),
			event("ignored", domain.EventRunQueued, domain.EntityRun, "b"),
			event("correction", domain.EventRunQueued, domain.EntityRun, "c"),
			event("intervention", domain.EventRunQueued, domain.EntityRun, "d"),
			event("action", domain.EventRunFailover, domain.EntityRun, "e"),
		}
		rows[0].At = testTime.Add(-time.Hour)
		rows[2].Detail.ActiveCorrection = true
		rows[3].Detail.HumanIntervention = true
		must(t, db.Update(ctx, func(tx Tx) error {
			for _, row := range rows {
				if err := tx.AppendEvent(ctx, row); err != nil {
					return err
				}
			}
			return nil
		}))
		got := readValue(t, db, func(r Reader) ([]domain.AuditRow, error) {
			return r.Audit(ctx, AuditFilter{Window: domain.TimeRange{From: testTime, To: testTime.Add(time.Hour)}, HistoryKinds: []domain.EventKind{domain.EventRunCompleted}, MetricActions: []domain.EventKind{domain.EventRunFailover}})
		})
		equal(t, len(got), 4)
		for i, id := range []domain.ID{"history", "correction", "intervention", "action"} {
			equal(t, got[i].EventID, id)
		}
	})
}

func TestMetricAuditProjectsRunHistory(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		ctx := t.Context()
		queued := event("queued", domain.EventRunQueued, domain.EntityRun, "a")
		queued.At = testTime.Add(-time.Hour)
		queued.Detail.Changes = []domain.FieldChange{{Field: "brief", After: []byte(`"` + strings.Repeat("x", 3072) + `"`)}}
		queued.Detail.HumanIntervention = true
		failover := event("failover", domain.EventRunFailover, domain.EntityRun, "b")
		failover.Detail.Changes = queued.Detail.Changes
		done := event("done", domain.EventRunCompleted, domain.EntityRun, "a")
		done.Detail.Changes = queued.Detail.Changes
		done.Detail.ArtifactHashes = []domain.Hash{"evidence"}
		flagged := event("flagged", domain.EventRunQueued, domain.EntityRun, "c")
		flagged.Detail.HumanIntervention = true
		must(t, db.Update(ctx, func(tx Tx) error {
			for _, row := range []domain.AuditRow{queued, failover, done, flagged} {
				if err := tx.AppendEvent(ctx, row); err != nil {
					return err
				}
			}
			return nil
		}))
		got := readValue(t, db, func(r Reader) ([]domain.AuditRow, error) {
			return r.Audit(ctx, AuditFilter{
				Window:        domain.TimeRange{From: testTime, To: testTime.Add(time.Hour)},
				HistoryKinds:  []domain.EventKind{domain.EventRunQueued, domain.EventRunFailover, domain.EventRunCompleted},
				MetricActions: []domain.EventKind{domain.EventRunFailover},
			})
		})
		equal(t, len(got), 4)
		for i, row := range []domain.AuditRow{queued, failover, done, flagged} {
			equal(t, got[i].EntityID, row.EntityID)
			equal(t, got[i].At, row.At)
			equal(t, len(got[i].Detail.Changes), 0)
		}
		equal(t, got[2].Detail.ArtifactHashes[0], domain.Hash("evidence"))
		equal(t, got[3].Detail.HumanIntervention, true)
		original := readValue(t, db, func(r Reader) ([]domain.AuditRow, error) {
			return r.Audit(ctx, AuditFilter{EventIDs: []domain.ID{queued.EventID}})
		})
		equal(t, len(original[0].Detail.Changes[0].After), 3074)
	})
}

func openTestLedger(t *testing.T, path string) *ledgerDB {
	t.Helper()
	db, err := OpenSQLite(t.Context(), path)
	must(t, err)
	ledger := db.(*ledgerDB)
	t.Cleanup(func() { must(t, ledger.Close()) })
	return ledger
}

func event(id domain.ID, kind domain.EventKind, entity domain.EntityKind, record domain.ID) domain.AuditRow {
	return domain.AuditRow{EventID: id, Kind: kind, EntityKind: entity, EntityID: record, Actor: testActor, At: testTime}
}

func dossierEvent(id domain.ID, kind domain.EventKind, d domain.Dossier) domain.AuditRow {
	e := event(id, kind, domain.EntityDossier, d.ID)
	e.DossierID, e.DossierRev, e.At = ptr(d.ID), ptr(d.Rev), d.LastEventAt
	return e
}

func makeDossier(id domain.ID) domain.Dossier {
	return domain.Dossier{
		ID: id, KRID: "kr-1", Owner: testActor.ID, Rev: 1,
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Deliver example", Acceptance: []domain.Check{}},
			SHA256: domain.Hash(strings.Repeat("a", 64))},
		DependsOn: []domain.ID{}, RepoTargets: []domain.RepoTarget{},
		State: domain.DossierOpen, WaitingOn: domain.WaitNone, Attempts: []domain.Attempt{}, PolicyPackVer: "phase0-v1",
		CreatedBy: testActor, CreatedAt: testTime, LastEventAt: testTime,
	}
}

func insertDossiers(t *testing.T, db Database, ds ...domain.Dossier) {
	t.Helper()
	ctx := t.Context()
	must(t, db.Update(ctx, func(tx Tx) error {
		o := domain.Objective{ID: "o-1", Title: "Example objective", CreatedBy: testActor, CreatedAt: testTime}
		kr := domain.KeyResult{ID: "kr-1", ObjectiveID: o.ID, Title: "Example result", CreatedBy: testActor, CreatedAt: testTime}
		if err := tx.InsertObjective(ctx, o, event("event-o", domain.EventOKREntered, domain.EntityObjective, o.ID)); err != nil {
			return err
		}
		if err := tx.InsertKeyResult(ctx, kr, event("event-kr", domain.EventOKREntered, domain.EntityKeyResult, kr.ID)); err != nil {
			return err
		}
		for _, d := range ds {
			if err := tx.InsertDossier(ctx, d, dossierEvent("created-"+d.ID, domain.EventDossierCreated, d)); err != nil {
				return err
			}
		}
		return nil
	}))
}

func readValue[T any](t *testing.T, db Database, fn func(Reader) (T, error)) T {
	t.Helper()
	var value T
	must(t, db.View(t.Context(), func(r Reader) error {
		var err error
		value, err = fn(r)
		return err
	}))
	return value
}

func readDossier(t *testing.T, db Database, id domain.ID) domain.Dossier {
	t.Helper()
	return readValue(t, db, func(r Reader) (domain.Dossier, error) { return r.Dossier(t.Context(), id) })
}

func readEvents(t *testing.T, db Database) []domain.OutboxRow {
	t.Helper()
	return readValue(t, db, func(r Reader) ([]domain.OutboxRow, error) { return r.Outbox(t.Context(), 0, 100) })
}

func parked(d domain.Dossier) domain.Dossier {
	d.State = domain.DossierParked
	d.Rev++
	d.ParkReason = &domain.ParkReason{
		Kind: domain.ParkSteer, Text: "Pause the example", ReactivateWhen: ptr(testTime.Add(24 * time.Hour)),
	}
	d.LastEventAt = testTime.Add(time.Second)
	return d
}

func TestSnapshotsAndOutboxReopen(t *testing.T) { onBothStores(t, testSnapshotsAndOutboxReopen) }

func testSnapshotsAndOutboxReopen(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	before := makeDossier("d1")
	insertDossiers(t, db, before)
	initial := readEvents(t, db)
	want := parked(before)
	parkEvent := dossierEvent("event-park", domain.EventDossierStateChanged, want)
	parkEvent.Detail.Changes = []domain.FieldChange{{Field: "state", Before: []byte(`"open"`), After: []byte(`"parked"`)}}
	must(t, db.View(ctx, func(r Reader) error {
		// Establish the snapshot at View entry even before the callback's first read.
		must(t, db.Update(ctx, func(tx Tx) error {
			return tx.UpdateDossier(ctx, before.Rev, want, parkEvent)
		}))
		snapshotDossier, err := r.Dossier(ctx, before.ID)
		must(t, err)
		equal(t, snapshotDossier, before)
		audit, err := r.Audit(ctx, AuditFilter{DossierID: &before.ID})
		must(t, err)
		equal(t, len(audit), 1)
		outbox, err := r.Outbox(ctx, initial[len(initial)-1].Cursor, 10)
		must(t, err)
		equal(t, len(outbox), 0)
		return nil
	}))
	equal(t, readDossier(t, db, before.ID), want)
	must(t, db.Close())

	reopened := open()
	equal(t, readDossier(t, reopened, before.ID), want)
	must(t, reopened.View(ctx, func(r Reader) error {
		audit, err := r.Audit(ctx, AuditFilter{DossierID: &before.ID})
		must(t, err)
		equal(t, audit, []domain.AuditRow{dossierEvent("created-d1", domain.EventDossierCreated, before), parkEvent})

		first, err := r.Outbox(ctx, 0, 1)
		must(t, err)
		equal(t, first, initial[:1])
		after := initial[len(initial)-1].Cursor
		pending, err := r.Outbox(ctx, after, 1)
		must(t, err)
		equal(t, pending, []domain.OutboxRow{{Cursor: after + 1, Event: parkEvent}})
		retry, err := r.Outbox(ctx, after, 1)
		must(t, err)
		equal(t, retry, pending)
		empty, err := r.Outbox(ctx, pending[0].Cursor, 1)
		must(t, err)
		equal(t, len(empty), 0)
		for _, limit := range []int{0, -1} {
			if _, err := r.Outbox(ctx, 0, limit); err == nil {
				t.Errorf("accepted outbox limit %d", limit)
			}
		}
		return nil
	}))
}

func TestRollsBackPoisonedAndFailedCommit(t *testing.T) {
	tests := []struct {
		name, failing string // the table whose insert fails
		callbackErr   bool
		cancel        bool
	}{
		{name: "audit", failing: "audit_events"},
		{name: "outbox", failing: "outbox"},
		{name: "commit"},
		{name: "callback", callbackErr: true},
		{name: "cancellation", cancel: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
				ctx := t.Context()
				db := open()
				db.db.SetMaxOpenConns(1)
				d := makeDossier("d1")
				insertDossiers(t, db, d)
				initial := readEvents(t, db)
				repair := func() {}
				if tc.failing != "" {
					repair = failWrite(t, db, tc.failing, "event-park")
				} else if tc.name == "commit" {
					repair = failCommit(t, db, "event-park")
				}
				next := parked(d)
				next.DependsOn = []domain.ID{"unresolved"}
				parkEvent := dossierEvent("event-park", domain.EventDossierStateChanged, next)

				refusal := errors.New("abort command")
				commandCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				err := db.Update(commandCtx, func(tx Tx) error {
					e := event("event-other", domain.EventOKRPrioritySet, domain.EntityObjective, "o-1")
					must(t, tx.SetObjectivePriority(ctx, "o-1", 2, e))
					writeErr := tx.UpdateDossier(ctx, d.Rev, next, parkEvent)
					if tc.failing != "" {
						if writeErr == nil {
							t.Fatal("expected injected write to fail")
						}
						equal(t, tx.AppendEvent(ctx, e), writeErr)
					} else {
						must(t, writeErr)
					}
					if tc.cancel {
						cancel()
					}
					if tc.callbackErr {
						return refusal
					}
					return nil
				})
				if err == nil {
					t.Fatal("update committed after failure")
				}
				if tc.callbackErr && !errors.Is(err, refusal) || tc.cancel && !errors.Is(err, context.Canceled) {
					t.Fatalf("unexpected update error: %v", err)
				}
				if tc.name == "commit" && !strings.Contains(err.Error(), "commit ledger update") {
					t.Fatalf("expected the commit to fail, got %v", err)
				}
				equal(t, readDossier(t, db, d.ID), d)
				equal(t, readEvents(t, db), initial)
				objective := readValue(t, db, func(r Reader) (domain.Objective, error) { return r.Objective(ctx, "o-1") })
				equal(t, objective.Priority, 0)
				repair()
				must(t, db.Update(ctx, func(tx Tx) error { return tx.UpdateDossier(ctx, d.Rev, next, parkEvent) }))
				fresh := open()
				equal(t, readDossier(t, fresh, d.ID), next)
				equal(t, len(readEvents(t, fresh)), len(initial)+1)
			})
		})
	}
}

func TestAuditOutboxAppendOnly(t *testing.T) { onBothStores(t, testAuditOutboxAppendOnly) }

func testAuditOutboxAppendOnly(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	insertDossiers(t, db, makeDossier("d1"))
	initial := readEvents(t, db)
	for _, query := range []string{
		"UPDATE outbox SET cursor = cursor + 100",
		"UPDATE audit_events SET at = at + 1",
		"DELETE FROM audit_events",
		"INSERT INTO outbox (event_id) VALUES ('unrecorded')",
	} {
		if _, err := db.db.ExecContext(ctx, query); err == nil {
			t.Errorf("modified append-only history with %q", query)
		}
	}
	equal(t, readEvents(t, db), initial)
}

// Pruning drops only an outbox cursor prefix older than the horizon; audit history stays whole.
func TestPruneOutboxKeepsAudit(t *testing.T) { onBothStores(t, testPruneOutboxKeepsAudit) }

func testPruneOutboxKeepsAudit(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	insertDossiers(t, db)
	horizon := testTime.Add(time.Hour)
	fresh := event("event-fresh", domain.EventOKRPrioritySet, domain.EntityObjective, "o-1")
	fresh.At = horizon
	// A later event stamped before the horizon, as after a clock correction, stays deliverable.
	skewed := event("event-skewed", domain.EventOKRPrioritySet, domain.EntityObjective, "o-1")
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.AppendEvent(ctx, fresh))
		return tx.AppendEvent(ctx, skewed)
	}))
	readAudit := func() []domain.AuditRow {
		return readValue(t, db, func(r Reader) ([]domain.AuditRow, error) { return r.Audit(ctx, AuditFilter{}) })
	}
	audit, events := readAudit(), readEvents(t, db)
	equal(t, len(events), 4)
	for range 2 {
		must(t, PruneOutbox(ctx, db, horizon))
		equal(t, readEvents(t, db), events[2:])
		equal(t, readAudit(), audit)
	}
}

func TestLatestWakeCursorUsesShardIndex(t *testing.T) {
	db := openTestLedger(t, ":memory:")
	rows, err := db.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+latestWakeCursorSQL, "KR:example")
	must(t, err)
	defer rows.Close()
	found := false
	for rows.Next() {
		var id, parent, unused int
		var detail string
		must(t, rows.Scan(&id, &parent, &unused, &detail))
		found = found || strings.Contains(detail, "SEARCH outbox USING COVERING INDEX outbox_wake_shard_cursor (wake_shard=?)")
	}
	must(t, rows.Err())
	if !found {
		t.Fatal("wake lookup did not seek to the shard in the covering index")
	}
}

func TestProtocolEventReplay(t *testing.T) { onBothStores(t, testProtocolEventReplay) }

func testProtocolEventReplay(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d := makeDossier("d1")
	insertDossiers(t, db, d)
	e := event("event-defect", domain.EventDefectReported, domain.EntityDossier, d.ID)
	e.DossierID = &d.ID
	e.Detail.RelatedIDs = []domain.ID{"follow-up"}
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.AppendEvent(ctx, e))
		return tx.AppendEvent(ctx, e)
	}))
	initial := readEvents(t, db)
	equal(t, len(initial), 4)
	equal(t, initial[3].Event, e)
	changed, moved := e, e
	changed.Detail.ReasonCode = "changed"
	moved.At = e.At.AddDate(0, 1, 0)
	for _, conflicting := range []domain.AuditRow{changed, moved} {
		err := db.Update(ctx, func(tx Tx) error {
			return tx.AppendEvent(ctx, conflicting)
		})
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("different event under the same id returned %v", err)
		}
	}
	equal(t, readEvents(t, db), initial)
	equal(t, readDossier(t, db, d.ID), d)
}

func TestMemoryAndEmptyLedger(t *testing.T) { onBothStores(t, testMemoryAndEmptyLedger) }

func testMemoryAndEmptyLedger(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()

	must(t, db.View(ctx, func(r Reader) error {
		if _, ok := r.(Tx); ok {
			t.Fatal("snapshot reader exposes writes")
		}
		missingCases := []struct {
			name string
			err  error
		}{
			{"objective", discard(r.Objective(ctx, "missing"))},
			{"key result", discard(r.KeyResult(ctx, "missing"))},
			{"dossier", discard(r.Dossier(ctx, "missing"))},
			{"run", discard(r.Run(ctx, "missing"))},
			{"artifact", discard(r.Artifact(ctx, "missing"))},
			{"verdict by key", discard(r.VerdictByKey(ctx, "missing", "missing"))},
			{"ask", discard(r.Ask(ctx, "missing"))},
			{"repository", discard(r.Repository(ctx, "missing"))},
			{"observation", discard(r.Observation(ctx, "missing"))},
			{"observation by key", discard(r.ObservationByKey(ctx, "missing", "missing"))},
			{"node", discard(r.Node(ctx, "missing"))},
			{"node by token hash", discard(r.NodeByTokenHash(ctx, testHash("f")))},
			{"node heartbeat", discard(r.NodeHeartbeat(ctx, "missing"))},
			{"pool", discard(r.Pool(ctx, "missing"))},
			{"side effect", discard(r.SideEffect(ctx, testHash("e")))},
			{"alert", discard(r.Alert(ctx, "missing"))},
			{"shard lock", discard(r.ShardLock(ctx, "KR:missing"))},
			{"budget policy", discard(r.BudgetPolicy(ctx, "team"))},
		}
		for _, tc := range missingCases {
			if !errors.Is(tc.err, ErrNotFound) {
				t.Errorf("%s: got %v, want ErrNotFound", tc.name, tc.err)
			}
		}

		dossiers, err := r.Dossiers(ctx)
		must(t, err)
		equal(t, dossiers, []domain.Dossier{})
		objectives, err := r.Objectives(ctx)
		must(t, err)
		equal(t, objectives, []domain.Objective{})
		krs, err := r.KeyResults(ctx)
		must(t, err)
		equal(t, krs, []domain.KeyResult{})
		nodes, err := r.Nodes(ctx)
		must(t, err)
		equal(t, nodes, []domain.Node{})
		hbs, err := r.NodeHeartbeats(ctx)
		must(t, err)
		equal(t, hbs, []domain.NodeHeartbeat{})
		pools, err := r.Pools(ctx, nil)
		must(t, err)
		equal(t, pools, []domain.PoolSnapshot{})
		claims, err := r.PathClaims(ctx, nil)
		must(t, err)
		equal(t, claims, []domain.PathClaim{})
		effects, err := r.SideEffects(ctx, SideEffectFilter{})
		must(t, err)
		equal(t, effects, []domain.SideEffect{})
		alerts, err := r.Alerts(ctx, nil)
		must(t, err)
		equal(t, alerts, []domain.Alert{})
		digests, err := r.Digests(ctx, "")
		must(t, err)
		equal(t, digests, []domain.Digest{})
		triggers, err := r.WakeTriggers(ctx, "", false)
		must(t, err)
		equal(t, triggers, []domain.WakeTrigger{})
		locks, err := r.ShardLocks(ctx)
		must(t, err)
		equal(t, locks, []domain.ShardLock{})
		policies, err := r.BudgetPolicies(ctx)
		must(t, err)
		equal(t, policies, []domain.BudgetPolicy{})
		return nil
	}))
	insertDossiers(t, db, makeDossier("d1"))
	equal(t, readDossier(t, db, "d1"), makeDossier("d1"))
}

func discard[T any](_ T, err error) error { return err }

func TestRetroSinceAndBaselineRoundTrip(t *testing.T) {
	onBothStores(t, testRetroSinceAndBaselineRoundTrip)
}

func testRetroSinceAndBaselineRoundTrip(t *testing.T, open func() *ledgerDB) {
	db := open()
	ctx := t.Context()
	cutoff := testTime.Add(-7 * 24 * time.Hour)
	hash := domain.Hash(strings.Repeat("a", 64))
	repo := domain.Repository{
		ID: "repo-retro", Root: "/tmp/retro", Rev: 1, Targets: []domain.PublicationTarget{},
		RefTips: []domain.GitTip{}, Bindings: []domain.RefBinding{},
		RegisteredAt: testTime, RetroSince: &cutoff,
	}
	art := domain.Artifact{
		SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(hash), Size: 49, RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
	obs := domain.Observation{
		ID: "obs-base", RepoID: repo.ID, Ref: "refs/heads/main",
		GitOID: strings.Repeat("b", 40), ArtifactSHA256: hash, ObservedAt: testTime, Baseline: true,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertRepository(ctx, repo, event("ev-repo", domain.EventRepoRegistered, domain.EntityRepository, repo.ID)))
		must(t, tx.InsertArtifact(ctx, art, event("ev-art", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))))
		return tx.InsertObservation(ctx, obs, event("ev-obs", domain.EventObservationRecorded, domain.EntityObservation, obs.ID))
	}))
	must(t, db.View(ctx, func(r Reader) error {
		gotRepo, err := r.Repository(ctx, repo.ID)
		must(t, err)
		equal(t, gotRepo, repo)
		gotObs, err := r.Observation(ctx, obs.ID)
		must(t, err)
		equal(t, gotObs, obs)
		return nil
	}))
}

// TestDeleteDossierReleasesRecordedClaim: a claim that an earlier version recorded does not keep
// a cancelled dossier from being pruned.
func TestDeleteDossierReleasesRecordedClaim(t *testing.T) {
	onBothStores(t, testDeleteDossierReleasesRecordedClaim)
}

func testDeleteDossierReleasesRecordedClaim(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d := makeDossier("d1")
	insertDossiers(t, db, d)
	hash := domain.Hash(strings.Repeat("a", 64))
	repo := domain.Repository{ID: "repo", Root: "/srv/alice/app", Rev: 1, RegisteredAt: testTime}
	art := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(hash), Size: 49, RetentionClass: "evidence", SecretScan: domain.ScanClean}
	obs := domain.Observation{ID: "obs", RepoID: repo.ID, GitOID: strings.Repeat("b", 40), ArtifactSHA256: hash, ObservedAt: testTime}
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertRepository(ctx, repo, event("ev-repo", domain.EventRepoRegistered, domain.EntityRepository, repo.ID)))
		must(t, tx.InsertArtifact(ctx, art, event("ev-art", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))))
		return tx.InsertObservation(ctx, obs, event("ev-obs", domain.EventObservationRecorded, domain.EntityObservation, obs.ID))
	}))
	_, err := db.db.ExecContext(ctx, `INSERT INTO unclaimed_work (id, observation_id, state, expires_at, claimed_dossier_id, resolved_at)
		VALUES ('item', 'obs', 'claimed', 1, 'd1', 1)`)
	must(t, err)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.DeleteDossier(ctx, d.ID, event("ev-prune", domain.EventOKRPruned, domain.EntityDossier, d.ID))
	}))
	var kept int
	must(t, db.db.QueryRowContext(ctx, "SELECT count(*) FROM unclaimed_work WHERE claimed_dossier_id IS NULL").Scan(&kept))
	equal(t, kept, 1)
}

func TestDesignFirstSurvivesLedgerRoundTrip(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		d := makeDossier("design-first")
		d.Intent.DesignFirst = true
		d.Intent.Acceptance = []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "check", Required: true, FailOnBase: true, BeforeLanding: true}}
		d.Intent.SHA256 = domain.SHA256Hex([]byte(`{"goal":"Deliver example","acceptance":[{"id":"probe","kind":"probe","spec":"check","required":true,"fail_on_base":true,"before_landing":true}],"design_first":true}`))
		plain := makeDossier("plain")
		plain.Intent.SHA256 = domain.SHA256Hex([]byte(`{"goal":"Deliver example","acceptance":[]}`))
		insertDossiers(t, db, d, plain)
		equal(t, readDossier(t, db, d.ID).Intent.Acceptance[0].BeforeLanding, true)
		equal(t, readDossier(t, db, d.ID).Intent.DesignFirst, true)

		// A row from before the migration has only its intent hash.
		_, err := db.db.ExecContext(t.Context(), "UPDATE dossiers SET intent_design_first = NULL")
		must(t, err)
		equal(t, readDossier(t, db, d.ID).Intent.DesignFirst, true)
		equal(t, readDossier(t, db, plain.ID).Intent.DesignFirst, false)

		d.Rev++
		d.Intent.Rev++
		d.Intent.IntentDraft = plain.Intent.IntentDraft
		d.Intent.SHA256 = plain.Intent.SHA256
		must(t, db.Update(t.Context(), func(tx Tx) error {
			return tx.UpdateDossier(t.Context(), d.Rev-1, d, dossierEvent("revised", domain.EventIntentRevised, d))
		}))
		equal(t, readDossier(t, db, d.ID).Intent.DesignFirst, false)
	})
}
