package metrics_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

const day = 24 * time.Hour

var now = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

func TestReportEmpty(t *testing.T) {
	db := &snapshot{reader: &reader{}}
	clock := &fixedClock{at: now.In(time.FixedZone("UTC+8", 8*60*60)).Add(990 * time.Nanosecond)}
	report, err := metrics.New(db, clock, 0).Report(t.Context(), domain.TimeRange{})
	if err != nil {
		t.Fatal(err)
	}
	if db.views != 1 || clock.reads != 1 {
		t.Fatalf("report used %d views and %d clock reads, want one of each", db.views, clock.reads)
	}
	if report.AsOf != now || report.Window != (domain.TimeRange{From: now.Add(-28 * day), To: now}) {
		t.Fatalf("report time = %v, window = %+v", report.AsOf, report.Window)
	}
	if report.ContractVersion != domain.ReadContractVersion || report.MetricDefVer != metrics.DefinitionVersion || len(report.Measurements) != 8 {
		t.Fatalf("unexpected report metadata: %+v", report)
	}
	if slices.ContainsFunc(report.Measurements, func(m metrics.Measurement) bool { return m.Name == "core_object_count" }) {
		t.Fatalf("unexpected core_object_count in report: %+v", report.Measurements)
	}
	if len(report.RepoIDs) != 0 || report.Repositories == nil || len(report.Repositories) != 0 || len(report.ConfirmedByBasis) != 2 {
		t.Fatalf("unexpected source scope or basis split: %+v", report)
	}
	for _, n := range report.ConfirmedByBasis {
		if n != 0 {
			t.Fatalf("confirmation basis count = %d, want zero", n)
		}
	}
	for _, m := range report.Measurements {
		switch m.Name {
		case metrics.CostPerConfirmed, metrics.MetaOverheadShare:
			assertUnavailable(t, m, "no ")
			if m.Reading.Basis != nil || m.Reading.Freshness == nil || *m.Reading.Freshness != now {
				t.Errorf("%s reading = %+v, want unavailable at %v without a basis", m.Name, m.Reading, now)
			}
		default:
			assertMeasuredAt(t, m, now)
			assertUnavailable(t, m, "no ")
		}
	}
}

func TestReportingWindows(t *testing.T) {
	tz := time.FixedZone("UTC+8", 8*60*60)
	from, to := now.Add(-2*day), now.Add(-day)
	for _, tc := range []struct {
		name string
		in   domain.TimeRange
		want domain.TimeRange
		ids  []domain.ID
	}{
		{"default", domain.TimeRange{}, domain.TimeRange{From: now.Add(-28 * day), To: now}, []domain.ID{"before", "from", "inside", "to"}},
		{"explicit and half-open", domain.TimeRange{From: from.In(tz), To: to.In(tz)}, domain.TimeRange{From: from, To: to}, []domain.ID{"from", "inside"}},
		{"unbounded start", domain.TimeRange{To: to}, domain.TimeRange{To: to}, []domain.ID{"before", "from", "inside"}},
		{"unbounded end", domain.TimeRange{From: from}, domain.TimeRange{From: from}, []domain.ID{"from", "inside", "now", "to"}},
		{"empty interval", domain.TimeRange{From: from, To: from}, domain.TimeRange{From: from, To: from}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &reader{dossiers: []domain.Dossier{
				confirmed("before", from.Add(-time.Microsecond), domain.ConfirmHuman),
				confirmed("from", from, domain.ConfirmHuman),
				confirmed("inside", to.Add(-time.Microsecond), domain.ConfirmHuman),
				confirmed("to", to, domain.ConfirmHuman),
				confirmed("now", now, domain.ConfirmHuman),
			}}
			report := read(t, fixture, tc.in)
			m := get(t, report, metrics.ActiveCorrections)
			if report.Window != tc.want || !slices.Equal(m.NamedDossiers, tc.ids) {
				t.Fatalf("window = %+v, dossiers = %v, want %+v and %v", report.Window, m.NamedDossiers, tc.want, tc.ids)
			}
		})
	}

	t.Run("sub-microsecond bounds over persisted audit times", func(t *testing.T) {
		fixture := &reader{
			dossiers: []domain.Dossier{confirmed("D", from.Add(time.Microsecond), domain.ConfirmHuman)},
			events: []domain.AuditRow{
				action("before", domain.EventSteerApplied, from, true, true),
				action("inside", domain.EventSteerApplied, to, true, true),
				action("after", domain.EventSteerApplied, to.Add(time.Microsecond), true, true),
			},
		}
		report := read(t, fixture, domain.TimeRange{From: from.Add(time.Nanosecond), To: to.Add(time.Nanosecond)})
		m := get(t, report, metrics.ActiveCorrections)
		assertRatio(t, m, 1, 1)
		assertEvents(t, m, "inside")
	})

	t.Run("reversed window", func(t *testing.T) {
		db := &snapshot{}
		_, err := metrics.New(db, &fixedClock{at: now}, 0).Report(t.Context(), domain.TimeRange{From: to, To: from})
		if err == nil || db.views != 0 {
			t.Fatalf("reversed window returned %v after %d views", err, db.views)
		}
	})
}

