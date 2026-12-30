package kernel

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (tx *testTx) Token(_ context.Context, id domain.ID) (domain.PrincipalToken, error) {
	return get(tx.tokens, id)
}

func (tx *testTx) TokenByHash(_ context.Context, hash domain.Hash) (domain.PrincipalToken, error) {
	for _, token := range tx.tokens {
		if token.TokenHash == hash {
			return token, nil
		}
	}
	return domain.PrincipalToken{}, store.ErrNotFound
}

func (tx *testTx) Tokens(_ context.Context, owner *domain.ID) ([]domain.PrincipalToken, error) {
	return slices.DeleteFunc(ordered(tx.tokens), func(t domain.PrincipalToken) bool {
		return owner != nil && t.Owner != *owner
	}), nil
}

func (tx *testTx) InsertToken(ctx context.Context, token domain.PrincipalToken, event domain.AuditRow) error {
	if _, err := tx.TokenByHash(ctx, token.TokenHash); err == nil {
		return store.ErrConflict
	}
	put(&tx.tokens, token.ID, token)
	return tx.AppendEvent(ctx, event)
}

func (tx *testTx) RevokeToken(ctx context.Context, id domain.ID, at time.Time, event domain.AuditRow) error {
	token, err := tx.Token(ctx, id)
	if err != nil {
		return err
	}
	token.RevokedAt = &at
	tx.tokens[id] = token
	return tx.AppendEvent(ctx, event)
}

func (tx *testTx) TeamMember(_ context.Context, id domain.ID) (domain.TeamMember, error) {
	return get(tx.members, id)
}

func (tx *testTx) TeamMembers(context.Context) ([]domain.TeamMember, error) {
	return ordered(tx.members), nil
}

func (tx *testTx) UpsertTeamMember(ctx context.Context, member domain.TeamMember, event domain.AuditRow) error {
	put(&tx.members, member.ID, member)
	return tx.AppendEvent(ctx, event)
}

func (tx *testTx) Grant(_ context.Context, id domain.ID) (domain.AuthorizationGrant, error) {
	tx.grantCalls++
	return get(tx.grants, id)
}

func (tx *testTx) Grants(_ context.Context, grantee *domain.ID) ([]domain.AuthorizationGrant, error) {
	tx.grantsCalls++
	return slices.DeleteFunc(ordered(tx.grants), func(g domain.AuthorizationGrant) bool {
		return grantee != nil && g.GranteeID != *grantee
	}), nil
}

func (tx *testTx) InsertGrant(ctx context.Context, grant domain.AuthorizationGrant, event domain.AuditRow) error {
	put(&tx.grants, grant.ID, grant)
	return tx.AppendEvent(ctx, event)
}

func (tx *testTx) RevokeGrant(ctx context.Context, id domain.ID, at time.Time, event domain.AuditRow) error {
	grant, err := tx.Grant(ctx, id)
	if err != nil {
		return err
	}
	grant.RevokedAt = &at
	tx.grants[id] = grant
	return tx.AppendEvent(ctx, event)
}

func (tx *testTx) VerdictsOf(_ context.Context, ids []domain.ID) ([]domain.Verdict, error) {
	tx.teamScanCalls++
	tx.allVerdictsCalls++
	return ofItems(tx.verdicts, ids, func(v domain.Verdict) domain.ID { return v.DossierID })
}

func (tx *testTx) Verdict(_ context.Context, id domain.ID) (domain.Verdict, error) {
	for _, v := range tx.verdicts {
		if v.ID == id {
			return v, nil
		}
	}
	return domain.Verdict{}, store.ErrNotFound
}

func (tx *testTx) DenyVerdict(ctx context.Context, id domain.ID, at time.Time, event domain.AuditRow) error {
	for i, v := range tx.verdicts {
		if v.ID == id && v.DeniedAt == nil {
			tx.verdicts[i].DeniedAt = &at
			return tx.AppendEvent(ctx, event)
		}
	}
	return store.ErrConflict
}

func (tx *testTx) MarkVerdictSpotChecked(ctx context.Context, id domain.ID, event domain.AuditRow) error {
	for i, v := range tx.verdicts {
		if v.ID == id && !v.SpotChecked && v.DeniedAt == nil {
			tx.verdicts[i].SpotChecked = true
			return tx.AppendEvent(ctx, event)
		}
	}
	return store.ErrConflict
}

func (tx *testTx) AllSteers(context.Context) ([]domain.Steer, error) {
	tx.teamScanCalls++
	tx.allSteersCalls++
	return slices.Clone(tx.steers), nil
}

func (tx *testTx) Steers(_ context.Context, dossier domain.ID) ([]domain.Steer, error) {
	return slices.DeleteFunc(slices.Clone(tx.steers), func(s domain.Steer) bool { return s.DossierID != dossier }), nil
}

func (tx *testTx) SteersIn(ctx context.Context, id domain.ID, w domain.TimeRange) ([]domain.Steer, error) {
	rows, err := tx.Steers(ctx, id)
	return slices.DeleteFunc(rows, func(row domain.Steer) bool {
		return (!w.From.IsZero() && row.CreatedAt.Before(w.From)) || (!w.To.IsZero() && !row.CreatedAt.Before(w.To))
	}), err
}

