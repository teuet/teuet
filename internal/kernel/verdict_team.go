package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const spotCheckConfirmed = "spot_check_confirmed"

func relayedVerdict(provenance domain.VerdictProvenance) bool {
	return provenance == domain.VerdictHumanRelayed || provenance == domain.VerdictL3Delegated
}

func sampleRelayedVerdict(id domain.ID) bool {
	sum := sha256.Sum256([]byte(string(id) + "spot_check"))
	return binary.BigEndian.Uint64(sum[:8]) <= ^uint64(0)/10
}

var (
	errNoMessageVerifier   = fmt.Errorf("%w: no message check is set up on this server", ErrForbidden)
	errMessageNotConfirmed = fmt.Errorf("%w: the check did not confirm that this person wrote the quoted message", ErrForbidden)
)

// messageVerifier runs VerifyMessage at most once per command even on serializable retries.
func (s *service) messageVerifier(ctx context.Context, relay domain.MessageRelay) func(time.Time) (bool, error) {
	var once sync.Once
	var verified bool
	var err error
	return func(at time.Time) (bool, error) {
		once.Do(func() {
			if s.cfg.VerifyMessage == nil {
				err = errNoMessageVerifier
				return
			}
			verified, err = s.cfg.VerifyMessage(ctx, relay.OnBehalfOf, relay.SourceMsgID, relay.Quote, at)
			if err == nil && !verified {
				err = errMessageNotConfirmed
			}
		})
		return verified && err == nil, err
	}
}

// verifyRelayedMessage validates a supervisor's human-relayed message (SPEC §7.5), shared by
// relayed verdicts and relayed goal writes.
func verifyRelayedMessage(actor domain.Principal, relay domain.MessageRelay, at time.Time, verify func(time.Time) (bool, error)) error {
	if actor.Kind != domain.PrincipalL3 || !memberID(relay.OnBehalfOf) ||
		!hasText(relay.SourceMsgID) || !hasText(relay.Quote) {
		return fmt.Errorf("%w: relayed message requires on_behalf_of, source_msg_id and quote", ErrForbidden)
	}
	ok, err := verify(at)
	if !ok {
		return messageVerificationRefused(err)
	}
	return nil
}

// verifyVerdict checks the authority behind a relayed or delegated verdict and names its human.
func (c command) verifyVerdict(req VerdictRequest, d domain.Dossier, verify func(time.Time) (bool, error)) (*domain.ID, error) {
	if c.actor.Kind != domain.PrincipalL3 || req.AskID != nil {
		return nil, ErrForbidden
	}
	if req.Provenance == domain.VerdictHumanRelayed {
		if req.OnBehalfOf == nil || req.GrantRef != "" {
			return nil, ErrForbidden
		}
		relay := domain.MessageRelay{OnBehalfOf: *req.OnBehalfOf, SourceMsgID: req.SourceMsgID, Quote: req.Quote}
		if err := verifyRelayedMessage(c.actor, relay, c.at, verify); err != nil {
			return nil, err
		}
		return req.OnBehalfOf, nil
	}
	if !hasText(req.GrantRef) || req.SourceMsgID != "" || req.Quote != "" {
		return nil, ErrForbidden
	}
	grant, err := c.tx.Grant(c.ctx, domain.ID(req.GrantRef))
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrForbidden
	}
	if err != nil {
		return nil, err
	}
	allowed, err := c.grantCovers(grant, c.actor, d, c.at)
	if err != nil {
		return nil, err
	}
	if grant.Scope != "verdict" && grant.Scope != "verdict:"+string(req.Decision) {
		if allowed, err = c.grantAccepts(grant, c.actor, d, c.at); err != nil {
			return nil, err
		}
		allowed = allowed && req.Decision == domain.DecisionApprove
	}
	if !allowed || (req.OnBehalfOf != nil && *req.OnBehalfOf != grant.HumanID) {
		return nil, ErrForbidden
	}
	return &grant.HumanID, nil
}

