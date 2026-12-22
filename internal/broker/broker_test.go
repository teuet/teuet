package broker

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var testNow = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

type seqIDs struct {
	mu sync.Mutex
	n  int
}

func (s *seqIDs) NewID() domain.ID {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return domain.ID(fmt.Sprintf("id-%d", s.n))
}

type fixedIDs struct{ id domain.ID }

func (f fixedIDs) NewID() domain.ID { return f.id }

func freshPool(id domain.ID, units int, at time.Time) domain.PoolSnapshot {
	at = domain.UTC(at)
	return domain.PoolSnapshot{
		ID:                id,
		Circuit:           domain.CircuitClosed,
		RemainingUnits:    domain.Measured(units, at),
		RemainingFraction: domain.Measured(1.0, at),
		LastProbeAt:       new(at),
		ProbeOK:           new(true),
		UpdatedAt:         at,
	}
}

func TestClassifyProbeCircuitOncePerIncident(t *testing.T) {
	ids := &seqIDs{}
	current := domain.PoolSnapshot{ID: "pool-a", NodeID: "node-1", Runtime: "fake", Circuit: domain.CircuitClosed}
	first := New(ids).ClassifyProbe(current, ProbeInput{
		PoolID: "pool-a", OK: false, ErrorClass: "auth", At: testNow,
	})
	if !first.CircuitOpened || first.CircuitClosed || first.ResolveAlert {
		t.Fatalf("first failure = %+v", first)
	}
	if first.RaiseAlertKind == nil || *first.RaiseAlertKind != domain.AlertCredentialInvalid {
		t.Fatalf("alert = %v", first.RaiseAlertKind)
	}
	if first.Snapshot.Circuit != domain.CircuitOpen || first.Snapshot.IncidentID != "id-1" {
		t.Fatalf("snapshot = %+v", first.Snapshot)
	}
	if first.Snapshot.ProbeOK == nil || *first.Snapshot.ProbeOK {
		t.Fatal("probe was not recorded as failed")
	}
	if ids.n != 1 {
		t.Fatalf("id calls = %d", ids.n)
	}

	second := New(ids).ClassifyProbe(first.Snapshot, ProbeInput{
		PoolID: "pool-a", OK: false, ErrorClass: " quota ", At: testNow.Add(time.Minute),
	})
	if second.CircuitOpened || second.CircuitClosed {
		t.Fatalf("quota failure changed circuit state: %+v", second)
	}
	if second.RaiseAlertKind == nil || *second.RaiseAlertKind != domain.AlertFailover {
		t.Fatalf("quota failure did not request failover: %+v", second)
	}
	if second.Snapshot.IncidentID != first.Snapshot.IncidentID || second.Snapshot.Circuit != domain.CircuitOpen {
		t.Fatalf("incident changed: %+v", second.Snapshot)
	}
	if ids.n != 1 {
		t.Fatalf("repeat minted an id: %d", ids.n)
	}

	closed := New(ids).ClassifyProbe(second.Snapshot, ProbeInput{
		PoolID: "pool-a", OK: true, RemainingUnits: new(3), CapacityUnits: new(4), At: testNow.Add(2 * time.Minute),
	})
	if !closed.CircuitClosed || !closed.ResolveAlert || closed.CircuitOpened || closed.RaiseAlertKind != nil {
		t.Fatalf("close = %+v", closed)
	}
	if closed.Snapshot.Circuit != domain.CircuitClosed || closed.Snapshot.IncidentID != "" || closed.Snapshot.RetryAt != nil {
		t.Fatalf("closed snapshot = %+v", closed.Snapshot)
	}
	if closed.Snapshot.RemainingUnits.Value == nil || *closed.Snapshot.RemainingUnits.Value != 3 {
		t.Fatalf("units = %+v", closed.Snapshot.RemainingUnits)
	}
	if closed.Snapshot.RemainingFraction.Value == nil || *closed.Snapshot.RemainingFraction.Value != 0.75 {
		t.Fatalf("fraction = %+v", closed.Snapshot.RemainingFraction)
	}
	if closed.Snapshot.RemainingFraction.Basis == nil || *closed.Snapshot.RemainingFraction.Basis != domain.BasisMeasured {
		t.Fatal("quota fraction was not measured")
	}
	if closed.Snapshot.ProbeOK == nil || !*closed.Snapshot.ProbeOK {
		t.Fatal("successful probe was not recorded")
	}

	reopened := New(ids).ClassifyProbe(closed.Snapshot, ProbeInput{
		PoolID: "pool-a", OK: false, ErrorClass: "AUTH", At: testNow.Add(3 * time.Minute),
	})
	if !reopened.CircuitOpened || reopened.Snapshot.IncidentID != "id-2" {
		t.Fatalf("new incident = %+v", reopened.Snapshot)
	}
	if reopened.RaiseAlertKind == nil || *reopened.RaiseAlertKind != domain.AlertCredentialInvalid {
		t.Fatalf("reopen alert = %v", reopened.RaiseAlertKind)
	}
}

