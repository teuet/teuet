package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type refusal struct {
	original domain.CoordinatorDecision
	reason   string
}

type refusalKey struct{}

// WithRefusal keeps the original request for replay when L0 applies an escalation instead.
func WithRefusal(ctx context.Context, original domain.CoordinatorDecision, reason string) context.Context {
	return context.WithValue(ctx, refusalKey{}, refusal{original, reason})
}

const decisionResult domain.EventKind = "l2.result"

func (w waker) ApplyDecision(ctx context.Context, tx store.Tx, lifecycle Lifecycle, run domain.Run, decision domain.CoordinatorDecision, now time.Time) (ApplyResult, error) {
	if err := ctx.Err(); err != nil {
		return ApplyResult{}, err
	}
	if tx == nil || w.ids == nil {
		return ApplyResult{}, errors.New("coord: nil transaction or id generator")
	}
	if lifecycle == nil {
		return ApplyResult{}, errors.New("coord: nil lifecycle")
	}
	at, err := requireNow(now)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := validateRun(run); err != nil {
		return ApplyResult{}, err
	}
	if err := validateDecision(decision); err != nil {
		return ApplyResult{}, err
	}
	epoch, err := wokenEpoch(ctx, tx, run.ID)
	if err != nil {
		return ApplyResult{}, err
	}
	lock, found, err := readLock(ctx, tx, run.ShardKey)
	if err != nil {
		return ApplyResult{}, err
	}
	if !found || lock.HolderRunID == nil || lock.Epoch != epoch {
		return ApplyResult{}, ErrStaleShardEpoch
	}
	consumed, err := consumedForRun(ctx, tx, run, decision.DossierID)
	if err != nil {
		return ApplyResult{}, err
	}
	if len(consumed) == 0 {
		return ApplyResult{}, fmt.Errorf("coord: dossier %s run %s: %w", decision.DossierID, run.ID, ErrDossierNotInWake)
	}
	request := decision
	refused, ok := ctx.Value(refusalKey{}).(refusal)
	if ok {
		request = refused.original
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return ApplyResult{}, err
	}
	digest := string(domain.SHA256Hex(raw))
	decided, err := decisionsForRun(ctx, tx, run.ID, &decision.DossierID)
	if err != nil {
		return ApplyResult{}, err
	}
	prior := decided[decision.DossierID]
	if prior.Kind == decisionResult {
		if prior.Detail.ReasonCode != digest || len(prior.Detail.Changes) != 1 {
			return ApplyResult{}, store.ErrConflict
		}
		var result ApplyResult
		err := json.Unmarshal(prior.Detail.Changes[0].After, &result)
		return result, err
	}
	dossier, err := tx.Dossier(ctx, decision.DossierID)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("coord: load dossier %s: %w", decision.DossierID, err)
	}
	switch prior.Kind {
	case domain.EventReworkDecided:
		return ApplyResult{StaleBaseRev: true, CurrentRev: dossier.Rev}, nil
	case domain.EventL2Decision:
		return ApplyResult{}, store.ErrConflict
	}
	if decision.BaseRev != dossier.Rev || !slices.ContainsFunc(consumed, func(t domain.WakeTrigger) bool { return !outdated(dossier, t) }) {
		return w.rejectStale(ctx, tx, run, dossier, consumed, at)
	}

	// The decision comes before its effect, so that a question the effect opens can cite it.
	event := w.event(at, domain.EventL2Decision, domain.EntityDossier, dossier.ID)
	event.Actor = domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
	event.DossierID = &dossier.ID
	event.Detail.ReasonCode = string(decision.Decision)
	event.Detail.RelatedIDs = []domain.ID{run.ID}
	if event.Detail.Changes, err = decisionChanges(consumed, decision); err != nil {
		return ApplyResult{}, err
	}
	if err := tx.AppendEvent(ctx, event); err != nil {
		return ApplyResult{}, err
	}
	updated, attempt, err := lifecycle.ApplyCoordinatorEffect(ctx, tx, run, dossier, decision, at)
	if err != nil {
		return ApplyResult{}, err
	}
	current := updated.Rev
	if current == 0 {
		current = dossier.Rev
	}
	result := ApplyResult{
		Applied: true, CurrentRev: current,
		EscalatedToL3: decision.Decision == domain.CoordEscalateIntent, Attempt: attempt,
		Refused: refused.reason,
	}
	// The decision must precede the effect. Record its reply in the same
	// transaction so later changes to the item cannot change a retry's answer.
	reply, err := json.Marshal(result)
	if err != nil {
		return ApplyResult{}, err
	}
	event = w.event(at, decisionResult, domain.EntityRun, run.ID)
	event.DossierID = &dossier.ID
	event.Detail.RelatedIDs = []domain.ID{run.ID}
	event.Detail.ReasonCode = digest
	event.Detail.Changes = []domain.FieldChange{{Field: "result", After: reply}}
	return result, tx.AppendEvent(ctx, event)
}

