package metrics_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestLinkageCohort(t *testing.T) {
	first, end := now.Add(-14*day), now.Add(-7*day)
	oldestScan, recentScan := now.Add(-time.Hour), now.Add(-time.Minute)
	fixture := &reader{repos: []domain.Repository{
		{ID: "r2", LastScanAt: &recentScan},
		{ID: "r1", LastScanAt: &oldestScan},
	}, observations: []domain.Observation{
		{ID: "a", RepoID: "r1", GitOID: "same-oid", ObservedAt: first, AutoLinkedDossierID: new(domain.ID("d1")), ArtifactSHA256: "shared-hash"},
		{ID: "b", RepoID: "r2", GitOID: "same-oid", ObservedAt: first, AutoLinkedDossierID: new(domain.ID("d1")), ArtifactSHA256: "shared-hash"},
		{ID: "c", RepoID: "r1", GitOID: "other-oid", ObservedAt: first.Add(day), ArtifactSHA256: "other-hash"},
		{ID: "d", RepoID: "r1", GitOID: "open-oid", ObservedAt: end.Add(-time.Microsecond), ArtifactSHA256: "open-hash"},
		{ID: "too-early", RepoID: "r1", ObservedAt: first.Add(-time.Microsecond), ArtifactSHA256: "excluded-before"},
		{ID: "too-late", RepoID: "r2", ObservedAt: end, AutoLinkedDossierID: new(domain.ID("d3")), ArtifactSHA256: "excluded-end"},
	}}
	for _, obs := range fixture.observations {
		fixture.events = append(fixture.events, domain.AuditRow{EventID: "observed-" + obs.ID, EntityID: obs.ID, Kind: domain.EventObservationRecorded, At: obs.ObservedAt})
	}
	fixture.events = append(fixture.events,
		domain.AuditRow{EventID: "scan-r1", EntityID: "r1", Kind: domain.EventRepoScanned, At: oldestScan},
		domain.AuditRow{EventID: "scan-r2", EntityID: "r2", Kind: domain.EventRepoScanned, At: recentScan},
		domain.AuditRow{EventID: "stale-scan", EntityID: "r1", Kind: domain.EventRepoScanned, At: oldestScan.Add(-day)},
	)
	report := read(t, fixture, domain.TimeRange{From: first, To: end})
	if !slices.Equal(report.RepoIDs, []domain.ID{"r1", "r2"}) {
		t.Fatalf("registered source IDs = %v", report.RepoIDs)
	}
	if len(report.Repositories) != 2 ||
		report.Repositories[0].RepoID != "r1" || report.Repositories[0].LastSuccess.Value == nil || !report.Repositories[0].LastSuccess.Value.Equal(oldestScan) ||
		report.Repositories[1].RepoID != "r2" || report.Repositories[1].LastSuccess.Value == nil || !report.Repositories[1].LastSuccess.Value.Equal(recentScan) {
		t.Fatalf("per-repository scan freshness = %+v", report.Repositories)
	}
	m := get(t, report, metrics.LinkageRate)
	assertRatio(t, m, 2, 4)
	assertMeasuredAt(t, m, oldestScan)
	if !slices.Equal(m.ObservationIDs, []domain.ID{"a", "b", "c", "d"}) || !slices.Equal(m.NamedDossiers, []domain.ID{"d1"}) {
		t.Fatalf("unexpected observation cohort: %+v", m)
	}
	if !slices.Equal(m.Evidence.ArtifactHashes, []domain.Hash{"open-hash", "other-hash", "shared-hash"}) {
		t.Fatalf("evidence hashes = %v", m.Evidence.ArtifactHashes)
	}
	assertEvents(t, m, "observed-a", "observed-b", "observed-c", "observed-d", "scan-r1", "scan-r2")
}

func TestLinkageMissingInputs(t *testing.T) {
	lastScan := now.Add(-time.Minute)
	scanned := domain.Repository{ID: "r1", LastScanAt: &lastScan}
	for _, tc := range []struct {
		name      string
		fixture   reader
		reason    string
		freshness time.Time
	}{
		{"no sources", reader{}, "no registered Git repositories", now},
		{"unscanned source with partial coverage", reader{repos: []domain.Repository{scanned, {ID: "r2"}}}, "no successful scan for registered repositories [r2]", lastScan},
		{"scanned without commits", reader{repos: []domain.Repository{scanned}}, metrics.ReasonCode("no_window_observations", nil), lastScan},
		{"only excluded fleet commits", reader{repos: []domain.Repository{scanned}, observations: []domain.Observation{
			{ID: "worker", RepoID: "r1", Ref: "refs/heads/fleet/d1/r1", ObservedAt: now.Add(-day)},
		}}, metrics.ReasonCode("no_window_observations_fleet_excluded", nil), lastScan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := read(t, &tc.fixture, domain.TimeRange{})
			if len(report.Repositories) != len(tc.fixture.repos) {
				t.Fatalf("report repositories = %+v, want %d entries", report.Repositories, len(tc.fixture.repos))
			}
			if tc.name == "unscanned source with partial coverage" {
				r1, r2 := report.Repositories[0], report.Repositories[1]
				if r1.RepoID != "r1" || r1.LastSuccess.Value == nil || !r1.LastSuccess.Value.Equal(lastScan) ||
					r2.RepoID != "r2" || r2.LastSuccess.Value != nil || r2.LastSuccess.Unavailable == "" ||
					r2.LastSuccess.Freshness == nil || !r2.LastSuccess.Freshness.Equal(now) {
					t.Fatalf("partial coverage repository freshness = %+v", report.Repositories)
				}
			}
			m := get(t, report, metrics.LinkageRate)
			assertMeasuredAt(t, m, tc.freshness)
			assertUnavailable(t, m, tc.reason)
		})
	}
}

