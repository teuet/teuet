package metrics_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestBypassCohort(t *testing.T) {
	first, end := now.Add(-14*day), now.Add(-7*day)
	oldestScan, recentScan := now.Add(-time.Hour), now.Add(-time.Minute)
	fixture := &reader{repos: []domain.Repository{
		{ID: "r2", LastScanAt: &recentScan},
		{ID: "r1", LastScanAt: &oldestScan},
	}, observations: []domain.Observation{
		{ID: "a", RepoID: "r1", GitOID: "same-oid", ObservedAt: first, AutoLinkedDossierID: new(domain.ID("d1")), ArtifactSHA256: "shared-hash"},
		{ID: "b", RepoID: "r2", GitOID: "same-oid", ObservedAt: first, AutoLinkedDossierID: new(domain.ID("d1")), ArtifactSHA256: "shared-hash"},
		{ID: "c", RepoID: "r1", GitOID: "other-oid", ObservedAt: first.Add(day), ArtifactSHA256: "claimed-hash"},
		{ID: "d", RepoID: "r1", GitOID: "open-oid", ObservedAt: end.Add(-time.Microsecond), ArtifactSHA256: "open-hash"},
		{ID: "too-early", RepoID: "r1", ObservedAt: first.Add(-time.Microsecond), ArtifactSHA256: "excluded-before"},
		{ID: "too-late", RepoID: "r2", ObservedAt: end, AutoLinkedDossierID: new(domain.ID("d3")), ArtifactSHA256: "excluded-end"},
	}, items: []domain.UnclaimedWork{
		{ID: "uc", ObservationID: "c", State: domain.UnclaimedClaimed, ClaimedDossierID: new(domain.ID("d2")), ResolvedAt: new(now.Add(-5 * day))},
		{ID: "ud", ObservationID: "d", State: domain.UnclaimedOpen, ExpiresAt: now.Add(-time.Microsecond)},
		{ID: "excluded", ObservationID: "too-early", State: domain.UnclaimedExpired, ResolvedAt: new(first.Add(day))},
	}}
	for _, obs := range fixture.observations {
		fixture.events = append(fixture.events, domain.AuditRow{EventID: "observed-" + obs.ID, EntityID: obs.ID, Kind: domain.EventObservationRecorded, At: obs.ObservedAt})
	}
	fixture.events = append(fixture.events,
		domain.AuditRow{EventID: "scan-r1", EntityID: "r1", Kind: domain.EventRepoScanned, At: oldestScan},
		domain.AuditRow{EventID: "scan-r2", EntityID: "r2", Kind: domain.EventRepoScanned, At: recentScan},
		domain.AuditRow{EventID: "stale-scan", EntityID: "r1", Kind: domain.EventRepoScanned, At: oldestScan.Add(-day)},
		domain.AuditRow{EventID: "claim-c", EntityID: "uc", Kind: domain.EventUnclaimedClaimed, At: *fixture.items[0].ResolvedAt},
	)
	for _, tc := range []struct {
		name    string
		expired bool
	}{
		{"P0-48 rates with open work and measured zero expiry", false},
		{"P0-43 expiry after a cohort closes", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caseFixture := *fixture
			wantExpired := 0
			if tc.expired {
				caseFixture.items = slices.Clone(fixture.items)
				caseFixture.items[1].State = domain.UnclaimedExpired
				caseFixture.items[1].ResolvedAt = &now
				caseFixture.events = append(slices.Clone(fixture.events), domain.AuditRow{
					EventID: "expiry-d", EntityID: "ud", Kind: domain.EventUnclaimedExpired, At: now,
				})
				wantExpired = 1
			}
			report := read(t, &caseFixture, domain.TimeRange{From: first, To: end})
			if !slices.Equal(report.RepoIDs, []domain.ID{"r1", "r2"}) {
				t.Fatalf("registered source IDs = %v", report.RepoIDs)
			}
			if len(report.Repositories) != 2 ||
				report.Repositories[0].RepoID != "r1" || report.Repositories[0].LastSuccess.Value == nil || !report.Repositories[0].LastSuccess.Value.Equal(oldestScan) ||
				report.Repositories[1].RepoID != "r2" || report.Repositories[1].LastSuccess.Value == nil || !report.Repositories[1].LastSuccess.Value.Equal(recentScan) {
				t.Fatalf("per-repository scan freshness = %+v", report.Repositories)
			}
			for _, check := range []struct {
				name  metrics.Name
				count int
			}{
				{metrics.LinkageRate, 2}, {metrics.BackfillRate, 1}, {metrics.ExpiredRate, wantExpired},
			} {
				m := get(t, report, check.name)
				assertRatio(t, m, check.count, 4)
				assertMeasuredAt(t, m, oldestScan)
				if !slices.Equal(m.ObservationIDs, []domain.ID{"a", "b", "c", "d"}) || !slices.Equal(m.NamedDossiers, []domain.ID{"d1", "d2"}) {
					t.Fatalf("unexpected observation cohort: %+v", m)
				}
				if !slices.Equal(m.Evidence.ArtifactHashes, []domain.Hash{"claimed-hash", "open-hash", "shared-hash"}) {
					t.Fatalf("%s evidence hashes = %v", m.Name, m.Evidence.ArtifactHashes)
				}
				wantEvents := []domain.ID{"observed-a", "observed-b", "observed-c", "observed-d", "scan-r1", "scan-r2"}
				if check.name == metrics.BackfillRate {
					wantEvents = append(wantEvents, "claim-c")
				}
				if check.name == metrics.ExpiredRate && tc.expired {
					wantEvents = append(wantEvents, "expiry-d")
				}
				assertEvents(t, m, wantEvents...)
			}
		})
	}
}