func TestClassifyProbeClasses(t *testing.T) {
	cases := []struct {
		name  string
		class string
		alert domain.AlertKind
	}{
		{name: "empty", alert: domain.AlertCredentialInvalid},
		{name: "unknown", class: "vendor_blip", alert: domain.AlertCredentialInvalid},
		{name: "environment", class: "environment"},
		{name: "failure", class: "failure"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			units := 6
			at := testNow
			current := freshPool("pool-a", units, at)
			decision := New(&seqIDs{}).ClassifyProbe(current, ProbeInput{
				PoolID: "pool-a", OK: false, ErrorClass: tc.class, At: at.Add(time.Minute),
			})
			if decision.CircuitOpened != (tc.alert != "") {
				t.Fatalf("opened = %v", decision.CircuitOpened)
			}
			if tc.alert != "" {
				if decision.RaiseAlertKind == nil || *decision.RaiseAlertKind != tc.alert {
					t.Fatalf("alert = %v, want %s", decision.RaiseAlertKind, tc.alert)
				}
				if decision.Snapshot.Circuit != domain.CircuitOpen || decision.Snapshot.IncidentID == "" {
					t.Fatalf("snapshot = %+v", decision.Snapshot)
				}
			} else {
				if decision.RaiseAlertKind != nil || decision.Snapshot.Circuit != domain.CircuitClosed {
					t.Fatalf("non-incident changed the circuit: %+v", decision)
				}
				if decision.Snapshot.RemainingUnits.Value != nil || decision.Snapshot.RemainingUnits.Unavailable != "quota_probe_failed" {
					t.Fatalf("units = %+v", decision.Snapshot.RemainingUnits)
				}
			}
			if decision.Snapshot.ProbeOK == nil || *decision.Snapshot.ProbeOK {
				t.Fatal("failed probe recorded ok")
			}
		})
	}
}

