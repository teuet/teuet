package cli

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
)

func displayReading[T any](source domain.Reading[T], asOf time.Time, reason string) domain.Reading[T] {
	if source.Freshness == nil && !asOf.IsZero() {
		source.Freshness = &asOf
	}
	if source.Value == nil && source.Unavailable == "" {
		source.Unavailable = reason
	}
	return source
}

func displayEvidence(evidence domain.Evidence) domain.Evidence {
	return domain.Evidence{EventIDs: domain.NonNilSlice(evidence.EventIDs), ArtifactHashes: domain.NonNilSlice(evidence.ArtifactHashes)}
}

func mapList[S, T any](entries []S, convert func(S) T) []T {
	values := make([]T, len(entries))
	for i, item := range entries {
		values[i] = convert(item)
	}
	return values
}

func mapReading[S, T any](source domain.Reading[[]S], convert func(S) T) domain.Reading[[]T] {
	result := domain.Reading[[]T]{Unavailable: source.Unavailable, Freshness: source.Freshness, Basis: source.Basis, Stale: source.Stale}
	if source.Value != nil {
		values := mapList(*source.Value, convert)
		result.Value, result.Unavailable = &values, ""
	}
	return result
}

const (
	missingParkReason = "park reason is missing from the Now snapshot"
	missingRepoScan   = "no successful Git scan is recorded"
)

func normalizeFinding(f domain.AuditFinding) domain.AuditFinding {
	f.EvidenceRefs = domain.NonNilSlice(f.EvidenceRefs)
	return f
}

// Run rows use the read-contract display readings and expose only the listed fields.
type runJSON struct {
	ID                   domain.ID                   `json:"id"`
	DossierID            *domain.ID                  `json:"dossier_id,omitempty"`
	Role                 domain.RunRole              `json:"role"`
	NodeID               domain.ID                   `json:"node_id"`
	LeaseEpoch           int64                       `json:"lease_epoch"`
	LeaseExpiresAt       *time.Time                  `json:"lease_expires_at,omitempty"`
	QueuedAt             time.Time                   `json:"queued_at"`
	LeasedAt             *time.Time                  `json:"leased_at,omitempty"`
	EndedAt              *time.Time                  `json:"ended_at,omitempty"`
	Outcome              *domain.RunOutcome          `json:"outcome,omitempty"`
	ErrorClass           string                      `json:"error_class,omitempty"`
	ErrorMessage         string                      `json:"error_message,omitempty"`
	Shortcuts            map[domain.Shortcut]string  `json:"shortcuts,omitempty"`
	Runtime              string                      `json:"runtime"`
	Model                *string                     `json:"model,omitempty"`
	ModelTier            *string                     `json:"model_tier,omitempty"`
	PoolID               domain.ID                   `json:"pool_id,omitempty"`
	SessionID            string                      `json:"session_id,omitempty"`
	ShardKey             string                      `json:"shard_key,omitempty"`
	WorktreePath         string                      `json:"worktree_path,omitempty"`
	ReviewerIndependence domain.ReviewerIndependence `json:"reviewer_independence,omitempty"`
	RouterStateVer       string                      `json:"router_state_ver,omitempty"`
	PolicyPackVer        string                      `json:"policy_pack_ver,omitempty"`
	FailoverFrom         *domain.ID                  `json:"failover_from,omitempty"`
	ShadowProposalID     *domain.ID                  `json:"shadow_proposal_id,omitempty"`
	ShadowOfRunID        *domain.ID                  `json:"shadow_of_run_id,omitempty"`
	TriggerKind          string                      `json:"trigger_kind,omitempty"`
	IntentRev            domain.Revision             `json:"intent_rev"`
	Tokens               domain.Reading[int64]       `json:"tokens"`
	Cost                 domain.Reading[float64]     `json:"cost"`
}