func TestBypassMissingInputs(t *testing.T) {
	lastScan := now.Add(-time.Minute)
	scanned := domain.Repository{ID: "r1", LastScanAt: &lastScan}
	obs := domain.Observation{ID: "linked", RepoID: "r1", ObservedAt: now.Add(-day), AutoLinkedDossierID: new(domain.ID("d1")), ArtifactSHA256: "linked-hash"}
	for _, tc := range []struct {
		name         string
		fixture      reader
		reason       string
		freshness    time.Time
		knownLinkage bool
	}{
		{"no sources", reader{}, "no registered Git repositories", now, false},
		{"unscanned source with partial coverage", reader{repos: []domain.Repository{scanned, {ID: "r2"}}, observations: []domain.Observation{obs}}, "no successful scan for registered repositories [r2]", now, false},
		{"scanned without commits", reader{repos: []domain.Repository{scanned}}, metrics.ReasonCode("no_window_observations", nil), lastScan, false},
		{"only excluded fleet commits", reader{repos: []domain.Repository{scanned}, observations: []domain.Observation{
			{ID: "worker", RepoID: "r1", Ref: "refs/heads/fleet/d1/r1", ObservedAt: now.Add(-day)},
		}}, metrics.ReasonCode("no_window_observations_fleet_excluded", nil), lastScan, false},
		{"missing unclaimed row", reader{repos: []domain.Repository{scanned}, observations: []domain.Observation{
			obs, {ID: "missing", RepoID: "r1", ObservedAt: now.Add(-day), ArtifactSHA256: "unclaimed-hash"},
		}}, "missing unclaimed-work record for observation missing", lastScan, true},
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
			for _, name := range []metrics.Name{metrics.LinkageRate, metrics.BackfillRate, metrics.ExpiredRate} {
				m := get(t, report, name)
				assertMeasuredAt(t, m, tc.freshness)
				if tc.knownLinkage && name == metrics.LinkageRate {
					assertRatio(t, m, 1, 2)
				} else {
					assertUnavailable(t, m, tc.reason)
				}
			}
		})
	}
}

