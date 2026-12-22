package work

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const legacyClaimFingerprint = "claim_request_sha256"

func (p processor) Claim(ctx context.Context, tx store.Tx, lifecycle Lifecycle, actor domain.Principal, req ClaimRequest, now time.Time) (ClaimResult, error) {
	if err := validateClaimActor(actor, req.IdempotencyKey); err != nil {
		return ClaimResult{}, err
	}
	if req.ItemID == "" {
		return ClaimResult{}, fmt.Errorf("claim requires a work item")
	}
	draft, err := claimDraft(req.DossierID, req.BaseRev, req.NewDossier)
	if err != nil {
		return ClaimResult{}, err
	}
	req.NewDossier = draft
	digest, err := fingerprintClaim("claim", "claim", req)
	if err != nil {
		return ClaimResult{}, err
	}
	requestID := domain.ClaimRequestID{
		Actor:          actor,
		IdempotencyKey: req.IdempotencyKey,
		RequestSHA256:  digest,
	}
	if req.IdempotencyKey != "" {
		existing, err := lookupClaimKey(ctx, tx, requestID, req.ItemID)
		if err == nil {
			return loadClaimResult(ctx, tx, existing)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return ClaimResult{}, err
		}
	}
	item, err := tx.UnclaimedItem(ctx, req.ItemID)
	if err != nil {
		return ClaimResult{}, err
	}
	if item.State == domain.UnclaimedClaimed {
		return replayClaim(ctx, tx, item, requestID)
	}
	now = domain.UTC(now)
	if item.State != domain.UnclaimedOpen || !now.Before(item.ExpiresAt) {
		return ClaimResult{}, fmt.Errorf("work item is no longer claimable: %w", store.ErrConflict)
	}
	observation, err := tx.Observation(ctx, item.ObservationID)
	if err != nil {
		return ClaimResult{}, err
	}

	dossier, err := claimDossier(ctx, tx, lifecycle, actor, req.DossierID, req.BaseRev, req.NewDossier, observation.RepoID, now)
	if err != nil {
		return ClaimResult{}, err
	}
	item, err = p.resolveClaim(ctx, tx, lifecycle, dossier, observation, item, requestID, now)
	if err != nil {
		return ClaimResult{}, err
	}
	dossier, err = tx.Dossier(ctx, dossier.ID)
	if err != nil {
		return ClaimResult{}, err
	}
	return ClaimResult{Item: item, Dossier: dossier}, nil
}

