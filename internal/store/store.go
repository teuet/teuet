// Package store defines the transactional ledger boundary (SPEC §1.3, §11, §12.2).
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var (
	// ErrNotFound means a record lookup had no match.
	ErrNotFound = errors.New("record not found")
	// ErrConflict means a unique key or expected current revision/state did not match.
	ErrConflict = errors.New("ledger write conflict")
	// ErrReadOnly means a write transaction was attempted on a read-only replica store (SPEC §11.1).
	ErrReadOnly = errors.New("ledger connection is read-only")
)

// StaleRevision is the conflict for a write whose base revision no longer matches the dossier:
// it names the current revision and the command that re-reads it.
func StaleRevision(dossier domain.ID, current domain.Revision) error {
	return fmt.Errorf("%w: base revision is stale; dossier is now at rev %d (re-read with `teuet dossier show %s`)", ErrConflict, current, dossier)
}

// DefaultLeaderLockKey is the deterministic Postgres advisory-lock key for L0 sweep leadership (SPEC §11.1).
const DefaultLeaderLockKey int64 = 0x74657565744c3001 // "teuetL0\x01"

// DefaultNotifyChannel is the Postgres LISTEN/NOTIFY channel fired on outbox inserts (SPEC §11.1–§11.2).
const DefaultNotifyChannel = "teuet_outbox"

// LeaderLease represents an active database advisory-lock leadership term across stateless kernel replicas (SPEC §11.1, §8.2).
// Lost is closed if the underlying DB session drops or leadership is released.
type LeaderLease interface {
	Lost() <-chan struct{}
	Release(ctx context.Context) error
}

// Elector acquires mutually exclusive sweep and dead-man leadership via a session-scoped DB advisory lock (SPEC §11.1).
type Elector interface {
	TryAcquire(ctx context.Context) (LeaderLease, bool, error)
}

// OutboxStream delivers live outbox wakeups paired with durable cursor catch-up via Reader.Outbox (SPEC §11.1–§11.2).
type OutboxStream interface {
	// Wait blocks until an outbox event with cursor > afterCursor is available or ctx is cancelled.
	Wait(ctx context.Context, afterCursor int64) error
}

// TeamDatabase extends Database with leader election and live outbox notifications (SPEC §11.1–§11.2).
// Both Postgres (team mode) and SQLite (single-user default) satisfy this contract so upper layers share one code path.
type TeamDatabase interface {
	Database
	Elector
	OutboxStream
}

// PostgresConfig configures a Postgres team ledger or read-only replica connection (SPEC §11.1).
type PostgresConfig struct {
	DSN           string
	MaxOpenConns  int
	LeaderLockKey int64
	NotifyChannel string
	ReadOnly      bool
}

// Store grants snapshot reads and atomic writes. A callback error or context cancellation rolls
// back an update. The callback runs once, with one writer reserved before its first read (SPEC §1.3 K1–K3).
// RecordHeartbeat persists node liveness, extends active lease expiries, and advances each
// lease's last_event_at (kernel-clock-normalized, monotonic) without audit/outbox rows (SPEC §8.3).
// RecordL3Heartbeat advances one L3 principal's last_seen_at the same way, from an authenticated
// API call (SPEC §7.6, §8.3); last_seen_at only ever moves forward.
type Store interface {
	View(context.Context, func(Reader) error) error
	Update(context.Context, func(Tx) error) error
	RecordHeartbeat(ctx context.Context, hb domain.NodeHeartbeat, leaseExpiresAt time.Time, leases []domain.LeaseHeartbeat) error
	// An observer may report node liveness only while no worker instance is present.
	RecordObserverHeartbeat(ctx context.Context, nodeID domain.ID, build, version, upgradePolicy string, draining bool, at time.Time) error
	RecordL3Heartbeat(ctx context.Context, principalID domain.ID, owner domain.ID, at time.Time) error
}

// Database is an open ledger and its resource lifetime (SPEC §11.1).
type Database interface {
	Store
	Close() error
}

// AuditFilter selects events; empty fields are unbounded and nonempty fields are ANDed (SPEC §7.1, §14.2).
// AfterRev is exclusive and ThroughRev inclusive. A revision bound selects only revision-bearing rows.
type AuditFilter struct {
	Window     domain.TimeRange
	EntityID   *domain.ID
	DossierID  *domain.ID
	Kinds      []domain.EventKind
	AfterRev   *domain.Revision
	ThroughRev *domain.Revision
}