func TestLinkageExcludesFleetOnlyObservations(t *testing.T) {
	lastScan := now.Add(-time.Minute)
	firstSeen := now.Add(-day)
	const fleetRef = "refs/heads/fleet/d1/r1"
	report := read(t, &reader{
		repos: []domain.Repository{{ID: "r1", LastScanAt: &lastScan}},
		observations: []domain.Observation{
			{ID: "worker", RepoID: "r1", Ref: fleetRef, ObservedAt: firstSeen, ArtifactSHA256: "worker-hash"},
			{ID: "linked", RepoID: "r1", Ref: fleetRef, ObservedAt: firstSeen, ArtifactSHA256: "linked-hash", AutoLinkedDossierID: new(domain.ID("d1"))},
			{ID: "ordinary", RepoID: "r1", Ref: "refs/heads/main", ObservedAt: firstSeen, ArtifactSHA256: "ordinary-hash"},
		},
	}, domain.TimeRange{})
	assertRatio(t, get(t, report, metrics.LinkageRate), 1, 2)
}

func TestLinkageExcludesDeliveredCommits(t *testing.T) {
	lastScan, seen := now.Add(-time.Minute), now.Add(-day)
	merged, pending := strings.Repeat("a", 40), strings.Repeat("b", 40)
	report := read(t, &reader{
		repos: []domain.Repository{{ID: "r1", LastScanAt: &lastScan}},
		observations: []domain.Observation{
			{ID: "merged", RepoID: "r1", GitOID: merged, ObservedAt: seen},
			{ID: "earlier", RepoID: "r1", ArtifactSHA256: "earlier-commit", ObservedAt: seen},
			{ID: "outside", RepoID: "r1", ArtifactSHA256: "outside-commit", ObservedAt: seen},
			{ID: "pending", RepoID: "r1", GitOID: pending, ObservedAt: seen},
			{ID: "linked", RepoID: "r1", ObservedAt: seen, AutoLinkedDossierID: new(domain.ID("d1"))},
		},
		events: []domain.AuditRow{
			{Kind: domain.EventRunCompleted, At: seen, Detail: domain.EventDetail{
				ArtifactHashes: []domain.Hash{"manifest"},
				Changes:        []domain.FieldChange{{Field: "repo_deliveries", After: []byte(`[{"RepoID":"r1","CommitSHA256":"earlier-commit"}]`)}},
			}},
			{Kind: domain.EventDossierStateChanged, At: seen, Detail: domain.EventDetail{
				ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{"manifest"},
			}},
			{Kind: domain.EventDossierStateChanged, At: seen, Detail: domain.EventDetail{
				ReasonCode: "external_commit", ArtifactHashes: []domain.Hash{"outside-commit"},
			}},
		},
		effects: []domain.SideEffect{
			{OpID: "op-1", State: domain.SideEffectCommitted, ResultRef: merged},
			{OpID: "op-2", State: domain.SideEffectOutcomeUnknown, ResultRef: pending},
		},
	}, domain.TimeRange{})
	assertRatio(t, get(t, report, metrics.LinkageRate), 1, 2)
}

