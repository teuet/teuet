// Package steer implements the L0 steer protocol (SPEC §7.1).
package steer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// Defaults bound interrupting corrective steers (SPEC §7.1, Appendix A).
const (
	CorrectionWindow = 30 * time.Minute
	CorrectionLimit  = 2
)

// Request is an authenticated proposal. Unsolicited and applied revision are computed by L0.
// An Ask reference counts as solicitation only when L0 verifies it against an open Ask (SPEC §2.7, §13.1).
type Request struct {
	DossierID   domain.ID
	OnBehalfOf  *domain.ID
	SourceMsgID string
	Kind        domain.SteerKind
	Scope       domain.SteerScope
	BaseRev     *domain.Revision
	Payload     domain.SteerPayload
	AskID       *domain.ID
	ActionToken string
	Now         bool `json:",omitempty"`
	// Live and TargetRunID mark an info steer sent by `teuet say` for live delivery
	// rather than history only (SPEC §2.7). A nil TargetRunID asks
	// L0 to target the dossier's current active worker run, if any; it stays nil when
	// there is none, and the message waits for the dossier's next run (§7.1, §8.3).
	Live         bool
	TargetRunID  *domain.ID
	Mark         *domain.ActionMark `json:"-"`
	BySupervisor bool               `json:"-"`
}

// Outcome describes a durably recorded steer decision (SPEC §7.1).
type Outcome string

const (
	Applied     Outcome = "applied"
	Stale       Outcome = "stale"
	RateLimited Outcome = "rate_limited"
)

// Result carries the current revision and intervening delta.
// Stale and rate-limited are committed results. The caller may then report rejection (SPEC §7.1).
type Result struct {
	Outcome         Outcome
	CurrentRev      domain.Revision
	State           domain.DossierState `json:",omitempty"`
	Steer           *domain.Steer
	Delta           []domain.AuditRow
	RetryAt         *time.Time    `json:",omitempty"`
	EndedRuns       []domain.ID   `json:",omitempty"`
	ContinuingRuns  []domain.ID   `json:",omitempty"`
	RunNotice       string        `json:",omitempty"`
	Checks          *CheckChanges `json:",omitempty"`
	OldRouting      *Routing      `json:",omitempty"`
	NewRouting      *Routing      `json:",omitempty"`
	RoutingWarnings []string      `json:",omitempty"`

	DeliveryTakenBack bool `json:",omitempty"`
}

// RateLimitMessage formats the refusal for an interrupting correction limit.
func (r Result) RateLimitMessage() string {
	when := ""
	if r.RetryAt != nil {
		when = "next accepted at " + r.RetryAt.UTC().Format(time.RFC3339) + "; "
	}
	return "interrupting correction limit reached; " + when + "use `teuet say` to reach the running worker without ending it"
}

// CheckChanges tells what a correction did to the acceptance checks. Kept holds the checks of
// active rules that stay required beside the checks it names (SPEC §2.7, §6.5).
type CheckChanges struct {
	Added   []domain.Check `json:"added,omitempty"`
	Removed []domain.Check `json:"removed,omitempty"`
	Kept    []domain.Check `json:"kept,omitempty"`
}

type Routing struct {
	Capabilities []string          `json:"required_capabilities"`
	Tier         *domain.ModelTier `json:"min_model_tier"`
}

func RoutingOf(d domain.Dossier) Routing {
	return Routing{domain.NonNilSlice(d.RequiredCapabilities), d.MinModelTier}
}

// Lifecycle applies the validated effect using the selected revision within the same
// transaction, including any lifecycle transitions and epoch revocations (SPEC §3.2, §7.1).
type Lifecycle interface {
	ApplySteerEffect(context.Context, store.Tx, domain.Dossier, domain.Steer) (domain.Dossier, error)
	Interrupts(context.Context, store.Tx, domain.Dossier, domain.Steer) (bool, error)
}

// Processor applies steers inside the caller's transaction. A Go error rolls back the decision (SPEC §7.1).
type Processor interface {
	Apply(context.Context, store.Tx, Lifecycle, domain.Principal, Request, time.Time) (Result, error)
}

// MessageVerifier verifies that a relayed steer's source_msg_id came from onBehalfOf before at (SPEC §7.5).
type MessageVerifier func(ctx context.Context, onBehalfOf domain.ID, sourceMsgID string, at time.Time) (bool, error)

// New constructs the deterministic L0 steer processor (SPEC §1.3 K2, §7.1).
func New(ids domain.IDGenerator) Processor {
	return &processor{ids: ids}
}

// NewWithVerifier constructs an L0 steer processor that accepts verified human-relayed steers (SPEC §7.1, §7.5).
func NewWithVerifier(ids domain.IDGenerator, verify MessageVerifier) Processor {
	return &processor{ids: ids, verify: verify}
}

