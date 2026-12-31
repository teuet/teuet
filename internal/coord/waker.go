package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ShardLeaseTTL supplies the timestamp required by the shard lock schema.
// Ownership follows queued and leased runs through their terminal receipts or reclaim.
const ShardLeaseTTL = 120 * time.Second

const (
	coordinatorRouter = "phase1-static"
	coordinatorPolicy = "phase1-v1"
	outboxPage        = 256
)

type waker struct {
	ids domain.IDGenerator
}

func (w waker) NoteTrigger(ctx context.Context, tx store.Tx, req TriggerRequest) (NoteResult, error) {
	if err := ctx.Err(); err != nil {
		return NoteResult{}, err
	}
	if tx == nil || w.ids == nil {
		return NoteResult{}, errors.New("coord: nil transaction or id generator")
	}
	now, err := requireNow(req.Now)
	if err != nil {
		return NoteResult{}, err
	}
	if req.DossierID == "" || domain.WakeRules[req.Cause].Who != "l2" || domain.WakeRules[req.Cause].Wakes == "" {
		return NoteResult{}, fmt.Errorf("coord: dossier %q cause %q: %w", req.DossierID, req.Cause, ErrInvalidTrigger)
	}
	dossier, err := tx.Dossier(ctx, req.DossierID)
	if err != nil {
		return NoteResult{}, fmt.Errorf("coord: load dossier %s: %w", req.DossierID, err)
	}
	if domain.TerminalState(dossier.State) != (req.Cause == domain.WakeClosedFindings) {
		return NoteResult{}, fmt.Errorf("coord: dossier %s is %s: %w", dossier.ID, dossier.State, ErrNotWakeable)
	}
	if dossier.Intent.Rev <= 0 {
		return NoteResult{}, fmt.Errorf("coord: dossier %s has no intent revision: %w", dossier.ID, ErrInvalidTrigger)
	}

	key, err := w.assignShard(ctx, tx, dossier, now, activeShardCounts(ctx, tx))
	if err != nil {
		return NoteResult{}, err
	}
	escalate, err := wakeBudgetSpent(ctx, tx, dossier, []domain.WakeCause{req.Cause})
	if err != nil {
		return NoteResult{}, err
	}
	if escalate {
		event := w.event(now, domain.EventL3Escalated, domain.EntityDossier, dossier.ID)
		event.DossierID = &dossier.ID
		event.Detail.ReasonCode = ReasonWakeBudget
		event.Detail.RelatedIDs = []domain.ID{domain.ID(key)}
		if err := tx.AppendEvent(ctx, event); err != nil {
			return NoteResult{}, err
		}
		return NoteResult{ShardKey: key, EscalatedToL3: true, Reason: ReasonWakeBudget}, nil
	}

	if req.Cause == domain.WakeUpstreamChanged {
		if merged, ok, err := w.coalesceUpstreamTrigger(ctx, tx, dossier, req.Detail, now); err != nil {
			return NoteResult{}, err
		} else if ok {
			return NoteResult{ShardKey: merged.ShardKey, Trigger: &merged}, nil
		}
	}

	trigger := domain.WakeTrigger{
		ID: w.ids.NewID(), ShardKey: key, DossierID: dossier.ID, IntentRev: dossier.Intent.Rev,
		Cause: req.Cause, Detail: req.Detail, CreatedAt: now,
	}
	event := w.event(now, domain.EventL2WakeRequested, domain.EntityWakeTrigger, trigger.ID)
	event.DossierID = &dossier.ID
	event.Detail.ReasonCode = string(req.Cause)
	if err := tx.InsertWakeTrigger(ctx, trigger, event); err != nil {
		return NoteResult{}, err
	}
	return NoteResult{ShardKey: key, Trigger: &trigger}, nil
}