func (p processor) ClaimRef(ctx context.Context, tx store.Tx, lifecycle Lifecycle, actor domain.Principal, req ClaimRefRequest, now time.Time) (ClaimRefResult, error) {
	if err := validateClaimActor(actor, req.IdempotencyKey); err != nil {
		return ClaimRefResult{}, err
	}
	if !localRef(req.Ref) {
		return ClaimRefResult{}, fmt.Errorf("ref claim requires HEAD or a full local branch ref")
	}
	if req.RepoID != nil && *req.RepoID == "" {
		return ClaimRefResult{}, fmt.Errorf("repository ID must not be empty")
	}
	draft, err := claimDraft(req.DossierID, req.BaseRev, req.NewDossier)
	if err != nil {
		return ClaimRefResult{}, err
	}
	req.NewDossier = draft
	digest, err := fingerprintClaim("claim_ref", "ref claim", req)
	if err != nil {
		return ClaimRefResult{}, err
	}
	requestID := domain.ClaimRequestID{Actor: actor, IdempotencyKey: req.IdempotencyKey, RequestSHA256: digest}
	if req.IdempotencyKey != "" {
		existing, err := lookupClaimKey(ctx, tx, requestID, "")
		if err == nil {
			return replayRefClaim(ctx, tx, req.Ref, existing, requestID)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return ClaimRefResult{}, err
		}
	}
	if req.RepoID != nil {
		if _, err := tx.Repository(ctx, *req.RepoID); err != nil {
			return ClaimRefResult{}, err
		}
	}

	now = domain.UTC(now)
	openState := domain.UnclaimedOpen
	openItems, err := tx.Unclaimed(ctx, &openState)
	if err != nil {
		return ClaimRefResult{}, err
	}
	observations, err := tx.Observations(ctx, req.RepoID)
	if err != nil {
		return ClaimRefResult{}, err
	}
	repos, err := tx.Repositories(ctx)
	if err != nil {
		return ClaimRefResult{}, err
	}
	repoTips := make(map[domain.ID][]domain.GitTip, len(repos))
	for _, r := range repos {
		repoTips[r.ID] = r.RefTips
	}
	obsByID := make(map[domain.ID]domain.Observation, len(observations))
	for _, obs := range observations {
		obsByID[obs.ID] = obs
	}

	type candidate struct {
		item domain.UnclaimedWork
		obs  domain.Observation
	}
	var matches []candidate
	var matchedRepo domain.ID
	for _, item := range openItems {
		if !now.Before(item.ExpiresAt) {
			continue
		}
		obs, ok := obsByID[item.ObservationID]
		if !ok {
			continue
		}
		ref := obs.Ref
		if ref == "" {
			ref = domain.TipRefForOID(repoTips[obs.RepoID], obs.GitOID)
		}
		if ref != req.Ref {
			continue
		}
		if req.RepoID == nil {
			if matchedRepo != "" && matchedRepo != obs.RepoID {
				return ClaimRefResult{}, fmt.Errorf("multiple repositories have open unclaimed work on %s; specify --repo: %w", req.Ref, store.ErrConflict)
			}
			matchedRepo = obs.RepoID
		}
		matches = append(matches, candidate{item: item, obs: obs})
	}
	if len(matches) == 0 {
		return ClaimRefResult{}, fmt.Errorf("no open unclaimed work on %s: %w", req.Ref, store.ErrNotFound)
	}
	// Link oldest sightings first so the newest observation becomes the current delivery artifact.
	slices.SortFunc(matches, func(a, b candidate) int {
		if order := a.obs.ObservedAt.Compare(b.obs.ObservedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.item.ID, b.item.ID)
	})

	dossier, err := claimDossier(ctx, tx, lifecycle, actor, req.DossierID, req.BaseRev, req.NewDossier, matches[0].obs.RepoID, now)
	if err != nil {
		return ClaimRefResult{}, err
	}
	claimed := make([]domain.UnclaimedWork, 0, len(matches))
	for i, match := range matches {
		reqID := domain.ClaimRequestID{Actor: actor, RequestSHA256: digest}
		if i == 0 {
			reqID.IdempotencyKey = req.IdempotencyKey
		}
		item, err := p.resolveClaim(ctx, tx, lifecycle, dossier, match.obs, match.item, reqID, now)
		if err != nil {
			return ClaimRefResult{}, err
		}
		claimed = append(claimed, item)
	}
	dossier, err = tx.Dossier(ctx, dossier.ID)
	if err != nil {
		return ClaimRefResult{}, err
	}
	return ClaimRefResult{Ref: req.Ref, Items: claimed, Dossier: dossier}, nil
}

func validateClaimActor(actor domain.Principal, key string) error {
	if actor.ID == "" || (actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3) {
		return fmt.Errorf("claim requires an authenticated human or L3 principal")
	}
	if key != "" && (strings.TrimSpace(key) == "" || strings.ContainsRune(key, 0)) {
		return fmt.Errorf("claim idempotency key must contain non-whitespace text")
	}
	return nil
}

func claimDraft(dossierID *domain.ID, baseRev *domain.Revision, newDossier *domain.DossierDraft) (*domain.DossierDraft, error) {
	switch {
	case dossierID != nil && newDossier == nil:
		if *dossierID == "" || baseRev == nil || *baseRev <= 0 {
			return nil, fmt.Errorf("existing dossier claim requires its ID and positive base revision")
		}
		return nil, nil
	case dossierID == nil && newDossier != nil && baseRev == nil:
		if newDossier.KRID == "" {
			return nil, fmt.Errorf("new dossier claim requires a key result")
		}
		draft := *newDossier
		draft.Weight = domain.WeightLight
		return &draft, nil
	default:
		return nil, fmt.Errorf("claim requires exactly one destination")
	}
}

