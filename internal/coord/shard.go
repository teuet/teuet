package coord

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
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
// Existing trigger rows keep the key they were written with. A closed item is no load and always
// uses the base key, so that its findings stay in one batch.
func (w waker) assignShard(ctx context.Context, tx store.Tx, dossier domain.Dossier, now time.Time, counts func() (map[domain.ID]int, error)) (string, error) {
	base, err := baseShardKey(ctx, tx, dossier)
	if err != nil || domain.TerminalState(dossier.State) {
		return base, err
	}
	active, err := counts()
	if err != nil {
		return "", err
	}
	locks, err := tx.ShardLocks(ctx)
	if err != nil {
		return "", fmt.Errorf("coord: list shard locks: %w", err)
	}
	currentN, under := readHotState(base, locks)
	desired, nextUnder, changed := nextHotState(currentN, under, active[dossier.KRID], now)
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

func baseShardKey(ctx context.Context, tx store.Tx, dossier domain.Dossier) (string, error) {
	if dossier.KRID != "" {
		return krShardPrefix + string(dossier.KRID), nil
	}
	objectives, err := tx.Objectives(ctx)
	if err != nil {
		return "", fmt.Errorf("coord: list objectives: %w", err)
	}
	if len(objectives) != 1 || objectives[0].ID == "" {
		return "", fmt.Errorf("coord: dossier %s has no KR: %w", dossier.ID, ErrInvalidTrigger)
	}
	return objectiveShardPrefix + string(objectives[0].ID), nil
}

// Rehoming changes triggers and locks, so the active counts stay valid for the pass.
func activeShardCounts(ctx context.Context, tx store.Reader) func() (map[domain.ID]int, error) {
	return sync.OnceValues(func() (map[domain.ID]int, error) {
		dossiers, err := tx.Dossiers(ctx)
		if err != nil {
			return nil, fmt.Errorf("coord: list dossiers: %w", err)
		}
		counts := make(map[domain.ID]int)
		for _, d := range dossiers {
			if !domain.TerminalState(d.State) {
				counts[d.KRID]++
			}
		}
		return counts, nil
	})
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

// dossierWakes counts the coordinator runs this dossier's current intent_rev has already woken,
// per cause and in all (SPEC §4.2). A wake before the latest "retry" answer to a hold
// (domain.L3RetryReason, kernel.retryHeld) does not count: that answer allows new attempts.
func dossierWakes(ctx context.Context, tx store.Tx, dossierID domain.ID, intentRev domain.Revision) (map[domain.WakeCause]int, int, error) {
	triggers, err := loadTriggers(ctx, tx, "", false)
	if err != nil {
		return nil, 0, err
	}
	resetAt, err := latestWakeBudgetResetAt(ctx, tx, dossierID)
	if err != nil {
		return nil, 0, err
	}
	type wake struct {
		run   domain.ID
		cause domain.WakeCause
	}
	seen, runs, wakes := map[wake]bool{}, map[domain.ID]bool{}, map[domain.WakeCause]int{}
	for _, trigger := range triggers {
		if trigger.DossierID != dossierID || trigger.IntentRev != intentRev || trigger.ConsumedByRunID == nil ||
			resetAt != nil && !trigger.CreatedAt.After(*resetAt) {
			continue
		}
		if one := (wake{*trigger.ConsumedByRunID, trigger.Cause}); !seen[one] {
			seen[one], runs[one.run] = true, true
			wakes[one.cause]++
		}
	}
	return wakes, len(runs), nil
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

// Closing a window only adds runs to its own shard, and each key is visited once.
func activeShardWork(ctx context.Context, tx store.Reader) func(string) (bool, error) {
	load := sync.OnceValues(func() (map[string]bool, error) {
		runs, err := tx.ActiveRuns(ctx)
		if err != nil {
			return nil, err
		}
		held := make(map[string]bool)
		for _, run := range runs {
			if run.Role == domain.RunCoordinator {
				held[run.ShardKey] = true
			}
		}
		return held, nil
	})
	return func(key string) (bool, error) {
		held, err := load()
		return held[key], err
	}
}
