package coord

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	krShardPrefix        = "KR:"
	objectiveShardPrefix = "O:"
)

// assignShard selects KR:<id>, or O:<id> when the dossier has no KR and the ledger
// has exactly one objective. Hot shards become KR:<id>#<bucket> (SPEC §4.2, §11.5).
// Existing trigger rows keep the key they were written with.
func (w waker) assignShard(ctx context.Context, tx store.Tx, dossier domain.Dossier, now time.Time) (string, error) {
	base, objectiveMode, err := baseShardKey(ctx, tx, dossier)
	if err != nil {
		return "", err
	}
	dossiers, err := tx.Dossiers(ctx)
	if err != nil {
		return "", fmt.Errorf("coord: list dossiers: %w", err)
	}
	active := countActive(dossiers, dossier.KRID, objectiveMode)
	locks, err := tx.ShardLocks(ctx)
	if err != nil {
		return "", fmt.Errorf("coord: list shard locks: %w", err)
	}
	currentN, under := readHotState(base, locks)
	desired, nextUnder, changed := nextHotState(currentN, under, active, now)
	if changed {
		if err := w.persistHotState(ctx, tx, base, locks, currentN, desired, nextUnder, now); err != nil {
			return "", err
		}
	}
	if desired <= 1 {
		return base, nil
	}
	return fmt.Sprintf("%s#%d", base, bucketIndex(dossier.ID, desired)), nil
}

func baseShardKey(ctx context.Context, tx store.Tx, dossier domain.Dossier) (string, bool, error) {
	if dossier.KRID != "" {
		return krShardPrefix + string(dossier.KRID), false, nil
	}
	objectives, err := tx.Objectives(ctx)
	if err != nil {
		return "", false, fmt.Errorf("coord: list objectives: %w", err)
	}
	if len(objectives) != 1 || objectives[0].ID == "" {
		return "", false, fmt.Errorf("coord: dossier %s has no KR: %w", dossier.ID, ErrInvalidTrigger)
	}
	return objectiveShardPrefix + string(objectives[0].ID), true, nil
}

func countActive(dossiers []domain.Dossier, krID domain.ID, objectiveMode bool) int {
	n := 0
	for _, dossier := range dossiers {
		if domain.TerminalState(dossier.State) {
			continue
		}
		if objectiveMode {
			if dossier.KRID == "" {
				n++
			}
			continue
		}
		if dossier.KRID == krID {
			n++
		}
	}
	return n
}

// readHotState trusts the base lock's bucket count once that row exists.
// Child keys are consulted only before the base row is written. The merge hold
// lives on the base row so leftover child locks do not keep a merged shard split.
func readHotState(base string, locks []domain.ShardLock) (int, *time.Time) {
	prefix := base + "#"
	var baseLock *domain.ShardLock
	childN := 1
	for i := range locks {
		lock := &locks[i]
		if lock.ShardKey == base {
			baseLock = lock
			continue
		}
		if !strings.HasPrefix(lock.ShardKey, prefix) {
			continue
		}
		suffix := strings.TrimPrefix(lock.ShardKey, prefix)
		index, err := strconv.Atoi(suffix)
		if err != nil || strconv.Itoa(index) != suffix || index < 0 {
			continue
		}
		if index+1 > childN {
			childN = index + 1
		}
		if lock.Buckets > childN {
			childN = lock.Buckets
		}
	}
	if baseLock != nil {
		n := baseLock.Buckets
		if n < 1 {
			n = 1
		}
		return n, baseLock.UnderMergeSince
	}
	return childN, nil
}

// nextHotState is the hot-shard split and merge-back rule (SPEC §4.2).
// Above 15 active dossiers, n = ceil(active/15). Between 5 and 15 an existing
// split is kept and the merge hold is cleared. Below 5 the hold must run for
// 24h before new triggers return to the base key.
func nextHotState(currentN int, under *time.Time, active int, now time.Time) (int, *time.Time, bool) {
	if currentN < 1 {
		currentN = 1
	}
	now = domain.UTC(now)
	if under != nil {
		held := domain.UTC(*under)
		under = &held
	}
	desired := currentN
	var nextUnder *time.Time
	switch {
	case active > HotShardActiveLimit:
		desired = (active + HotShardActiveLimit - 1) / HotShardActiveLimit
	case currentN > 1 && active < HotShardMergeBelow:
		desired = currentN
		if under == nil {
			held := now
			nextUnder = &held
		} else {
			nextUnder = under
			if !now.Before(under.Add(HotShardMergeHold)) {
				desired = 1
				nextUnder = nil
			}
		}
	case currentN > 1:
		desired = currentN
	default:
		desired = 1
	}
	return desired, nextUnder, desired != currentN || !sameInstant(under, nextUnder)
}

func (w waker) persistHotState(ctx context.Context, tx store.Tx, base string, locks []domain.ShardLock, currentN, desired int, under *time.Time, now time.Time) error {
	var current *domain.ShardLock
	for i := range locks {
		if locks[i].ShardKey == base {
			current = &locks[i]
			break
		}
	}
	next := domain.ShardLock{ShardKey: base, Buckets: desired, UnderMergeSince: under, UpdatedAt: now}
	if next.Buckets < 1 {
		next.Buckets = 1
	}
	expected := int64(0)
	if current != nil {
		next.Epoch = current.Epoch
		next.HolderRunID = current.HolderRunID
		next.LeaseExpiresAt = current.LeaseExpiresAt
		expected = current.Epoch
	}
	event := w.event(now, domain.EventShardLocked, domain.EntityShardLock, domain.ID(base))
	event.Detail.ReasonCode = hotReason(currentN, desired, under)
	if err := tx.UpsertShardLock(ctx, expected, next, event); err != nil {
		return fmt.Errorf("coord: record hot shard %s: %w", base, err)
	}
	return nil
}