func claimDossier(ctx context.Context, tx store.Tx, lifecycle Lifecycle, actor domain.Principal, dossierID *domain.ID, baseRev *domain.Revision, draft *domain.DossierDraft, repoID domain.ID, now time.Time) (domain.Dossier, error) {
	var dossier domain.Dossier
	var err error
	if draft != nil {
		if draft.RepoTargets == nil {
			draft.RepoTargets = []domain.RepoTarget{{RepoID: repoID}} // the claimed commit names it
		}
		dossier, err = lifecycle.CreateObservedDossier(ctx, tx, actor, *draft, now)
	} else {
		dossier, err = tx.Dossier(ctx, *dossierID)
	}
	if err != nil {
		return domain.Dossier{}, err
	}
	if baseRev != nil && dossier.Rev != *baseRev {
		return domain.Dossier{}, store.StaleRevision(dossier.ID, dossier.Rev)
	}
	if domain.TerminalState(dossier.State) {
		return domain.Dossier{}, fmt.Errorf("cannot claim to a terminal dossier: %w", store.ErrConflict)
	}
	return dossier, nil
}

func (p processor) resolveClaim(ctx context.Context, tx store.Tx, lifecycle Lifecycle, dossier domain.Dossier, observation domain.Observation, item domain.UnclaimedWork, requestID domain.ClaimRequestID, now time.Time) (domain.UnclaimedWork, error) {
	item.State = domain.UnclaimedClaimed
	item.ClaimedDossierID = &dossier.ID
	item.ClaimRequest = &requestID
	item.ResolvedAt = &now
	event := p.event(requestID.Actor, now, domain.EventUnclaimedClaimed, domain.EntityUnclaimed, item.ID)
	event.DossierID = &dossier.ID
	event.Detail.RelatedIDs = []domain.ID{observation.ID}
	event.Detail.ArtifactHashes = []domain.Hash{observation.ArtifactSHA256}
	if err := tx.ResolveUnclaimed(ctx, item, event); err != nil {
		return domain.UnclaimedWork{}, err
	}
	if err := p.link(ctx, tx, lifecycle, dossier, observation, requestID.Actor, now); err != nil {
		return domain.UnclaimedWork{}, err
	}
	return item, nil
}

// Hash the versioned, immutable request so replays survive changes to the dossier.
func fingerprintClaim(kind, label string, req any) (domain.Hash, error) {
	h := sha256.New()
	h.Write([]byte(kind + "\x001\x00"))
	if err := json.NewEncoder(h).Encode(req); err != nil {
		return "", fmt.Errorf("invalid %s draft: %w", label, err)
	}
	return domain.Hash(hex.EncodeToString(h.Sum(nil))), nil
}

func lookupClaimKey(ctx context.Context, tx store.Tx, requestID domain.ClaimRequestID, itemID domain.ID) (domain.UnclaimedWork, error) {
	item, err := tx.UnclaimedByClaimKey(ctx, requestID.Actor.ID, requestID.IdempotencyKey)
	if err != nil {
		return domain.UnclaimedWork{}, err
	}
	if (itemID == "" || item.ID == itemID) && item.State == domain.UnclaimedClaimed &&
		item.ClaimedDossierID != nil && item.ClaimRequest != nil && *item.ClaimRequest == requestID {
		return item, nil
	}
	return domain.UnclaimedWork{}, fmt.Errorf("claim idempotency key already used for a different request: %w", store.ErrConflict)
}

