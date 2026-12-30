package store

import (
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// recallTermMatch uses the same index range for candidate lookup and document frequency.
func recallTermMatch(postgres, paths bool) string {
	word := "word"
	if postgres {
		word = `(word COLLATE "C")`
	}
	match := "term >= " + word + " AND term < " + word + " || '\U0010ffff'"
	if paths {
		match = "term = " + word
	}
	return "bucket = substr(" + word + ", 1, 1) AND " + match
}

const recallWords = "(SELECT trim(value, '\"') AS word FROM json_each(?, '$')) AS words"

func recallContextQuery(postgres, bounded bool) string {
	limit := ""
	if bounded {
		limit = " LIMIT ?"
	}
	return "SELECT word, (SELECT count(*) FROM (SELECT DISTINCT dossier_id FROM recall_terms WHERE kind = 'attempt' AND " +
		recallTermMatch(postgres, false) + limit + ") AS matching_items), '' FROM " + recallWords +
		" UNION ALL SELECT '', (SELECT count(*) FROM (SELECT id FROM dossiers" + limit + ") AS items), COALESCE(" +
		"(SELECT content FROM l3_journals WHERE member_id = ? ORDER BY version DESC LIMIT 1), '')"
}

// RecallContext reads document frequencies and the known page together for one recall.
func (r *ledgerReader) RecallContext(ctx context.Context, terms []string, cap int) (int, map[string]int, string, error) {
	prefixes := recallPrefixes(terms)
	args := []any{jsonArray(prefixes), domain.KnownMemberID}
	if cap > 0 {
		args = []any{cap, jsonArray(prefixes), cap, domain.KnownMemberID}
	}
	rows, err := r.tx.QueryContext(ctx, recallContextQuery(r.tx.postgres, cap > 0), args...)
	if err != nil {
		return 0, nil, "", err
	}
	defer rows.Close()
	counts := make(map[string]int, len(terms))
	var total int
	var known string
	for rows.Next() {
		var word, content string
		var count int
		if err := rows.Scan(&word, &count, &content); err != nil {
			return 0, nil, "", err
		}
		if word == "" {
			total, known = count, content
		} else {
			counts[word] = count
		}
	}
	for i, word := range terms {
		counts[word] = counts[prefixes[i]]
	}
	return total, counts, known, rows.Err()
}

// recallCandidates drives the search from lookup terms on both engines. Postgres's
// lateral subquery keeps each prefix probe an index range rather than a corpus join.
func recallCandidates(postgres, paths, bounded bool) string {
	kind := "'attempt'"
	if paths {
		kind = "'path'"
	}
	match := recallTermMatch(postgres, paths)
	probe := "SELECT dossier_id FROM recall_terms WHERE kind = " + kind + " AND " + match + " ORDER BY term, dossier_id"
	if bounded {
		// Limit each index probe before deduplicating hits or looking up dossiers.
		probe += " LIMIT ?"
	} else {
		probe += " OFFSET 0"
	}
	if postgres {
		return "SELECT hit.dossier_id FROM " + recallWords + " CROSS JOIN LATERAL (" + probe + ") AS hit"
	}
	if bounded {
		return "SELECT hit.value AS dossier_id FROM " + recallWords +
			" CROSS JOIN json_each((SELECT json_group_array(dossier_id) FROM (" + probe + ") AS probe), '$') AS hit"
	}
	return "SELECT dossier_id FROM " + recallWords + " CROSS JOIN recall_terms WHERE kind = " + kind + " AND " + match
}

// Keep the candidate set on the outer side of dossier lookups, including when
// an empty candidate set makes a scan of another small table look cheap.
func recallSources(postgres, paths, bounded bool) string {
	source := " FROM (SELECT DISTINCT dossier_id FROM (" + recallCandidates(postgres, paths, bounded) + ") AS hits"
	if bounded {
		source += " ORDER BY dossier_id LIMIT ?"
	}
	source += ") AS candidates"
	if postgres {
		return source + " CROSS JOIN LATERAL (SELECT * FROM dossiers WHERE id = candidates.dossier_id OFFSET 0) AS dossiers"
	}
	return source + " CROSS JOIN dossiers"
}

// RecallSource projects the worker's closing text and its run IDs in round order.
// An exact remaining count must account for duplicates and superseded rounds.
type RecallSource struct {
	ID        domain.ID
	CreatedAt time.Time
	Attempts  []domain.Attempt
}

func recallSourcesQuery(postgres bool) string {
	attempts := "json_each(dossiers.attempts_json, '$') AS attempt"
	order := "attempt.key"
	if postgres {
		attempts = "json_each(dossiers.attempts_json, '$') WITH ORDINALITY AS attempt"
		order = "attempt.ordinality"
	}
	return "SELECT dossiers.id, created_at, json_extract(attempt.value, '$.approach'), json_extract(attempt.value, '$.run_ids')" +
		recallSources(postgres, false, false) + " CROSS JOIN " + attempts +
		" WHERE dossiers.id = candidates.dossier_id AND json_extract(attempt.value, '$.failure_class') IS NULL" +
		" AND json_extract(attempt.value, '$.approach') NOT IN ('', ?) ORDER BY dossiers.id, " + order
}

func (r *ledgerReader) RecallSources(ctx context.Context, terms []string) ([]RecallSource, error) {
	rows, err := r.tx.QueryContext(ctx, recallSourcesQuery(r.tx.postgres), jsonArray(recallPrefixes(terms)), domain.AttemptApproachNotReported)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []RecallSource
	for rows.Next() {
		var id domain.ID
		var created time.Time
		var a domain.Attempt
		if err := rows.Scan(&id, timestampColumn{&created}, &a.Approach, jsonColumn{value: &a.RunIDs, nullable: true}); err != nil {
			return nil, err
		}
		if len(sources) == 0 || sources[len(sources)-1].ID != id {
			sources = append(sources, RecallSource{ID: id, CreatedAt: created})
		}
		source := &sources[len(sources)-1]
		source.Attempts = append(source.Attempts, a)
	}
	return sources, rows.Err()
}

// RecallHistoryFilter selects events that can change a conclusion or its rank.
func RecallHistoryFilter(ids []domain.ID) AuditFilter {
	return AuditFilter{DossierIDs: ids, Kinds: []domain.EventKind{
		domain.EventRunQueued, domain.EventRunFailover, domain.EventRunCompleted,
		domain.EventDossierReopened, domain.EventDossierStateChanged, domain.EventBlindSampleReviewed,
	}}
}

// Only replay markers and the reason for a change of judgment affect recall.
// Read those fields in ledger order, leaving receipts and patches in the ledger.
func (r *ledgerReader) RecallHistory(ctx context.Context, ids []domain.ID) ([]domain.AuditRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	filter := RecallHistoryFilter(ids)
	const fields = `dossier_id, kind, entity_id, at, COALESCE(json_extract(detail_json, '$.reason_code'), ''),
		(SELECT change.value FROM json_each(detail_json, '$.changes') AS change
		 WHERE json_extract(change.value, '$.field') = CASE kind
			WHEN 'run.completed' THEN 'patch_identity'
			WHEN 'run.queued' THEN 'lowest_effort'
			WHEN 'run.failover' THEN 'lowest_effort' END LIMIT 1)`
	query, args := auditSelection(filter, r.tx.postgres, fields, "")
	return readList(ctx, r.tx, func(row scanner) (domain.AuditRow, error) {
		var event domain.AuditRow
		var change *domain.FieldChange
		err := row.Scan(&event.DossierID, &event.Kind, &event.EntityID, timestampColumn{&event.At}, &event.Detail.ReasonCode,
			jsonColumn{value: &change, nullable: true})
		if change != nil {
			event.Detail.Changes = []domain.FieldChange{*change}
		}
		return event, err
	}, query, args...)
}

func (r *ledgerReader) RecallLabel(ctx context.Context, id domain.ID) (domain.DossierState, string, error) {
	var state domain.DossierState
	var title string
	err := r.tx.QueryRowContext(ctx, "SELECT state, intent_title FROM dossiers WHERE id = ?", id).Scan(&state, &title)
	return state, title, err
}

func recallArgs(terms []string, limit int) []any {
	args := []any{jsonColumn{value: recallPrefixes(terms)}}
	if limit > 0 {
		args = append(args, limit, limit)
	}
	return args
}

func recallPrefixes(terms []string) []string {
	terms = slices.Clone(terms)
	for i, term := range terms {
		terms[i] = recallPrefix(term)
	}
	return terms
}

func recallChangesQuery(postgres, bounded bool) string {
	match := ` FROM audit_events AS event
		WHERE event.dossier_id = dossiers.id AND event.kind = 'run.completed'
		AND EXISTS (SELECT 1 FROM json_each(event.detail_json, '$.artifact_hashes') AS hash
			WHERE trim(hash.value, '"') = dossiers.delivery_sha256)
		ORDER BY event.rowid DESC LIMIT 1`
	query := "SELECT " + qualifyFields("audit_events", auditColumns) + recallSources(postgres, true, bounded)
	if postgres {
		query += " CROSS JOIN LATERAL (SELECT " + qualifyFields("event", auditColumns) + ", event.rowid" + match + ") AS audit_events"
	} else {
		query += " CROSS JOIN audit_events ON audit_events.rowid = (SELECT event.rowid" + match + ")"
	}
	return query + " WHERE dossiers.id = candidates.dossier_id AND dossiers.confirmed_at > ? AND dossiers.id <> ? ORDER BY audit_events.rowid"
}

// RecallChanges selects the last completion of each current delivery that might name the files.
func (r *ledgerReader) RecallChanges(ctx context.Context, after time.Time, except domain.ID, files []string, limit int) ([]domain.AuditRow, error) {
	args := append(recallArgs(files, limit), after.UnixMicro(), except)
	rows, err := readList(ctx, r.tx, scanAudit, recallChangesQuery(r.tx.postgres, limit > 0), args...)
	return slices.DeleteFunc(rows, func(event domain.AuditRow) bool { return !domain.RecallTouches(event, files) }), err
}

const decisionSteer = "scope = 'info' AND CAST(json_extract(payload_json, '$.decision') AS TEXT) IN ('1', 'true')"

func (r *ledgerReader) ReferenceDecisions(ctx context.Context, items, upstream, krs []domain.ID, limit int) ([]domain.Steer, error) {
	in := func(column string, ids []domain.ID) string {
		if len(ids) == 0 {
			return "FALSE"
		}
		return column + " IN (" + placeholders(len(ids)) + ")"
	}
	direct := in("dossiers.id", items)
	parent := in("dossiers.id", upstream)
	group := in("dossiers.kr_id", krs)
	const whitespace = "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
	var args []any
	appendIDs := func(groups ...[]domain.ID) {
		for _, ids := range groups {
			for _, id := range ids {
				args = append(args, id)
			}
		}
	}
	appendIDs(items, upstream, krs)
	args = append(args, whitespace)
	appendIDs(items, upstream)
	args = append(args, limit)
	query := "SELECT " + qualifyFields("steers", steerColumns) + " FROM dossiers JOIN steers ON steers.dossier_id = dossiers.id" +
		" WHERE (" + direct + " OR " + parent + " OR " + group + ") AND " + decisionSteer +
		" AND trim(json_extract(steers.payload_json, '$.note'), ?) <> ''" +
		" AND NOT EXISTS (SELECT 1 FROM steers AS replacement WHERE " + decisionSteer +
		" AND json_extract(replacement.payload_json, '$.replaces') = steers.id)" +
		" ORDER BY CASE WHEN " + direct + " THEN 1 WHEN " + parent + " THEN 2 ELSE 3 END, steers.created_at DESC, steers.id DESC LIMIT ?"
	return readList(ctx, r.tx, scanSteer, query, args...)
}