func encodeRun(run domain.Run, asOf time.Time) runJSON {
	costReason := "run cost is missing"
	if run.Model != nil && (run.ModelTier == nil || *run.ModelTier == "") {
		costReason = "unlisted model"
	}
	return runJSON{
		ID: run.ID, DossierID: run.DossierID, Role: run.Role, NodeID: run.NodeID,
		LeaseEpoch: run.LeaseEpoch, LeaseExpiresAt: run.LeaseExpiresAt,
		QueuedAt: run.QueuedAt, LeasedAt: run.LeasedAt, EndedAt: run.EndedAt, Outcome: run.Outcome,
		ErrorClass: run.ErrorClass, ErrorMessage: run.ErrorMessage, Shortcuts: run.Shortcuts,
		Runtime: run.Runtime, Model: run.Model, ModelTier: run.ModelTier,
		PoolID: run.PoolID, SessionID: run.SessionID, ShardKey: run.ShardKey,
		WorktreePath: run.WorktreePath, ReviewerIndependence: run.ReviewerIndependence,
		RouterStateVer: run.RouterStateVer, PolicyPackVer: run.PolicyPackVer,
		FailoverFrom: run.FailoverFrom, ShadowProposalID: run.ShadowProposalID,
		ShadowOfRunID: run.ShadowOfRunID, TriggerKind: run.TriggerKind, IntentRev: run.IntentRev,
		Tokens: displayReading(domain.Reading[int64]{Value: run.Tokens}, asOf, "run token usage is missing"),
		Cost:   displayReading(domain.Reading[float64]{Value: run.Cost, Basis: run.CostBasis}, asOf, costReason),
	}
}

type unclaimedItemJSON struct {
	domain.UnclaimedItem
	ObservedAt time.Time        `json:"observed_at,omitzero"`
	Evidence   *domain.Evidence `json:"evidence,omitempty"`
	ClaimArgs  []string         `json:"claim_args"`
}

func encodeUnclaimed(source domain.Reading[[]domain.UnclaimedItem]) domain.Reading[[]unclaimedItemJSON] {
	return mapReading(source, func(item domain.UnclaimedItem) unclaimedItemJSON {
		var evidence *domain.Evidence
		if len(item.Evidence.EventIDs)+len(item.Evidence.ArtifactHashes) != 0 {
			evidence = &item.Evidence
		}
		return unclaimedItemJSON{item, item.ObservedAt, evidence, []string{"claim", "--item", string(item.ID)}}
	})
}

type waitJSON struct {
	domain.DossierWait
	ParkReasonUnavailable string `json:"park_reason_unavailable,omitempty"`
}

type nowJSON struct {
	domain.NowView
	Waiting        domain.Reading[[]waitJSON]          `json:"waiting"`
	ActiveRuns     domain.Reading[[]runJSON]           `json:"active_runs"`
	UnclaimedItems domain.Reading[[]unclaimedItemJSON] `json:"unclaimed"`
}

func encodeNow(view domain.NowView) nowJSON {
	// Older pool snapshots can lack quota reading metadata.
	view.Pools = mapReading(view.Pools, func(pool domain.PoolSnapshot) domain.PoolSnapshot {
		pool.RemainingUnits = displayReading(pool.RemainingUnits, view.AsOf, "remaining pool units unavailable")
		pool.RemainingFraction = displayReading(pool.RemainingFraction, view.AsOf, "remaining pool quota fraction unavailable")
		return pool
	})
	return nowJSON{
		NowView: view,
		Waiting: mapReading(view.Waiting, func(wait domain.DossierWait) waitJSON {
			row := waitJSON{DossierWait: wait}
			if wait.State == domain.DossierParked && wait.ParkReason == nil {
				row.ParkReasonUnavailable = missingParkReason
			}
			return row
		}),
		ActiveRuns:     mapReading(view.ActiveRuns, func(run domain.ActiveRun) runJSON { return encodeRun(run.Run, view.AsOf) }),
		UnclaimedItems: encodeUnclaimed(view.Unclaimed),
	}
}

// dossierJSON is the one shape for `show` and `dossier show`: domain.DossierView's own fields
// (the nested "dossier" object and its one "attempts" list), with Runs re-encoded for
// display metadata (cost freshness, and so on). dossier.* lives only at view.dossier.*;
// it is never duplicated at the top level.
type dossierJSON struct {
	domain.DossierView
	Runs   []runJSON          `json:"runs"`
	Status *domain.StatusLine `json:"status,omitempty"` // the item's line of the status; `show` only
}

func encodeDossier(view domain.DossierView) dossierJSON {
	return dossierJSON{
		DossierView: view,
		Runs:        mapList(view.Runs, func(run domain.Run) runJSON { return encodeRun(run, view.AsOf) }),
	}
}

type measurementView struct {
	Name           metrics.Name            `json:"name"`
	Reading        domain.Reading[float64] `json:"reading"`
	Fraction       string                  `json:"fraction,omitempty"`
	SampleSize     int                     `json:"sample_size"`
	NamedDossiers  []domain.ID             `json:"named_dossiers"`
	ObservationIDs []domain.ID             `json:"observation_ids"`
	Evidence       domain.Evidence         `json:"evidence"`
}