// UpstreamIDFromDetail extracts the upstream item ID from an upstream_changed detail
// formatted as "<title> (<id>): <changes>".
func UpstreamIDFromDetail(detail string) domain.ID {
	label := detail
	if idx := strings.LastIndex(detail, ": "); idx >= 0 {
		label = detail[:idx]
	}
	if open := strings.LastIndexByte(label, '('); open >= 0 && strings.HasSuffix(label, ")") {
		return domain.ID(label[open+1 : len(label)-1])
	}
	return ""
}

// coalesceUpstreamTrigger merges another upstream_changed notice for the same upstream item into
// the existing pending trigger so several changes between two wakes make one trigger (SPEC §4.2).
func (w waker) coalesceUpstreamTrigger(ctx context.Context, tx store.Tx, dossier domain.Dossier, detail string, now time.Time) (domain.WakeTrigger, bool, error) {
	upID := UpstreamIDFromDetail(detail)
	if upID == "" {
		return domain.WakeTrigger{}, false, nil
	}
	allPending, err := tx.WakeTriggers(ctx, "", true)
	if err != nil {
		return domain.WakeTrigger{}, false, err
	}
	var pending []domain.WakeTrigger
	match := -1
	for _, tr := range allPending {
		if tr.DossierID != dossier.ID {
			continue
		}
		if tr.Cause == domain.WakeUpstreamChanged && tr.IntentRev == dossier.Intent.Rev && UpstreamIDFromDetail(tr.Detail) == upID {
			match = len(pending)
		}
		pending = append(pending, tr)
	}
	if match < 0 {
		return domain.WakeTrigger{}, false, nil
	}
	merged := mergeUpstreamDetail(pending[match].Detail, detail)
	if merged == pending[match].Detail {
		return pending[match], true, nil
	}
	pending[match].Detail = merged
	event := w.event(now, domain.EventL2WakeRequested, domain.EntityDossier, dossier.ID)
	event.DossierID = &dossier.ID
	event.Detail.ReasonCode = string(domain.WakeUpstreamChanged)
	if err := tx.ResolvePendingWakeTriggers(ctx, dossier.ID, event); err != nil {
		return domain.WakeTrigger{}, false, err
	}
	for _, tr := range pending {
		inserted := w.event(now, domain.EventL2WakeRequested, domain.EntityWakeTrigger, tr.ID)
		inserted.DossierID = &dossier.ID
		inserted.Detail.ReasonCode = string(tr.Cause)
		if err := tx.InsertWakeTrigger(ctx, tr, inserted); err != nil {
			return domain.WakeTrigger{}, false, err
		}
	}
	return pending[match], true, nil
}

func mergeUpstreamDetail(existing, added string) string {
	split := func(s string) (string, []string) {
		idx := strings.LastIndex(s, ": ")
		if idx < 0 {
			return s, nil
		}
		return s[:idx], strings.Split(s[idx+2:], ", ")
	}
	_, prev := split(existing)
	label, next := split(added)
	var changes []string
	for _, ch := range append(prev, next...) {
		if ch != "" && !slices.Contains(changes, ch) {
			changes = append(changes, ch)
		}
	}
	if len(changes) == 0 {
		return added
	}
	return label + ": " + strings.Join(changes, ", ")
}

// wakeBudgetSpent reports whether the item has had all wakes of one of causes, or of any cause,
// for its goal revision (SPEC §4.2).
func wakeBudgetSpent(ctx context.Context, tx store.Tx, dossier domain.Dossier, causes []domain.WakeCause) (bool, error) {
	wakes, all, err := dossierWakes(ctx, tx, dossier.ID, dossier.Intent.Rev)
	return all >= MaxWakesPerDossierRev || slices.ContainsFunc(causes, func(cause domain.WakeCause) bool {
		return wakes[cause] >= MaxWakesPerCause
	}), err
}

