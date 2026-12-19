package coord

import "errors"

// Stable Reason strings on NoteResult, CloseWindowResult, and audit details (SPEC §4.2).
const (
	ReasonWakeBudget        = "wake_budget"
	ReasonShardHourlyBudget = "shard_hourly_budget"
	ReasonCoalesceWindow    = "coalesce_window"
	ReasonShardLocked       = "shard_locked"
	ReasonStaleBaseRev      = "stale_base_rev"
)

var (
	// ErrInvalidTrigger means the wake request has no dossier, no known cause, or no timestamp.
	ErrInvalidTrigger = errors.New("invalid wake trigger")
	// ErrNotWakeable means the dossier is terminal and cannot enter an L2 window.
	ErrNotWakeable = errors.New("dossier cannot accept an L2 wake")
	// ErrInvalidDecision means the coordinator output is outside the allowed action set.
	ErrInvalidDecision = errors.New("invalid coordinator decision")
	// ErrNotCoordinator means the run is not an open coordinator run produced by a wake.
	ErrNotCoordinator = errors.New("not an open coordinator run")
	// ErrDossierNotInWake means the decision names a dossier this coordinator run did not consume.
	ErrDossierNotInWake = errors.New("dossier was not in the coordinator wake")
	// ErrStaleShardEpoch means the shard lock moved on after this coordinator run was queued (K6).
	ErrStaleShardEpoch = errors.New("stale shard epoch")
)
