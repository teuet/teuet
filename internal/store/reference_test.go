package store

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestReferenceReads(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		ctx, db := t.Context(), open()
		d1, d2 := makeDossier("reference-item"), makeDossier("other-item")
		d1.Attempts = []domain.Attempt{{Approach: "Learned: pkg/Cache_Name.go stays small"}}
		d2.Attempts = []domain.Attempt{{Approach: "Learned: Reste à revoir"}}
		hash := domain.SHA256Hex([]byte("delivery"))
		artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1,
			CASRef: "cas:sha256:" + string(hash), Size: 41, RetentionClass: "delivery", SecretScan: domain.ScanRedacted}
		must(t, db.Update(ctx, func(tx Tx) error {
			return tx.InsertArtifact(ctx, artifact, event("delivery", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash)))
		}))
		d2.State, d2.ConfirmedAt, d2.ConfirmBasis = domain.DossierConfirmed, &testTime, ptr(domain.ConfirmHuman)
		d2.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: 1, DeliveredAt: testTime}
		insertDossiers(t, db, d1, d2)

		steer := func(id, dossier domain.ID, note string) domain.Steer {
			return domain.Steer{ID: id, DossierID: dossier, Author: testActor, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
				Payload: domain.SteerPayload{Note: &note, Decision: true}, Disposition: domain.SteerApplied, CreatedAt: testTime}
		}
		old, next := steer("old-steer", d1.ID, "Old decision"), steer("next-steer", d2.ID, "Current decision")
		next.Payload.Replaces = &old.ID
		empty := steer("blank-steer", d1.ID, "\t\u00a0")
		completed := func(id domain.ID, paths string) domain.AuditRow {
			ev := event(id, domain.EventRunCompleted, domain.EntityRun, "run")
			ev.DossierID = &d2.ID
			ev.Detail = domain.EventDetail{ArtifactHashes: []domain.Hash{hash}, Changes: []domain.FieldChange{{Field: "changed_paths", After: []byte(paths)}}}
			return ev
		}
		must(t, db.Update(ctx, func(tx Tx) error {
			for _, st := range []domain.Steer{old, next, empty} {
				if err := tx.InsertSteer(ctx, st, event(st.ID, domain.EventSteerApplied, domain.EntitySteer, st.ID)); err != nil {
					return err
				}
			}
			return tx.AppendEvent(ctx, completed("first-completion", "[\"pkg/old.go\"]"))
		}))
		must(t, db.Update(ctx, func(tx Tx) error {
			return tx.AppendEvent(ctx, completed("last-completion", "[\"pkg/Cache_Name.go\"]"))
		}))

		candidates := readValue(t, db, func(r Reader) ([]domain.Dossier, error) {
			return r.RecallDossiers(ctx, []string{"pkg/cachename.go"}, 0)
		})
		equal(t, len(candidates), 1)
		equal(t, candidates[0].ID, d1.ID)
		for file, count := range map[string]int{"pkg/old.go": 0, "pkg/cachename.go": 1} {
			rows := readValue(t, db, func(r Reader) ([]domain.AuditRow, error) {
				return r.RecallChanges(ctx, testTime.Add(-time.Minute), d1.ID, []string{file}, 0)
			})
			equal(t, len(rows), count)
		}
		items := []domain.ID{d1.ID}
		decisions := func(krs []domain.ID) []domain.Steer {
			return readValue(t, db, func(r Reader) ([]domain.Steer, error) {
				return r.ReferenceDecisions(ctx, items, nil, krs, 5)
			})
		}
		equal(t, len(decisions(nil)), 0)
		rows := decisions([]domain.ID{d1.KRID})
		equal(t, len(rows), 1)
		equal(t, rows[0].ID, next.ID)
		// Backfill uses the durable attempts and completion events as its sources.
		must(t, db.Update(ctx, func(tx Tx) error {
			sql := tx.(*ledgerTx).tx
			if _, err := sql.ExecContext(ctx, "DELETE FROM recall_terms"); err != nil {
				return err
			}
			return backfillRecallTerms(ctx, sql)
		}))
		assertRecall := func(term string, count int) {
			t.Helper()
			items := readValue(t, db, func(r Reader) ([]domain.Dossier, error) {
				return r.RecallDossiers(ctx, []string{term}, 0)
			})
			equal(t, len(items), count)
		}
		assertRecall("pkg/cachename.go", 1)
		changes := readValue(t, db, func(r Reader) ([]domain.AuditRow, error) {
			return r.RecallChanges(ctx, testTime.Add(-time.Minute), d1.ID, []string{"pkg/cachename.go"}, 0)
		})
		equal(t, len(changes), 1)
		d1.Rev++
		d1.Attempts = []domain.Attempt{{Approach: "Learned: pkg/renamed.go replaces the earlier path"}}
		must(t, db.Update(ctx, func(tx Tx) error {
			return tx.UpdateDossier(ctx, 1, d1, dossierEvent("updated-attempt", domain.EventDossierStateChanged, d1))
		}))
		assertRecall("pkg/cachename.go", 0)
		assertRecall("pkg/renamed.go", 1)

	})
}