func (w waker) CloseWindow(ctx context.Context, tx store.Tx, objects cas.Store, shardKey string, now time.Time, canRoute func(...domain.Dossier) bool) (CloseWindowResult, error) {
	if err := ctx.Err(); err != nil {
		return CloseWindowResult{}, err
	}
	if tx == nil || w.ids == nil {
		return CloseWindowResult{}, errors.New("coord: nil transaction or id generator")
	}
	at, err := requireNow(now)
	if err != nil {
		return CloseWindowResult{}, err
	}
	if err := w.rehomePending(ctx, tx, at); err != nil {
		return CloseWindowResult{}, err
	}
	if shardKey != "" {
		return w.closeOne(ctx, tx, objects, shardKey, at, activeShardWork(ctx, tx), wakeCursorRange(ctx, tx), canRoute)
	}
	return w.closeReady(ctx, tx, objects, at, canRoute)
}

func (w waker) closeReady(ctx context.Context, tx store.Tx, objects cas.Store, now time.Time, canRoute func(...domain.Dossier) bool) (CloseWindowResult, error) {
	pending, err := loadTriggers(ctx, tx, "", true)
	if err != nil {
		return CloseWindowResult{}, err
	}
	keys := make(map[string]struct{})
	for _, trigger := range pending {
		keys[trigger.ShardKey] = struct{}{}
	}

	hasWork := activeShardWork(ctx, tx)
	cursors := wakeCursorRange(ctx, tx)
	var result, deferred CloseWindowResult
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		one, err := w.closeOne(ctx, tx, objects, key, now, hasWork, cursors, canRoute)
		if err != nil {
			return CloseWindowResult{}, err
		}
		if len(one.Packs) == 0 {
			if one.Deferred {
				if !deferred.Deferred {
					deferred = one
				} else if deferred.Reason != one.Reason {
					deferred.Reason = "deferred"
				}
			}
			continue
		}
		if len(result.Packs) == 0 {
			result.ShardKey, result.ShardEpoch = one.ShardKey, one.ShardEpoch
		} else {
			result.ShardKey, result.ShardEpoch = "", 0
		}
		result.Packs = append(result.Packs, one.Packs...)
		result.QueuedRuns = append(result.QueuedRuns, one.QueuedRuns...)
	}
	if len(result.Packs) == 0 {
		return CloseWindowResult{Deferred: deferred.Deferred, Reason: deferred.Reason}, nil
	}
	return result, nil
}

func (w waker) closeOne(ctx context.Context, tx store.Tx, objects cas.Store, shardKey string, now time.Time,
	hasWork func(string) (bool, error), cursors func(string) (int64, int64, error), canRoute func(...domain.Dossier) bool) (CloseWindowResult, error) {
	result := CloseWindowResult{ShardKey: shardKey}
	// A closed key result or objective never gets a run; its triggers stay pending.
	if closed, err := ShardClosed(ctx, tx, shardKey); err != nil || closed {
		return result, err
	}
	pending, err := loadTriggers(ctx, tx, shardKey, true)
	if err != nil {
		return CloseWindowResult{}, err
	}
	if len(pending) == 0 {
		return result, nil
	}
	sortTriggers(pending)
	if now.Before(pending[0].CreatedAt.Add(CoalesceWindow)) {
		result.Deferred = true
		result.Reason = ReasonCoalesceWindow
		return result, nil
	}

	lock, _, err := readLock(ctx, tx, shardKey)
	if err != nil {
		return CloseWindowResult{}, err
	}
	result.ShardEpoch = lock.Epoch
	held, err := hasWork(shardKey)
	if err != nil {
		return CloseWindowResult{}, err
	}
	if held {
		result.Deferred = true
		result.Reason = ReasonShardLocked
		return result, nil
	}

	units, err := w.loadUnits(ctx, tx, pending)
	if err != nil || len(units) == 0 {
		return CloseWindowResult{}, err
	}
	from, through, err := cursors(shardKey)
	if err != nil {
		return CloseWindowResult{}, err
	}
	packs, err := splitPacks(shardKey, units, canRoute)
	if err != nil {
		return CloseWindowResult{}, err
	}
	epoch := lock.Epoch + 1
	runs := make([]domain.Run, 0, len(packs))
	for i := range packs {
		pack := &packs[i]
		pack.ShardEpoch, pack.FromCursor, pack.ThroughCursor = epoch, from, through
		run, err := w.enqueuePack(ctx, tx, objects, pack, now)
		if err != nil {
			return CloseWindowResult{}, err
		}
		runs = append(runs, run)
	}

	holder := runs[len(runs)-1].ID
	lease := now.Add(ShardLeaseTTL)
	next := domain.ShardLock{
		ShardKey: shardKey, Epoch: epoch, HolderRunID: &holder, LeaseExpiresAt: &lease,
		Buckets: max(1, lock.Buckets), UnderMergeSince: lock.UnderMergeSince, UpdatedAt: now,
	}
	event := w.event(now, domain.EventShardLocked, domain.EntityShardLock, domain.ID(shardKey))
	event.Detail.ReasonCode = "acquired"
	event.Detail.RelatedIDs = runIDs(runs)
	if err := tx.UpsertShardLock(ctx, lock.Epoch, next, event); err != nil {
		return CloseWindowResult{}, err
	}
	result.ShardEpoch = epoch
	result.Packs = packs
	result.QueuedRuns = runs
	return result, nil
}