func (c command) hasOpenOwnerOnlyAsk(dossierID domain.ID) (bool, error) {
	asks, err := c.tx.Asks(c.ctx, &dossierID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(asks, func(a domain.Ask) bool {
		return a.State == domain.AskOpen && (a.Kind == domain.AskAuthorization || a.Kind == domain.AskIrreversibleRisk)
	}), nil
}

func (c command) verdictGrantsAcceptance(v domain.Verdict, d domain.Dossier) (bool, error) {
	if v.Provenance != domain.VerdictL3Delegated || v.Decision != domain.DecisionApprove || !hasText(v.GrantRef) {
		return false, nil
	}
	grant, err := c.tx.Grant(c.ctx, domain.ID(v.GrantRef))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return c.grantAccepts(grant, v.Principal, d, v.CreatedAt)
}

// grantAccepts holds the one set of conditions under which an acceptance grant lets its
// grantee's approval confirm item d at time at (SPEC §7.5): grantee, owner, repositories,
// expiry, revocation, exclusions, no irreversible item, no open owner-only Ask.
func (c command) grantAccepts(grant domain.AuthorizationGrant, supervisor domain.Principal, d domain.Dossier, at time.Time) (bool, error) {
	isAcceptance, excluded, err := domain.ParseAcceptanceGrantScope(grant.Scope)
	if err != nil || !isAcceptance || domain.AcceptanceGrantExcludes(excluded, d) {
		return false, nil
	}
	if covers, err := c.grantCovers(grant, supervisor, d, at); err != nil || !covers {
		return false, err
	}
	effects, err := c.tx.SideEffects(c.ctx, &d.ID)
	if err != nil || domain.DeriveRisk(d, hasIrreversibleEffect(effects)).Class == domain.RiskIrreversible {
		return false, err
	}
	ownerAsk, err := c.hasOpenOwnerOnlyAsk(d.ID)
	return err == nil && !ownerAsk, err
}

// grantCovers holds the conditions common to every grant scope.
func (c command) grantCovers(grant domain.AuthorizationGrant, supervisor domain.Principal, d domain.Dossier, at time.Time) (bool, error) {
	if !grantCoversRepos(grant, d) || !credentialActive(grant.CreatedAt, grant.ExpiresAt, grant.RevokedAt, at) {
		return false, nil
	}
	byMember, err := store.ByMember(c.ctx, c.tx)
	if err != nil {
		return false, err
	}
	// The owner of an older item can be the supervisor under its earlier name.
	owner := byMember(domain.Principal{ID: d.Owner, Kind: domain.PrincipalL3}).ID
	return owner == grant.HumanID && byMember(domain.Principal{ID: grant.GranteeID, Kind: domain.PrincipalL3}) == byMember(supervisor), nil
}

func grantCoversRepos(grant domain.AuthorizationGrant, d domain.Dossier) bool {
	if len(grant.Repos) == 0 {
		return true
	}
	if len(d.RepoTargets) == 0 {
		return false
	}
	for _, target := range d.RepoTargets {
		if !slices.Contains(grant.Repos, target.RepoID) {
			return false
		}
	}
	return true
}

func verdictHuman(ctx context.Context, r store.Reader, v domain.Verdict) (domain.ID, error) {
	switch v.Provenance {
	case domain.VerdictHumanRelayed:
		if v.OnBehalfOf != nil {
			return *v.OnBehalfOf, nil
		}
	case domain.VerdictL3Delegated:
		grant, err := r.Grant(ctx, domain.ID(v.GrantRef))
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		return grant.HumanID, nil
	}
	return "", nil
}

func denyEligible(v domain.Verdict, at time.Time) bool {
	return v.DeniedAt == nil && !at.Before(v.CreatedAt) && at.Before(v.CreatedAt.Add(domain.RelayedDenyWindow))
}

func (s *service) DenyVerdict(ctx context.Context, actor domain.Principal, req DenyVerdictRequest) (domain.Verdict, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Verdict{}, ErrForbidden
	}
	return write(ctx, s, actor, func(c command) (domain.Verdict, error) {
		v, err := c.tx.Verdict(ctx, req.VerdictID)
		if err != nil {
			return domain.Verdict{}, err
		}
		return c.denyVerdict(v, req.Reason, "")
	})
}

