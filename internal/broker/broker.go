// Package broker implements credential pool circuits and active probe classification
// (SPEC §8.1, §8.5).
package broker

import (
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Defaults govern live pool probes and failover backoff (SPEC §8.1, §8.5, Appendix A).
const (
	ProbeInterval = 10 * time.Minute
	BackoffBase   = 2 * time.Second
	BackoffCap    = 5 * time.Minute
)

// Reasons a quota reading is unavailable (SPEC §1.3 K7).
const (
	WaitProbeStale   = "probe_stale"
	WaitProbeMissing = "probe_missing"
)

// ProbeInput supplies the raw result of one scheduled live pool probe (SPEC §8.1).
type ProbeInput struct {
	PoolID           domain.ID
	OK               bool
	ErrorClass       string
	RetryAt          *time.Time
	RemainingUnits   *int
	CapacityUnits    *int
	RemainingPercent *float64
	QuotaUnavailable string
	domain.QuotaWindow
	At time.Time
}

// ProbeDecision is the deterministic pool state transition computed from a probe result (SPEC §1.3 K2, §8.1).
type ProbeDecision struct {
	Snapshot       domain.PoolSnapshot
	CircuitOpened  bool
	CircuitClosed  bool
	RaiseAlertKind *domain.AlertKind
	ResolveAlert   bool
}

// Broker is the decision port used by the fleet wiring.
type Broker interface {
	Snapshot(pools []domain.PoolSnapshot, now time.Time) []domain.PoolSnapshot
	ClassifyProbe(current domain.PoolSnapshot, input ProbeInput) ProbeDecision
	Backoff(poolID, incidentID domain.ID, attempt int) time.Duration
}

// New binds the incident ID generator for fleet callers.
func New(ids domain.IDGenerator) Broker {
	return decider{ids: ids}
}

type decider struct{ ids domain.IDGenerator }

// Backoff returns the deterministic retry delay for a pool incident.
func (decider) Backoff(poolID, incidentID domain.ID, attempt int) time.Duration {
	return backoff(poolID, incidentID, attempt)
}