func hotReason(currentN, desired int, under *time.Time) string {
	switch {
	case desired == 1 && currentN > 1:
		return "merge_back"
	case desired > currentN:
		return "hot_split"
	case under != nil:
		return "merge_hold"
	default:
		return "hot_shard"
	}
}

// bucketIndex hashes the dossier id into [0, n). The digest is SHA-256 so the
// bucket stays put for a given id and bucket count (SPEC §4.2, §1.3 K2).
func bucketIndex(id domain.ID, n int) int {
	if n <= 1 {
		return 0
	}
	sum := sha256.Sum256([]byte(id))
	var value uint64
	for i := 0; i < 8; i++ {
		value = (value << 8) | uint64(sum[i])
	}
	return int(value % uint64(n))
}

func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// dossierWakes counts the coordinator runs this dossier's current intent_rev has already woken
// (SPEC §4.2). A wake trigger consumed before the dossier's latest owner "retry" answer
// (domain.L3RetryReason, kernel.answerL3HoldRetry) does not count: that answer is the owner
// manually authorizing one more attempt after a wake-budget or escalate-intent L3 hold, and
// without this cutoff the next trigger would immediately re-trip the same spent budget and
// re-escalate, since intent_rev itself does not change on a bare retry.
func dossierWakes(ctx context.Context, tx store.Tx, dossierID domain.ID, intentRev domain.Revision) (int, error) {
	triggers, err := loadTriggers(ctx, tx, "", false)
	if err != nil {
		return 0, err
	}
	resetAt, err := latestWakeBudgetResetAt(ctx, tx, dossierID)
	if err != nil {
		return 0, err
	}
	seen := map[domain.ID]struct{}{}
	for _, trigger := range triggers {
		if trigger.DossierID != dossierID || trigger.IntentRev != intentRev || trigger.ConsumedByRunID == nil {
			continue
		}
		if resetAt != nil && !trigger.CreatedAt.After(*resetAt) {
			continue
		}
		seen[*trigger.ConsumedByRunID] = struct{}{}
	}
	return len(seen), nil
}

// autoWakeRetryGranted reports whether L0 has already spent its one automatic extra wake
// (wakeBudgetDecision, waker.go) for dossierID's intentRev. Unlike dossierWakes, this is not
// reset by an owner "retry" answer: the grant is a one-time-per-revision allowance, so once it
// is spent a later exhaustion for the same intent_rev escalates even after the owner has
// manually retried past an earlier hold.
func autoWakeRetryGranted(ctx context.Context, tx store.Tx, dossierID domain.ID, intentRev domain.Revision) (bool, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{
		DossierID: &dossierID,
		Kinds:     []domain.EventKind{domain.EventL2WakeBudgetAutoRetried},
	})
	if err != nil {
		return false, err
	}
	marker := autoWakeRetryReason(intentRev)
	for _, row := range rows {
		if row.Detail.ReasonCode == marker {
			return true, nil
		}
	}
	return false, nil
}

// autoWakeRetryReason encodes the intent_rev an automatic wake-budget retry was granted for,
// so autoWakeRetryGranted can tell a grant for the dossier's current revision from a stale one.
func autoWakeRetryReason(intentRev domain.Revision) string {
	return fmt.Sprintf("intent_rev=%d", intentRev)
}

// latestWakeBudgetResetAt returns the time of the dossier's most recent owner "retry" answer
// to an L3 hold, or nil if it never had one.
func latestWakeBudgetResetAt(ctx context.Context, tx store.Tx, dossierID domain.ID) (*time.Time, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{
		DossierID: &dossierID,
		Kinds:     []domain.EventKind{domain.EventDossierWaitingChanged},
	})
	if err != nil {
		return nil, err
	}
	var latest *time.Time
	for _, row := range rows {
		if row.Detail.ReasonCode != domain.L3RetryReason {
			continue
		}
		if latest == nil || row.At.After(*latest) {
			at := row.At
			latest = &at
		}
	}
	return latest, nil
}

func shardWakesInHour(ctx context.Context, tx store.Tx, shardKey string, now time.Time) (int, error) {
	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("coord: list runs: %w", err)
	}
	cutoff := now.Add(-shardBudgetWindow)
	n := 0
	for _, run := range runs {
		if run.Role != domain.RunCoordinator || run.ShardKey != shardKey {
			continue
		}
		if run.StartedAt.After(cutoff) && !run.StartedAt.After(now) {
			n++
		}
	}
	return n, nil
}

func loadTriggers(ctx context.Context, tx store.Tx, shardKey string, pendingOnly bool) ([]domain.WakeTrigger, error) {
	triggers, err := tx.WakeTriggers(ctx, shardKey, pendingOnly)
	if err != nil {
		return nil, fmt.Errorf("coord: list wake triggers: %w", err)
	}
	if triggers == nil {
		return []domain.WakeTrigger{}, nil
	}
	return triggers, nil
}

func readLock(ctx context.Context, tx store.Tx, shardKey string) (domain.ShardLock, bool, error) {
	lock, err := tx.ShardLock(ctx, shardKey)
	if errors.Is(err, store.ErrNotFound) {
		return domain.ShardLock{}, false, nil
	}
	if err != nil {
		return domain.ShardLock{}, false, fmt.Errorf("coord: load shard lock %s: %w", shardKey, err)
	}
	return lock, true, nil
}

func shardHasWork(ctx context.Context, tx store.Reader, shardKey string) (bool, error) {
	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return false, err
	}
	for _, run := range runs {
		if run.Role == domain.RunCoordinator && run.ShardKey == shardKey && run.EndedAt == nil {
			return true, nil
		}
	}
	return false, nil
}