func TestCorrectionsAndInterventions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		denominator int
		wantCorrect []domain.ID
		wantHuman   []domain.ID
		fewActions  bool
	}{
		{"P0-46 fraction", 3, []domain.ID{"steer"}, []domain.ID{"info", "steer"}, true},
		{"P0-46 threshold", 10, []domain.ID{"steer", "verdict"}, []domain.ID{"answer", "info", "solicited", "steer", "verdict"}, false},
		{"zero with observed denominator", 12, nil, nil, false},
		{"actions with no denominator", 0, []domain.ID{"steer"}, []domain.ID{"info", "steer"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &reader{dossiers: []domain.Dossier{
				confirmed("old", now.Add(-29*day), domain.ConfirmHuman),
				{ID: "delivered", State: domain.DossierDelivered},
			}}
			var names, confirms []domain.ID
			bases := []domain.ConfirmBasis{domain.ConfirmHuman, domain.ConfirmProbe}
			wantByBasis := map[domain.ConfirmBasis]int{domain.ConfirmHuman: 0, domain.ConfirmProbe: 0}
			for i := range tc.denominator {
				id := domain.ID(fmt.Sprintf("d%02d", i))
				at := now.Add(-day)
				basis := bases[i%len(bases)]
				wantByBasis[basis]++
				dossier := confirmed(id, at, basis)
				dossier.Delivery = &domain.Delivery{ArtifactSHA256: "delivery-hash"}
				fixture.dossiers = append(fixture.dossiers, dossier)
				fixture.events = append(fixture.events,
					transition(id+"-delivered", id, domain.DossierDelivered, at),
					transition(id+"-confirmed", id, domain.DossierConfirmed, at),
				)
				names = append(names, id)
				confirms = append(confirms, id+"-confirmed")
			}
			if tc.fewActions || tc.denominator == 10 {
				fixture.events = append(fixture.events,
					action("steer", domain.EventSteerApplied, now.Add(-28*day), true, true),
					action("info", domain.EventSteerApplied, now.Add(-day), false, true),
					action("stale", domain.EventSteerRejectedStale, now.Add(-day), false, false),
					action("before", domain.EventSteerApplied, now.Add(-28*day-time.Microsecond), true, true),
					action("end", domain.EventVerdictRecorded, now, true, true),
				)
			}
			if tc.denominator == 10 {
				fixture.events = append(fixture.events,
					action("verdict", domain.EventVerdictRecorded, now.Add(-day), true, true),
					action("solicited", domain.EventSteerApplied, now.Add(-day), false, true),
					action("answer", domain.EventVerdictRecorded, now.Add(-time.Hour), false, true),
					action("compound-ask", domain.EventAskAnswered, now.Add(-time.Hour), false, false),
					action("timeout", domain.EventAskTimedOut, now.Add(-time.Hour), false, false),
				)
			}
			report := read(t, fixture, domain.TimeRange{})
			if !reflect.DeepEqual(report.ConfirmedByBasis, wantByBasis) {
				t.Fatalf("basis split = %v, want %v", report.ConfirmedByBasis, wantByBasis)
			}
			for _, check := range []struct {
				name   metrics.Name
				events []domain.ID
			}{
				{metrics.ActiveCorrections, tc.wantCorrect},
				{metrics.HumanInterventions, tc.wantHuman},
			} {
				m := get(t, report, check.name)
				assertMeasuredAt(t, m, now)
				if tc.denominator == 0 {
					assertUnavailable(t, m, "no confirmed dossiers")
				} else {
					assertRatio(t, m, len(check.events), tc.denominator)
					if !slices.Equal(m.Evidence.ArtifactHashes, []domain.Hash{"delivery-hash"}) {
						t.Fatalf("confirmation artifacts = %v", m.Evidence.ArtifactHashes)
					}
				}
				if !slices.Equal(m.NamedDossiers, names) {
					t.Fatalf("named dossiers = %v, want %v", m.NamedDossiers, names)
				}
				assertEvents(t, m, slices.Concat(confirms, check.events)...)
			}
		})
	}
}