// Reader reads one snapshot. Lists have deterministic order by primary key, except Audit and Outbox
// which use cursor order. A nil list filter selects all rows (SPEC §7.1, §11.2, §13–§14).
type Reader interface {
	TokenReport(context.Context, domain.TimeRange, bool) (domain.TokenReport, error)
	Objective(context.Context, domain.ID) (domain.Objective, error)
	KeyResult(context.Context, domain.ID) (domain.KeyResult, error)
	Dossier(context.Context, domain.ID) (domain.Dossier, error)
	Dossiers(context.Context) ([]domain.Dossier, error)
	// ActiveDossiers returns only dossiers not yet in a terminal state (SPEC §4.3): the
	// live set a dispatch sweep like scheduler.Pull needs, without scanning the full
	// (potentially large) history of confirmed and cancelled dossiers.
	ActiveDossiers(context.Context) ([]domain.Dossier, error)
	Run(context.Context, domain.ID) (domain.Run, error)
	Runs(context.Context, *domain.ID) ([]domain.Run, error)
	// ActiveRuns returns every run across the ledger that has not ended (SPEC §4.3): the
	// live set a dispatch sweep like scheduler.Pull needs (in-flight pool counts, the
	// queued candidate list), without scanning the ledger's full terminal run history.
	ActiveRuns(context.Context) ([]domain.Run, error)
	Artifact(context.Context, domain.Hash) (domain.Artifact, error)
	Artifacts(context.Context) ([]domain.Artifact, error)
	ArtifactLinks(context.Context, domain.ID) ([]domain.ArtifactLink, error)
	AllArtifactLinks(context.Context) ([]domain.ArtifactLink, error)
	ProbeResults(context.Context, domain.ID) ([]domain.ProbeResult, error)
	AllProbeResults(context.Context) ([]domain.ProbeResult, error)
	Verdicts(context.Context, domain.ID) ([]domain.Verdict, error)
	VerdictByKey(context.Context, domain.ID, string) (domain.Verdict, error)
	Ask(context.Context, domain.ID) (domain.Ask, error)
	Asks(context.Context, *domain.ID) ([]domain.Ask, error)
	Steers(context.Context, domain.ID) ([]domain.Steer, error)
	// PendingLiveMessages returns a dossier's undelivered live steer notes (`teuet say`,
	// SPEC §2.7), in send order.
	PendingLiveMessages(context.Context, domain.ID) ([]domain.Steer, error)
	Conflicts(context.Context, *domain.ID) ([]domain.SteerConflict, error)
	Repository(context.Context, domain.ID) (domain.Repository, error)
	Repositories(context.Context) ([]domain.Repository, error)
	Observation(context.Context, domain.ID) (domain.Observation, error)
	ObservationByKey(context.Context, domain.ID, string) (domain.Observation, error)
	Observations(context.Context, *domain.ID) ([]domain.Observation, error)
	UnclaimedItem(context.Context, domain.ID) (domain.UnclaimedWork, error)
	UnclaimedByClaimKey(context.Context, domain.ID, string) (domain.UnclaimedWork, error)
	Unclaimed(context.Context, *domain.UnclaimedState) ([]domain.UnclaimedWork, error)
	Audit(context.Context, AuditFilter) ([]domain.AuditRow, error)
	// ActionEntry is the first event the principal wrote under an action token, or ErrNotFound.
	ActionEntry(ctx context.Context, principal domain.ID, token string) (domain.AuditRow, error)
	Outbox(context.Context, int64, int) ([]domain.OutboxRow, error)
	// LatestCursor is the greatest outbox cursor written so far, 0 for an empty ledger. It is a
	// single indexed read (the outbox's own primary key), never a scan of audit history, so a
	// cheap invalidation signal for an in-memory read cache: unchanged between two reads, the
	// ledger has not mutated since (SPEC §11.2).
	LatestCursor(ctx context.Context) (int64, error)

	// Fleet execution reads (SPEC §4.2, §4.9–§4.10, §7.4, §8.1–§8.5, §9.3, §10.1).
	Objectives(context.Context) ([]domain.Objective, error)
	KeyResults(context.Context) ([]domain.KeyResult, error)
	RunLimits(context.Context) ([]domain.RunLimit, error)
	FormerHandles(context.Context) ([]domain.FormerHandle, error)
	Node(context.Context, domain.ID) (domain.Node, error)
	NodeByTokenHash(context.Context, domain.Hash) (domain.Node, error)
	Nodes(context.Context) ([]domain.Node, error)
	NodeHeartbeat(context.Context, domain.ID) (domain.NodeHeartbeat, error)
	NodeHeartbeats(context.Context) ([]domain.NodeHeartbeat, error)
	L3Heartbeat(context.Context, domain.ID) (domain.L3Heartbeat, error)
	L3Heartbeats(context.Context) ([]domain.L3Heartbeat, error)
	Pool(context.Context, domain.ID) (domain.PoolSnapshot, error)
	Pools(ctx context.Context, nodeID *domain.ID) ([]domain.PoolSnapshot, error)
	PathClaims(ctx context.Context, repoID *domain.ID) ([]domain.PathClaim, error)
	SideEffect(context.Context, domain.Hash) (domain.SideEffect, error)
	SideEffects(ctx context.Context, dossierID *domain.ID) ([]domain.SideEffect, error)
	Alert(context.Context, domain.ID) (domain.Alert, error)
	Alerts(ctx context.Context, state *domain.AlertState) ([]domain.Alert, error)
	Digests(ctx context.Context, kind string) ([]domain.Digest, error)
	WakeTriggers(ctx context.Context, shardKey string, pendingOnly bool) ([]domain.WakeTrigger, error)
	ShardLock(context.Context, string) (domain.ShardLock, error)
	ShardLocks(context.Context) ([]domain.ShardLock, error)
	HostedL3Lease(context.Context, domain.ID) (domain.HostedL3Lease, error)
	HostedL3Leases(context.Context) ([]domain.HostedL3Lease, error)
	HostedL3Heartbeat(context.Context, domain.ID) (domain.HostedL3Heartbeat, error)
	HostedL3Heartbeats(context.Context) ([]domain.HostedL3Heartbeat, error)
	// LatestL3Journal returns a member's highest-versioned stored journal artifact, or
	// ErrNotFound when none has ever been set (SPEC §8.3, requirement 1).
	LatestL3Journal(ctx context.Context, memberID domain.ID) (domain.L3Journal, error)
	// L3Journals returns every stored journal version for memberID in ascending version order.
	L3Journals(ctx context.Context, memberID domain.ID) ([]domain.L3Journal, error)
	// RecentL3Journals returns up to limit most recent journal versions for memberID in descending version order.
	RecentL3Journals(ctx context.Context, memberID domain.ID, limit int) ([]domain.L3Journal, error)
	BudgetPolicy(ctx context.Context, scope string) (domain.BudgetPolicy, error)
	BudgetPolicies(context.Context) ([]domain.BudgetPolicy, error)

	// Self-review and evolution reads (SPEC §5, §6).
	AuditFinding(context.Context, domain.ID) (domain.AuditFinding, error)
	AuditFindings(ctx context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error)
	BlindSample(context.Context, domain.ID) (domain.BlindSample, error)
	BlindSamples(ctx context.Context, weekKey string) ([]domain.BlindSample, error)
	EvalCase(context.Context, domain.ID) (domain.EvalCase, error)
	EvalCases(context.Context) ([]domain.EvalCase, error)
	GenomeVersion(ctx context.Context, track domain.GenomeTrack, ver int64) (domain.GenomeVersion, error)
	ActiveGenome(ctx context.Context, track domain.GenomeTrack) (domain.GenomeVersion, error)
	GenomeVersions(ctx context.Context, track domain.GenomeTrack) ([]domain.GenomeVersion, error)
	Proposal(context.Context, domain.ID) (domain.Proposal, error)
	Proposals(ctx context.Context, state *domain.ProposalState) ([]domain.Proposal, error)
	Experiment(context.Context, domain.ID) (domain.Experiment, error)
	Experiments(ctx context.Context, activeOnly bool) ([]domain.Experiment, error)
	ExperimentAssignments(ctx context.Context, experimentID domain.ID) ([]domain.ExperimentAssignment, error)
	DossierAssignments(ctx context.Context, dossierID domain.ID) ([]domain.ExperimentAssignment, error)
	ShadowObservations(ctx context.Context, proposalID domain.ID) ([]domain.ShadowObservation, error)

	// Team reads (SPEC §2.4, §7.1–§7.7, §9.2, §9.7, §14.1).
	Token(context.Context, domain.ID) (domain.PrincipalToken, error)
	TokenByHash(context.Context, domain.Hash) (domain.PrincipalToken, error)
	Tokens(ctx context.Context, owner *domain.ID) ([]domain.PrincipalToken, error)
	TeamMember(context.Context, domain.ID) (domain.TeamMember, error)
	TeamMembers(context.Context) ([]domain.TeamMember, error)
	Grant(context.Context, domain.ID) (domain.AuthorizationGrant, error)
	Grants(ctx context.Context, granteeID *domain.ID) ([]domain.AuthorizationGrant, error)
	Verdict(context.Context, domain.ID) (domain.Verdict, error)
	AllVerdicts(context.Context) ([]domain.Verdict, error)
	AllSteers(context.Context) ([]domain.Steer, error)
	// LatestOutboxCursor answers the ledger's current write position with one indexed query
	// (SPEC §11.2, §14.1): the cheap fingerprint a cached read aggregate (e.g. TeamView's
	// Decisions/Evidence scan) checks before reusing a prior computation instead of repeating it.
	LatestOutboxCursor(context.Context) (int64, error)
	// RecentSteers returns up to limit of the most recent steers (optionally scoped to one dossier
	// and, when dissentOnly, to disposition = dissent), newest first, ties broken ascending by id —
	// the same order TeamView sorts by — skipping offset rows first. It is the indexed query behind
	// the Team view's capped Steers and Dissents pages (SPEC §14.1), used instead of AllSteers so
	// paging that history never loads the rest of the table. CountSteers answers the same scope's
	// true total with a single COUNT query.
	RecentSteers(ctx context.Context, dossierID *domain.ID, dissentOnly bool, limit, offset int) ([]domain.Steer, error)
	CountSteers(ctx context.Context, dossierID *domain.ID, dissentOnly bool) (int, error)
	// RecentRelayedVerdicts / CountRelayedVerdicts are the same bounded shape for relayed and
	// delegated verdicts (SPEC §7.5, §14.1), behind the Team view's capped RelayedVerdicts page.
	RecentRelayedVerdicts(ctx context.Context, dossierID *domain.ID, limit, offset int) ([]domain.Verdict, error)
	CountRelayedVerdicts(ctx context.Context, dossierID *domain.ID) (int, error)
	// RecentConflicts / CountConflicts are the same bounded shape for steer conflicts
	// (SPEC §7.1–§7.2, §14.1), behind the Team view's capped Conflicts page.
	RecentConflicts(ctx context.Context, dossierID *domain.ID, limit, offset int) ([]domain.SteerConflict, error)
	CountConflicts(ctx context.Context, dossierID *domain.ID) (int, error)
}