func decisionChanges(consumed []domain.WakeTrigger, decision domain.CoordinatorDecision) ([]domain.FieldChange, error) {
	var causes []string
	for _, trigger := range consumed {
		causes = append(causes, string(trigger.Cause))
	}
	slices.Sort(causes)
	cause, err := json.Marshal(strings.Join(slices.Compact(causes), ", "))
	if err != nil {
		return nil, err
	}
	decision.Brief, _ = domain.RedactText(decision.Brief)
	decision.Hypothesis, _ = domain.RedactText(decision.Hypothesis)
	decision.Evidence, decision.Findings = slices.Clone(decision.Evidence), slices.Clone(decision.Findings)
	for i := range decision.Evidence {
		decision.Evidence[i], _ = domain.RedactText(decision.Evidence[i])
	}
	for i := range decision.Findings {
		decision.Findings[i].Reason, _ = domain.RedactText(decision.Findings[i].Reason)
	}
	decided, err := json.Marshal(decision)
	return []domain.FieldChange{{Field: domain.L2CauseField, After: cause}, {Field: domain.L2DecisionField, After: decided}}, err
}

func (w waker) rejectStale(ctx context.Context, tx store.Tx, run domain.Run, dossier domain.Dossier, consumed []domain.WakeTrigger, now time.Time) (ApplyResult, error) {
	result := ApplyResult{StaleBaseRev: true, CurrentRev: dossier.Rev}
	escalated, err := w.retryWake(ctx, tx, dossier, consumed, run.ID, now, ReasonStaleBaseRev, "")
	if err != nil {
		return ApplyResult{}, err
	}
	result.EscalatedToL3 = escalated
	event := w.event(now, domain.EventL2Decision, domain.EntityDossier, dossier.ID)
	event.DossierID = &dossier.ID
	event.Detail.ReasonCode = ReasonStaleBaseRev
	event.Detail.RelatedIDs = []domain.ID{run.ID}
	if err := tx.AppendEvent(ctx, event); err != nil {
		return ApplyResult{}, err
	}
	return result, nil
}

func (w waker) retryWake(ctx context.Context, tx store.Tx, d domain.Dossier, triggers []domain.WakeTrigger, runID domain.ID, now time.Time, reason, failureNote string) (bool, error) {
	triggers = slices.DeleteFunc(triggers, func(trigger domain.WakeTrigger) bool { return outdated(d, trigger) })
	if len(triggers) == 0 {
		return false, nil
	}
	causes := make([]domain.WakeCause, len(triggers))
	for i, trigger := range triggers {
		causes[i] = trigger.Cause
	}
	escalate, err := wakeBudgetSpent(ctx, tx, d, causes)
	if err != nil {
		return false, err
	}
	if !escalate {
		return false, w.requeueTriggers(ctx, tx, d, triggers, now, reason, failureNote)
	}
	event := w.event(now, domain.EventL3Escalated, domain.EntityDossier, d.ID)
	event.DossierID = &d.ID
	event.Detail.ReasonCode = ReasonWakeBudget
	event.Detail.RelatedIDs = []domain.ID{runID}
	return true, tx.AppendEvent(ctx, event)
}