func TestClassifyProbeQuotaRetryAndMissingUnits(t *testing.T) {
	ids := &seqIDs{}
	vendor := testNow.Add(4 * time.Minute)
	opened := New(ids).ClassifyProbe(domain.PoolSnapshot{ID: "pool-a"}, ProbeInput{
		PoolID: "pool-a", OK: false, ErrorClass: "quota", RetryAt: &vendor, At: testNow,
	})
	if !opened.CircuitOpened || opened.Snapshot.Circuit != domain.CircuitOpen || opened.Snapshot.IncidentID == "" ||
		opened.Snapshot.ProbeOK == nil || *opened.Snapshot.ProbeOK {
		t.Fatalf("quota failure = %+v", opened)
	}
	if opened.Snapshot.RetryAt == nil || !opened.Snapshot.RetryAt.Equal(domain.UTC(vendor)) {
		t.Fatalf("retry = %v", opened.Snapshot.RetryAt)
	}
	if opened.Snapshot.RemainingUnits.Value != nil || opened.Snapshot.RemainingUnits.Unavailable != "probe_omitted_units" {
		t.Fatalf("missing units = %+v", opened.Snapshot.RemainingUnits)
	}
	if opened.RaiseAlertKind == nil || *opened.RaiseAlertKind != domain.AlertFailover {
		t.Fatalf("alert = %v", opened.RaiseAlertKind)
	}

	kept := New(ids).ClassifyProbe(opened.Snapshot, ProbeInput{
		PoolID: "pool-a", OK: false, ErrorClass: "quota", At: testNow.Add(time.Minute),
	})
	if kept.Snapshot.RetryAt == nil || !kept.Snapshot.RetryAt.Equal(*opened.Snapshot.RetryAt) {
		t.Fatalf("retry changed on repeat: %v", kept.Snapshot.RetryAt)
	}
	if kept.CircuitOpened {
		t.Fatal("repeat quota opened a second circuit")
	}

	shorter := testNow.Add(3 * time.Minute)
	kept = New(ids).ClassifyProbe(kept.Snapshot, ProbeInput{
		PoolID: "pool-a", ErrorClass: "quota", RetryAt: &shorter, At: testNow.Add(time.Minute),
	})
	if kept.Snapshot.RetryAt == nil || !kept.Snapshot.RetryAt.Equal(vendor) {
		t.Fatalf("shorter retry shortened the open incident: %v", kept.Snapshot.RetryAt)
	}

	later := testNow.Add(10 * time.Minute)
	moved := New(ids).ClassifyProbe(kept.Snapshot, ProbeInput{
		PoolID: "pool-a", OK: false, ErrorClass: "quota", RetryAt: &later, At: testNow.Add(2 * time.Minute),
	})
	if moved.Snapshot.RetryAt == nil || !moved.Snapshot.RetryAt.Equal(domain.UTC(later)) {
		t.Fatalf("explicit retry = %v", moved.Snapshot.RetryAt)
	}

	synthesized := New(nil).ClassifyProbe(domain.PoolSnapshot{ID: "pool-b"}, ProbeInput{
		PoolID: "pool-b", OK: false, ErrorClass: "quota", RetryAt: new(testNow.Add(-time.Second)), At: testNow,
	})
	want := testNow.Add(New(nil).Backoff("pool-b", synthesized.Snapshot.IncidentID, 1))
	if synthesized.Snapshot.RetryAt == nil || !synthesized.Snapshot.RetryAt.Equal(want) {
		t.Fatalf("synthesized retry = %v, want %v", synthesized.Snapshot.RetryAt, want)
	}
}

func TestClassifyProbeOrderingIdentityAndCopy(t *testing.T) {
	models := []string{"mid"}
	repos := []domain.ID{"repo-1"}
	units := 4
	at := testNow
	current := freshPool("pool-a", units, at)
	current.Models = models
	current.AllowedRepos = repos
	current.NodeID = "node-1"

	mismatch := New(nil).ClassifyProbe(current, ProbeInput{PoolID: "pool-b", OK: false, ErrorClass: "auth", At: at.Add(time.Minute)})
	if mismatch.CircuitOpened || mismatch.Snapshot.ID != "pool-a" || mismatch.Snapshot.Circuit != domain.CircuitClosed {
		t.Fatalf("mismatch = %+v", mismatch)
	}

	stale := New(nil).ClassifyProbe(current, ProbeInput{PoolID: "pool-a", OK: false, ErrorClass: "auth", At: at.Add(-time.Microsecond)})
	if stale.CircuitOpened || stale.Snapshot.IncidentID != "" {
		t.Fatalf("stale probe applied: %+v", stale.Snapshot)
	}
	stale.Snapshot.Models[0] = "changed"
	*stale.Snapshot.RemainingUnits.Value = 0
	if models[0] != "mid" || *current.RemainingUnits.Value != units {
		t.Fatal("classified snapshot aliases the input")
	}

	sameInstant := New(&seqIDs{}).ClassifyProbe(current, ProbeInput{PoolID: "pool-a", OK: false, ErrorClass: "auth", At: at})
	if !sameInstant.CircuitOpened {
		t.Fatal("probe at the current instant was ignored")
	}

	negative := -3
	invalid := New(nil).ClassifyProbe(domain.PoolSnapshot{ID: "pool-a"}, ProbeInput{
		PoolID: "pool-a", OK: true, RemainingUnits: &negative, CapacityUnits: new(0), At: at,
	})
	if invalid.Snapshot.RemainingUnits.Unavailable != "probe_invalid_units" {
		t.Fatalf("invalid units = %+v", invalid.Snapshot.RemainingUnits)
	}
	if invalid.Snapshot.RemainingFraction.Unavailable != "probe_invalid_units" {
		t.Fatalf("invalid fraction = %+v", invalid.Snapshot.RemainingFraction)
	}

	one := 1
	noCap := New(nil).ClassifyProbe(domain.PoolSnapshot{ID: "pool-a"}, ProbeInput{
		PoolID: "pool-a", OK: true, RemainingUnits: &one, At: at,
	})
	if noCap.Snapshot.RemainingUnits.Value == nil || *noCap.Snapshot.RemainingUnits.Value != 1 {
		t.Fatalf("units = %+v", noCap.Snapshot.RemainingUnits)
	}
	if noCap.Snapshot.RemainingFraction.Unavailable != "capacity_unreported" || noCap.Snapshot.RemainingFraction.Value != nil {
		t.Fatalf("fraction = %+v", noCap.Snapshot.RemainingFraction)
	}
	if noCap.Snapshot.NodeID != "" || !reflect.DeepEqual(noCap.Snapshot.AllowedRepos, []domain.ID(nil)) {
		t.Fatalf("identity = %+v", noCap.Snapshot)
	}

	zero := 0
	measuredZero := New(nil).ClassifyProbe(domain.PoolSnapshot{ID: "pool-a"}, ProbeInput{
		PoolID: "pool-a", OK: true, RemainingUnits: &zero, CapacityUnits: new(4), At: at,
	})
	if measuredZero.Snapshot.RemainingUnits.Value == nil || *measuredZero.Snapshot.RemainingUnits.Value != 0 {
		t.Fatalf("measured zero = %+v", measuredZero.Snapshot.RemainingUnits)
	}
	if measuredZero.Snapshot.RemainingUnits.Unavailable != "" {
		t.Fatal("measured zero was marked unavailable")
	}
}