// A landing is a commit of its item whether or not L0 can scan the repository. Without a scan
// the counts of two successive landings say how many commits arrived outside an item.
func TestLinkageCountsLandings(t *testing.T) {
	scan := now.Add(-2 * day)
	oid := func(c string) string { return strings.Repeat(c, 40) }
	landing := func(op, dossier, result string, at time.Time, reason string, count string) (domain.SideEffect, domain.AuditRow) {
		row := domain.AuditRow{EventID: domain.ID("committed-" + op), EntityID: domain.ID(op), Kind: domain.EventSideEffectCommitted, At: at}
		if count != "" {
			row.Detail.Changes = []domain.FieldChange{{Field: domain.LandingCountField, After: []byte(count)}}
		}
		return domain.SideEffect{OpID: domain.Hash(op), DossierID: domain.ID(dossier), State: domain.SideEffectCommitted, ResultRef: result, Reason: reason, UpdatedAt: at}, row
	}
	fixture := &reader{
		repos: []domain.Repository{{ID: "unscanned"}, {ID: "scanned", LastScanAt: &scan}},
		observations: []domain.Observation{
			{ID: "result", RepoID: "scanned", GitOID: oid("5"), ObservedAt: now.Add(-3 * day)},
			{ID: "bound", RepoID: "scanned", GitOID: oid("6"), ObservedAt: now.Add(-3 * day), AutoLinkedDossierID: new(domain.ID("d6"))},
			{ID: "by-hand", RepoID: "scanned", GitOID: oid("7"), ObservedAt: now.Add(-3 * day)},
		},
	}
	for _, l := range []struct {
		op, dossier, result string
		at                  time.Time
		reason, count       string
	}{
		{"old", "d0", oid("0"), now.Add(-40 * day), "", `{"repo_id":"unscanned","branch":"refs/heads/main","height":10,"added":1}`},
		{"first", "d1", oid("1"), now.Add(-5 * day), "", `{"repo_id":"unscanned","branch":"refs/heads/main","height":11,"added":1}`},  // follows old directly
		{"second", "d2", oid("2"), now.Add(-4 * day), "", `{"repo_id":"unscanned","branch":"refs/heads/main","height":16,"added":2}`}, // three commits by hand before it
		{"uncounted", "d3", oid("3"), now.Add(-3 * day), "", ""},                                                                      // an older node reported no count
		{"present", "d4", oid("4"), now.Add(-3 * day), domain.SideEffectAlreadyPresent, ""},
		{"seen", "d5", oid("5"), now.Add(-3 * day), "", `{"repo_id":"scanned","branch":"refs/heads/main","height":9,"added":1}`},
		{"linked", "d6", oid("6"), now.Add(-3 * day), "", `{"repo_id":"scanned","branch":"refs/heads/main","height":12,"added":1}`}, // the scan saw the two between
	} {
		effect, row := landing(l.op, l.dossier, l.result, l.at, l.reason, l.count)
		fixture.effects, fixture.events = append(fixture.effects, effect), append(fixture.events, row)
	}
	m := get(t, read(t, fixture, domain.TimeRange{}), metrics.LinkageRate)
	// Linked: first, second, uncounted, seen and the bound commit. Outside: three by hand on the
	// unscanned branch and the one the scan observed.
	assertRatio(t, m, 5, 9)
	if !slices.Equal(m.NamedDossiers, []domain.ID{"d1", "d2", "d3", "d5", "d6"}) {
		t.Fatalf("named items = %v", m.NamedDossiers)
	}
}

func TestLinkageBaselineExclusion(t *testing.T) {
	lastScan := now.Add(-time.Minute)
	scanned := domain.Repository{ID: "r1", LastScanAt: &lastScan}

	t.Run("only baseline commits yields unavailable with exclusion count (K7)", func(t *testing.T) {
		fx := &reader{
			repos: []domain.Repository{scanned},
			observations: []domain.Observation{
				{ID: "b1", RepoID: "r1", ObservedAt: now.Add(-day), ArtifactSHA256: "h1", Baseline: true},
				{ID: "b2", RepoID: "r1", ObservedAt: now.Add(-day), ArtifactSHA256: "h2", Baseline: true},
			},
		}
		report := read(t, fx, domain.TimeRange{})
		if report.BaselineExcluded != 2 || report.BaselineExclusionReason == "" {
			t.Fatalf("baseline exclusion = (%d, %q), want (2, non-empty)", report.BaselineExcluded, report.BaselineExclusionReason)
		}
		wantReason := metrics.ReasonCode("no_window_observations_baseline_excluded", map[string]any{"excluded": 2})
		assertUnavailable(t, get(t, report, metrics.LinkageRate), wantReason)
	})

	t.Run("baseline commits excluded from denominator alongside in-window observations", func(t *testing.T) {
		fx := &reader{
			repos: []domain.Repository{scanned},
			observations: []domain.Observation{
				{ID: "b1", RepoID: "r1", ObservedAt: now.Add(-day), ArtifactSHA256: "h1", Baseline: true},
				{ID: "linked", RepoID: "r1", ObservedAt: now.Add(-day), AutoLinkedDossierID: new(domain.ID("d1")), ArtifactSHA256: "h2"},
				{ID: "ordinary", RepoID: "r1", ObservedAt: now.Add(-day), ArtifactSHA256: "h3"},
			},
		}
		report := read(t, fx, domain.TimeRange{})
		if report.BaselineExcluded != 1 || report.BaselineExclusionReason == "" {
			t.Fatalf("baseline exclusion = (%d, %q), want (1, non-empty)", report.BaselineExcluded, report.BaselineExclusionReason)
		}
		assertRatio(t, get(t, report, metrics.LinkageRate), 1, 2)
	})
}