func TestReportReadFailure(t *testing.T) {
	broken := errors.New("fixture read failure")
	for _, stage := range []string{"dossiers", "Asks", "audit facts", "evidence", "repositories", "observations", "side effects", "runs"} {
		t.Run(stage, func(t *testing.T) {
			fixture := &reader{failure: stage, err: broken, repos: []domain.Repository{{ID: "r1", LastScanAt: &now}}}
			db := &snapshot{reader: fixture}
			report, err := metrics.New(db, &fixedClock{at: now}, 0).Report(t.Context(), domain.TimeRange{})
			if !errors.Is(err, broken) || !strings.Contains(err.Error(), stage) || !reflect.DeepEqual(report, metrics.Report{}) || db.views != 1 {
				t.Fatalf("report = %+v, error = %v, views = %d", report, err, db.views)
			}
		})
	}
	db := &snapshot{reader: &reader{}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := metrics.New(db, &fixedClock{at: now}, 0).Report(ctx, domain.TimeRange{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled report returned %v", err)
	}
}

type fixedClock struct {
	at    time.Time
	reads int
}

func (c *fixedClock) Now() time.Time {
	c.reads++
	return c.at
}

type snapshot struct {
	store.Store // An unexpected write fails the test.
	reader      *reader
	views       int
}

func (s *snapshot) View(ctx context.Context, f func(store.Reader) error) error {
	s.views++
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(s.reader)
}

func (r *reader) ResourceReport(context.Context, domain.TimeRange) (*domain.ResourceReport, error) {
	return nil, nil
}

type reader struct {
	store.Reader
	pools        []domain.PoolSnapshot
	dossiers     []domain.Dossier
	asks         []domain.Ask
	runs         []domain.Run
	repos        []domain.Repository
	observations []domain.Observation
	effects      []domain.SideEffect
	events       []domain.AuditRow
	runReads     int
	failure      string
	err          error
}

func (r *reader) readError(stage string) error {
	if r.failure == stage {
		return r.err
	}
	return nil
}

func (r *reader) MetricDossiers(ctx context.Context) ([]domain.Dossier, error) {
	return r.Dossiers(ctx)
}

func (r *reader) MetricRuns(ctx context.Context, _ domain.TimeRange, _ []domain.ID, _ domain.TimeRange) ([]domain.Run, error) {
	return r.Runs(ctx, nil)
}

func (r *reader) Dossiers(context.Context) ([]domain.Dossier, error) {
	return r.dossiers, r.readError("dossiers")
}

func (r *reader) Asks(context.Context, *domain.ID) ([]domain.Ask, error) {
	return r.asks, r.readError("Asks")
}

func (r *reader) Pools(context.Context, *domain.ID) ([]domain.PoolSnapshot, error) {
	return r.pools, r.readError("pools")
}

func (r *reader) Runs(context.Context, *domain.ID) ([]domain.Run, error) {
	r.runReads++
	runs := slices.Clone(r.runs)
	for i := range runs {
		runs[i] = runs[i].Classified()
	}
	return runs, r.readError("runs")
}

func (r *reader) Repositories(context.Context) ([]domain.Repository, error) {
	return r.repos, r.readError("repositories")
}

func (r *reader) Observations(context.Context, *domain.ID) ([]domain.Observation, error) {
	return r.observations, r.readError("observations")
}

func (r *reader) SideEffects(context.Context, store.SideEffectFilter) ([]domain.SideEffect, error) {
	return r.effects, r.readError("side effects")
}

// VerdictsOf, AllSteers, and ProbeResultsOf are the bulk reads efficiency makes instead of one
// query per dossier; no fixture here exercises their own content unless set on reader.
func (r *reader) VerdictsOf(context.Context, []domain.ID) ([]domain.Verdict, error) { return nil, nil }
func (r *reader) AllSteers(context.Context) ([]domain.Steer, error)                 { return nil, nil }
func (r *reader) ProbeResultsOf(context.Context, []domain.ID) ([]domain.ProbeResult, error) {
	return nil, nil
}
func (r *reader) AuditFindings(context.Context, *domain.ID) ([]domain.AuditFinding, error) {
	return nil, nil
}
func (r *reader) BlindSamples(context.Context, string) ([]domain.BlindSample, error) {
	return nil, nil
}
func (r *reader) ActiveGenome(context.Context, domain.GenomeTrack) (domain.GenomeVersion, error) {
	return domain.GenomeVersion{}, store.ErrNotFound
}

func (r *reader) Audit(_ context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	stage := "audit facts"
	if len(filter.Kinds) > 0 {
		stage = "evidence"
	}
	var rows []domain.AuditRow
	for _, event := range r.events {
		if !metrics.InWindow(event.At, filter.Window) && !slices.Contains(filter.HistoryKinds, event.Kind) {
			continue
		}
		if !slices.Contains(filter.HistoryKinds, event.Kind) && !filter.IncludesAction(event) {
			continue
		}
		if len(filter.Kinds) == 0 || slices.Contains(filter.Kinds, event.Kind) {
			rows = append(rows, event)
		}
	}
	return rows, r.readError(stage)
}

func confirmed(id domain.ID, at time.Time, basis domain.ConfirmBasis) domain.Dossier {
	return domain.Dossier{ID: id, State: domain.DossierConfirmed, ConfirmedAt: &at, ConfirmBasis: &basis}
}

func action(id domain.ID, kind domain.EventKind, at time.Time, correction, intervention bool) domain.AuditRow {
	return domain.AuditRow{
		EventID: id, Kind: kind, At: at,
		Actor:  domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman},
		Detail: domain.EventDetail{ActiveCorrection: correction, HumanIntervention: intervention},
	}
}

func transition(id, dossier domain.ID, state domain.DossierState, at time.Time) domain.AuditRow {
	return domain.AuditRow{
		EventID: id, EntityID: dossier, EntityKind: domain.EntityDossier, DossierID: &dossier,
		Kind: domain.EventDossierStateChanged, At: at,
		Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "state", After: json.RawMessage(fmt.Sprintf("%q", state))}}},
	}
}