func TestClassifyProbeIncidentFallback(t *testing.T) {
	input := ProbeInput{PoolID: "pool-a", OK: false, ErrorClass: "auth", At: testNow}
	pool := domain.PoolSnapshot{ID: "pool-a"}
	fromNil := New(nil).ClassifyProbe(pool, input)
	fromEmpty := New(fixedIDs{}).ClassifyProbe(pool, input)
	if fromNil.Snapshot.IncidentID == "" || fromNil.Snapshot.IncidentID != fromEmpty.Snapshot.IncidentID {
		t.Fatalf("fallback ids = %q %q", fromNil.Snapshot.IncidentID, fromEmpty.Snapshot.IncidentID)
	}
	other := New(nil).ClassifyProbe(domain.PoolSnapshot{ID: "pool-a"}, ProbeInput{
		PoolID: "pool-a", OK: false, ErrorClass: "auth", At: testNow.Add(time.Second),
	})
	if other.Snapshot.IncidentID == fromNil.Snapshot.IncidentID {
		t.Fatal("distinct probe times shared an incident id")
	}
}

func TestSnapshotFreshnessSortAndCopy(t *testing.T) {
	units := 7
	models := []string{"mid"}
	probed := testNow
	fresh := freshPool("pool-b", units, probed)
	fresh.Models = models
	fresh.Circuit = domain.CircuitOpen
	fresh.IncidentID = "inc-1"
	retry := probed.Add(time.Hour)
	fresh.RetryAt = &retry
	staleSource := freshPool("pool-a", units, probed)
	missing := domain.PoolSnapshot{ID: "pool-c", Circuit: domain.CircuitClosed, RemainingUnits: domain.Measured(units, probed)}

	view := New(nil).Snapshot([]domain.PoolSnapshot{fresh, staleSource, missing}, probed.Add(ProbeInterval-time.Microsecond))
	if len(view) != 3 || view[0].ID != "pool-a" || view[1].ID != "pool-b" || view[2].ID != "pool-c" {
		t.Fatalf("order = %+v", []domain.ID{view[0].ID, view[1].ID, view[2].ID})
	}
	if view[0].RemainingUnits.Value == nil || *view[0].RemainingUnits.Value != units {
		t.Fatalf("just-fresh units = %+v", view[0].RemainingUnits)
	}
	if view[1].Circuit != domain.CircuitOpen || view[1].IncidentID != "inc-1" {
		t.Fatalf("open circuit was rewritten: %+v", view[1])
	}
	if view[2].RemainingUnits.Unavailable != WaitProbeMissing || view[2].RemainingUnits.Value != nil {
		t.Fatalf("missing = %+v", view[2].RemainingUnits)
	}
	view[1].Models[0] = "changed"
	*view[1].RemainingUnits.Value = 0
	if models[0] != "mid" || *fresh.RemainingUnits.Value != units {
		t.Fatal("snapshot aliases the input")
	}

	aged := New(nil).Snapshot([]domain.PoolSnapshot{staleSource}, probed.Add(ProbeInterval))
	if got := aged[0].RemainingUnits; !got.Stale || got.Value == nil || *got.Value != units || got.Unavailable != "" {
		t.Fatalf("stale units = %+v", aged[0].RemainingUnits)
	}
	if got := aged[0].RemainingFraction; !got.Stale || got.Value == nil || *got.Value != 1 || got.Unavailable != "" {
		t.Fatalf("stale fraction = %+v", aged[0].RemainingFraction)
	}
	if aged[0].Circuit != domain.CircuitClosed {
		t.Fatal("staleness changed the circuit")
	}
	if aged[0].RemainingUnits.Freshness == nil || !aged[0].RemainingUnits.Freshness.Equal(probed) {
		t.Fatalf("freshness = %v", aged[0].RemainingUnits.Freshness)
	}
}

