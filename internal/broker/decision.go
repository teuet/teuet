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
	}
	next.ProbeOK = &input.OK
	kind := circuitAlert(strings.ToLower(strings.TrimSpace(input.ErrorClass)))
	if kind == domain.AlertFailover {
		if input.RetryAt == nil {
			input.RetryAt = input.ResetsAt
		}
		if input.ResetsAt == nil {
			input.ResetsAt = input.RetryAt
		}
	}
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
	next.QuotaWindow = ownedQuotaWindow(input.QuotaWindow)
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
		// quota window is over: the circuit and its failover alert stay open until recovery (SPEC §8.5).
		if next.ResetsAt == nil && current.ResetsAt != nil {
			next.QuotaWindow = ownedQuotaWindow(current.QuotaWindow)
		}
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
		next.RetryAt = nil
	}
	if decision.CircuitOpened || kind == domain.AlertFailover {
		decision.RaiseAlertKind = &kind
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
	pool.QuotaWindow = ownedQuotaWindow(pool.QuotaWindow)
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

func ownedQuotaWindow(q domain.QuotaWindow) domain.QuotaWindow {
	q.ResetsAt = copyPtr(q.ResetsAt)
	q.ActualRemainingPercent = copyPtr(q.ActualRemainingPercent)
	q.ReservePercent = copyPtr(q.ReservePercent)
	q.Windows = slices.Clone(q.Windows)
	for i := range q.Windows {
		q.Windows[i].RemainingPercent = copyPtr(q.Windows[i].RemainingPercent)
		if at := q.Windows[i].ResetsAt; at != nil {
			q.Windows[i].ResetsAt = new(domain.UTC(*at))
		}
	}
	return q
}

func copyPtr[T any](value *T) *T {
	if value == nil {
		return nil
	}
	return new(*value)
}

// Degraded reports whether the pool has an open circuit or failed its last probe.
func Degraded(pool domain.PoolSnapshot) bool {
	return pool.Circuit == domain.CircuitOpen || pool.ProbeOK != nil && !*pool.ProbeOK
}

// ProviderWait reports whether a blocked pool has a scheduled retry.
func ProviderWait(pool domain.PoolSnapshot, now time.Time) bool {
	return pool.RetryAt != nil && now.Before(*pool.RetryAt) && CircuitBlocked(pool, now)
}
