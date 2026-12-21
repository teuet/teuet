// Package broker implements credential pool circuits, active probe classification,
// capacity-paced failover admission, and the secret-isolating keystore port (SPEC §8.1, §8.5, §9.1).
package broker

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Defaults govern live pool probes, failover backoff, and node-local handle lifetime
// (SPEC §8.1, §8.5, §9.1, Appendix A). Each new lease mints a new handle.
const (
	ProbeInterval   = 10 * time.Minute
	BackoffBase     = 2 * time.Second
	BackoffCap      = 5 * time.Minute
	HandleTTL       = time.Hour
	ActionMerge     = "merge"
	FleetBranchGlob = "fleet/*"
)

// Wait reasons are stable AdmitDecision.WaitReason values (SPEC §8.5, §1.3 K7).
const (
	WaitNoPool          = "no_pool"
	WaitInvalidBatch    = "invalid_batch"
	WaitInvalidPool     = "invalid_pool"
	WaitInvalidCircuit  = "invalid_circuit"
	WaitCircuitOpen     = "circuit_open"
	WaitQuotaExhausted  = "quota_exhausted"
	WaitProbeStale      = "probe_stale"
	WaitProbeMissing    = "probe_missing"
	WaitQuotaUnmeasured = "quota_unmeasured"
)

// Scope restricts a minted credential handle to one repository and action (SPEC §9.1, §9.6).
type Scope struct {
	RepoID     domain.ID
	Action     string
	BranchGlob string
}

// Handle is an opaque short-lived credential reference handed to a node for child-process env injection.
// Secret values never cross into the kernel, ledger, logs, or audit rows (SPEC §1.3 K5, §9.1).
type Handle struct {
	ID        domain.ID
	PoolID    domain.ID
	EnvVar    string
	ExpiresAt time.Time
}

// Keystore isolates long-lived vendor and repository secrets outside the kernel and worker shells (SPEC §9.1).
// Mint returns an opaque Handle; EnvForHandle resolves scoped child-process env vars strictly on the owning node.
type Keystore interface {
	Mint(ctx context.Context, poolID domain.ID, scope Scope, now time.Time) (Handle, error)
	EnvForHandle(ctx context.Context, handleID domain.ID) (map[string]string, error)
	Revoke(ctx context.Context, handleID domain.ID) error
}

// NewLocalKeystore constructs an in-process node-side keystore that never exposes secret values across L0 APIs (SPEC §1.3 K5, §9.1).
// Long-lived material is registered with InstallPool on the returned store. The kernel must not call EnvForHandle.
func NewLocalKeystore(ids domain.IDGenerator) Keystore {
	return newLocalKeystore(ids)
}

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

// AdmitRequest asks the broker to admit a batch onto a qualified fallback pool or compute backoff (SPEC §8.5).
type AdmitRequest struct {
	CandidatePools []domain.PoolSnapshot
	FailedPoolID   *domain.ID
	Attempt        int
	BatchSize      int
	Now            time.Time
}

// AdmitDecision selects an eligible pool (bounded by remaining units) or a deterministic RetryAt (SPEC §8.5).
type AdmitDecision struct {
	Admitted   bool
	PoolID     domain.ID
	MaxBatch   int
	RetryAt    *time.Time
	WaitReason string
}

// Broker is the decision port used by the fleet wiring.
type Broker interface {
	Snapshot(pools []domain.PoolSnapshot, now time.Time) []domain.PoolSnapshot
	Admit(req AdmitRequest) AdmitDecision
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
