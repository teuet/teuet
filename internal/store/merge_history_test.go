package store

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestMergeHistoryUpgrade(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		ctx, db := t.Context(), open()
		d := makeDossier("item")
		publisher := makeDossier("publisher-item")
		insertDossiers(t, db, d, publisher)

		hash := domain.Hash(strings.Repeat("b", 64))
		artifact := domain.Artifact{
			SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash),
			Size: 1, RetentionClass: "evidence", SecretScan: domain.ScanClean,
		}
		leaseExpiry := testTime.Add(time.Hour)
		must(t, db.Update(ctx, func(tx Tx) error {
			if err := tx.InsertArtifact(ctx, artifact, event("artifact", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))); err != nil {
				return err
			}
			for _, id := range []domain.ID{"checked-delivery", "old-local", "old-batch", "publisher-verifier"} {
				item := d
				if id == "publisher-verifier" {
					item = publisher
				}
				run := domain.Run{
					ID: id, DossierID: &item.ID, Kind: domain.KindItem, IntentRev: d.Intent.Rev,
					Role: domain.RunVerifier, Runtime: "verifier", NodeID: "node",
					LeaseEpoch: 1, QueuedAt: testTime, LeasedAt: &testTime, LeaseExpiresAt: &leaseExpiry,
					RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
				}
				leased := event("lease-"+id, domain.EventRunLeased, domain.EntityRun, id)
				leased.DossierID = &item.ID
				if id == "old-batch" {
					leased.Detail.Changes = []domain.FieldChange{{Field: "held_merge_batch", After: json.RawMessage(`{"target":"refs/heads/main"}`)}}
				}
				if id == "old-local" || id == "publisher-verifier" {
					leased.Detail.Changes = []domain.FieldChange{{Field: "verifier_published_oid", After: json.RawMessage(`"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`)}}
				}
				if err := tx.InsertRun(ctx, run, leased); err != nil {
					return err
				}
				if id == "publisher-verifier" {
					effect := domain.SideEffect{
						DossierID: publisher.ID, RunID: id, LeaseEpoch: 1, IntentRev: 1, Action: domain.ActionMerge,
						Target: "example.invalid/review/main", State: domain.SideEffectCommitted,
						ResultRef: strings.Repeat("a", 40), RequestedAt: testTime, UpdatedAt: testTime,
					}
					effect.OpID = domain.SideEffectOpID(effect.DossierID, effect.IntentRev, effect.Action, effect.Target)
					if err := tx.InsertSideEffect(ctx, effect, event("published", domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(effect.OpID))); err != nil {
						return err
					}
					continue
				}
				check := domain.ID("suite")
				if id == "old-batch" {
					check = "another-check"
				}
				probe := domain.ProbeResult{
					ID: id + "-" + check, DossierID: d.ID, IntentRev: d.Intent.Rev, CheckID: check, RunID: id,
					DeliverySHA256: hash, EvidenceSHA256: hash, Result: domain.VerificationPass, RecordedAt: testTime,
				}
				probeEvent := event("event-"+probe.ID, domain.EventProbeRecorded, domain.EntityProbe, probe.ID)
				probeEvent.DossierID = &d.ID
				if err := tx.InsertProbeResult(ctx, probe, probeEvent); err != nil {
					return err
				}
			}
			batch := event("batch-checked", "merge.held_batch_checked", domain.EntityRun, "old-batch")
			batch.DossierID = &d.ID
			batch.Detail.Changes = []domain.FieldChange{{Field: "batch_published_commit", After: json.RawMessage(`"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`)}}
			if err := tx.AppendEvent(ctx, batch); err != nil {
				return err
			}
			ask := domain.Ask{
				ID: "question", Kind: domain.AskProductTradeoff, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: "merge_retry_limit:item:1", Question: "The merge has stopped. Acknowledge?",
				Options: []string{"acknowledge"}, OpenedAt: testTime, Deadline: leaseExpiry,
				TimeoutDefault: domain.TimeoutKeepWaiting, State: domain.AskOpen, Tier: domain.InboxP1,
			}
			if err := tx.InsertAsk(ctx, ask, event("opened-question", domain.EventAskOpened, domain.EntityAsk, ask.ID)); err != nil {
				return err
			}
			ask.ID, ask.RootCauseKey = "regression", "post_merge_regression:suite:delivery:old-local-suite"
			ask.Question, ask.Options = "Accept the failure after publication?", []string{"no_action"}
			return tx.InsertAsk(ctx, ask, event("opened-regression", domain.EventAskOpened, domain.EntityAsk, ask.ID))
		}))

		before := readEvents(t, db)
		execute(t, db, "DELETE FROM schema_migrations WHERE version = 202612271610")
		upgraded := open()
		after := readEvents(t, upgraded)
		again := readEvents(t, open())
		if !slices.EqualFunc(before, after, func(a, b domain.OutboxRow) bool {
			return a.Cursor == b.Cursor && a.Event.EventID == b.Event.EventID
		}) || !slices.EqualFunc(after, again, func(a, b domain.OutboxRow) bool {
			x, _ := json.Marshal(a)
			y, _ := json.Marshal(b)
			return string(x) == string(y)
		}) {
			t.Fatal("migration changed history identity or repeated on reopen")
		}

		probes := readValue(t, upgraded, func(r Reader) ([]domain.ProbeResult, error) {
			return r.ProbeResults(ctx, d.ID)
		})
		if len(probes) != 3 {
			t.Fatalf("probe count = %d, want 3", len(probes))
		}
		checks := map[domain.ID]domain.ID{}
		for _, p := range probes {
			checks[p.ID] = p.CheckID
		}
		if checks["checked-delivery-suite"] != "suite" || checks["old-local-suite"] != "Check after publication: suite" ||
			checks["old-batch-another-check"] != "another-check" {
			t.Fatalf("migrated checks = %v", checks)
		}
		for _, row := range after {
			switch row.Event.EventID {
			case "batch-checked":
				if row.Event.Kind != domain.EventDossierTouched || len(row.Event.Detail.Changes) != 1 ||
					row.Event.Detail.Changes[0].Field != "detail" ||
					!strings.Contains(string(row.Event.Detail.Changes[0].After), strings.Repeat("a", 40)) {
					t.Fatalf("migrated batch event = %+v", row.Event)
				}
			case "lease-old-local":
				if row.Event.Kind != domain.EventRunLeased || len(row.Event.Detail.Changes) != 1 ||
					row.Event.Detail.Changes[0].Field != "detail" {
					t.Fatal("local published marker was not archived")
				}
			case "lease-publisher-verifier":
				if row.Event.Kind != domain.EventRunLeased || len(row.Event.Detail.Changes) != 1 ||
					row.Event.Detail.Changes[0].Field != "verifier_published_oid" {
					t.Fatal("publisher verification lost its active lease evidence")
				}
			case "event-old-local-suite":
				if row.Event.Kind != domain.EventDossierTouched {
					t.Fatalf("archived probe event kind = %s", row.Event.Kind)
				}
			}
		}
		asks := readValue(t, upgraded, func(r Reader) ([]domain.Ask, error) { return r.Asks(ctx, &d.ID) })
		if len(asks) != 2 {
			t.Fatalf("migrated question count = %d, want 2", len(asks))
		}
		for _, ask := range asks {
			switch ask.ID {
			case "question":
				if ask.State != domain.AskOpen || ask.RootCauseKey != "merge_retry_limit:item:1" ||
					!slices.Equal(ask.Options, []string{"acknowledge"}) {
					t.Fatalf("active merge stop question changed: %+v", ask)
				}
			case "regression":
				if ask.State != domain.AskOpen || ask.RootCauseKey != "Check after publication: suite:delivery:old-local-suite" ||
					ask.Question != "Accept the failure after publication?" || !slices.Equal(ask.Options, []string{"no_action"}) {
					t.Fatalf("migrated regression question = %+v", ask)
				}
			default:
				t.Fatalf("unexpected question %s", ask.ID)
			}
		}
		runs := readValue(t, upgraded, func(r Reader) ([]domain.Run, error) { return r.Runs(ctx, &d.ID) })
		for _, run := range runs {
			want := leaseExpiry
			if run.ID == "old-local" || run.ID == "old-batch" {
				want = testTime
			}
			if run.LeaseExpiresAt == nil || !run.LeaseExpiresAt.Equal(want) || run.LeaseEpoch != 1 {
				t.Fatalf("unexpected lease for %s", run.ID)
			}
		}
		if _, err := upgraded.db.ExecContext(ctx, "UPDATE audit_events SET kind = 'other' WHERE event_id = 'batch-checked'"); err == nil {
			t.Fatal("audit events lost the append-only guard")
		}
	})
}