func TestAdmitBoundsTwoDossiersToOneUnit(t *testing.T) {
	pool := freshPool("pool-b", 1, testNow)
	first := New(nil).Admit(AdmitRequest{CandidatePools: []domain.PoolSnapshot{pool}, BatchSize: 2, Now: testNow})
	if !first.Admitted || first.PoolID != "pool-b" || first.MaxBatch != 1 || first.RetryAt != nil || first.WaitReason != "" {
		t.Fatalf("first dossier = %+v", first)
	}

	exhausted := freshPool("pool-b", 0, testNow)
	second := New(nil).Admit(AdmitRequest{
		CandidatePools: []domain.PoolSnapshot{exhausted}, BatchSize: 1, Attempt: 1, Now: testNow,
	})
	if second.Admitted || second.WaitReason != WaitQuotaExhausted || second.RetryAt == nil {
		t.Fatalf("second dossier = %+v", second)
	}
	want := testNow.Add(New(nil).Backoff("pool-b", "", 1))
	if !second.RetryAt.Equal(want) {
		t.Fatalf("retry = %v, want %v", second.RetryAt, want)
	}
	again := New(nil).Admit(AdmitRequest{
		CandidatePools: []domain.PoolSnapshot{exhausted}, BatchSize: 1, Attempt: 1, Now: testNow,
	})
	if again.RetryAt == nil || !again.RetryAt.Equal(*second.RetryAt) || again.WaitReason != second.WaitReason {
		t.Fatalf("backoff was not deterministic: %+v vs %+v", second, again)
	}
	if pool.RemainingUnits.Value == nil || *pool.RemainingUnits.Value != 1 {
		t.Fatal("admit mutated the caller snapshot")
	}
}

func TestAdmitFallbackPacing(t *testing.T) {
	retry := testNow.Add(10 * time.Minute)
	failed := freshPool("pool-a", 0, testNow)
	failed.Circuit = domain.CircuitOpen
	failed.IncidentID = "inc-a"
	failed.RetryAt = &retry
	fallback := freshPool("pool-b", 1, testNow)
	richer := freshPool("pool-c", 4, testNow)
	richerLater := freshPool("pool-d", 4, testNow)

	got := New(nil).Admit(AdmitRequest{
		CandidatePools: []domain.PoolSnapshot{failed, fallback, richerLater, richer},
		FailedPoolID:   new(domain.ID("pool-a")),
		BatchSize:      10,
		Now:            testNow,
	})
	if !got.Admitted || got.PoolID != "pool-c" || got.MaxBatch != 4 {
		t.Fatalf("fallback = %+v", got)
	}

	noFallback := New(nil).Admit(AdmitRequest{
		CandidatePools: []domain.PoolSnapshot{failed},
		FailedPoolID:   new(domain.ID("pool-a")),
		BatchSize:      2,
		Attempt:        0,
		Now:            testNow,
	})
	if noFallback.Admitted || noFallback.WaitReason != WaitQuotaExhausted || noFallback.RetryAt == nil || !noFallback.RetryAt.Equal(retry) {
		t.Fatalf("wait = %+v", noFallback)
	}

	refill := failed
	refill.RetryAt = new(testNow)
	refill.RemainingUnits = domain.Unavailable[int]("probe_omitted_units", testNow)
	refilled := New(nil).Admit(AdmitRequest{
		CandidatePools: []domain.PoolSnapshot{refill},
		FailedPoolID:   new(domain.ID("pool-a")),
		BatchSize:      5,
		Now:            testNow,
	})
	if !refilled.Admitted || refilled.PoolID != "pool-a" || refilled.MaxBatch != 1 {
		t.Fatalf("refill = %+v", refilled)
	}

	stale := freshPool("pool-a", 1, testNow.Add(-ProbeInterval))
	stale.Circuit = domain.CircuitOpen
	stale.IncidentID = "inc-a"
	stale.RetryAt = new(testNow)
	staleAdmit := New(nil).Admit(AdmitRequest{CandidatePools: []domain.PoolSnapshot{stale}, BatchSize: 3, Now: testNow})
	if !staleAdmit.Admitted || staleAdmit.MaxBatch != 1 {
		t.Fatalf("stale open pool after retry = %+v", staleAdmit)
	}
}

