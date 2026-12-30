package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

const maxActionToken = 128

// ActionResult answers "did my action land": the ledger entry recorded under (actor, token),
// or Found=false. Verdicts use their idempotency key as the token.
type ActionResult struct {
	Found      bool              `json:"found"`
	Kind       string            `json:"kind,omitempty"`
	EntityKind domain.EntityKind `json:"entity_kind,omitempty"`
	EntityID   domain.ID         `json:"entity_id,omitempty"`
	DossierID  *domain.ID        `json:"dossier_id,omitempty"`
	At         time.Time         `json:"at,omitzero"`
}

// actionMark derives the replay mark from a request whose token field was cleared, so the
// digest covers exactly what the operator asked for. A request without a token has no mark.
func actionMark(token string, request any) (*domain.ActionMark, error) {
	if token == "" {
		return nil, nil
	}
	if len(token) > maxActionToken || !hasText(token) {
		return nil, invalid("action token must be 1-128 characters")
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	return &domain.ActionMark{Token: token, Digest: hex.EncodeToString(sum[:])}, nil
}

// priorAction returns the entry already recorded under the mark: nil when the token is new,
// the entry on a same-request replay, and a conflict when the token was used for another request.
func (c command) priorAction(mark *domain.ActionMark) (*domain.AuditRow, error) {
	if mark == nil {
		return nil, nil
	}
	row, err := c.tx.ActionEntry(c.ctx, c.actor, mark.Token)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.Detail.Action == nil || row.Detail.Action.Digest != mark.Digest {
		return nil, store.ErrConflict
	}
	return &row, nil
}

// replaySteer rebuilds the original steer result from the recorded entry.
func (c command) replaySteer(row domain.AuditRow) (steer.Result, error) {
	d, err := c.tx.Dossier(c.ctx, *row.DossierID)
	if err != nil {
		return steer.Result{}, err
	}
	history, err := c.tx.Steers(c.ctx, d.ID)
	if err != nil {
		return steer.Result{}, err
	}
	for _, s := range history {
		if s.ID == row.EntityID {
			checks, err := c.recordedCheckChanges(s)
			result := steer.Result{Outcome: steer.Applied, CurrentRev: d.Rev, State: d.State, Steer: &s, Checks: checks}
			if err == nil && s.TargetRunID != nil {
				err = c.replayWorkerMessage(&result)
			}
			if err != nil || !s.Payload.Rework {
				return result, err
			}
			result.DeliveryTakenBack, err = c.messageTookBackDelivery(d.ID, s.ID)
			return result, err
		}
	}
	return steer.Result{}, store.ErrNotFound
}

// Ledger order distinguishes a message before startup from one sent during
// the run even when both events have the same timestamp.
func (c command) replayWorkerMessage(result *steer.Result) error {
	id := *result.Steer.TargetRunID
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		EntityIDs: []domain.ID{id, result.Steer.ID},
		Kinds:     []domain.EventKind{domain.EventRunRevoked, domain.EventRunStarted, domain.EventSteerApplied},
	})
	if err != nil {
		return err
	}
	canInject := false
	for _, event := range rows {
		switch event.Kind {
		case domain.EventRunStarted:
			canInject = event.Detail.ReasonCode == workerInject
		case domain.EventSteerApplied:
			if canInject {
				result.ContinuingRuns = []domain.ID{id}
			}
		case domain.EventRunRevoked:
			if event.Detail.ReasonCode == dispatch.MessageStop && slices.Contains(event.Detail.RelatedIDs, result.Steer.ID) {
				result.EndedRuns = []domain.ID{id}
			}
		}
	}
	return nil
}

func (c command) messageTookBackDelivery(dossierID, messageID domain.ID) (bool, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &dossierID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	return slices.ContainsFunc(rows, func(event domain.AuditRow) bool {
		return event.Detail.ReasonCode == dispatch.UnreadMessageCode && slices.Contains(event.Detail.RelatedIDs, messageID)
	}), err
}

func (c command) recordedCheckChanges(s domain.Steer) (*steer.CheckChanges, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &s.DossierID, Kinds: []domain.EventKind{domain.EventIntentRevised}})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		for _, change := range row.Detail.Changes {
			if change.Field == checkChangesField && slices.Contains(row.Detail.RelatedIDs, s.ID) {
				var checks steer.CheckChanges
				return &checks, json.Unmarshal(change.After, &checks)
			}
		}
	}
	return nil, nil
}

func (s *service) ActionResult(ctx context.Context, actor domain.Principal, token string) (ActionResult, error) {
	if !authenticated(actor) {
		return ActionResult{}, ErrForbidden
	}
	return read(ctx, s.db, func(r store.Reader) (ActionResult, error) {
		if v, err := r.VerdictByKey(ctx, actor.ID, token); err == nil && v.Principal == actor {
			return ActionResult{Found: true, Kind: "verdict." + string(v.Decision), EntityKind: domain.EntityVerdict,
				EntityID: v.ID, DossierID: &v.DossierID, At: v.CreatedAt}, nil
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return ActionResult{}, err
		}
		row, err := r.ActionEntry(ctx, actor, token)
		if errors.Is(err, store.ErrNotFound) {
			return ActionResult{}, nil
		}
		return ActionResult{Found: true, Kind: string(row.Kind), EntityKind: row.EntityKind,
			EntityID: row.EntityID, DossierID: row.DossierID, At: row.At}, err
	})
}
