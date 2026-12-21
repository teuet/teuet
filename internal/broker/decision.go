package broker

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Snapshot returns pools in ID order and marks missing or stale quota readings.
func (decider) Snapshot(pools []domain.PoolSnapshot, now time.Time) []domain.PoolSnapshot {
	now = domain.UTC(now)
	out := make([]domain.PoolSnapshot, len(pools))
	for i, raw := range pools {
		pool := ownedSnapshot(raw)
		pool.UpdatedAt = domain.UTC(pool.UpdatedAt)
		if pool.RetryAt != nil {
			*pool.RetryAt = domain.UTC(*pool.RetryAt)
		}
		if pool.LastProbeAt != nil {
			*pool.LastProbeAt = domain.UTC(*pool.LastProbeAt)
		}
		switch {
		case pool.LastProbeAt == nil:
			pool.RemainingUnits = domain.Unavailable[int](WaitProbeMissing, now)
			pool.RemainingFraction = domain.Unavailable[float64](WaitProbeMissing, now)
		case !pool.LastProbeAt.Add(ProbeInterval).After(now):
			// A measured value older than the probe bound is stale, not missing (K7).
			retainStaleReading(&pool.RemainingUnits, *pool.LastProbeAt)
			retainStaleReading(&pool.RemainingFraction, *pool.LastProbeAt)
		default:
			pool.RemainingUnits.Stale = false
			pool.RemainingFraction.Stale = false
		}
		out[i] = pool
	}
	slices.SortStableFunc(out, func(a, b domain.PoolSnapshot) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// Admit selects a qualified pool or returns the time to retry.
func (decider) Admit(req AdmitRequest) AdmitDecision {
	now := domain.UTC(req.Now)
	if req.BatchSize < 1 {
		return AdmitDecision{WaitReason: WaitInvalidBatch}
	}
	if len(req.CandidatePools) == 0 {
		return AdmitDecision{WaitReason: WaitNoPool}
	}
	var failed domain.ID
	if req.FailedPoolID != nil {
		failed = *req.FailedPoolID
	}
	fits := make([]poolFit, len(req.CandidatePools))
	for i, pool := range req.CandidatePools {
		fits[i] = assessPool(pool, now)
	}
	if best := pickPool(fits, failed); best.eligible {
		return AdmitDecision{Admitted: true, PoolID: best.pool.ID, MaxBatch: min(req.BatchSize, best.units)}
	}
	gov := governingPool(fits, failed)
	return wait(gov, req.Attempt, now)
}

// ClassifyProbe computes the pool transition and any alert effect. A nil or
// empty ID generator result falls back to a hash of the pool and probe time.
func (d decider) ClassifyProbe(current domain.PoolSnapshot, input ProbeInput) ProbeDecision {
	at := domain.UTC(input.At)
	decision := ProbeDecision{Snapshot: ownedSnapshot(current)}
	wrongPool := input.PoolID != "" && current.ID != "" && input.PoolID != current.ID
	stale := current.LastProbeAt != nil && at.Before(domain.UTC(*current.LastProbeAt))
	if wrongPool || stale {
		return decision
	}
	next := &decision.Snapshot
	if next.ID == "" {
		next.ID = input.PoolID
	}
	next.UpdatedAt = at
	next.LastProbeAt = &at
	percent := input.RemainingPercent
	if percent != nil && !(*percent >= 0 && *percent <= 100) {
		percent = nil
		input.QuotaUnavailable = "probe_invalid_units"
	}
	units := input.RemainingUnits
	positive := units != nil && *units > 0
	exhausted := units != nil && *units == 0
	if percent != nil {
		positive, exhausted = *percent > 0, *percent == 0
	}
	if input.OK && exhausted {
		input.OK, input.ErrorClass = false, "quota"
		if input.RetryAt == nil {
			input.RetryAt = input.ResetsAt
		}
	}
	next.ProbeOK = &input.OK
	kind := circuitAlert(strings.ToLower(strings.TrimSpace(input.ErrorClass)))
	if !input.OK && kind == "" {
		reason := input.QuotaUnavailable
		if reason == "" {
			reason = "quota_probe_failed"
		}
		next.QuotaWindow = domain.QuotaWindow{}
		next.RemainingUnits = domain.Unavailable[int](reason, at)
		next.RemainingFraction = domain.Unavailable[float64](reason, at)
		return decision
	}
	next.QuotaWindow = input.QuotaWindow
	if next.ResetsAt != nil {
		next.ResetsAt = new(domain.UTC(*next.ResetsAt))
	}
	next.RemainingUnits, next.RemainingFraction = quotaReadings(units, input.CapacityUnits, at)
	if percent != nil {
		next.RemainingFraction = domain.Measured(*percent/100, at)
	} else if next.RemainingFraction.Value == nil && input.QuotaUnavailable != "" {
		next.RemainingFraction = domain.Unavailable[float64](input.QuotaUnavailable, at)
	}

	if input.OK && next.Circuit == domain.CircuitOpen && next.RetryAt != nil && at.Before(domain.UTC(*next.RetryAt)) &&
		!positive {
		// A passing probe without a measured positive quota reading (codex's login
		// check) proves only that the credential works, not that the vendor's stated
		// quota window is over: the circuit stays open until RetryAt (SPEC §8.5) and
		// ProbeOK keeps the failure, so the incident and its alert stay open too.
		next.ProbeOK = copyPtr(current.ProbeOK)
		return decision
	}
	if input.OK {
		decision.CircuitClosed = next.Circuit == domain.CircuitOpen
		decision.ResolveAlert = decision.CircuitClosed
		next.Circuit = domain.CircuitClosed
		next.IncidentID = ""
		next.RetryAt = nil
		return decision
	}

	if next.Circuit != domain.CircuitOpen || next.IncidentID == "" {
		next.Circuit = domain.CircuitOpen
		next.IncidentID = incidentID(next.ID, at, d.ids)
		decision.CircuitOpened = true
		decision.RaiseAlertKind = &kind
		next.RetryAt = nil
	}
	next.RetryAt = resolveRetry(next.ID, next.IncidentID, at, input.RetryAt, next.RetryAt)
	return decision
}

// backoff is full jitter over the exponential ceiling. The fraction is the
// leading 8 bytes of SHA-256(length-prefixed pool_id, incident_id, attempt),
// so the same triple always yields the same delay in [0, ceiling] (SPEC §8.5, §1.3 K2).
func backoff(poolID, incidentID domain.ID, attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	ceiling := backoffCeiling(attempt)
	span := uint64(ceiling) + 1
	sum := hashKey(poolID, incidentID, attempt)
	pick := binary.BigEndian.Uint64(sum[:8]) % span
	return time.Duration(pick)
}

func incidentID(poolID domain.ID, at time.Time, ids domain.IDGenerator) domain.ID {
	if ids != nil {
		if id := ids.NewID(); id != "" {
			return id
		}
	}
	sum := hashKey(poolID, domain.ID(at.Format(time.RFC3339Nano)), 0)
	return domain.ID("incident-" + hex.EncodeToString(sum[:8]))
}

func resolveRetry(poolID, incident domain.ID, at time.Time, given, existing *time.Time) *time.Time {
	var retry time.Time
	for _, candidate := range []*time.Time{existing, given} {
		if candidate != nil && candidate.After(at) && candidate.After(retry) {
			retry = domain.UTC(*candidate)
		}
	}
	if retry.IsZero() {
		retry = at.Add(backoff(poolID, incident, 1))
	}
	return &retry
}

func wait(gov poolFit, attempt int, now time.Time) AdmitDecision {
	retry := now.Add(backoff(gov.pool.ID, gov.pool.IncidentID, attempt))
	if gov.pool.RetryAt != nil {
		if vendor := domain.UTC(*gov.pool.RetryAt); vendor.After(retry) {
			retry = vendor
		}
	}
	return AdmitDecision{RetryAt: &retry, WaitReason: gov.reason}
}

func backoffCeiling(attempt int) time.Duration {
	// 2s << 8 = 512s, which is already past the 5 min cap. Larger shifts would overflow Duration.
	if attempt >= 8 {
		return BackoffCap
	}
	ceiling := BackoffBase << attempt
	if ceiling <= 0 || ceiling > BackoffCap {
		return BackoffCap
	}
	return ceiling
}

func hashKey(poolID, incidentID domain.ID, attempt int) [32]byte {
	h := sha256.New()
	write := func(s string) {
		fmt.Fprintf(h, "%d:%s\x00", len(s), s)
	}
	write(string(poolID))
	write(string(incidentID))
	write(strconv.Itoa(attempt))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func circuitAlert(class string) domain.AlertKind {
	switch {
	case class == "environment" || class == "failure":
		return ""
	case IsQuotaClass(class):
		return domain.AlertFailover
	default:
		// auth, an empty probe class, and unknown classes fail closed as credential death.
		return domain.AlertCredentialInvalid
	}
}

// IsQuotaClass reports whether a probe's error class is a vendor quota failure (SPEC §4.5,
// §8.1, requirement 4): the literal "quota" class a plugin that classifies its own errors
// reports, or a raw HTTP 429 / RESOURCE_EXHAUSTED status a probe surfaces unclassified. Either
// is a failover, never credential death; shared with the audit package's credential_invalid
// detector so the two never drift onto separate lists of class names.
func IsQuotaClass(class string) bool {
	class = strings.ToLower(strings.TrimSpace(class))
	return class == "quota" || strings.Contains(class, "429") || strings.Contains(class, "resource_exhausted")
}

type poolFit struct {
	pool     domain.PoolSnapshot
	units    int
	eligible bool
	reason   string
}

func quotaExhausted(pool domain.PoolSnapshot) bool {
	units, fraction := pool.RemainingUnits, pool.RemainingFraction
	return units.Unavailable == "" && units.Value != nil && *units.Value == 0 ||
		fraction.Unavailable == "" && fraction.Value != nil && *fraction.Value == 0
}

// CircuitBlocked reports whether the pool is still waiting for recovery or its retry window.
func CircuitBlocked(pool domain.PoolSnapshot, now time.Time) bool {
	return quotaExhausted(pool) || (pool.Circuit == domain.CircuitOpen || pool.ProbeOK != nil && !*pool.ProbeOK) &&
		(pool.RetryAt == nil || now.Before(*pool.RetryAt))
}

// RecoveryCapacity bounds admissions once an open pool's retry window has elapsed.
// A stale measurement is not remaining capacity.
func RecoveryCapacity(pool domain.PoolSnapshot, now time.Time) int {
	if quotaExhausted(pool) {
		return 0
	}
	if pool.RemainingUnits.Stale || pool.RemainingFraction.Stale {
		return 1
	}
	units, measured := readingUnits(pool.RemainingUnits)
	if pool.LastProbeAt != nil && pool.LastProbeAt.Add(ProbeInterval).After(now) && measured && units > 0 {
		return units
	}
	return 1
}

func assessPool(pool domain.PoolSnapshot, now time.Time) poolFit {
	fit := poolFit{pool: pool}
	if pool.ID == "" {
		fit.reason = WaitInvalidPool
		return fit
	}
	if pool.Circuit != "" && pool.Circuit != domain.CircuitClosed && pool.Circuit != domain.CircuitOpen {
		fit.reason = WaitInvalidCircuit
		return fit
	}
	if pool.LastProbeAt == nil {
		fit.reason = WaitProbeMissing
		return fit
	}
	if quotaExhausted(pool) {
		fit.reason = WaitQuotaExhausted
		return fit
	}
	if CircuitBlocked(pool, now) {
		fit.reason = WaitCircuitOpen
		return fit
	}
	if pool.Circuit == domain.CircuitOpen {
		fit.eligible = true
		fit.units = RecoveryCapacity(pool, now)
		return fit
	}
	if pool.RemainingUnits.Stale || pool.RemainingFraction.Stale || !pool.LastProbeAt.Add(ProbeInterval).After(now) {
		fit.reason = WaitProbeStale
		return fit
	}
	units, measured := readingUnits(pool.RemainingUnits)
	if !measured {
		fit.reason = WaitQuotaUnmeasured
		return fit
	}
	fit.eligible = true
	fit.units = units
	return fit
}

func readingUnits(reading domain.Reading[int]) (int, bool) {
	if reading.Stale || reading.Value == nil || reading.Unavailable != "" || *reading.Value < 0 {
		return 0, false
	}
	return *reading.Value, true
}

// retainStaleReading keeps a measured value and marks it stale. A reading that
// never had a value stays unavailable, with the probe time as its freshness.
func retainStaleReading[T any](reading *domain.Reading[T], probed time.Time) {
	if reading.Value == nil {
		*reading = domain.Unavailable[T](WaitProbeStale, probed)
		return
	}
	reading.Stale = true
	reading.Unavailable = ""
}

// pickPool prefers a fallback over the failed pool, then a healthier pool (not Degraded), then more units and a lower ID.
func pickPool(fits []poolFit, failed domain.ID) poolFit {
	var fallback, retry poolFit
	for _, fit := range fits {
		if !fit.eligible {
			continue
		}
		best := &fallback
		if fit.pool.ID == failed {
			best = &retry
		}
		if !best.eligible || Degraded(fit.pool) != Degraded(best.pool) && !Degraded(fit.pool) || Degraded(fit.pool) == Degraded(best.pool) && (fit.units > best.units || (fit.units == best.units && fit.pool.ID < best.pool.ID)) {
			*best = fit
		}
	}
	if fallback.eligible {
		return fallback
	}
	return retry
}

func governingPool(fits []poolFit, failed domain.ID) poolFit {
	if failed != "" {
		for _, fit := range fits {
			if fit.pool.ID == failed {
				return fit
			}
		}
	}
	best := fits[0]
	for _, fit := range fits[1:] {
		if fit.pool.ID < best.pool.ID {
			best = fit
		}
	}
	return best
}

func quotaReadings(units, capacity *int, at time.Time) (domain.Reading[int], domain.Reading[float64]) {
	if units == nil {
		return domain.Unavailable[int]("probe_omitted_units", at), domain.Unavailable[float64]("probe_omitted_units", at)
	}
	if *units < 0 {
		return domain.Unavailable[int]("probe_invalid_units", at), domain.Unavailable[float64]("probe_invalid_units", at)
	}
	measured := domain.Measured(*units, at)
	if capacity == nil || *capacity <= 0 {
		return measured, domain.Unavailable[float64]("capacity_unreported", at)
	}
	return measured, domain.Measured(float64(*units)/float64(*capacity), at)
}

// ownedSnapshot keeps returned snapshots independent of the caller's input.
func ownedSnapshot(pool domain.PoolSnapshot) domain.PoolSnapshot {
	pool.Models = slices.Clone(pool.Models)
	pool.ModelCapabilities = domain.CloneModelCapabilities(pool.ModelCapabilities)
	pool.AllowedRepos = slices.Clone(pool.AllowedRepos)
	pool.RetryAt = copyPtr(pool.RetryAt)
	pool.ResetsAt = copyPtr(pool.ResetsAt)
	pool.LastProbeAt = copyPtr(pool.LastProbeAt)
	pool.ProbeOK = copyPtr(pool.ProbeOK)
	pool.RemainingUnits.Value = copyPtr(pool.RemainingUnits.Value)
	pool.RemainingUnits.Freshness = copyPtr(pool.RemainingUnits.Freshness)
	pool.RemainingUnits.Basis = copyPtr(pool.RemainingUnits.Basis)
	pool.RemainingFraction.Value = copyPtr(pool.RemainingFraction.Value)
	pool.RemainingFraction.Freshness = copyPtr(pool.RemainingFraction.Freshness)
	pool.RemainingFraction.Basis = copyPtr(pool.RemainingFraction.Basis)
	return pool
}

func copyPtr[T any](value *T) *T {
	if value == nil {
		return nil
	}
	return new(*value)
}

// quotaFloor is the remaining-quota fraction below which a pool counts as degraded.
const quotaFloor = 0.15

// Degraded reports whether a routable pool is near its quota floor, still recovering from an
// open circuit, or failed its last probe. It is derived from the probe data the pool already
// carries, so dispatch can prefer a healthier pool before any failure (K2).
func Degraded(pool domain.PoolSnapshot) bool {
	if pool.Circuit == domain.CircuitOpen || pool.ProbeOK != nil && !*pool.ProbeOK {
		return true
	}
	frac := pool.RemainingFraction
	return !frac.Stale && frac.Unavailable == "" && frac.Value != nil && *frac.Value < quotaFloor
}

// ProviderWait reports whether a blocked pool has a scheduled retry.
func ProviderWait(pool domain.PoolSnapshot, now time.Time) bool {
	return pool.RetryAt != nil && now.Before(*pool.RetryAt) && CircuitBlocked(pool, now)
}

// CapacityWait reports whether every pool serving runtime sits in an accepted backoff window
// (open circuit with a vendor or backoff RetryAt still ahead). The run is waiting on provider
// capacity until the earliest RetryAt, not stalled.
func CapacityWait(pools []domain.PoolSnapshot, runtime string, now time.Time) (time.Time, bool) {
	var until time.Time
	for _, pool := range pools {
		if pool.Runtime != runtime {
			continue
		}
		if !ProviderWait(pool, now) {
			return time.Time{}, false
		}
		if until.IsZero() || pool.RetryAt.Before(until) {
			until = domain.UTC(*pool.RetryAt)
		}
	}
	return until, !until.IsZero()
}

// CapacityWaitText is the one rendering of a provider-capacity wait.
func CapacityWaitText(until time.Time) string {
	return "waiting on provider capacity (until " + domain.UTC(until).Format(time.RFC3339) + ")"
}
