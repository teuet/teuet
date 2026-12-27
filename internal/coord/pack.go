package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// bytesPerToken is the deterministic stand-in for a model tokenizer (SPEC §4.2).
// The cap is applied to canonical JSON of the pack inputs. A single dossier that
// exceeds the cap is still emitted alone; the batch is split instead of truncated.
const bytesPerToken = 4

type unit struct {
	ctx      DossierContext
	triggers []domain.WakeTrigger
}

func (w waker) loadUnits(ctx context.Context, tx store.Tx, pending []domain.WakeTrigger) ([]unit, error) {
	grouped := map[domain.ID][]domain.WakeTrigger{}
	var order []domain.ID
	for _, trigger := range pending {
		if _, ok := grouped[trigger.DossierID]; !ok {
			order = append(order, trigger.DossierID)
		}
		grouped[trigger.DossierID] = append(grouped[trigger.DossierID], trigger)
	}
	slices.Sort(order)
	units := make([]unit, 0, len(order))
	for _, id := range order {
		dossier, err := tx.Dossier(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("coord: load triggered dossier %s: %w", id, err)
		}
		if dossier.WaitingOn == domain.WaitHuman {
			continue
		}
		steers, err := tx.Steers(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("coord: load steers %s: %w", id, err)
		}
		if steers == nil {
			steers = []domain.Steer{}
		}
		// Decisions reach the coordinator only in the reference of its lease (SPEC §4.1).
		steers = slices.DeleteFunc(steers, func(s domain.Steer) bool { return s.Payload.Decision })
		sortSteers(steers)
		rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{
			domain.EventRuleApplied, domain.EventL2Decision, domain.EventDependencyChanged, domain.EventDossierSteered,
		}})
		if err != nil {
			return nil, fmt.Errorf("coord: load actions %s: %w", id, err)
		}
		failed, err := FailedChecks(ctx, tx, dossier)
		if err != nil {
			return nil, err
		}
		triggers := append([]domain.WakeTrigger(nil), grouped[id]...)
		sortTriggers(triggers)
		actions := domain.ItemActions(rows)
		shareReworkText(&dossier, actions)
		units = append(units, unit{
			ctx:      DossierContext{Dossier: dossier, OpenSteers: steers, LastActions: actions, FailedChecks: failed},
			triggers: triggers,
		})
	}
	return units, nil
}

// L2's rework brief can become both the item's approach and the reason in its action log.
// Keep exact matches once, with references to the first copy in this item.
func shareReworkText(d *domain.Dossier, actions []domain.ItemAction) {
	refs := map[string]string{d.Approach: "See current approach."}
	d.Attempts = slices.Clone(d.Attempts)
	for i, attempt := range d.Attempts {
		if ref, ok := refs[attempt.Approach]; ok {
			if len(ref) < len(attempt.Approach) {
				d.Attempts[i].Approach = ref
			}
		} else if attempt.Approach != "" {
			refs[attempt.Approach] = fmt.Sprintf("See attempt %d approach.", attempt.AttemptNo)
		}
	}
	for i, action := range actions {
		if ref := refs[action.Reason]; ref != "" && len(ref) < len(action.Reason) {
			actions[i].Reason = ref
		}
	}
}

func splitPacks(shardKey string, units []unit, canRoute func(...[]string) bool) ([]ContextPack, error) {
	const envelope = len(`{"dossiers":[],"trigger_details":[]}`)
	var packs []ContextPack
	var requirements [][]string
	cur, size := ContextPack{ShardKey: shardKey}, envelope
	for _, item := range units {
		raw, err := json.Marshal(item.ctx)
		if err != nil {
			return nil, fmt.Errorf("coord: estimate context: %w", err)
		}
		details := make([]string, 0, len(item.triggers))
		for _, trigger := range item.triggers {
			details = append(details, trigger.Detail)
		}
		detailJSON, _ := json.Marshal(details)
		itemBytes := len(raw) + len(detailJSON) - 2 // The envelope already includes brackets.
		next := size + itemBytes + 2                // One comma each for dossiers and trigger details.
		required := item.ctx.Dossier.RequiredCapabilities
		requirements = append(requirements, required)
		if len(cur.Triggered) > 0 && (tokens(next) > DefaultContextCapTokens || canRoute != nil && !canRoute(requirements...)) {
			packs = append(packs, cur)
			cur, size = ContextPack{ShardKey: shardKey}, envelope
			requirements = append(requirements[:0], required)
		}
		if len(cur.Triggered) == 0 {
			next = size + itemBytes
		}
		size, cur.EstimatedTokens = next, tokens(next)
		cur.Triggered = append(cur.Triggered, item.ctx)
		cur.Triggers = append(cur.Triggers, item.triggers...)
	}
	if len(cur.Triggered) > 0 {
		packs = append(packs, cur)
	}
	for _, pack := range packs {
		sortTriggers(pack.Triggers)
	}
	return packs, nil
}

func tokens(bytes int) int { return (bytes + bytesPerToken - 1) / bytesPerToken }

func sortSteers(steers []domain.Steer) {
	slices.SortFunc(steers, func(a, b domain.Steer) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

// Each shard is closed at most once per pass, so only the upper cursor must
// include the events from earlier closes in the same transaction.
func wakeCursorRange(ctx context.Context, tx store.Tx) func(string) (int64, int64, error) {
	load := sync.OnceValues(func() (map[string]int64, error) {
		rows, err := readOutbox(ctx, tx)
		if err != nil {
			return nil, err
		}
		cursors := make(map[string]int64)
		for _, row := range rows {
			if row.Event.Kind != domain.EventL2Woken {
				continue
			}
			if run, err := tx.Run(ctx, row.Event.EntityID); err == nil {
				cursors[run.ShardKey] = max(cursors[run.ShardKey], row.Cursor)
			}
		}
		return cursors, nil
	})
	return func(key string) (int64, int64, error) {
		cursors, err := load()
		if err != nil {
			return 0, 0, err
		}
		through, err := tx.LatestOutboxCursor(ctx)
		return cursors[key], through, err
	}
}

func readOutbox(ctx context.Context, tx store.Tx) ([]domain.OutboxRow, error) {
	var all []domain.OutboxRow
	var after int64
	for {
		page, err := tx.Outbox(ctx, after, outboxPage)
		if err != nil {
			return nil, fmt.Errorf("coord: read outbox: %w", err)
		}
		if len(page) == 0 {
			break
		}
		all = append(all, page...)
		after = page[len(page)-1].Cursor
		if len(page) < outboxPage {
			break
		}
	}
	return all, nil
}
