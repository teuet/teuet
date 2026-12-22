package kernel

import (
	"context"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

// snapshotStore lets the existing metrics reporter read the same snapshot as
// the rest of the export.
type snapshotStore struct {
	store.Store
	reader store.Reader
}

func (db snapshotStore) View(ctx context.Context, load func(store.Reader) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return load(db.reader)
}

func (s *service) ExternalSnapshot(ctx context.Context, req SnapshotRequest) (domain.ExternalSnapshot, error) {
	if !req.Window.To.IsZero() && req.Window.To.Before(req.Window.From) {
		return domain.ExternalSnapshot{}, invalid("snapshot window starts after it ends")
	}
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.ExternalSnapshot, error) {
		reporter := metrics.New(snapshotStore{reader: r}, s.clock, s.cfg.ScanInterval)
		efficiency, err := reporter.Efficiency(ctx, req.Window)
		if err != nil {
			return domain.ExternalSnapshot{}, err
		}
		at := efficiency.AsOf
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return domain.ExternalSnapshot{}, err
		}
		goals, err := loadGoals(ctx, r, dossiers, nil, at)
		if err != nil {
			return domain.ExternalSnapshot{}, err
		}
		router, policy, err := activeGenomes(ctx, r)
		if err != nil {
			return domain.ExternalSnapshot{}, err
		}
		payload, err := activePolicyPayload(policy)
		if err != nil {
			return domain.ExternalSnapshot{}, err
		}
		runs, err := r.Runs(ctx, nil)
		if err != nil {
			return domain.ExternalSnapshot{}, err
		}
		var capacity domain.NowView
		if err := s.loadCapacity(ctx, r, &capacity, runs, at, false); err != nil {
			return domain.ExternalSnapshot{}, err
		}
		out := domain.ExternalSnapshot{
			SnapshotVersion: domain.SnapshotVersion, ContractVersion: domain.ReadContractVersion,
			MetricDefVer: efficiency.MetricDefVer, GeneratedAt: at, Window: efficiency.Window,
			ConfirmedByBasis: efficiency.ConfirmedByBasis, Objectives: []domain.SnapshotObjective{},
			Dossiers: []domain.SnapshotDossierSummary{}, ActiveRuleCount: len(payload.GlobalRules),
			NodeHealth: capacity.NodeHealth, Quota: capacity.Quota, Budget: capacity.Budget,
		}
		clean := func(text string) string {
			safe, count := domain.RedactText(text)
			out.RedactionsMade += count
			return safe
		}
		if router != nil {
			out.ActiveRouterVer = clean(router.Label)
		}
		if policy != nil {
			out.ActivePolicyVer = clean(policy.Label)
		}
		for _, progress := range goals.Objectives {
			obj := domain.SnapshotObjective{
				ID: progress.Objective.ID, Title: clean(progress.Objective.Title), Priority: progress.Objective.Priority,
				KeyResults: []domain.SnapshotKeyResult{},
			}
			for _, kr := range progress.KeyResults {
				obj.KeyResults = append(obj.KeyResults, domain.SnapshotKeyResult{
					ID: kr.KeyResult.ID, Title: clean(kr.KeyResult.Title), TotalDossiers: kr.TotalDossiers,
					ConfirmedCount: kr.ConfirmedCount, ConfirmedRatio: kr.ConfirmedRatio,
				})
			}
			out.Objectives = append(out.Objectives, obj)
		}
		for _, d := range dossiers {
			out.Dossiers = append(out.Dossiers, domain.SnapshotDossierSummary{
				ID: d.ID, KRID: d.KRID, State: d.State, WaitingOn: d.WaitingOn,
				ComplexityTier: d.ComplexityTier, PolicyPackVer: clean(d.PolicyPackVer), ReworkCount: d.ReworkCount,
			})
		}
		out.Primary = snapshotMetrics(efficiency.Primary)
		out.Diagnostic = snapshotMetrics(efficiency.Diagnostic)
		out.Weight = snapshotMetrics(efficiency.Weight)
		out.AuditHealth = efficiency.AuditHealth
		out.AuditHealth.ColdStartEval = nil
		out.AuditHealth.Precision = snapshotMetric(out.AuditHealth.Precision)
		out.AuditHealth.CatchRate = snapshotMetric(out.AuditHealth.CatchRate)
		out.AuditHealth.BlindSampleMissRate = snapshotMetric(out.AuditHealth.BlindSampleMissRate)
		out.AuditHealth.WrongShare.NamedDossiers = nil
		out.AuditHealth.WrongShare.Evidence = domain.EmptyEvidence()
		return out, nil
	})
}

func snapshotMetrics(rows []domain.MetricReading) []domain.MetricReading {
	out := make([]domain.MetricReading, 0, len(rows))
	for _, row := range rows {
		out = append(out, snapshotMetric(row))
	}
	return out
}

func snapshotMetric(row domain.MetricReading) domain.MetricReading {
	return domain.MetricReading{
		Name: row.Name, Category: row.Category, Reading: row.Reading,
		Ratio: row.Ratio, SampleSize: row.SampleSize, Evidence: domain.EmptyEvidence(),
	}
}