func TestBypassExcludesFleetOnlyObservations(t *testing.T) {
	lastScan := now.Add(-time.Minute)
	firstSeen := now.Add(-day)
	const fleetRef = "refs/heads/fleet/d1/r1"
	for _, legacy := range []bool{false, true} {
		name := "no unclaimed row"
		if legacy {
			name = "expired legacy unclaimed row"
		}
		t.Run(name, func(t *testing.T) {
			fixture := &reader{
				repos: []domain.Repository{{ID: "r1", LastScanAt: &lastScan}},
				observations: []domain.Observation{
					{ID: "worker", RepoID: "r1", Ref: fleetRef, ObservedAt: firstSeen, ArtifactSHA256: "worker-hash"},
					{ID: "linked", RepoID: "r1", Ref: fleetRef, ObservedAt: firstSeen, ArtifactSHA256: "linked-hash", AutoLinkedDossierID: new(domain.ID("d1"))},
					{ID: "ordinary", RepoID: "r1", Ref: "refs/heads/main", ObservedAt: firstSeen, ArtifactSHA256: "ordinary-hash"},
				},
				items: []domain.UnclaimedWork{{ID: "u1", ObservationID: "ordinary", State: domain.UnclaimedClaimed}},
			}
			if legacy {
				fixture.items = append(fixture.items, domain.UnclaimedWork{ID: "u2", ObservationID: "worker", State: domain.UnclaimedExpired, ResolvedAt: &now})
			}
			report := read(t, fixture, domain.TimeRange{})
			assertRatio(t, get(t, report, metrics.ExpiredRate), 0, 2)
			assertRatio(t, get(t, report, metrics.BackfillRate), 1, 2)
			assertRatio(t, get(t, report, metrics.LinkageRate), 1, 2)
		})
	}
}

func TestBypassExcludesDeliveredCommits(t *testing.T) {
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
		items: []domain.UnclaimedWork{
			{ID: "u1", ObservationID: "merged", State: domain.UnclaimedOpen},
			{ID: "u2", ObservationID: "pending", State: domain.UnclaimedOpen},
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

func TestBypassBaselineExclusion(t *testing.T) {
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
		for _, name := range []metrics.Name{metrics.LinkageRate, metrics.BackfillRate, metrics.ExpiredRate} {
			assertUnavailable(t, get(t, report, name), wantReason)
		}
	})

	t.Run("baseline commits excluded from denominator alongside in-window observations", func(t *testing.T) {
		fx := &reader{
			repos: []domain.Repository{scanned},
			observations: []domain.Observation{
				{ID: "b1", RepoID: "r1", ObservedAt: now.Add(-day), ArtifactSHA256: "h1", Baseline: true},
				{ID: "linked", RepoID: "r1", ObservedAt: now.Add(-day), AutoLinkedDossierID: new(domain.ID("d1")), ArtifactSHA256: "h2"},
				{ID: "claimed", RepoID: "r1", ObservedAt: now.Add(-day), ArtifactSHA256: "h3"},
			},
			items: []domain.UnclaimedWork{
				{ID: "u1", ObservationID: "claimed", State: domain.UnclaimedClaimed, ClaimedDossierID: new(domain.ID("d2")), ResolvedAt: new(now.Add(-time.Hour))},
			},
		}
		report := read(t, fx, domain.TimeRange{})
		if report.BaselineExcluded != 1 || report.BaselineExclusionReason == "" {
			t.Fatalf("baseline exclusion = (%d, %q), want (1, non-empty)", report.BaselineExcluded, report.BaselineExclusionReason)
		}
		assertRatio(t, get(t, report, metrics.LinkageRate), 1, 2)
		assertRatio(t, get(t, report, metrics.BackfillRate), 1, 2)
		assertRatio(t, get(t, report, metrics.ExpiredRate), 0, 2)
	})
}