func read(t *testing.T, fixture *reader, window domain.TimeRange) metrics.Report {
	t.Helper()
	db := &snapshot{reader: fixture}
	report, err := metrics.New(db, &fixedClock{at: now}, 0).Report(t.Context(), window)
	if err != nil || db.views != 1 {
		t.Fatalf("report returned %v after %d views", err, db.views)
	}
	return report
}

func get(t *testing.T, report metrics.Report, name metrics.Name) metrics.Measurement {
	t.Helper()
	for _, m := range report.Measurements {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("missing metric %q", name)
	return metrics.Measurement{}
}

func assertRatio(t *testing.T, m metrics.Measurement, numerator, denominator int) {
	t.Helper()
	if m.Reading.Unavailable != "" || m.SampleSize != denominator || m.Ratio == nil || *m.Ratio != (metrics.Ratio{Numerator: numerator, Denominator: denominator}) {
		t.Fatalf("%s = %+v with ratio %v, want %d/%d", m.Name, m, m.Ratio, numerator, denominator)
	}
	if denominator < metrics.MinSample {
		if m.Reading.Value != nil {
			t.Fatalf("small sample %s exposes numeric ratio %v", m.Name, *m.Reading.Value)
		}
		return
	}
	assertValue(t, m, float64(numerator)/float64(denominator))
}

func assertValue(t *testing.T, m metrics.Measurement, want float64) {
	t.Helper()
	if m.Reading.Value == nil || *m.Reading.Value != want || m.Reading.Unavailable != "" {
		t.Fatalf("%s reading = %+v, want %v", m.Name, m.Reading, want)
	}
}

func assertMeasuredAt(t *testing.T, m metrics.Measurement, want time.Time) {
	t.Helper()
	if m.Reading.Basis == nil || *m.Reading.Basis != domain.BasisMeasured || m.Reading.Freshness == nil || *m.Reading.Freshness != want {
		t.Fatalf("%s reading = %+v, want measured at %v", m.Name, m.Reading, want)
	}
}

func assertUnavailable(t *testing.T, m metrics.Measurement, reason string) {
	t.Helper()
	if m.Reading.Value != nil || m.Ratio != nil || !strings.Contains(m.Reading.Unavailable, reason) {
		t.Fatalf("%s = %+v, want unavailable with %q", m.Name, m, reason)
	}
}

func assertEvents(t *testing.T, m metrics.Measurement, want ...domain.ID) {
	t.Helper()
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(m.Evidence.EventIDs, want) {
		t.Fatalf("%s event evidence = %v, want %v", m.Name, m.Evidence.EventIDs, want)
	}
}