type metricView struct {
	ContractVersion         int                                       `json:"contract_version"`
	MetricDefVer            int                                       `json:"metric_def_ver"`
	AsOf                    time.Time                                 `json:"as_of"`
	From                    time.Time                                 `json:"window_from"`
	To                      time.Time                                 `json:"window_to"`
	RepoIDs                 []domain.ID                               `json:"repo_ids"`
	RepoFreshness           domain.Reading[[]domain.RepositoryStatus] `json:"repository_scan_freshness"`
	SessionScope            domain.Reading[int]                       `json:"session_scope"`
	GitScope                string                                    `json:"git_scope"`
	BaselineExcluded        int                                       `json:"baseline_excluded,omitempty"`
	BaselineExclusionReason string                                    `json:"baseline_exclusion_reason,omitempty"`
	DefectSource            string                                    `json:"defect_source"`
	ConfirmedByBasis        map[domain.ConfirmBasis]int               `json:"confirmed_by_basis"`
	Measurements            []measurementView                         `json:"measurements"`
}

func renderMetrics(ctx context.Context, s *operator, window domain.TimeRange) (metricView, error) {
	report, err := s.metrics.Report(ctx, window)
	if err != nil {
		return metricView{}, err
	}
	rows := mapList(report.Measurements, func(m metrics.Measurement) measurementView {
		row := measurementView{
			Name: m.Name, SampleSize: m.SampleSize, NamedDossiers: domain.NonNilSlice(m.NamedDossiers),
			ObservationIDs: domain.NonNilSlice(m.ObservationIDs), Evidence: displayEvidence(m.Evidence),
			Reading: displayReading(m.Reading, report.AsOf, "measurement is missing"),
		}
		if m.Ratio != nil && m.Ratio.Denominator > 0 {
			row.Fraction = fmt.Sprintf("%d/%d", m.Ratio.Numerator, m.Ratio.Denominator)
			if m.SampleSize < metrics.MinSample && m.Reading.Unavailable == "" {
				row.Reading.Value, row.Reading.Unavailable = nil, ""
			}
		}
		return row
	})
	return metricView{
		ContractVersion: report.ContractVersion, MetricDefVer: report.MetricDefVer, AsOf: report.AsOf,
		From: report.Window.From, To: report.Window.To, RepoIDs: domain.NonNilSlice(report.RepoIDs),
		RepoFreshness:           metricRepoFreshness(ctx, s.local(), report),
		SessionScope:            domain.Unavailable[int]("no node session source is registered yet", report.AsOf),
		GitScope:                "Registered local repositories. Work producing neither a commit nor a session is outside the observation scope; pre-registration baseline commits older than a repository's retro-registration window are excluded from bypass denominators.",
		BaselineExcluded:        report.BaselineExcluded,
		BaselineExclusionReason: report.BaselineExclusionReason,
		DefectSource:            "ledger-reported defects",
		ConfirmedByBasis:        report.ConfirmedByBasis, Measurements: rows,
	}, nil
}

func displayRepoFreshness(source domain.Reading[[]domain.RepositoryStatus], asOf time.Time) domain.Reading[[]domain.RepositoryStatus] {
	return mapReading(source, func(repo domain.RepositoryStatus) domain.RepositoryStatus {
		repo.LastSuccess = displayReading(repo.LastSuccess, asOf, missingRepoScan)
		return repo
	})
}

func metricRepoFreshness(ctx context.Context, l0 kernel.Queries, report metrics.Report) domain.Reading[[]domain.RepositoryStatus] {
	if len(report.Repositories) > 0 || len(report.RepoIDs) == 0 {
		return displayRepoFreshness(domain.Measured(report.Repositories, report.AsOf), report.AsOf)
	}
	view, err := l0.Now(ctx)
	if err != nil || view.Repositories.Value == nil {
		return displayReading(domain.Reading[[]domain.RepositoryStatus]{}, view.AsOf, "repository scan freshness is missing from Now")
	}
	source := view.Repositories
	statuses := slices.DeleteFunc(slices.Clone(*source.Value), func(repo domain.RepositoryStatus) bool {
		return !slices.Contains(report.RepoIDs, repo.RepoID)
	})
	source.Value = &statuses
	return displayRepoFreshness(source, view.AsOf)
}