func (tx *testTx) LatestWakeCursor(ctx context.Context, shard string) (int64, error) {
	for i, event := range slices.Backward(tx.events) {
		if event.Kind == domain.EventL2Woken {
			if run, err := tx.Run(ctx, event.EntityID); err == nil && run.ShardKey == shard {
				return int64(i + 1), nil
			}
		}
	}
	return 0, nil
}

func (tx *testTx) LatestOutboxCursor(context.Context) (int64, error) {
	return int64(len(tx.events)), nil
}

func sortedTeamSteers(rows []domain.Steer) []domain.Steer {
	out := slices.Clone(rows)
	slices.SortFunc(out, func(a, b domain.Steer) int { return recentFirst(a.CreatedAt, a.ID, b.CreatedAt, b.ID) })
	return out
}

func pageSlice[T any](rows []T, limit, offset int) []T {
	if offset >= len(rows) {
		return []T{}
	}
	end := min(offset+limit, len(rows))
	return slices.Clone(rows[offset:end])
}

func (tx *testTx) RecentSteers(_ context.Context, dossierID *domain.ID, limit, offset int) ([]domain.Steer, error) {
	rows := slices.DeleteFunc(sortedTeamSteers(tx.steers), func(s domain.Steer) bool {
		return dossierID != nil && s.DossierID != *dossierID
	})
	return pageSlice(rows, limit, offset), nil
}

func (tx *testTx) CountSteers(_ context.Context, dossierID *domain.ID) (int, error) {
	n := 0
	for _, s := range tx.steers {
		if dossierID == nil || s.DossierID == *dossierID {
			n++
		}
	}
	return n, nil
}

func (tx *testTx) RecentRelayedVerdicts(_ context.Context, dossierID *domain.ID, limit, offset int) ([]domain.Verdict, error) {
	rows := slices.Clone(tx.verdicts)
	slices.SortFunc(rows, func(a, b domain.Verdict) int { return recentFirst(a.CreatedAt, a.ID, b.CreatedAt, b.ID) })
	rows = slices.DeleteFunc(rows, func(v domain.Verdict) bool {
		return !relayedVerdict(v.Provenance) || (dossierID != nil && v.DossierID != *dossierID)
	})
	return pageSlice(rows, limit, offset), nil
}

func (tx *testTx) RelayedVerdictsSince(_ context.Context, since time.Time, except []domain.ID) ([]domain.Verdict, error) {
	rows := slices.DeleteFunc(slices.Clone(tx.verdicts), func(v domain.Verdict) bool {
		return !relayedVerdict(v.Provenance) || v.CreatedAt.Before(since) || slices.Contains(except, v.ID)
	})
	slices.SortFunc(rows, func(a, b domain.Verdict) int { return recentFirst(a.CreatedAt, a.ID, b.CreatedAt, b.ID) })
	return rows, nil
}

func (tx *testTx) CountRelayedVerdicts(_ context.Context, dossierID *domain.ID) (int, error) {
	n := 0
	for _, v := range tx.verdicts {
		if relayedVerdict(v.Provenance) && (dossierID == nil || v.DossierID == *dossierID) {
			n++
		}
	}
	return n, nil
}

// InsertGenomeVersion keeps the active version of each track, which is all the kernel tests read.
func (tx *testTx) InsertGenomeVersion(ctx context.Context, row domain.GenomeVersion, ev domain.AuditRow) error {
	tx.genomes = maps.Clone(tx.genomes)
	put(&tx.genomes, row.Track, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) ActiveGenome(_ context.Context, track domain.GenomeTrack) (domain.GenomeVersion, error) {
	return get(tx.genomes, track)
}

func (tx *testTx) GenomeVersions(_ context.Context, track domain.GenomeTrack) ([]domain.GenomeVersion, error) {
	if gv, ok := tx.genomes[track]; ok {
		return []domain.GenomeVersion{gv}, nil
	}
	return nil, nil
}

func (tx *testTx) InsertSteer(ctx context.Context, steer domain.Steer, event domain.AuditRow) error {
	tx.steers = append(tx.steers, steer)
	return tx.AppendEvent(ctx, event)
}

func (tx *testTx) BlindSamples(_ context.Context, week string) ([]domain.BlindSample, error) {
	return slices.DeleteFunc(slices.Clone(tx.blindSamples), func(b domain.BlindSample) bool { return week != "" && b.WeekKey != week }), nil
}

func (tx *testTx) InsertBlindSample(ctx context.Context, row domain.BlindSample, ev domain.AuditRow) error {
	tx.blindSamples = append(slices.Clone(tx.blindSamples), row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) EvalCases(context.Context) ([]domain.EvalCase, error) { return tx.evalCases, nil }

func (tx *testTx) InsertEvalCase(ctx context.Context, row domain.EvalCase, ev domain.AuditRow) error {
	tx.evalCases = append(slices.Clone(tx.evalCases), row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) InsertAuditFinding(ctx context.Context, row domain.AuditFinding, ev domain.AuditRow) error {
	tx.findings = append(tx.findings, row)
	return tx.AppendEvent(ctx, ev)
}

func (tx *testTx) GenomeVersion(_ context.Context, track domain.GenomeTrack, ver int64) (domain.GenomeVersion, error) {
	if gv, ok := tx.genomes[track]; ok && gv.Version == ver {
		return gv, nil
	}
	return domain.GenomeVersion{}, store.ErrNotFound
}
