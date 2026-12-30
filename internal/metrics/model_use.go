package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// WorkerFirstPass scores first worker deliveries whose results were known by through.
func WorkerFirstPass(ctx context.Context, r store.Reader, runs []domain.Run, through time.Time) (map[domain.ID]bool, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: firstPassKinds})
	if err != nil {
		return nil, err
	}
	verdicts, err := r.VerdictsOf(ctx, nil)
	if err != nil {
		return nil, err
	}
	passes, _, err := workerFirstPass(runs, rows, slices.Values(verdicts), through)
	return passes, err
}

// WorkerFirstPassFor also reports whether the item had been confirmed by through.
func WorkerFirstPassFor(ctx context.Context, r store.Reader, runs []domain.Run, d domain.Dossier, through time.Time) (map[domain.ID]bool, bool, error) {
	window := domain.TimeRange{From: d.CreatedAt, To: through.Add(time.Microsecond)}
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Window: window, Kinds: firstPassKinds})
	if err != nil {
		return nil, false, err
	}
	verdicts, err := r.VerdictsIn(ctx, d.ID, window)
	if err != nil {
		return nil, false, err
	}
	return workerFirstPass(runs, rows, slices.Values(verdicts), through)
}

var firstPassKinds = []domain.EventKind{domain.EventDossierStateChanged, domain.EventIntentRevised, domain.EventDossierReopened}

func workerFirstPass(runs []domain.Run, rows []domain.AuditRow, verdicts iter.Seq[domain.Verdict], through time.Time) (map[domain.ID]bool, bool, error) {
	after := func(at time.Time) bool { return !through.IsZero() && at.After(through) }
	type revision struct {
		dossier domain.ID
		intent  domain.Revision
	}
	type delivery struct {
		key  revision
		run  domain.ID
		hash domain.Hash
	}
	type artifact struct {
		dossier domain.ID
		hash    domain.Hash
	}
	type firstDelivery struct {
		delivery
		at, confirmedAt time.Time
	}
	workers := make(map[domain.ID]domain.Run)
	reworks := make(map[revision]time.Time)
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.Kind != domain.KindItem || run.DossierID == nil {
			continue
		}
		if run.Provenance != nil && *run.Provenance == domain.RunFromRework {
			key := revision{*run.DossierID, run.IntentRev}
			if at := reworks[key]; at.IsZero() || run.QueuedAt.Before(at) {
				reworks[key] = run.QueuedAt
			}
		}
		if run.EndedAt != nil && !after(*run.EndedAt) && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			workers[run.ID] = run
		}
	}
	passes := make(map[domain.ID]bool)
	first := make(map[revision]firstDelivery)
	active := make(map[domain.ID]delivery)
	seen := make(map[artifact]delivery)
	confirmed := false
	for _, row := range rows {
		if row.DossierID == nil || after(row.At) || !slices.Contains(firstPassKinds, row.Kind) {
			continue
		}
		id := *row.DossierID
		if row.Kind == domain.EventIntentRevised || row.Kind == domain.EventDossierReopened {
			delete(active, id)
			continue
		}
		if dispatch.DeliveryEvent(row) {
			index := slices.IndexFunc(row.Detail.Changes, func(c domain.FieldChange) bool { return c.Field == "delivery" })
			if index < 0 {
				continue
			}
			var recorded domain.Delivery
			if err := json.Unmarshal(row.Detail.Changes[index].After, &recorded); err != nil {
				return nil, false, err
			}
			key := revision{id, recorded.IntentRev}
			d := delivery{key: key, hash: recorded.ArtifactSHA256}
			a := artifact{id, d.hash}
			if prior, ok := seen[a]; ok {
				// A resubmission can still be accepted, but it cannot create another sample.
				if prior.key == key {
					d = prior
				}
				active[id] = d
				continue
			}
			if row.Detail.ReasonCode == "run_receipt" && len(row.Detail.RelatedIDs) > 0 {
				run := workers[row.Detail.RelatedIDs[0]]
				if run.DossierID != nil && *run.DossierID == id && run.IntentRev == recorded.IntentRev {
					d.run = run.ID
				}
			}
			if d.run != "" && first[key].run == "" {
				first[key] = firstDelivery{delivery: d, at: row.At}
			}
			active[id], seen[a] = d, d
			continue
		}
		accepted := row.Detail.ReasonCode == "acceptance_satisfied"
		if !accepted && row.Detail.ReasonCode != "acceptance_failed" {
			continue
		}
		confirmed = confirmed || accepted
		d := active[id]
		f := first[d.key]
		if f.run == "" || !f.confirmedAt.IsZero() ||
			(len(row.Detail.ArtifactHashes) > 0 && !slices.Contains(row.Detail.ArtifactHashes, d.hash)) {
			continue
		}
		if !accepted {
			// Only the settled failure counts. A probe receipt may still be retried.
			passes[f.run] = false
			continue
		}
		if _, known := passes[f.run]; !known {
			rework := reworks[d.key]
			passes[f.run] = f.delivery == d && (rework.IsZero() || rework.After(row.At))
		}
		f.confirmedAt = row.At
		first[d.key] = f
	}
	for v := range verdicts {
		f := first[revision{v.DossierID, v.IntentRev}]
		if f.run != "" && f.hash == v.ArtifactSHA256 && v.Decision == domain.DecisionReject &&
			!after(v.CreatedAt) && !v.CreatedAt.Before(f.at) && (v.DeniedAt == nil || after(*v.DeniedAt)) &&
			(f.confirmedAt.IsZero() || !v.CreatedAt.After(f.confirmedAt)) {
			passes[f.run] = false
		}
	}
	return passes, confirmed, nil
}