func (w waker) requeueTriggers(ctx context.Context, tx store.Tx, dossier domain.Dossier, consumed []domain.WakeTrigger, now time.Time, reason, failureNote string) error {
	key, err := w.assignShard(ctx, tx, dossier, now, activeShardCounts(ctx, tx))
	if err != nil {
		return err
	}
	for i, previous := range consumed {
		detail := previous.Detail
		if i == 0 && failureNote != "" {
			detail = appendCoordinatorFailureNote(detail, failureNote)
		}
		trigger := domain.WakeTrigger{
			ID: w.ids.NewID(), ShardKey: key, DossierID: dossier.ID, IntentRev: dossier.Intent.Rev,
			Cause: previous.Cause, Detail: detail, CreatedAt: now,
		}
		event := w.event(now, domain.EventL2WakeRequested, domain.EntityWakeTrigger, trigger.ID)
		event.DossierID = &dossier.ID
		event.Detail.ReasonCode = reason
		if err := tx.InsertWakeTrigger(ctx, trigger, event); err != nil {
			return err
		}
	}
	return nil
}

func appendCoordinatorFailureNote(detail, failureNote string) string {
	note := strings.TrimSpace(failureNote)
	if note == "" {
		return detail
	}
	const maxNote = 512
	if len(note) > maxNote {
		note = strings.TrimSpace(note[:maxNote]) + "..."
	}
	line := "Previous coordinator decision refused or failed: " + note
	if strings.Contains(detail, line) {
		return detail
	}
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return line
	}
	return detail + "\n" + line
}

func coordinatorFailureNote(ctx context.Context, r store.Reader, run domain.Run) (string, error) {
	if run.Outcome == nil || *run.Outcome != domain.RunFailed {
		return "", nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{EntityID: &run.ID, Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return "", err
	}
	for _, row := range slices.Backward(rows) {
		for _, ch := range row.Detail.Changes {
			if ch.Field == domain.ReceiptErrorMessageField {
				var msg string
				if json.Unmarshal(ch.After, &msg) == nil {
					return strings.TrimSpace(msg), nil
				}
			}
		}
	}
	return "", nil
}

func decisionsForRun(ctx context.Context, tx store.Reader, runID domain.ID, dossierID *domain.ID) (map[domain.ID]domain.AuditRow, error) {
	kinds := []domain.EventKind{domain.EventL2Decision, domain.EventReworkDecided}
	if dossierID != nil {
		kinds = append(kinds, decisionResult)
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: dossierID, Kinds: kinds})
	if err != nil {
		return nil, err
	}
	decided := make(map[domain.ID]domain.AuditRow)
	for _, ev := range rows {
		if ev.Kind == domain.EventReworkDecided &&
			ev.Detail.ReasonCode != string(domain.SteerApproach) &&
			ev.Detail.ReasonCode != "review_reopened" &&
			ev.Detail.ReasonCode != "unread_message" {
			continue
		}
		if ev.DossierID != nil && slices.Contains(ev.Detail.RelatedIDs, runID) {
			decided[*ev.DossierID] = ev
		}
	}
	return decided, nil
}

// FinishRun returns unprocessed triggers to their shard and releases the group
// when all of its queued or leased runs have ended.
func FinishRun(ctx context.Context, tx store.Tx, ids domain.IDGenerator, run domain.Run, now time.Time, reason string) ([]domain.ID, error) {
	w := waker{ids: ids}
	decided, err := decisionsForRun(ctx, tx, run.ID, nil)
	if err != nil {
		return nil, err
	}
	triggers, err := loadTriggers(ctx, tx, run.ShardKey, false)
	if err != nil {
		return nil, err
	}
	byDossier := make(map[domain.ID][]domain.WakeTrigger)
	var dossierIDs []domain.ID
	for _, trigger := range triggers {
		if trigger.ConsumedByRunID == nil || *trigger.ConsumedByRunID != run.ID || decided[trigger.DossierID].Kind != "" {
			continue
		}
		if len(byDossier[trigger.DossierID]) == 0 {
			dossierIDs = append(dossierIDs, trigger.DossierID)
		}
		byDossier[trigger.DossierID] = append(byDossier[trigger.DossierID], trigger)
	}
	failureNote, err := coordinatorFailureNote(ctx, tx, run)
	if err != nil {
		return nil, err
	}
	var escalated []domain.ID
	for _, id := range domain.OrderedIDs(dossierIDs) {
		d, err := tx.Dossier(ctx, id)
		if err != nil {
			return nil, err
		}
		if stale(d, byDossier[id][0]) || d.State == domain.DossierParked {
			continue
		}
		exhausted, err := w.retryWake(ctx, tx, d, byDossier[id], run.ID, now, reason, failureNote)
		if err != nil {
			return nil, err
		}
		if exhausted {
			escalated = append(escalated, id)
		}
	}
	return escalated, w.releaseShard(ctx, tx, run, now, reason)
}