func TestAdmitRejectsUnusablePools(t *testing.T) {
	cases := []struct {
		name   string
		pools  []domain.PoolSnapshot
		batch  int
		reason string
	}{
		{name: "none", batch: 1, reason: WaitNoPool},
		{name: "empty batch", pools: []domain.PoolSnapshot{freshPool("pool-a", 2, testNow)}, reason: WaitInvalidBatch},
		{name: "negative batch", pools: []domain.PoolSnapshot{freshPool("pool-a", 2, testNow)}, batch: -1, reason: WaitInvalidBatch},
		{name: "missing probe", pools: []domain.PoolSnapshot{{ID: "pool-a", Circuit: domain.CircuitClosed, RemainingUnits: domain.Measured(3, testNow)}}, batch: 1, reason: WaitProbeMissing},
		{name: "stale", pools: []domain.PoolSnapshot{freshPool("pool-a", 9, testNow.Add(-ProbeInterval))}, batch: 1, reason: WaitProbeStale},
		{name: "unmeasured", pools: []domain.PoolSnapshot{{ID: "pool-a", Circuit: domain.CircuitClosed, LastProbeAt: new(testNow), ProbeOK: new(true)}}, batch: 1, reason: WaitQuotaUnmeasured},
		{name: "blank id", pools: []domain.PoolSnapshot{{Circuit: domain.CircuitClosed, LastProbeAt: new(testNow)}}, batch: 1, reason: WaitInvalidPool},
		{name: "bad circuit", pools: []domain.PoolSnapshot{{ID: "pool-a", Circuit: "half", LastProbeAt: new(testNow)}}, batch: 1, reason: WaitInvalidCircuit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := New(nil).Admit(AdmitRequest{CandidatePools: tc.pools, BatchSize: tc.batch, Now: testNow})
			if got.Admitted || got.WaitReason != tc.reason {
				t.Fatalf("got %+v", got)
			}
		})
	}

	open := freshPool("pool-a", 5, testNow)
	open.Circuit = domain.CircuitOpen
	open.IncidentID = "inc-a"
	got := New(nil).Admit(AdmitRequest{CandidatePools: []domain.PoolSnapshot{open}, BatchSize: 1, Now: testNow})
	if got.Admitted || got.WaitReason != WaitCircuitOpen {
		t.Fatalf("auth-open pool admitted: %+v", got)
	}
}

func TestAdmitTreatsEmptyFailedPoolIDAsAbsent(t *testing.T) {
	pool := freshPool("pool-a", 2, testNow)
	pool.Circuit = domain.CircuitOpen
	pool.IncidentID = "inc-a"
	pool.RetryAt = new(testNow)
	got := New(nil).Admit(AdmitRequest{
		CandidatePools: []domain.PoolSnapshot{pool},
		FailedPoolID:   new(domain.ID("")),
		BatchSize:      4,
		Now:            testNow,
	})
	if !got.Admitted || got.PoolID != "pool-a" || got.MaxBatch != 2 {
		t.Fatalf("empty failed id = %+v", got)
	}
}

