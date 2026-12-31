package metrics_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestDefectCohort(t *testing.T) {
	start := now.Add(-58 * day)
	from := now.Add(-28 * day)
	dossiers := []domain.Dossier{
		confirmed("at-start", start, domain.ConfirmHuman),
		confirmed("before-start", start.Add(-time.Microsecond), domain.ConfirmHuman),
		confirmed("with-defects", now.Add(-40*day), domain.ConfirmProbe),
		confirmed("at-maturity", now.Add(-30*day), domain.ConfirmHuman),
		confirmed("immature", now.Add(-30*day+time.Microsecond), domain.ConfirmHuman),
		confirmed("current", now.Add(-day), domain.ConfirmHuman),
	}
	for _, state := range []domain.DossierState{
		domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered, domain.DossierCancelled, domain.DossierParked,
	} {
		dossiers = append(dossiers, domain.Dossier{ID: domain.ID(state), State: state})
	}
	confirmedAt := now.Add(-40 * day)
	defectEnd := confirmedAt.Add(30 * day)
	defect := func(id, dossier domain.ID, at time.Time) domain.AuditRow {
		return domain.AuditRow{EventID: id, EntityKind: domain.EntityDossier, EntityID: dossier, DossierID: &dossier, Kind: domain.EventDefectReported, At: at}
	}
	fixture := &reader{dossiers: dossiers, events: []domain.AuditRow{
		transition("confirmed-start", "at-start", domain.DossierConfirmed, start),
		transition("confirmed-with-defects", "with-defects", domain.DossierConfirmed, confirmedAt),
		transition("confirmed-maturity", "at-maturity", domain.DossierConfirmed, now.Add(-30*day)),
		defect("start-late", "at-start", start.Add(30*day)),
		defect("pre-confirmation", "with-defects", confirmedAt.Add(-time.Microsecond)),
		defect("same-clock", "with-defects", confirmedAt),
		defect("in-follow-up", "with-defects", confirmedAt.Add(5*day)),
		defect("last-in-follow-up", "with-defects", defectEnd.Add(-time.Microsecond)),
		defect("late", "with-defects", defectEnd),
		defect("out-of-cohort", "before-start", start.Add(day)),
		defect("immature-defect", "immature", now.Add(-4*day)),
		defect("delivered-defect", "delivered", now.Add(-4*day)),
	}}
	for _, tc := range []struct {
		name          string
		window        domain.TimeRange
		confirmations []domain.ID
		mature        []domain.ID
		defective     int
		events        []domain.ID
	}{
		{
			"default shifted half-open window", domain.TimeRange{}, []domain.ID{"current"},
			[]domain.ID{"at-start", "with-defects"}, 1,
			[]domain.ID{"confirmed-start", "confirmed-with-defects", "same-clock", "in-follow-up", "last-in-follow-up"},
		},
		{
			"exactly mature by report time", domain.TimeRange{From: from, To: now.Add(day)}, []domain.ID{"current"},
			[]domain.ID{"at-maturity", "at-start", "with-defects"}, 1,
			[]domain.ID{"confirmed-maturity", "confirmed-start", "confirmed-with-defects", "same-clock", "in-follow-up", "last-in-follow-up"},
		},
		{
			"wider window includes older confirmations", domain.TimeRange{From: start, To: now},
			[]domain.ID{"at-maturity", "at-start", "current", "immature", "with-defects"},
			[]domain.ID{"at-start", "before-start", "with-defects"}, 2,
			[]domain.ID{"confirmed-start", "confirmed-with-defects", "out-of-cohort", "same-clock", "in-follow-up", "last-in-follow-up"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := read(t, fixture, tc.window)
			m := get(t, report, metrics.ActiveCorrections)
			assertRatio(t, m, 0, len(tc.confirmations))
			if !slices.Equal(m.NamedDossiers, tc.confirmations) {
				t.Fatalf("current cohort = %v, want %v", m.NamedDossiers, tc.confirmations)
			}
			m = get(t, report, metrics.ReportedDefectRate)
			assertRatio(t, m, tc.defective, len(tc.mature))
			if !slices.Equal(m.NamedDossiers, tc.mature) {
				t.Fatalf("mature cohort = %v, want %v", m.NamedDossiers, tc.mature)
			}
			assertEvents(t, m, tc.events...)
		})
	}

	t.Run("mature cohort with zero reported defects", func(t *testing.T) {
		fixture := &reader{dossiers: []domain.Dossier{confirmed("no-defect", now.Add(-40*day), domain.ConfirmProbe)}}
		m := get(t, read(t, fixture, domain.TimeRange{}), metrics.ReportedDefectRate)
		assertRatio(t, m, 0, 1)
	})
}

