package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestRecallSearchUsesIndex(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db, ctx := open(), t.Context()
		d := makeDossier("a-matching-item")
		d.Attempts = []domain.Attempt{
			{Approach: "Decision: preserve the label", RunIDs: []domain.ID{"earlier"}},
			{Approach: domain.AttemptApproachNotReported},
			{Approach: "Learned: pkg/selected.go preserves the café label. Shared. See pkg/selected.go.bak.", RunIDs: []domain.ID{"matching-run"}},
		}
		hash := domain.SHA256Hex([]byte("delivery"))
		d.State, d.ConfirmedAt, d.ConfirmBasis = domain.DossierConfirmed, &testTime, ptr(domain.ConfirmHuman)
		d.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: 1, DeliveredAt: testTime}
		artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1,
			CASRef: "cas:sha256:" + string(hash), Size: 41, RetentionClass: "delivery", SecretScan: domain.ScanRedacted}
		must(t, db.Update(ctx, func(tx Tx) error {
			return tx.InsertArtifact(ctx, artifact, event("delivery", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash)))
		}))
		insertDossiers(t, db, d)
		completed := event("matching-completion", domain.EventRunCompleted, domain.EntityRun, "matching-run")
		completed.DossierID = &d.ID
		completed.Detail = domain.EventDetail{ArtifactHashes: []domain.Hash{hash}, Changes: []domain.FieldChange{
			{Field: domain.ChangedPathsField, After: []byte(`["pkg/selected.go","shared.go"]`)},
			{Field: "patch_identity", Before: []byte("null"), After: []byte(`"patch"`)},
		}}
		must(t, db.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, completed) }))
		unrelated := completed.Detail
		unrelated.Changes = []domain.FieldChange{{Field: domain.ChangedPathsField, After: []byte(`["unrelated.go","shared.go"]`)}}

		// Seed the same other item at both history sizes. Its attempt and path
		// postings stand in for unrelated finished work in the same ledger.
		attempts := []domain.Attempt{{Approach: "pkg/unrelated.go shared"}}
		postings := attemptTerms(attempts)
		var previous int
		for _, finished := range []int{100, 10_000} {
			t.Run(fmt.Sprint(finished), func(t *testing.T) {
				must(t, db.Update(ctx, func(tx Tx) error {
					sql := tx.(*ledgerTx).tx
					const series = "WITH RECURSIVE series(n) AS (SELECT CAST(? AS INTEGER) UNION ALL SELECT n+1 FROM series WHERE n < ?) "
					_, err := sql.ExecContext(ctx, series+"INSERT INTO dossiers ("+dossierColumns+") SELECT "+
						strings.Replace(dossierColumns, "id, ", "'finished-' || n, ", 1)+
						" FROM dossiers CROSS JOIN series WHERE id = ?", previous+1, finished, d.ID)
					if err != nil {
						return err
					}
					_, err = sql.ExecContext(ctx, "UPDATE dossiers SET attempts_json = ? WHERE id LIKE 'finished-%'",
						jsonArray(attempts))
					if err != nil {
						return err
					}
					_, err = sql.ExecContext(ctx, series+"INSERT INTO recall_terms(kind, bucket, term, dossier_id) "+
						"SELECT 'attempt', substr(trim(token.value, '\"'), 1, 1), trim(token.value, '\"'), 'finished-' || n "+
						"FROM series CROSS JOIN json_each(?, '$') AS token UNION ALL "+
						"SELECT 'path', 'u', 'unrelated.go', 'finished-' || n FROM series UNION ALL "+
						"SELECT 'path', 's', 'shared.go', 'finished-' || n FROM series WHERE TRUE ON CONFLICT DO NOTHING",
						previous+1, finished, jsonArray(postings))
					if err != nil {
						return err
					}
					_, err = sql.ExecContext(ctx, series+"INSERT INTO audit_events ("+auditColumns+") "+
						"SELECT 'finished-event-' || n, 'run.completed', 'run', 'finished-run-' || n, 'finished-' || n, "+
						"NULL, ?, 'human', ?, ? FROM series", previous+1, finished, testActor.ID, testTime.UnixMicro(), jsonColumn{value: unrelated})
					return err
				}))
				previous = finished
				for _, table := range []string{"dossiers", "audit_events", "recall_terms"} {
					execute(t, db, "ANALYZE "+table)
				}
				must(t, db.View(ctx, func(reader Reader) error {
					tx := reader.(*ledgerReader).tx
					terms := jsonArray([]string{"pkg/selected.go"})
					dossiers, err := reader.RecallSources(ctx, []string{"pkg/selected.go"})
					must(t, err)
					equal(t, len(dossiers), 1)
					equal(t, dossiers[0].ID, d.ID)
					for _, prefix := range []string{"pkg/sel", "caf"} {
						dossiers, err := reader.RecallSources(ctx, []string{prefix})
						must(t, err)
						if len(dossiers) != 1 || dossiers[0].ID != d.ID {
							t.Errorf("prefix %q returned %d dossiers, want only %s", prefix, len(dossiers), d.ID)
						}
					}
					changes, err := reader.RecallChanges(ctx, testTime.Add(-time.Minute), "another-item", []string{"pkg/selected.go"}, 0)
					must(t, err)
					equal(t, len(changes), 1)
					equal(t, changes[0].EventID, completed.EventID)
					const limit = 12
					corpus, counts, known, err := reader.RecallContext(ctx, []string{"shared", "pkg/sel", "absent"}, limit+1)
					must(t, err)
					equal(t, corpus, limit+1)
					equal(t, counts["shared"], limit+1)
					equal(t, counts["pkg/sel"], 1)
					equal(t, counts["absent"], 0)
					equal(t, known, "")
					fullCorpus, fullCounts, _, err := reader.RecallContext(ctx, []string{"shared", "pkg/sel"}, 0)
					must(t, err)
					equal(t, fullCorpus, finished+1)
					equal(t, fullCounts["shared"], finished+1)
					equal(t, fullCounts["pkg/sel"], 1)
					sharedFile := recallArgs([]string{"shared.go"}, limit)
					history, err := reader.RecallHistory(ctx, []domain.ID{d.ID})
					must(t, err)
					equal(t, len(history), 1)
					equal(t, history[0].EntityID, completed.EntityID)
					equal(t, history[0].Detail.Changes, completed.Detail.Changes[1:])
					equal(t, len(history[0].Detail.ArtifactHashes), 0)
					equal(t, len(dossiers[0].Attempts), 2)
					equal(t, dossiers[0].Attempts[0].RunIDs, d.Attempts[0].RunIDs)
					equal(t, dossiers[0].Attempts[1].Approach, d.Attempts[2].Approach)
					equal(t, dossiers[0].Attempts[1].RunIDs, d.Attempts[2].RunIDs)
					state, title, err := reader.RecallLabel(ctx, d.ID)
					must(t, err)
					equal(t, state, d.State)
					equal(t, title, d.Intent.Title)
					boundedChanges, err := reader.RecallChanges(ctx, testTime.Add(-time.Minute), "another-item", []string{"shared.go"}, limit)
					must(t, err)
					equal(t, len(boundedChanges), limit)
					for _, query := range []struct {
						sql  string
						args []any
					}{
						{recallSourcesQuery(db.postgres), []any{terms, domain.AttemptApproachNotReported}},
						{recallChangesQuery(db.postgres, false), []any{terms, testTime.Add(-time.Minute).UnixMicro(), "another-item"}},
						{recallSourcesQuery(db.postgres), []any{jsonArray([]string{"shared"}), domain.AttemptApproachNotReported}},
						{recallChangesQuery(db.postgres, true), append(sharedFile, testTime.Add(-time.Minute).UnixMicro(), "another-item")},
					} {
						plan := recallPlan(t, tx, query.sql, query.args...)
						if strings.Contains(plan, "SCAN dossiers") || strings.Contains(plan, "Seq Scan on dossiers") ||
							strings.Contains(plan, "SCAN recall_terms") || strings.Contains(plan, "Seq Scan on recall_terms") ||
							strings.Contains(plan, "Seq Scan on audit_events") {
							t.Fatalf("recall scanned ledger history:\n%s", plan)
						}
						searched := false
						for line := range strings.SplitSeq(plan, "\n") {
							if db.postgres {
								searched = searched || strings.Contains(line, "Index Cond:") && strings.Contains(line, "kind") && strings.Contains(line, "term ")
							} else {
								searched = searched || strings.Contains(line, "SEARCH recall_terms") && strings.Contains(line, "term")
							}
						}
						if !searched {
							t.Fatalf("recall did not search the term index:\n%s", plan)
						}
					}
					return nil
				}))
			})
		}
	})
}

func recallPlan(t *testing.T, tx ledgerSQL, query string, args ...any) string {
	t.Helper()
	explain := "EXPLAIN QUERY PLAN "
	if tx.postgres {
		explain = "EXPLAIN (ANALYZE, COSTS OFF) "
	}
	rows, err := tx.QueryContext(t.Context(), explain+query, args...)
	must(t, err)
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var detail string
		if tx.postgres {
			must(t, rows.Scan(&detail))
		} else {
			var id, parent, unused int
			must(t, rows.Scan(&id, &parent, &unused, &detail))
		}
		fmt.Fprintln(&plan, detail)
	}
	must(t, rows.Err())
	return plan.String()
}