func (c command) denyVerdict(v domain.Verdict, reason string, answeringAsk domain.ID) (domain.Verdict, error) {
	human, err := verdictHuman(c.ctx, c.tx, v)
	if err != nil {
		return domain.Verdict{}, err
	}
	if c.actor.ID != human {
		return domain.Verdict{}, ErrForbidden
	}
	if v.DeniedAt != nil {
		return v, nil
	}
	if !denyEligible(v, c.at) {
		return domain.Verdict{}, ErrForbidden
	}
	d, err := c.tx.Dossier(c.ctx, v.DossierID)
	if err != nil {
		return domain.Verdict{}, err
	}
	ev := c.event(domain.EventVerdictDenied, domain.EntityVerdict, v.ID, &d.ID)
	ev.Detail.HumanIntervention = true
	ev.Detail.ArtifactHashes = []domain.Hash{v.ArtifactSHA256}
	if hasText(reason) {
		reason, _ = domain.RedactText(reason)
		ev.Detail.Changes, err = fieldChange(nil, "reason", "", reason)
		if err != nil {
			return domain.Verdict{}, err
		}
	}
	if err := c.tx.DenyVerdict(c.ctx, v.ID, c.at, ev); err != nil {
		return domain.Verdict{}, err
	}
	v.DeniedAt = &c.at
	if d.State == domain.DossierConfirmed {
		ev := c.event(domain.EventDefectReported, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ReasonCode = "verdict_denied"
		ev.Detail.RelatedIDs = []domain.ID{v.ID}
		ev.Detail.ArtifactHashes = []domain.Hash{v.ArtifactSHA256}
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return domain.Verdict{}, err
		}
	} else if err := c.reconsiderDeniedVerdict(d, v); err != nil {
		return domain.Verdict{}, err
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return domain.Verdict{}, err
	}
	for _, ask := range asks {
		if ask.ID != answeringAsk && ask.State == domain.AskOpen && ask.RootCauseKey == domain.RelayedSpotCheckAskPrefix+string(v.ID) {
			if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, ""); err != nil {
				return domain.Verdict{}, err
			}
		}
	}
	return v, c.touch(d)
}

func (c command) reconsiderDeniedVerdict(d domain.Dossier, v domain.Verdict) error {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || v.IntentRev != d.Intent.Rev ||
		d.Delivery.ArtifactSHA256 != v.ArtifactSHA256 {
		return nil
	}
	if d.State == domain.DossierRunning {
		// Restore the delivery only while the denial can undo the rejection
		// without discarding newer rework or another failed acceptance check.
		rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID})
		if err != nil {
			return err
		}
		reversible := false
		for _, row := range rows {
			switch row.Kind {
			case domain.EventDossierStateChanged:
				reversible = row.Detail.ReasonCode == "acceptance_failed" && slices.Contains(row.Detail.RelatedIDs, v.ID)
			case domain.EventRunStarted, domain.EventRunLeased, domain.EventRunCompleted, domain.EventAttemptRecorded:
				reversible = false
			}
		}
		if !reversible {
			return nil
		}
		result, err := c.acceptance(d)
		if err != nil || result.failed {
			return err
		}
		ready, err := c.readyForDelivery(d)
		if err != nil || !ready {
			return err
		}
		next := d
		next.State = domain.DossierDelivered
		d, err = c.save(d, next, domain.EventDossierStateChanged,
			domain.EventDetail{ReasonCode: "verdict_denied", RelatedIDs: []domain.ID{v.ID}})
		if err != nil {
			return err
		}
	}
	_, err := c.settle(d, "")
	return err
}

func (c command) answerVerdictSpotCheck(ask domain.Ask, option *string) error {
	id, spotCheck := strings.CutPrefix(ask.RootCauseKey, domain.RelayedSpotCheckAskPrefix)
	if !spotCheck {
		return nil
	}
	if option == nil || (*option != "confirm" && *option != "deny") {
		return invalid("spot-check answer requires confirm or deny")
	}
	v, err := c.tx.Verdict(c.ctx, domain.ID(id))
	if err != nil {
		return err
	}
	if v.Provenance != domain.VerdictHumanRelayed || v.OnBehalfOf == nil || *v.OnBehalfOf != c.actor.ID ||
		!slices.Contains(ask.DossierIDs, v.DossierID) {
		return ErrForbidden
	}
	if *option == "deny" {
		_, err := c.denyVerdict(v, "spot_check_denied", ask.ID)
		return err
	}
	if !denyEligible(v, c.at) {
		return ErrForbidden
	}
	// No dedicated spot-check event exists in the frozen vocabulary.
	ev := c.event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &v.DossierID)
	ev.Detail.ReasonCode = spotCheckConfirmed
	ev.Detail.RelatedIDs = []domain.ID{ask.ID}
	return c.tx.MarkVerdictSpotChecked(c.ctx, v.ID, ev)
}
