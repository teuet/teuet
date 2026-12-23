package integration

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
)

func TestM2CLIReadContract(t *testing.T) {
	t.Parallel()
	p := newCLI(t)
	f := newM2Fleet(t, p.home)

	d := f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Confirm the scoped response"}})
	finding := f.seedFinding(d, domain.FindingActed)
	f.advance(time.Minute)
	current := f.dossier(d.ID)
	result, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach, BaseRev: &current.Rev,
		Payload: domain.SteerPayload{Approach: new("Reuse the current response contract")},
	})
	check(t, err)
	equal(t, "human correction recorded", result.Outcome, steer.Applied)
	d = f.delivered(f.dossier(d.ID), domain.DossierConfirmed)

	root := f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Unblock the next change"}})
	waiter := f.create(domain.DossierDraft{
		KRID: f.newKR("Dependent change"), Intent: domain.IntentDraft{Goal: "Use the prerequisite"}, DependsOn: []domain.ID{root.ID},
	})
	f.advance(15 * time.Minute)
	equal(t, "fixture open detector count", len(f.detectorAlerts()), 1)
	events := pairedEvents(t, f.db)
	rootEvent := revisionEvent(t, events, root).EventID
	knownEvents := make(map[domain.ID]bool)
	for _, event := range events {
		knownEvents[event.EventID] = true
	}
	window := m2Window(f.clock.Now())
	p.start("50ms")

	for _, tc := range []struct {
		name   string
		args   []string
		text   []string
		verify func(*testing.T, []byte)
	}{
		{"goals", []string{"goals"}, []string{"Goals", "Critical path", "Wait chains"}, func(t *testing.T, raw []byte) {
			view := decodeJSON[domain.GoalsView](t, raw)
			// Evidence on the view itself is a count and digest, never the id list (live-budget
			// requirement 1): the ids come from the scoped evidence read instead.
			if n := len(view.Evidence.EventIDs) + len(view.Evidence.ArtifactHashes); n != 0 {
				t.Fatalf("Goals evidence carries %d raw ids, want a count and digest only", n)
			}
			if view.Evidence.EventCount == 0 {
				t.Fatal("Goals evidence lost its count along with the id list")
			}
			evidenceRaw := p.runJSON("evidence", "goals")
			evidence := decodeJSON[domain.Evidence](t, evidenceRaw)
			if !slices.Contains(evidence.EventIDs, rootEvent) {
				t.Fatalf("goals evidence read does not link to prerequisite event %s", rootEvent)
			}
			if !slices.Contains(view.CriticalPath, root.ID) || !slices.Contains(view.CriticalPath, waiter.ID) {
				t.Fatalf("critical path missed cross-KR dependency: %v", view.CriticalPath)
			}
			equal(t, "wait chain", slices.ContainsFunc(view.WaitChains, func(chain domain.WaitChain) bool {
				return chain.DossierID == waiter.ID && chain.RootBlocker == root.ID
			}), true)
		}},
		{"efficiency", []string{"efficiency", "--from", window.From.Format(time.RFC3339), "--to", window.To.Format(time.RFC3339)},
			[]string{"Audit health (paired)", "precision:", "catch_rate:", "findings_per_100:", "wrong_share:", "1/1 (small sample)", string(d.ID), "unavailable ("},
			func(t *testing.T, raw []byte) {
				view := decodeJSON[domain.EfficiencyView](t, raw)
				for _, row := range []domain.MetricReading{view.AuditHealth.Precision, view.AuditHealth.CatchRate} {
					checkMetricRatio(t, row, 1, 1, d.ID)
					equal(t, row.Name+" fractional representation", row.Reading.Value == nil, true)
					equal(t, row.Name+" sample size", row.SampleSize, 1)
					if len(row.Evidence.EventIDs) == 0 {
						t.Fatalf("%s missing drill-down evidence", row.Name)
					}
					for _, id := range row.Evidence.EventIDs {
						equal(t, "metric evidence joins audit event", knownEvents[id], true)
					}
				}
				_ = readValue(t, "findings per 100 dossiers", view.AuditHealth.FindingsPer100Dossiers)
				unavailable(t, "no mature confirmed cohort", metricByName(t, view.Primary, metrics.ReportedDefectRate).Reading)
			}},
		{"evolution", []string{"evolution"}, []string{"Evolution", "router-v1", "policy-v1", "Forbidden zone"}, func(t *testing.T, raw []byte) {
			view := decodeJSON[domain.EvolutionView](t, raw)
			if view.ActiveRouter == nil || view.ActivePolicy == nil || len(view.Evidence.EventIDs) == 0 {
				t.Fatalf("missing genome versions or their evidence: %+v", view)
			}
			equal(t, "router version", view.ActiveRouter.Label, "router-v1")
			equal(t, "policy version", view.ActivePolicy.Label, "policy-v1")
			equal(t, "protected eval sets", slices.Contains(view.ForbiddenZone, "eval_cases"), true)
		}},
		{"now", []string{"now"}, []string{"Now", "detectors"}, func(t *testing.T, raw []byte) {
			view := decodeJSON[struct {
				Waiting        domain.Reading[[]domain.DossierWait] `json:"waiting"`
				DetectorAlerts domain.Reading[int]                  `json:"detector_alerts"`
			}](t, raw)
			waiting := readValue(t, "waiting dossiers", view.Waiting)
			equal(t, "waiting dossier links to evidence", slices.ContainsFunc(waiting, func(row domain.DossierWait) bool {
				return row.DossierID == waiter.ID && len(row.Evidence.EventIDs) > 0
			}), true)
			_ = readValue(t, "detector count", view.DetectorAlerts)
		}},
		{"dossier show", []string{"dossier", "show", string(d.ID)}, []string{"Dossier", "Confirm the scoped response", "confirmed"}, func(t *testing.T, raw []byte) {
			view := decodeJSON[struct {
				Evidence domain.Evidence       `json:"evidence"`
				Findings []domain.AuditFinding `json:"findings"`
				Runs     []struct {
					Tokens domain.Reading[int64] `json:"tokens"`
				} `json:"runs"`
			}](t, raw)
			equal(t, "dossier run count", len(view.Runs), 1)
			equal(t, "dossier findings", len(view.Findings), 1)
			equal(t, "dossier finding ID", view.Findings[0].ID, finding.ID)
			unavailable(t, "dossier run tokens", view.Runs[0].Tokens)
			if !slices.Contains(view.Evidence.ArtifactHashes, d.Delivery.ArtifactSHA256) || len(view.Evidence.EventIDs) == 0 {
				t.Fatalf("dossier evidence missing delivery or audit links: %+v", view.Evidence)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := p.runJSON(tc.args...)
			header := decodeJSON[struct {
				Version int `json:"contract_version"`
			}](t, raw)
			equal(t, "JSON read contract version", header.Version, domain.ReadContractVersion)
			tc.verify(t, raw)
			out := string(p.run(append([]string{"--text"}, tc.args...)...))
			for _, want := range tc.text {
				if !strings.Contains(out, want) {
					t.Fatalf("text output missing %q:\n%s", want, out)
				}
			}
		})
	}
}
