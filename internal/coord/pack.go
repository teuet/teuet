package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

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
	deps     []domain.Dossier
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
		sortSteers(steers)
		triggers := append([]domain.WakeTrigger(nil), grouped[id]...)
		sortTriggers(triggers)
		deps, err := directDeps(ctx, tx, dossier)
		if err != nil {
			return nil, err
		}
		units = append(units, unit{
			ctx:      DossierContext{Dossier: dossier, OpenSteers: steers},
			triggers: triggers, deps: deps,
		})
	}
	return units, nil
}

func directDeps(ctx context.Context, tx store.Tx, dossier domain.Dossier) ([]domain.Dossier, error) {
	ids := domain.OrderedIDs(dossier.DependsOn)
	deps := make([]domain.Dossier, 0, len(ids))
	for _, id := range ids {
		if id == "" || id == dossier.ID {
			continue
		}
		dep, err := tx.Dossier(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("coord: load dependency %s: %w", id, err)
		}
		deps = append(deps, dep)
	}
	return deps, nil
}

func splitPacks(shardKey string, units []unit) ([]ContextPack, error) {
	const envelope = len(`{"dossiers":[],"dependencies":[],"trigger_details":[]}`)
	var packs []ContextPack
	cur := ContextPack{ShardKey: shardKey}
	// Members with size zero are triggered. Dependencies include their separating comma.
	members := map[domain.ID]int{}
	deps := map[domain.ID]domain.Dossier{}
	depSizes := map[domain.ID]int{}
	inputBytes, depBytes := envelope, 0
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
		for _, dep := range item.deps {
			if depSizes[dep.ID] == 0 {
				raw, err := json.Marshal(dep)
				if err != nil {
					return nil, fmt.Errorf("coord: estimate context: %w", err)
				}
				depSizes[dep.ID], deps[dep.ID] = len(raw)+1, dep
			}
		}

		id := item.ctx.Dossier.ID
		for {
			nextDeps := depBytes - members[id]
			for _, dep := range item.deps {
				if _, present := members[dep.ID]; !present {
					nextDeps += depSizes[dep.ID]
				}
			}
			nextInput := inputBytes + itemBytes
			if len(cur.Triggered) > 0 {
				nextInput += 2 // One comma each for dossiers and trigger details.
			}
			tokens := (nextInput + max(0, nextDeps-1) + bytesPerToken - 1) / bytesPerToken
			if len(cur.Triggered) > 0 && tokens > DefaultContextCapTokens {
				packs = append(packs, finishPack(cur, members, deps))
				cur = ContextPack{ShardKey: shardKey}
				clear(members)
				inputBytes, depBytes = envelope, 0
				continue
			}
			inputBytes, depBytes = nextInput, nextDeps
			cur.EstimatedTokens = tokens
			cur.Triggered = append(cur.Triggered, item.ctx)
			cur.Triggers = append(cur.Triggers, item.triggers...)
			members[id] = 0
			for _, dep := range item.deps {
				if _, present := members[dep.ID]; !present {
					members[dep.ID] = depSizes[dep.ID]
				}
			}
			break
		}
	}
	if len(cur.Triggered) > 0 {
		packs = append(packs, finishPack(cur, members, deps))
	}
	return packs, nil
}

func finishPack(pack ContextPack, members map[domain.ID]int, deps map[domain.ID]domain.Dossier) ContextPack {
	sortTriggers(pack.Triggers)
	for id, size := range members {
		if size > 0 {
			pack.DirectDeps = append(pack.DirectDeps, deps[id])
		}
	}
	slices.SortFunc(pack.DirectDeps, func(a, b domain.Dossier) int { return cmp.Compare(a.ID, b.ID) })
	return pack
}

func sortSteers(steers []domain.Steer) {
	slices.SortFunc(steers, func(a, b domain.Steer) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func cursorRange(ctx context.Context, tx store.Tx, shardKey string) (int64, int64, error) {
	rows, err := readOutbox(ctx, tx)
	if err != nil {
		return 0, 0, err
	}
	var through int64
	var from int64
	for _, row := range rows {
		if row.Cursor > through {
			through = row.Cursor
		}
		if row.Event.Kind != domain.EventL2Woken {
			continue
		}
		run, err := tx.Run(ctx, row.Event.EntityID)
		if err != nil {
			continue
		}
		if run.ShardKey == shardKey && row.Cursor > from {
			from = row.Cursor
		}
	}
	return from, through, nil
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
