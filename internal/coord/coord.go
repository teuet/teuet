// Package coord implements stateless L2 wake coalescing, shard locking, hot-shard bucketing,
// hard-capped context packs, and CAS application of coordinator decisions (SPEC §1.4, §4.2, §4.5, §11.5).
package coord

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// L2 wake, context-cap, and hot-shard defaults (SPEC §4.2, Appendix A).
const (
	CoalesceWindow          = 60 * time.Second
	MaxWakesPerCause        = 2 // of an item and goal revision
	MaxWakesPerDossierRev   = 8 // of all causes together
	DefaultContextCapTokens = 64000
	HotShardActiveLimit     = 15
	HotShardMergeBelow      = 5
	HotShardMergeHold       = 24 * time.Hour
)

// TriggerRequest appends one L2 wake trigger for a dossier (SPEC §4.2).
type TriggerRequest struct {
	DossierID domain.ID
	Cause     domain.WakeCause
	Detail    string
	Now       time.Time
}

// NoteResult reports whether a trigger was queued or escalated to L3 because the per-dossier wake cap was reached (SPEC §4.2).
type NoteResult struct {
	ShardKey      string
	Trigger       *domain.WakeTrigger
	EscalatedToL3 bool
	Reason        string
}

// DossierContext carries one triggered dossier, its open steers and the last actions with their
// reasons inside an L2 context pack (SPEC §1.4, §4.2).
type DossierContext struct {
	Dossier     domain.Dossier
	OpenSteers  []domain.Steer
	LastActions []domain.ItemAction
	// FailedChecks says what failed in the checks of the present delivery.
	FailedChecks string `json:",omitempty"`
}

// ContextPack is one hard-capped stateless L2 input scoped to triggered dossiers only (SPEC §1.4, §4.2).
// When the scoped input exceeds DefaultContextCapTokens, CloseWindow splits across multiple packs rather than truncating.
type ContextPack struct {
	ShardKey   string
	ShardEpoch int64
	Triggers   []domain.WakeTrigger
	Triggered  []DossierContext
	// IntentGuidance is the active policy's coordinator template, filled when the pack is leased.
	IntentGuidance  string
	FromCursor      int64
	ThroughCursor   int64
	EstimatedTokens int
}

// CloseWindowResult carries the split packs and queued coordinator runs emitted when a coalesce window closes (SPEC §4.2).
type CloseWindowResult struct {
	ShardKey   string
	ShardEpoch int64
	Packs      []ContextPack
	QueuedRuns []domain.Run
	Deferred   bool
	Reason     string
}

// ApplyResult summarizes the CAS outcome of applying one CoordinatorDecision (SPEC §4.2, §4.5).
type ApplyResult struct {
	Refused       string
	Applied       bool
	StaleBaseRev  bool
	CurrentRev    domain.Revision
	EscalatedToL3 bool
	Attempt       *domain.Attempt
	RequeuedRun   *domain.Run
}

// Lifecycle applies coordinator decision effects to a dossier inside the caller's transaction
// without coord importing the kernel package (SPEC §1.3 K3, §4.2, §4.5).
type Lifecycle interface {
	ApplyCoordinatorEffect(ctx context.Context, tx store.Tx, run domain.Run, dossier domain.Dossier, decision domain.CoordinatorDecision, now time.Time) (domain.Dossier, *domain.Attempt, error)
}

// Waker manages stateless L2 wake coalescing, shard locks, context packs, and CAS decision application (SPEC §4.2, §4.5, §11.5).
// Passing an empty shardKey to CloseWindow evaluates all shards whose coalesce window has elapsed.
type Waker interface {
	NoteTrigger(ctx context.Context, tx store.Tx, req TriggerRequest) (NoteResult, error)
	CloseWindow(ctx context.Context, tx store.Tx, objects cas.Store, shardKey string, now time.Time, canRoute func(...domain.Dossier) bool) (CloseWindowResult, error)
	ApplyDecision(ctx context.Context, tx store.Tx, lifecycle Lifecycle, run domain.Run, decision domain.CoordinatorDecision, now time.Time) (ApplyResult, error)
}

// New constructs the deterministic L2 wake processor (SPEC §1.3 K2, §4.2).
// Time is supplied on each call so decisions do not read the wall clock.
func New(ids domain.IDGenerator) Waker {
	return waker{ids: ids}
}