func (w waker) enqueuePack(ctx context.Context, tx store.Tx, objects cas.Store, pack *ContextPack, now time.Time) (domain.Run, error) {
	tier := string(domain.BaseTier(nil, domain.RunCoordinator, false))
	provenance := domain.RunFromScheduled
	run := domain.Run{
		ID: w.ids.NewID(), Role: domain.RunCoordinator, Kind: domain.KindFleet, Cause: domain.RunCauseFirst, ModelTier: &tier, ShardKey: pack.ShardKey,
		RouterStateVer: coordinatorRouter, PolicyPackVer: coordinatorPolicy, Provenance: &provenance, QueuedAt: now,
	}
	queued := w.event(now, domain.EventRunQueued, domain.EntityRun, run.ID)
	queued.Detail.ReasonCode = pack.ShardKey
	raw, err := json.Marshal(pack)
	if err != nil {
		return domain.Run{}, err
	}
	if err := KeepBrief(ctx, tx, objects, w.ids, &queued, string(raw)); err != nil {
		return domain.Run{}, err
	}
	if err := tx.InsertRun(ctx, run, queued); err != nil {
		return domain.Run{}, err
	}
	ids := make([]domain.ID, len(pack.Triggers))
	for i := range pack.Triggers {
		ids[i] = pack.Triggers[i].ID
		consumed := run.ID
		at := now
		pack.Triggers[i].ConsumedByRunID = &consumed
		pack.Triggers[i].ConsumedAt = &at
	}
	woken := w.event(now, domain.EventL2Woken, domain.EntityRun, run.ID)
	woken.Detail.ReasonCode = fmt.Sprintf("epoch=%d from=%d through=%d", pack.ShardEpoch, pack.FromCursor, pack.ThroughCursor)
	woken.Detail.RelatedIDs = append([]domain.ID(nil), ids...)
	if err := tx.ConsumeWakeTriggers(ctx, ids, run.ID, now, woken); err != nil {
		return domain.Run{}, err
	}
	return run, nil
}

func (w waker) event(at time.Time, kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
	return domain.AuditRow{
		EventID: w.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id,
		Actor: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}, At: at,
	}
}

func requireNow(now time.Time) (time.Time, error) {
	if now.IsZero() {
		return time.Time{}, fmt.Errorf("coord: zero timestamp: %w", ErrInvalidTrigger)
	}
	return domain.UTC(now), nil
}

func sortTriggers(triggers []domain.WakeTrigger) {
	slices.SortFunc(triggers, func(a, b domain.WakeTrigger) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func runIDs(runs []domain.Run) []domain.ID {
	ids := make([]domain.ID, len(runs))
	for i := range runs {
		ids[i] = runs[i].ID
	}
	return ids
}