// CancelQueuedRun retires an unleased coordinator whose wake is being handed
// off to L3. It releases the shard without requeueing the consumed triggers.
func CancelQueuedRun(ctx context.Context, tx store.Tx, ids domain.IDGenerator, run domain.Run, now time.Time, reason string) error {
	if err := validateRun(run); err != nil {
		return err
	}
	w := waker{ids: ids}
	ended := now
	if ended.Before(run.QueuedAt) {
		ended = run.QueuedAt
	}
	run.EndedAt, run.Outcome = &ended, new(domain.RunCancelled)
	run.Cost, run.CostBasis = new(0.0), new(domain.BasisMeasured)
	run.ReservedCost = 0
	event := w.event(now, domain.EventRunRevoked, domain.EntityRun, run.ID)
	event.Detail.ReasonCode = reason
	if err := tx.UpdateRun(ctx, run.LeaseEpoch, run, event); err != nil {
		return err
	}
	return w.releaseShard(ctx, tx, run, now, reason)
}

func (w waker) releaseShard(ctx context.Context, tx store.Tx, run domain.Run, now time.Time, reason string) error {
	lock, found, err := readLock(ctx, tx, run.ShardKey)
	if err != nil || !found || lock.HolderRunID == nil {
		return err
	}
	held, err := activeShardWork(ctx, tx)(run.ShardKey)
	if err != nil || held {
		return err
	}
	released := lock
	released.HolderRunID = nil
	released.LeaseExpiresAt = nil
	released.UpdatedAt = now
	if released.Buckets < 1 {
		released.Buckets = 1
	}
	event := w.event(now, domain.EventShardReleased, domain.EntityShardLock, domain.ID(lock.ShardKey))
	event.Detail.ReasonCode = reason
	event.Detail.RelatedIDs = []domain.ID{run.ID}
	return tx.UpsertShardLock(ctx, lock.Epoch, released, event)
}

func validateRun(run domain.Run) error {
	if run.ID == "" || run.Role != domain.RunCoordinator || run.ShardKey == "" || run.Outcome != nil {
		return fmt.Errorf("coord: run %s: %w", run.ID, ErrNotCoordinator)
	}
	return nil
}

func validateDecision(decision domain.CoordinatorDecision) error {
	if !decision.Decision.Valid() {
		return fmt.Errorf("coord: decision %q: %w", decision.Decision, ErrInvalidDecision)
	}
	if decision.DossierID == "" {
		return fmt.Errorf("coord: decision has no dossier: %w", ErrInvalidDecision)
	}
	if decision.FailureClass != "" && !decision.FailureClass.Valid() {
		return fmt.Errorf("coord: failure class %q: %w", decision.FailureClass, ErrInvalidDecision)
	}
	return nil
}

func wokenEpoch(ctx context.Context, tx store.Tx, runID domain.ID) (int64, error) {
	rows, err := readOutbox(ctx, tx)
	if err != nil {
		return 0, err
	}
	var epoch int64
	found := false
	for _, row := range rows {
		if row.Event.Kind != domain.EventL2Woken || row.Event.EntityID != runID {
			continue
		}
		var parsed, from, through int64
		if _, err := fmt.Sscanf(row.Event.Detail.ReasonCode, "epoch=%d from=%d through=%d", &parsed, &from, &through); err != nil {
			return 0, fmt.Errorf("coord: run %s wake epoch: %w", runID, ErrNotCoordinator)
		}
		epoch = parsed
		found = true
	}
	if !found {
		return 0, fmt.Errorf("coord: run %s has no wake: %w", runID, ErrNotCoordinator)
	}
	return epoch, nil
}

func consumedForRun(ctx context.Context, tx store.Tx, run domain.Run, dossierID domain.ID) ([]domain.WakeTrigger, error) {
	triggers, err := loadTriggers(ctx, tx, run.ShardKey, false)
	if err != nil {
		return nil, err
	}
	var matched []domain.WakeTrigger
	for _, trigger := range triggers {
		if trigger.DossierID != dossierID || trigger.ConsumedByRunID == nil || *trigger.ConsumedByRunID != run.ID {
			continue
		}
		matched = append(matched, trigger)
	}
	return matched, nil
}
