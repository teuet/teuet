package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// WorkerFirstPass returns one result per confirmed revision, keyed by the first
// worker run that actually delivered it. Audit order distinguishes replacement
// deliveries even when they carry the same artifact or share a clock tick.
func WorkerFirstPass(ctx context.Context, r store.Reader, runs []domain.Run, through time.Time) (map[domain.ID]bool, error) {
	return workerFirstPass(ctx, r, runs, nil, domain.TimeRange{}, through)
}

// WorkerFirstPassFor reads one item's evidence from creation through its comparison cutoff.
func WorkerFirstPassFor(ctx context.Context, r store.Reader, runs []domain.Run, d domain.Dossier, through time.Time) (map[domain.ID]bool, error) {
	return workerFirstPass(ctx, r, runs, &d.ID, domain.TimeRange{From: d.CreatedAt, To: through.Add(time.Microsecond)}, through)
}

func workerFirstPass(ctx context.Context, r store.Reader, runs []domain.Run, dossier *domain.ID, window domain.TimeRange, through time.Time) (map[domain.ID]bool, error) {
	after := func(at time.Time) bool { return !through.IsZero() && at.After(through) }
	type revision struct {
		dossier domain.ID
		intent  domain.Revision
	}
	type delivery struct {
		revision revision
		run      domain.ID
		hash     domain.Hash
	}
	type result struct {
		delivery
		confirmed time.Time
		passed    bool
	}
	workers := make(map[domain.ID]domain.Run)
	reworks := make(map[revision]time.Time)
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.Kind != domain.KindItem {
			continue
		}
		if run.Provenance != nil && *run.Provenance == domain.RunFromRework {
			key := revision{*run.DossierID, run.IntentRev}
			if at := reworks[key]; at.IsZero() || run.QueuedAt.Before(at) {
				reworks[key] = run.QueuedAt
			}
		}
		if run.EndedAt != nil && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			workers[run.ID] = run
		}
	}
	passes := make(map[domain.ID]bool)
	if len(workers) == 0 {
		return passes, nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: dossier, Window: window, Kinds: []domain.EventKind{domain.EventDossierStateChanged, domain.EventIntentRevised, domain.EventDossierReopened}})
	if err != nil {
		return nil, err
	}
	first := make(map[revision]delivery)
	active := make(map[domain.ID]delivery)
	failed := make(map[revision]bool)
	results := make(map[revision]result)
	for _, row := range rows {
		if row.DossierID == nil || after(row.At) {
			continue
		}
		id := *row.DossierID
		if row.Kind == domain.EventIntentRevised || row.Kind == domain.EventDossierReopened {
			delete(active, id)
			continue
		}
		switch row.Detail.ReasonCode {
		case "run_receipt", "observed_commit":
			for _, change := range row.Detail.Changes {
				if change.Field != "delivery" {
					continue
				}
				var recorded domain.Delivery
				if err := json.Unmarshal(change.After, &recorded); err != nil {
					return nil, err
				}
				key := revision{id, recorded.IntentRev}
				d := delivery{revision: key, hash: recorded.ArtifactSHA256}
				if row.Detail.ReasonCode == "run_receipt" && len(row.Detail.RelatedIDs) > 0 {
					run, ok := workers[row.Detail.RelatedIDs[0]]
					if ok && *run.DossierID == id && run.IntentRev == recorded.IntentRev {
						d.run = run.ID
						if first[key].run == "" {
							first[key] = d
						}
					}
				}
				active[id] = d
				break
			}
		case "acceptance_failed":
			if d, ok := active[id]; ok {
				failed[d.revision] = true
			}
		case "acceptance_satisfied":
			d, ok := active[id]
			if !ok || first[d.revision].run == "" || !slices.Contains(row.Detail.ArtifactHashes, d.hash) {
				continue
			}
			key := d.revision
			rework := reworks[key]
			results[key] = result{first[key], row.At, first[key] == d &&
				(rework.IsZero() || rework.After(row.At))}
		}
	}
	if len(results) == 0 {
		return passes, nil
	}
	var verdicts []domain.Verdict
	var probes []domain.ProbeResult
	if dossier != nil {
		verdicts, err = r.VerdictsIn(ctx, *dossier, window)
		if err == nil {
			probes, err = r.ProbeResultsIn(ctx, *dossier, window)
		}
	} else {
		verdicts, err = r.AllVerdicts(ctx)
		if err == nil {
			probes, err = r.AllProbeResults(ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	for _, v := range verdicts {
		key := revision{v.DossierID, v.IntentRev}
		if res, ok := results[key]; ok && v.Decision == domain.DecisionReject && (v.DeniedAt == nil || after(*v.DeniedAt)) &&
			res.hash == v.ArtifactSHA256 && !v.CreatedAt.After(res.confirmed) {
			failed[key] = true
		}
	}
	for _, p := range probes {
		key := revision{p.DossierID, p.IntentRev}
		if res, ok := results[key]; ok && p.Result == domain.VerificationFail &&
			res.hash == p.DeliverySHA256 && !p.RecordedAt.After(res.confirmed) {
			failed[key] = true
		}
	}
	for key, res := range results {
		passes[res.run] = res.passed && !failed[key]
	}
	return passes, nil
}

type modelUseKey struct {
	runtime string
	model   string
	effort  string
	role    domain.RunRole
}

// ModelUse computes per-(runtime, model, effort, role) token, share, first-pass, and
// per-confirmed-item token and cost rows for the Efficiency view (SPEC §14.1).
func ModelUse(dossiers []domain.Dossier, runs []domain.Run, passes map[domain.ID]bool, window domain.TimeRange, asOf time.Time) []domain.ModelUseRow {
	type windowStats struct {
		runs      int
		reported  int
		tokens    int64
		fpCounted int
		fpPassed  int
	}
	type confirmedStats struct {
		dossiers  map[domain.ID]bool
		runs      int
		reported  int
		tokens    int64
		costCount int
		cost      float64
	}

	confirmedInWindow := make(map[domain.ID]bool)
	for _, d := range dossiers {
		if d.State == domain.DossierConfirmed && d.ConfirmedAt != nil && InWindow(*d.ConfirmedAt, window) {
			confirmedInWindow[d.ID] = true
		}
	}

	byKey := make(map[modelUseKey]*windowStats)
	confByKey := make(map[modelUseKey]*confirmedStats)
	runtimeTokens := make(map[string]int64)

	for _, run := range runs {
		if run.Role == domain.RunVerifier || run.Role == domain.RunMerge || run.Kind == domain.KindShadow {
			continue
		}
		model := ""
		if run.Model != nil {
			model = strings.TrimSpace(*run.Model)
		}
		if model == "" {
			continue
		}
		key := modelUseKey{runtime: run.Runtime, model: model, effort: run.Effort, role: run.Role}

		if runInWindow(run, window) {
			st := byKey[key]
			if st == nil {
				st = &windowStats{}
				byKey[key] = st
			}
			st.runs++
			if run.Tokens != nil && *run.Tokens >= 0 {
				st.reported++
				st.tokens += *run.Tokens
				runtimeTokens[run.Runtime] += *run.Tokens
			}
			if run.Role == domain.RunWorker {
				if passed, counted := passes[run.ID]; counted {
					st.fpCounted++
					if passed {
						st.fpPassed++
					}
				}
			}
		}

		if run.Kind != domain.KindSample && run.DossierID != nil && confirmedInWindow[*run.DossierID] {
			cs := confByKey[key]
			if cs == nil {
				cs = &confirmedStats{dossiers: make(map[domain.ID]bool)}
				confByKey[key] = cs
			}
			cs.dossiers[*run.DossierID] = true
			cs.runs++
			if run.Tokens != nil && *run.Tokens >= 0 {
				cs.reported++
				cs.tokens += *run.Tokens
			}
			if run.Cost != nil && run.CostBasis != nil && *run.CostBasis == domain.BasisMeasured &&
				*run.Cost >= 0 && !math.IsNaN(*run.Cost) && !math.IsInf(*run.Cost, 0) {
				cs.costCount++
				cs.cost += *run.Cost
			}
		}
	}

	rows := make([]domain.ModelUseRow, 0, len(byKey))
	for key, st := range byKey {
		row := domain.ModelUseRow{
			Runtime: key.runtime,
			Model:   key.model,
			Effort:  key.effort,
			Role:    key.role,
			Runs:    st.runs,
		}
		if st.reported*5 < st.runs*4 {
			reason := usageCoverageReason(st.reported, st.runs)
			row.Tokens = domain.Unavailable[float64](reason, asOf)
			row.RuntimeTokenShare = domain.Unavailable[float64](reason, asOf)
		} else {
			row.Tokens = domain.Measured(float64(st.tokens), asOf)
			if rtTotal := runtimeTokens[key.runtime]; rtTotal <= 0 {
				row.RuntimeTokenShare = domain.Unavailable[float64]("runtime token total is zero", asOf)
			} else {
				row.RuntimeTokenShare = domain.Measured(float64(st.tokens)/float64(rtTotal), asOf)
			}
		}

		switch {
		case key.role != domain.RunWorker:
			row.FirstPassRate = domain.Unavailable[float64]("worker runs only", asOf)
		case st.fpCounted == 0:
			row.FirstPassRate = domain.Unavailable[float64]("no confirmed worker deliveries", asOf)
		default:
			row.FirstPassRate = domain.Measured(float64(st.fpPassed)/float64(st.fpCounted), asOf)
		}

		cs := confByKey[key]
		switch {
		case cs == nil || len(cs.dossiers) == 0:
			row.TokensPerConfirmed = domain.Unavailable[float64]("no confirmed items", asOf)
			row.CostPerConfirmed = domain.Unavailable[float64]("no confirmed items", asOf)
		case cs.reported*5 < cs.runs*4:
			reason := usageCoverageReason(cs.reported, cs.runs)
			row.TokensPerConfirmed = domain.Unavailable[float64](reason, asOf)
			row.CostPerConfirmed = domain.Unavailable[float64](reason, asOf)
		default:
			n := float64(len(cs.dossiers))
			row.TokensPerConfirmed = domain.Measured(float64(cs.tokens)/n, asOf)
			if cs.costCount == 0 {
				row.CostPerConfirmed = domain.Unavailable[float64]("no measured cost", asOf)
			} else {
				row.CostPerConfirmed = domain.Measured(cs.cost/n, asOf)
			}
		}
		rows = append(rows, row)
	}

	slices.SortFunc(rows, func(a, b domain.ModelUseRow) int {
		switch {
		case a.Tokens.Value != nil && b.Tokens.Value != nil:
			if n := cmp.Compare(*b.Tokens.Value, *a.Tokens.Value); n != 0 {
				return n
			}
		case a.Tokens.Value != nil:
			return -1
		case b.Tokens.Value != nil:
			return 1
		}
		return cmp.Or(
			cmp.Compare(b.Runs, a.Runs),
			cmp.Compare(a.Runtime, b.Runtime),
			cmp.Compare(a.Model, b.Model),
			cmp.Compare(a.Effort, b.Effort),
			cmp.Compare(a.Role, b.Role),
		)
	})
	return rows
}

func runInWindow(run domain.Run, window domain.TimeRange) bool {
	if run.EndedAt != nil {
		return InWindow(*run.EndedAt, window)
	}
	return InWindow(run.QueuedAt, window)
}

func usageCoverageReason(reported, total int) string {
	return fmt.Sprintf("usage reported for %d of %d runs (below 80%%)", reported, total)
}