func loadClaimResult(ctx context.Context, tx store.Tx, item domain.UnclaimedWork) (ClaimResult, error) {
	dossier, err := tx.Dossier(ctx, *item.ClaimedDossierID)
	if err != nil {
		return ClaimResult{}, err
	}
	return ClaimResult{Item: item, Dossier: dossier}, nil
}

func replayRefClaim(ctx context.Context, tx store.Tx, ref string, existing domain.UnclaimedWork, requestID domain.ClaimRequestID) (ClaimRefResult, error) {
	dossier, err := tx.Dossier(ctx, *existing.ClaimedDossierID)
	if err != nil {
		return ClaimRefResult{}, err
	}
	claimed := domain.UnclaimedClaimed
	items, err := tx.Unclaimed(ctx, &claimed)
	if err != nil {
		return ClaimRefResult{}, err
	}
	var matched []domain.UnclaimedWork
	for _, item := range items {
		if item.ClaimedDossierID != nil && *item.ClaimedDossierID == dossier.ID &&
			item.ClaimRequest != nil && item.ClaimRequest.Actor == requestID.Actor &&
			item.ClaimRequest.RequestSHA256 == requestID.RequestSHA256 {
			matched = append(matched, item)
		}
	}
	return ClaimRefResult{Ref: ref, Items: matched, Dossier: dossier}, nil
}

func replayClaim(ctx context.Context, tx store.Tx, item domain.UnclaimedWork, requestID domain.ClaimRequestID) (ClaimResult, error) {
	if item.ClaimedDossierID == nil {
		return ClaimResult{}, fmt.Errorf("work item was already claimed: %w", store.ErrConflict)
	}
	if item.ClaimRequest != nil {
		if *item.ClaimRequest != requestID {
			return ClaimResult{}, fmt.Errorf("work item was already claimed: %w", store.ErrConflict)
		}
		return loadClaimResult(ctx, tx, item)
	}
	// Fallback only for rows claimed before migration 0003 added typed request identity.
	if requestID.IdempotencyKey != "" {
		return ClaimResult{}, fmt.Errorf("work item was already claimed: %w", store.ErrConflict)
	}
	encoded, err := json.Marshal(string(requestID.RequestSHA256))
	if err != nil {
		return ClaimResult{}, err
	}
	events, err := tx.Audit(ctx, store.AuditFilter{
		DossierID: item.ClaimedDossierID,
		Kinds:     []domain.EventKind{domain.EventUnclaimedClaimed},
	})
	if err != nil {
		return ClaimResult{}, err
	}
	for _, event := range events {
		if event.EntityKind != domain.EntityUnclaimed || event.EntityID != item.ID || event.Actor != requestID.Actor {
			continue
		}
		for _, change := range event.Detail.Changes {
			if change.Field == legacyClaimFingerprint && string(change.After) == string(encoded) {
				return loadClaimResult(ctx, tx, item)
			}
		}
	}
	return ClaimResult{}, fmt.Errorf("work item was already claimed: %w", store.ErrConflict)
}

func (p processor) Expire(ctx context.Context, tx store.Tx, now time.Time) error {
	now = domain.UTC(now)
	state := domain.UnclaimedOpen
	items, err := tx.Unclaimed(ctx, &state)
	if err != nil {
		return err
	}
	for _, item := range items {
		reasonCode := ""
		if now.Before(item.ExpiresAt) {
			// Close legacy items for excluded worker evidence before their TTL.
			observation, err := tx.Observation(ctx, item.ObservationID)
			if err != nil {
				return err
			}
			if !observation.IsUnlinkedFleetCommit() {
				continue
			}
			reasonCode = "fleet_branch"
		}
		item.State = domain.UnclaimedExpired
		item.ResolvedAt = &now
		event := p.event(kernelActor(), now, domain.EventUnclaimedExpired, domain.EntityUnclaimed, item.ID)
		event.Detail.RelatedIDs = []domain.ID{item.ObservationID}
		event.Detail.ReasonCode = reasonCode
		if err := tx.ResolveUnclaimed(ctx, item, event); err != nil {
			return err
		}
	}
	return nil
}