type processor struct {
	ids    domain.IDGenerator
	verify MessageVerifier
}

func (p *processor) Apply(ctx context.Context, tx store.Tx, lifecycle Lifecycle, actor domain.Principal, req Request, now time.Time) (Result, error) {
	now = domain.UTC(now)
	if err := validateRequest(actor, req, p.verify != nil); err != nil {
		return Result{}, err
	}
	if req.OnBehalfOf != nil || req.SourceMsgID != "" {
		ok, err := p.verify(ctx, *req.OnBehalfOf, req.SourceMsgID, now)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{}, fmt.Errorf("relayed steer message %q could not be verified for %s", req.SourceMsgID, *req.OnBehalfOf)
		}
	}
	dossier, err := tx.Dossier(ctx, req.DossierID)
	if err != nil {
		return Result{}, err
	}
	if req.Scope != domain.SteerInfo && *req.BaseRev != dossier.Rev {
		return p.rejectStale(ctx, tx, actor, req, dossier.Rev, now)
	}

	steer := domain.Steer{
		DossierID: dossier.ID, Author: actor, OnBehalfOf: req.OnBehalfOf, SourceMsgID: req.SourceMsgID,
		Kind: req.Kind, Scope: req.Scope,
		Payload: req.Payload, CreatedAt: now,
		Disposition: domain.SteerApplied, Unsolicited: true, Mark: req.Mark,
	}
	if steer.Scope == domain.SteerInfo {
		if err := classifyAsk(ctx, tx, &steer, req.AskID); err != nil {
			return Result{}, err
		}
		if req.Live {
			steer.Live = true
			if !steer.Payload.ForReviewer() &&
				(dossier.State != domain.DossierDelivered || steer.Payload.Rework || actor.Kind == domain.PrincipalRun) {
				steer.TargetRunID = req.TargetRunID
				if steer.TargetRunID == nil {
					target, err := activeWorkerRunID(ctx, tx, dossier, now)
					if err != nil {
						return Result{}, err
					}
					steer.TargetRunID = target
				}
			}
		}
		steer.ID = p.ids.NewID()
		return p.record(ctx, tx, dossier, steer, false, req.BySupervisor)
	}

	base := *req.BaseRev
	steer.BaseRev = &base
	steer.Payload = normalizePayload(req.Payload, dossier)
	if err := validateTransition(dossier.State, steer.Scope); err != nil {
		return Result{}, err
	}
	history, err := tx.Steers(ctx, dossier.ID)
	if err != nil {
		return Result{}, err
	}
	byMember, err := store.ByMember(ctx, tx)
	if err != nil {
		return Result{}, err
	}
	previous := previousPosition(history, dossier, steer, byMember)
	interrupts := false
	if isCorrective(steer) {
		interrupts, err = lifecycle.Interrupts(ctx, tx, dossier, steer)
		if err != nil {
			return Result{}, err
		}
		if interrupts {
			retryAt, limited, err := correctionLimit(ctx, tx, dossier.ID, steer, byMember)
			if err != nil {
				return Result{}, err
			}
			if limited {
				event := p.event(steer, domain.EventSteerRateLimited)
				event.EntityID = event.EventID
				event.Detail.ReasonCode = "interrupting_correction_limit"
				if err := tx.AppendEvent(ctx, event); err != nil {
					return Result{}, err
				}
				return Result{Outcome: RateLimited, CurrentRev: dossier.Rev, RetryAt: &retryAt}, nil
			}
		}
	}
	if err := classifyAsk(ctx, tx, &steer, req.AskID); err != nil {
		return Result{}, err
	}
	steer.ID = p.ids.NewID()
	dossier, steer, err = applyEffect(ctx, tx, lifecycle, dossier, steer)
	if err != nil {
		return Result{}, err
	}
	result, err := p.record(ctx, tx, dossier, steer, interrupts, req.BySupervisor)
	if err != nil {
		return Result{}, err
	}
	if previous != nil {
		if err := p.notifyOverride(ctx, tx, *previous, steer); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

func (p *processor) notifyOverride(ctx context.Context, tx store.Tx, previous, steer domain.Steer) error {
	event := p.event(steer, domain.EventSteerOverrideNotified)
	event.Detail.RelatedIDs = []domain.ID{previous.ID, previous.Author.ID}
	return tx.AppendEvent(ctx, event)
}

func (p *processor) rejectStale(ctx context.Context, tx store.Tx, actor domain.Principal, req Request, current domain.Revision, now time.Time) (Result, error) {
	delta, err := tx.Audit(ctx, store.AuditFilter{
		DossierID: &req.DossierID, AfterRev: req.BaseRev, ThroughRev: &current,
	})
	if err != nil {
		return Result{}, err
	}
	if delta == nil {
		delta = []domain.AuditRow{}
	}
	event := p.event(domain.Steer{DossierID: req.DossierID, Author: actor, CreatedAt: now}, domain.EventSteerRejectedStale)
	event.EntityID = event.EventID
	event.Detail.ReasonCode = "base_revision_mismatch"
	event.Detail.Changes = []domain.FieldChange{{
		Field: "rev", Before: revisionJSON(*req.BaseRev), After: revisionJSON(current),
	}}
	if err := tx.AppendEvent(ctx, event); err != nil {
		return Result{}, err
	}
	return Result{Outcome: Stale, CurrentRev: current, Delta: delta}, nil
}

func revisionJSON(rev domain.Revision) json.RawMessage {
	return fmt.Appendf(nil, "%d", rev)
}

// activeWorkerRunID finds the dossier's current active (non-ended) worker run, if any,
// so a live `teuet say` with no explicit target lands on the run actually in flight
// (SPEC §2.7, §8.7).
func activeWorkerRunID(ctx context.Context, tx store.Tx, dossier domain.Dossier, now time.Time) (*domain.ID, error) {
	runs, err := tx.Runs(ctx, &dossier.ID)
	if err != nil {
		return nil, err
	}
	for i := range runs {
		run := &runs[i]
		if run.Role == domain.RunWorker && run.EndedAt == nil && run.Kind != domain.KindShadow &&
			run.IntentRev == dossier.Intent.Rev && run.LeaseExpiresAt != nil && run.LeaseExpiresAt.After(now) {
			id := run.ID
			return &id, nil
		}
	}
	return nil, nil
}

func classifyAsk(ctx context.Context, tx store.Tx, steer *domain.Steer, id *domain.ID) error {
	if id == nil || steer.Author.Kind != domain.PrincipalHuman {
		return nil
	}
	ask, err := tx.Ask(ctx, *id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if ask.State == domain.AskOpen && ask.Addressee == steer.Author.ID &&
		!steer.CreatedAt.Before(ask.OpenedAt) && steer.CreatedAt.Before(ask.Deadline) &&
		slices.Contains(ask.DossierIDs, steer.DossierID) {
		steer.Unsolicited = false
		steer.AskID = &ask.ID
	}
	return nil
}

func applyEffect(ctx context.Context, tx store.Tx, lifecycle Lifecycle, dossier domain.Dossier, steer domain.Steer) (domain.Dossier, domain.Steer, error) {
	updated, err := lifecycle.ApplySteerEffect(ctx, tx, dossier, steer)
	if err != nil {
		return domain.Dossier{}, domain.Steer{}, err
	}
	if updated.ID != dossier.ID || updated.Rev <= dossier.Rev {
		return domain.Dossier{}, domain.Steer{}, fmt.Errorf("steer effect did not advance dossier revision: %w", store.ErrConflict)
	}
	steer.AppliedRev = &updated.Rev
	return updated, steer, nil
}

func (p *processor) record(ctx context.Context, tx store.Tx, dossier domain.Dossier, steer domain.Steer, interrupts, bySupervisor bool) (Result, error) {
	event := p.event(steer, domain.EventSteerApplied)
	event.Detail.BySupervisor = bySupervisor
	event.Detail.Action = steer.Mark
	event.Detail.HumanIntervention = !bySupervisor && steer.Author.Kind == domain.PrincipalHuman || (steer.OnBehalfOf != nil && steer.SourceMsgID != "")
	event.Detail.ActiveCorrection = event.Detail.HumanIntervention && steer.Unsolicited && steer.AppliedRev != nil && !KeepsIntent(steer)
	if interrupts {
		event.Detail.ReasonCode = interruptedReason
	} else if steer.Payload.Remark {
		event.Detail.ReasonCode = "remark"
	}
	if err := tx.InsertSteer(ctx, steer, event); err != nil {
		return Result{}, err
	}
	if steer.CreatedAt.After(dossier.LastEventAt) {
		touch := p.event(steer, domain.EventDossierTouched)
		touch.EntityKind, touch.EntityID = domain.EntityDossier, dossier.ID
		touch.Detail.BySupervisor = bySupervisor
		if err := tx.TouchDossier(ctx, dossier.ID, touch); err != nil {
			return Result{}, err
		}
	}
	return Result{Outcome: Applied, CurrentRev: dossier.Rev, State: dossier.State, Steer: &steer}, nil
}

func (p *processor) event(steer domain.Steer, kind domain.EventKind) domain.AuditRow {
	return domain.AuditRow{
		EventID: p.ids.NewID(), Kind: kind, EntityKind: domain.EntitySteer, EntityID: steer.ID,
		DossierID: &steer.DossierID, Actor: steer.Author, At: steer.CreatedAt,
	}
}
