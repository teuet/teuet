package store

import (
	"context"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// A suffix makes an infix lookup an indexed prefix range. Capping suffixes keeps
// long tokens from making index storage quadratic. Dispatch checks full tokens.
const recallPrefixRunes = 32

func recallPrefix(term string) string {
	remaining := recallPrefixRunes
	for index := range term {
		if remaining == 0 {
			return term[:index]
		}
		remaining--
	}
	return term
}

func attemptTerms(attempts []domain.Attempt) []string {
	var terms []string
	for _, attempt := range attempts {
		if attempt.FailureClass != nil || attempt.Approach == domain.AttemptApproachNotReported {
			continue
		}
		for _, token := range domain.RecallTokens(attempt.Approach) {
			for start := range token {
				terms = append(terms, recallPrefix(token[start:]))
			}
		}
	}
	return terms
}

func addRecallTerms(ctx context.Context, tx ledgerSQL, kind string, id domain.ID, terms []string) error {
	if len(terms) == 0 {
		return nil
	}
	slices.Sort(terms)
	_, err := tx.ExecContext(ctx, "INSERT INTO recall_terms(kind, bucket, term, dossier_id) "+
		"SELECT ?, substr(trim(token.value, '\"'), 1, 1), trim(token.value, '\"'), dossiers.id FROM dossiers CROSS JOIN json_each(?, '$') AS token "+
		"WHERE dossiers.id = ? ON CONFLICT DO NOTHING", kind, jsonColumn{value: slices.Compact(terms)}, id)
	return err
}

func addRecallChanges(ctx context.Context, tx ledgerSQL, event domain.AuditRow) error {
	if event.Kind != domain.EventRunCompleted || event.DossierID == nil || len(event.Detail.ArtifactHashes) == 0 {
		return nil
	}
	var terms []string
	for _, path := range domain.RecallPaths(event) {
		for {
			terms = append(terms, recallPrefix(path))
			_, suffix, ok := strings.Cut(path, "/")
			if !ok {
				break
			}
			path = suffix
		}
	}
	return addRecallTerms(ctx, tx, "path", *event.DossierID, terms)
}

func backfillRecallTerms(ctx context.Context, tx ledgerSQL) error {
	type attemptSource struct {
		id       domain.ID
		attempts []domain.Attempt
	}
	var after domain.ID
	for {
		rows, err := readList(ctx, tx, func(row scanner) (attemptSource, error) {
			var source attemptSource
			err := row.Scan(&source.id, jsonColumn{value: &source.attempts})
			return source, err
		}, "SELECT id, attempts_json FROM dossiers WHERE id > ? AND attempts_json <> '[]' ORDER BY id LIMIT 128", after)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, source := range rows {
			if err := addRecallTerms(ctx, tx, "attempt", source.id, attemptTerms(source.attempts)); err != nil {
				return err
			}
			after = source.id
		}
	}
	type completion struct {
		cursor int64
		event  domain.AuditRow
	}
	var cursor int64
	for {
		rows, err := readList(ctx, tx, func(row scanner) (completion, error) {
			var source completion
			source.event.Kind = domain.EventRunCompleted
			err := row.Scan(&source.cursor, &source.event.DossierID, jsonColumn{value: &source.event.Detail})
			return source, err
		}, "SELECT rowid, dossier_id, detail_json FROM audit_events WHERE rowid > ? AND kind = 'run.completed' ORDER BY rowid LIMIT 128", cursor)
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, source := range rows {
			if err := addRecallChanges(ctx, tx, source.event); err != nil {
				return err
			}
			cursor = source.cursor
		}
	}
}