func TestBackoffDeterministic(t *testing.T) {
	// Reference delays for SHA-256 over length-prefixed fields with full jitter.
	cases := []struct {
		pool     domain.ID
		incident domain.ID
		attempt  int
		ceiling  time.Duration
		want     time.Duration
	}{
		{"pool-a", "inc-1", 0, 2 * time.Second, 1_736_482_392},
		{"pool-a", "inc-1", 1, 4 * time.Second, 374_790_181},
		{"pool-a", "inc-2", 1, 4 * time.Second, 2_844_691_703},
		{"pool-b", "inc-1", 0, 2 * time.Second, 1_135_169_267},
		{"pool-a", "", 3, 16 * time.Second, 1_043_181_666},
		{"pool-a", "inc-1", -4, 2 * time.Second, 1_736_482_392},
		{"pool-a", "inc-1", 7, 256 * time.Second, 140_410_495_528},
		{"pool-a", "inc-1", 8, 5 * time.Minute, 223_830_493_353},
		{"pool-a", "inc-1", 40, 5 * time.Minute, 276_457_328_787},
	}
	for _, tc := range cases {
		got := New(nil).Backoff(tc.pool, tc.incident, tc.attempt)
		if again := New(nil).Backoff(tc.pool, tc.incident, tc.attempt); again != got {
			t.Fatalf("(%s,%s,%d) = %s then %s", tc.pool, tc.incident, tc.attempt, got, again)
		}
		if got < 0 || got > tc.ceiling {
			t.Fatalf("(%s,%s,%d) = %s outside [0,%s]", tc.pool, tc.incident, tc.attempt, got, tc.ceiling)
		}
		if got != tc.want {
			t.Fatalf("(%s,%s,%d) = %s, want %s", tc.pool, tc.incident, tc.attempt, got, tc.want)
		}
	}
	seen := map[time.Duration]struct{}{}
	for i := 0; i < 32; i++ {
		delay := New(nil).Backoff(domain.ID(fmt.Sprintf("pool-%02d", i)), "incident", 0)
		if delay < 0 || delay > BackoffBase {
			t.Fatalf("pool-%02d delay %s exceeds the 2s ceiling", i, delay)
		}
		seen[delay] = struct{}{}
	}
	if len(seen) < 8 {
		t.Fatalf("jitter collapsed to %d distinct delays", len(seen))
	}
}

func TestQuotaProbeErrorIsFailoverNotCredential(t *testing.T) {
	for _, class := range []string{"HTTP 429", "RESOURCE_EXHAUSTED"} {
		got := New(&seqIDs{}).ClassifyProbe(domain.PoolSnapshot{ID: "pool-a"}, ProbeInput{PoolID: "pool-a", ErrorClass: class, At: testNow})
		if got.RaiseAlertKind == nil || *got.RaiseAlertKind != domain.AlertFailover {
			t.Fatalf("%s: alert %v", class, got.RaiseAlertKind)
		}
	}
}

func TestFailedProbeClearsQuota(t *testing.T) {
	b := New(nil)
	success := b.ClassifyProbe(domain.PoolSnapshot{ID: "pool-a"}, ProbeInput{
		OK: true, RemainingUnits: new(1), CapacityUnits: new(1), At: testNow,
		QuotaWindow: domain.QuotaWindow{Window: "90m", ResetsAt: new(testNow.Add(90 * time.Minute))},
	}).Snapshot
	for _, reason := range []string{"", "quota_source_unavailable"} {
		failed := b.ClassifyProbe(success, ProbeInput{
			ErrorClass: "environment", QuotaUnavailable: reason, At: testNow.Add(time.Second),
		}).Snapshot
		want := reason
		if want == "" {
			want = "quota_probe_failed"
		}
		if failed.RemainingUnits.Value != nil || failed.RemainingFraction.Value != nil ||
			failed.RemainingUnits.Unavailable != want || failed.RemainingFraction.Unavailable != want ||
			failed.Window != "" || failed.ResetsAt != nil || failed.ProbeOK == nil || *failed.ProbeOK {
			t.Errorf("failed probe with reason %q retained quota or lost the failure reason: %+v", reason, failed)
		}
	}
}