func TestAskResponseTimes(t *testing.T) {
	from := now.Add(-2 * day)
	for _, tc := range []struct {
		name      string
		durations []time.Duration
		median    float64
		p95       float64
	}{
		{"empty", nil, 0, 0},
		{"observed zero", []time.Duration{0}, 0, 0},
		{"odd and fractional seconds", []time.Duration{3 * time.Second, time.Millisecond, time.Second}, 1, 3},
		{"even", []time.Duration{8 * time.Second, 2 * time.Second}, 5, 8},
		{"nearest rank at twenty", ascendingSeconds(20), 10.5, 19},
		{"nearest rank above twenty", ascendingSeconds(21), 11, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &reader{asks: []domain.Ask{
				{ID: "withdrawn", State: domain.AskWithdrawn, OpenedAt: from.Add(-day), ClosedAt: &from},
				{ID: "outside-end", State: domain.AskTimedOut, OpenedAt: from, ClosedAt: &now},
				{ID: "outside-start", State: domain.AskAnswered, OpenedAt: from.Add(-day), ClosedAt: new(from.Add(-time.Microsecond))},
				{ID: "open", State: domain.AskOpen, OpenedAt: from},
			}}
			var wantEvents []domain.ID
			for i, duration := range tc.durations {
				id := domain.ID(fmt.Sprintf("ask-%02d", i))
				closeKind, state := domain.EventAskAnswered, domain.AskAnswered
				if i%2 != 0 {
					closeKind, state = domain.EventAskTimedOut, domain.AskTimedOut
				}
				opened := from.Add(-duration)
				fixture.asks = append(fixture.asks, domain.Ask{
					ID: id, State: state, OpenedAt: opened, ClosedAt: &from, DossierIDs: []domain.ID{"d2", "d1"},
				})
				fixture.events = append(fixture.events,
					domain.AuditRow{EventID: id + "-opened", EntityID: id, Kind: domain.EventAskOpened, At: opened},
					domain.AuditRow{EventID: id + "-closed", EntityID: id, Kind: closeKind, At: from},
				)
				wantEvents = append(wantEvents, id+"-opened", id+"-closed")
			}
			report := read(t, fixture, domain.TimeRange{From: from, To: now})
			for _, check := range []struct {
				name metrics.Name
				want float64
			}{{metrics.AskResponseMedian, tc.median}, {metrics.AskResponseP95, tc.p95}} {
				m := get(t, report, check.name)
				assertMeasuredAt(t, m, now)
				if len(tc.durations) == 0 {
					assertUnavailable(t, m, "no Asks answered or timed out")
					continue
				}
				assertValue(t, m, check.want)
				if m.SampleSize != len(tc.durations) || m.Ratio != nil || !slices.Equal(m.NamedDossiers, []domain.ID{"d1", "d2"}) {
					t.Fatalf("unexpected duration cohort: %+v", m)
				}
				assertEvents(t, m, wantEvents...)
			}
		})
	}
}

func ascendingSeconds(n int) []time.Duration {
	durations := make([]time.Duration, n)
	for i := range durations {
		durations[i] = time.Duration(i+1) * time.Second
	}
	return durations
}

// A reopened item escaped from the cohort of its first confirmation and stays there. Without a
// mature confirmation the reading says when the first one matures.
func TestDefectCohortFollowsFirstConfirmation(t *testing.T) {
	first := now.Add(-40 * day)
	reopened := domain.AuditRow{EventID: "reopened", EntityKind: domain.EntityDossier, EntityID: "back", DossierID: new(domain.ID("back")), Kind: domain.EventDossierReopened, At: first.Add(5 * day)}
	report := read(t, &reader{
		dossiers: []domain.Dossier{{ID: "back", State: domain.DossierRunning}, confirmed("again", now.Add(-day), domain.ConfirmProbe)},
		events: []domain.AuditRow{
			transition("confirmed-back", "back", domain.DossierConfirmed, first), reopened,
			transition("confirmed-again-first", "again", domain.DossierConfirmed, now.Add(-45*day)),
			transition("confirmed-again", "again", domain.DossierConfirmed, now.Add(-day)),
		},
	}, domain.TimeRange{})
	m := get(t, report, metrics.ReportedDefectRate)
	assertRatio(t, m, 1, 2)
	if !slices.Equal(m.NamedDossiers, []domain.ID{"again", "back"}) {
		t.Fatalf("mature cohort = %v", m.NamedDossiers)
	}

	young := now.Add(-20 * day)
	report = read(t, &reader{
		dossiers: []domain.Dossier{confirmed("young", young, domain.ConfirmProbe)},
		events:   []domain.AuditRow{transition("confirmed-young", "young", domain.DossierConfirmed, young)},
	}, domain.TimeRange{})
	assertUnavailable(t, get(t, report, metrics.ReportedDefectRate),
		metrics.ReasonCode("no_mature_confirmations", map[string]any{"days": 30, "from": young.Add(30 * day).Format(time.DateOnly)}))
}