// FirstPassRate measures passes among deliveries with a known result.
func FirstPassRate(passed, scored int, asOf time.Time) domain.Reading[float64] {
	if scored == 0 {
		return domain.Unavailable[float64]("no worker delivery results", asOf)
	}
	return domain.Measured(float64(passed)/float64(scored), asOf)
}

type modelUseKey struct {
	runtime string
	model   string
	effort  string
	role    domain.RunRole
}

// modelUse computes per-(runtime, model, effort, role) token, share, first-pass, and
// per-confirmed-item token and cost rows for the Efficiency view (SPEC §14.1).
func modelUse(dossiers []domain.Dossier, runs []domain.Run, passes map[domain.ID]bool, prices Prices, window domain.TimeRange, asOf time.Time) []domain.ModelUseRow {
	type windowStats struct {
		runs      int
		reported  int
		tokens    int64
		fpCounted int
		fpPassed  int
	}
	type confirmedStats struct {
		dossiers map[domain.ID]bool
		runs     int
		reported int
		tokens   int64
		cost     costTotal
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
			cs.cost.add(run, prices.runAmount(run))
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

		if key.role == domain.RunWorker {
			row.FirstPassRate = FirstPassRate(st.fpPassed, st.fpCounted, asOf)
		} else {
			row.FirstPassRate = domain.Unavailable[float64]("worker runs only", asOf)
		}

		cs := confByKey[key]
		switch {
		case cs == nil || len(cs.dossiers) == 0:
			row.TokensPerConfirmed = domain.Unavailable[float64]("no confirmed items", asOf)
		case cs.reported*5 < cs.runs*4:
			row.TokensPerConfirmed = domain.Unavailable[float64](usageCoverageReason(cs.reported, cs.runs), asOf)
		default:
			row.TokensPerConfirmed = domain.Measured(float64(cs.tokens)/float64(len(cs.dossiers)), asOf)
		}
		if cs == nil {
			row.CostPerConfirmed = domain.Unavailable[float64]("no confirmed items", asOf)
		} else {
			row.CostPerConfirmed = cs.cost.reading(cs.cost.total/float64(len(cs.dossiers)), asOf)
			if row.CostPerConfirmed.Value != nil && cs.cost.settled*5 < cs.runs*4 {
				row.CostPerConfirmed = domain.Unavailable[float64](usageCoverageReason(cs.cost.settled, cs.runs), asOf)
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
