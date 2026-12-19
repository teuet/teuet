package integration

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
)

func metric(t *testing.T, report metrics.Report, name metrics.Name) metrics.Measurement {
	t.Helper()
	for _, m := range report.Measurements {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("report missing %s", name)
	return metrics.Measurement{}
}

func checkRatio(t *testing.T, m metrics.Measurement, numerator, denominator int) {
	t.Helper()
	if m.Ratio == nil || *m.Ratio != (metrics.Ratio{Numerator: numerator, Denominator: denominator}) ||
		m.SampleSize != denominator || m.Reading.Unavailable != "" ||
		m.Reading.Basis == nil || *m.Reading.Basis != domain.BasisMeasured || m.Reading.Freshness == nil ||
		len(m.Evidence.EventIDs)+len(m.Evidence.ArtifactHashes) == 0 {
		t.Fatalf("%s wants %d/%d with measured basis and evidence: %+v", m.Name, numerator, denominator, m)
	}
	if denominator < metrics.MinSample && m.Reading.Value != nil {
		t.Fatalf("%s exposed a numeric value for a small cohort: %+v", m.Name, m)
	}
}

func (f *ledger) confirm(d domain.Dossier, key string) domain.Dossier {
	f.t.Helper()
	_, err := f.l0.RecordVerdict(f.t.Context(), owner, approval(d, key))
	check(f.t, err)
	d = f.dossier(d.ID)
	equal(f.t, "confirmed metric cohort entry", d.State, domain.DossierConfirmed)
	return d
}

// P0-46–49: confirm or exclude actual L0 dossiers, and keep evidence with the measurements.
func TestMetricCohorts(t *testing.T) {
	f := newLedger(t)
	ctx := t.Context()
	reporter := metrics.New(f.db, f.time, 0)
	empty, err := reporter.Report(ctx, domain.TimeRange{})
	check(t, err)
	for _, name := range []metrics.Name{
		metrics.ActiveCorrections, metrics.ReportedDefectRate, metrics.HumanInterventions,
		metrics.AskResponseMedian, metrics.AskResponseP95, metrics.LinkageRate, metrics.BackfillRate, metrics.ExpiredRate,
	} {
		m := metric(t, empty, name)
		unavailable(t, string(name), m.Reading)
		equal(t, string(name)+" missing ratio", m.Ratio, nil)
	}
	equal(t, "core object count", readValue(t, "core objects", metric(t, empty, metrics.CoreObjectCount).Reading), 5.0)

	old := make([]domain.ID, 0, 2)
	for _, label := range []string{"mature-defect", "mature-clean"} {
		d := f.confirm(f.deliver(f.create(f.draft(label)), label), label)
		old = append(old, d.ID)
	}
	f.time.at = epoch.Add(5 * 24 * time.Hour)
	check(t, f.l0.ReportDefect(ctx, owner, kernel.DefectReport{DossierID: old[0]}))
	equal(t, "defect does not reopen confirmation", f.dossier(old[0]).State, domain.DossierConfirmed)

	f.time.at = epoch.Add(39 * 24 * time.Hour)
	var recent []domain.ID
	for _, label := range []string{"recent-corrected", "recent-annotated", "recent-straightthrough"} {
		d := f.create(f.draft(label))
		switch label {
		case "recent-corrected":
			result, err := f.l0.ApplySteer(ctx, owner, goalRequest(d, domain.IntentDraft{Goal: "Use the corrected evidence brief"}))
			check(t, err)
			equal(t, "corrective steer", result.Outcome, steer.Applied)
			d = f.dossier(d.ID)
		case "recent-annotated":
			note := "Context for the field reviewer"
			result, err := f.l0.ApplySteer(ctx, owner, steer.Request{
				DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
				Payload: domain.SteerPayload{Note: &note},
			})
			check(t, err)
			equal(t, "append-only note", result.Outcome, steer.Applied)
		}
		delivered := f.deliver(d, label)
		if label == "recent-straightthrough" {
			ask := openAsk(f, delivered, f.time.Now().Add(5*time.Minute))
			f.time.at = f.time.at.Add(time.Minute)
			req := approval(delivered, label)
			req.AskID = &ask.ID
			verdict, err := f.l0.RecordVerdict(ctx, owner, req)
			check(t, err)
			answered, err := f.l0.Ask(ctx, ask.ID)
			check(t, err)
			if answered.State != domain.AskAnswered || answered.AnswerVerdict == nil || *answered.AnswerVerdict != verdict.ID {
				t.Fatalf("verdict did not answer the Ask in the same command: %+v", answered)
			}
			equal(t, "Ask-answer verdict confirms", f.dossier(d.ID).State, domain.DossierConfirmed)
		} else {
			f.confirm(delivered, label)
		}
		recent = append(recent, d.ID)
	}
	unconfirmed := f.deliver(f.create(f.draft("Leave delivery unconfirmed")), "unconfirmed deployment")
	timeout := openAsk(f, unconfirmed, f.time.Now().Add(3*time.Minute))
	f.time.at = timeout.Deadline
	check(t, f.l0.Sweep(ctx))
	timedOut, err := f.l0.Ask(ctx, timeout.ID)
	check(t, err)
	equal(t, "Ask timeout state", timedOut.State, domain.AskTimedOut)
	equal(t, "safe timeout leaves delivery unconfirmed", f.dossier(unconfirmed.ID).State, domain.DossierDelivered)

	f.time.at = epoch.Add(40 * 24 * time.Hour)
	// These writes occur on the exclusive window boundary.
	boundary := f.confirm(f.deliver(f.create(f.draft("Confirm at the boundary")), "boundary deployment"), "boundary")
	equal(t, "boundary confirmation timestamp", *boundary.ConfirmedAt, f.time.Now())

	report, err := reporter.Report(ctx, domain.TimeRange{})
	check(t, err)
	equal(t, "read contract", report.ContractVersion, domain.ReadContractVersion)
	equal(t, "metric definition", report.MetricDefVer, metrics.DefinitionVersion)
	equal(t, "window starts 28 days ago", report.Window.From, f.time.Now().Add(-metrics.Window))
	equal(t, "window end is exclusive", report.Window.To, f.time.Now())
	equal(t, "human confirmation breakdown", report.ConfirmedByBasis[domain.ConfirmHuman], 3)
	for _, tc := range []struct {
		name metrics.Name
		num  int
		ids  []domain.ID
	}{
		{metrics.ActiveCorrections, 1, recent},
		{metrics.HumanInterventions, 5, recent},
		{metrics.ReportedDefectRate, 1, old},
	} {
		t.Run(string(tc.name), func(t *testing.T) {
			m := metric(t, report, tc.name)
			checkRatio(t, m, tc.num, len(tc.ids))
			if !slices.Equal(sorted(m.NamedDossiers), sorted(tc.ids)) {
				t.Fatalf("named cohort = %v, want %v", m.NamedDossiers, tc.ids)
			}
		})
	}
	for _, tc := range []struct {
		name metrics.Name
		want float64
	}{{metrics.AskResponseMedian, 120}, {metrics.AskResponseP95, 180}} {
		m := metric(t, report, tc.name)
		equal(t, string(tc.name), readValue(t, string(tc.name), m.Reading), tc.want)
		equal(t, "answered and timed-out Ask samples", m.SampleSize, 2)
		equal(t, "open and close evidence for each Ask", len(m.Evidence.EventIDs), 4)
	}
	pairedEvents(t, f.db)
}