// Tx writes each changed record and its audit/outbox pair together (SPEC §1.3 K3, §11.2).
// A failed write poisons the transaction. Update methods use the supplied current revision,
// epoch or state in their predicates. TouchDossier only advances last_event_at.
// TouchRepository only advances last_scan_at; like a heartbeat, scan freshness has no pair (SPEC §4.7).
// AppendEvent writes a pair for protocol decisions without changing a current-state record.
// PruneOutbox deletes the SQLite outbox rows before the first event at or after horizon and
// keeps their audit rows; a Postgres outbox, which holds revision uniqueness, is kept (SPEC §11.2).
type Tx interface {
	Reader
	InsertObjective(context.Context, domain.Objective, domain.AuditRow) error
	SetObjectivePriority(context.Context, domain.ID, int, domain.AuditRow) error
	SetObjectiveEmergency(context.Context, domain.ID, bool, domain.AuditRow) error
	NextOrdinal(ctx context.Context, kind domain.EntityKind, parent domain.ID) (int, error)
	SetAlias(ctx context.Context, kind domain.EntityKind, id domain.ID, alias string, e domain.AuditRow) error
	InsertKeyResult(context.Context, domain.KeyResult, domain.AuditRow) error
	// SetObjective and SetKeyResult write title, closed, and (for a KR) parent, ordinal, and handle.
	// A KR handle change rehomes its dossiers' handles; every replaced handle is kept as a former handle.
	SetObjective(context.Context, domain.Objective, domain.AuditRow) error
	SetKeyResult(context.Context, domain.KeyResult, domain.AuditRow) error
	// DeleteObjective and DeleteKeyResult remove a closed record `teuet okr prune` found no
	// dossier has ever referenced (SPEC §2.6); the paired audit event is kept (K3).
	DeleteObjective(context.Context, domain.ID, domain.AuditRow) error
	DeleteKeyResult(context.Context, domain.ID, domain.AuditRow) error
	// DeleteDossier removes a cancelled dossier `teuet okr prune` found nothing open points at
	// (SPEC §2.6), along with every row that exists only because of it. Audit history is kept in
	// full (K3): audit_events still carries every row it ever wrote naming this dossier.
	DeleteDossier(context.Context, domain.ID, domain.AuditRow) error
	// RememberHandle keeps the handle a dossier held before UpdateDossier moved it.
	RememberHandle(context.Context, domain.FormerHandle) error
	InsertDossier(context.Context, domain.Dossier, domain.AuditRow) error
	UpdateDossier(context.Context, domain.Revision, domain.Dossier, domain.AuditRow) error
	TouchDossier(context.Context, domain.ID, domain.AuditRow) error
	SetRunLimit(ctx context.Context, scope domain.ID, limit *domain.RunLimit, e domain.AuditRow) error
	InsertRun(context.Context, domain.Run, domain.AuditRow) error
	UpdateRun(context.Context, int64, domain.Run, domain.AuditRow) error
	InsertArtifact(context.Context, domain.Artifact, domain.AuditRow) error
	InsertArtifactLink(context.Context, domain.ArtifactLink, domain.AuditRow) error
	InsertProbeResult(context.Context, domain.ProbeResult, domain.AuditRow) error
	InsertVerdict(context.Context, domain.Verdict, domain.AuditRow) error
	InsertAsk(context.Context, domain.Ask, domain.AuditRow) error
	UpdateAsk(context.Context, domain.AskState, domain.Ask, domain.AuditRow) error
	InsertSteer(context.Context, domain.Steer, domain.AuditRow) error
	// MarkLiveMessagesDelivered sets delivered_at for live steer notes once the node
	// acknowledges live injection or the dossier's next run brief folds them in
	// (SPEC §2.7); unaudited, like TouchRepository.
	MarkLiveMessagesDelivered(ctx context.Context, ids []domain.ID, at time.Time) error
	InsertConflict(context.Context, domain.SteerConflict, domain.AuditRow) error
	ResolveConflict(context.Context, domain.SteerConflict, domain.AuditRow) error
	InsertRepository(context.Context, domain.Repository, domain.AuditRow) error
	UpdateRepository(context.Context, domain.Revision, domain.Repository, domain.AuditRow) error
	TouchRepository(ctx context.Context, id domain.ID, scannedAt time.Time) error
	InsertObservation(context.Context, domain.Observation, domain.AuditRow) error
	InsertUnclaimed(context.Context, domain.UnclaimedWork, domain.AuditRow) error
	ResolveUnclaimed(context.Context, domain.UnclaimedWork, domain.AuditRow) error
	AppendEvent(context.Context, domain.AuditRow) error
	PruneOutbox(ctx context.Context, horizon time.Time) error

	// Fleet execution writes; every mutation commits with its audit/outbox pair (SPEC §1.3 K3).
	// UpdateNode compares base revision; UpdateSideEffect and UpdateAlert compare expected state;
	// UpsertShardLock compares expected shard epoch (0 for initial insert);
	// ConsumeWakeTriggers pairs with EntityRun / coordinatorRunID.
	InsertNode(context.Context, domain.Node, domain.AuditRow) error
	UpdateNode(context.Context, domain.Revision, domain.Node, domain.AuditRow) error
	UpsertPool(context.Context, domain.PoolSnapshot, domain.AuditRow) error
	InsertPathClaim(context.Context, domain.PathClaim, domain.AuditRow) error
	ReleasePathClaim(ctx context.Context, id domain.ID, releasedAt time.Time, event domain.AuditRow) error
	InsertSideEffect(context.Context, domain.SideEffect, domain.AuditRow) error
	UpdateSideEffect(context.Context, domain.SideEffectState, domain.SideEffect, domain.AuditRow) error
	InsertAlert(context.Context, domain.Alert, domain.AuditRow) error
	UpdateAlert(context.Context, domain.AlertState, domain.Alert, domain.AuditRow) error
	InsertDigest(context.Context, domain.Digest, domain.AuditRow) error
	UpdateDigestDelivery(context.Context, domain.ID, bool, string, domain.AuditRow) error
	InsertWakeTrigger(context.Context, domain.WakeTrigger, domain.AuditRow) error
	ConsumeWakeTriggers(ctx context.Context, triggerIDs []domain.ID, runID domain.ID, consumedAt time.Time, event domain.AuditRow) error
	ResolvePendingWakeTriggers(ctx context.Context, dossierID domain.ID, event domain.AuditRow) error
	UpsertShardLock(ctx context.Context, expectedEpoch int64, lock domain.ShardLock, event domain.AuditRow) error
	// UpsertHostedL3Lease grants or renews the per-member hosted-L3 lease; expectedEpoch
	// follows the same CAS convention as UpsertShardLock (0 for initial insert).
	UpsertHostedL3Lease(ctx context.Context, expectedEpoch int64, lease domain.HostedL3Lease, event domain.AuditRow) error
	// Hosted liveness is unaudited but shares the lease check and alert or Ask transaction.
	RecordHostInstance(ctx context.Context, hb domain.NodeHeartbeat) error
	RecordHostedL3Heartbeat(ctx context.Context, hb domain.HostedL3Heartbeat) error
	// InsertL3Journal appends the next version of a member's journal artifact (SPEC §8.3,
	// requirement 1); versions are append-only, never edited in place.
	InsertL3Journal(ctx context.Context, journal domain.L3Journal, event domain.AuditRow) error
	UpsertBudgetPolicy(context.Context, domain.BudgetPolicy, domain.AuditRow) error

	// Self-review and evolution writes; every mutation commits with its audit/outbox pair (SPEC §1.3 K3, §5, §6).
	// UpdateAuditFinding, UpdateBlindSample, UpdateProposal, and UpdateExperiment compare expected current state;
	// InsertGenomeVersion deactivates any prior active version for the same track when Active is true.
	InsertAuditFinding(context.Context, domain.AuditFinding, domain.AuditRow) error
	UpdateAuditFinding(context.Context, domain.FindingState, domain.AuditFinding, domain.AuditRow) error
	InsertBlindSample(context.Context, domain.BlindSample, domain.AuditRow) error
	UpdateBlindSample(context.Context, domain.BlindSampleState, domain.BlindSample, domain.AuditRow) error
	InsertEvalCase(context.Context, domain.EvalCase, domain.AuditRow) error
	InsertGenomeVersion(context.Context, domain.GenomeVersion, domain.AuditRow) error
	InsertProposal(context.Context, domain.Proposal, domain.AuditRow) error
	UpdateProposal(context.Context, domain.ProposalState, domain.Proposal, domain.AuditRow) error
	InsertExperiment(context.Context, domain.Experiment, domain.AuditRow) error
	UpdateExperiment(context.Context, domain.ExperimentState, domain.Experiment, domain.AuditRow) error
	InsertExperimentAssignment(context.Context, domain.ExperimentAssignment, domain.AuditRow) error
	IncrementAssignmentDeviation(ctx context.Context, experimentID, dossierID domain.ID, event domain.AuditRow) error
	InsertShadowObservation(context.Context, domain.ShadowObservation, domain.AuditRow) error

	// Team writes; every mutation commits with its audit/outbox pair (SPEC §1.3 K3, §7.5–§7.7, §9.2).
	InsertToken(context.Context, domain.PrincipalToken, domain.AuditRow) error
	RevokeToken(ctx context.Context, id domain.ID, revokedAt time.Time, event domain.AuditRow) error
	UpsertTeamMember(context.Context, domain.TeamMember, domain.AuditRow) error
	InsertGrant(context.Context, domain.AuthorizationGrant, domain.AuditRow) error
	RevokeGrant(ctx context.Context, id domain.ID, revokedAt time.Time, event domain.AuditRow) error
	DenyVerdict(ctx context.Context, id domain.ID, deniedAt time.Time, event domain.AuditRow) error
	MarkVerdictSpotChecked(ctx context.Context, id domain.ID, event domain.AuditRow) error
}
