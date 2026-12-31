package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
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
	// errGrantNotHeld is one text for both cases, so that it does not tell whether the grant exists.
	errGrantNotHeld  = forbidden("the grant is unknown or covers another supervisor; pass one that the owner of the item gave to yours")
	errGrantDecision = forbidden("the grant does not cover this decision; use one that does or leave the verdict to the owner")
)

// forbidden is an ErrForbidden that names its reason and the way out.
func forbidden(reason string) error { return fmt.Errorf("%w: %s", ErrForbidden, reason) }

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
	if c.actor.Kind != domain.PrincipalL3 {
		return nil, forbidden("only a supervisor records a relayed or delegated verdict; a person uses --provenance human")
	}
	if req.AskID != nil {
		return nil, forbidden("--ask does not go with --provenance " + string(req.Provenance) + "; leave it out, and answer the question with teuet ask answer")
	}
	if req.Provenance == domain.VerdictHumanRelayed {
		if req.OnBehalfOf == nil || req.GrantRef != "" {
			return nil, forbidden("a human-relayed verdict needs --on-behalf-of and takes no --grant")
		}
		relay := domain.MessageRelay{OnBehalfOf: *req.OnBehalfOf, SourceMsgID: req.SourceMsgID, Quote: req.Quote}
		if err := verifyRelayedMessage(c.actor, relay, c.at, verify); err != nil {
			const next = "; ask the person to record the verdict directly"
			if err == ErrForbidden {
				return nil, forbidden("the message check failed" + next)
			}
			return nil, fmt.Errorf("%w%s", err, next)
		}
		// Relayed words only reach the supervisor's own items.
		if err := c.requireMayDecide(d); err != nil {
			return nil, err
		}
		return req.OnBehalfOf, c.requireRelayedFor(*req.OnBehalfOf, req.Decision, d)
	}
	if req.GrantRef == "" && req.Decision == domain.DecisionApprove {
		return nil, forbidden("no grant of the owner covers this verdict; ask the owner for an applicable acceptance grant or direct approval")
	}
	if !hasText(req.GrantRef) || req.SourceMsgID != "" || req.Quote != "" {
		return nil, forbidden("an l3-delegated verdict needs --grant and takes no --source-msg-id or --quote")
	}
	grant, err := c.tx.Grant(c.ctx, domain.ID(req.GrantRef))
	if errors.Is(err, store.ErrNotFound) {
		return nil, errGrantNotHeld
	}
	if err != nil {
		return nil, err
	}
	if err := c.grants().check(grant, c.actor, d, c.at); err != nil {
		return nil, err
	}
	if grant.Scope != "verdict" && grant.Scope != "verdict:"+string(req.Decision) {
		if req.Decision != domain.DecisionApprove {
			return nil, errGrantDecision
		}
		if err := c.grants().checkAcceptance(grant, d); err != nil {
			return nil, err
		}
	}
	if req.OnBehalfOf != nil && *req.OnBehalfOf != grant.HumanID {
		return nil, forbidden("--on-behalf-of is not the person who gave the grant; leave it out")
	}
	return &grant.HumanID, nil
}

// requireRelayedFor refuses the relayed words of a member who is neither the owner of d nor holds
// a grant of the owner for this decision (SPEC §7.5).
func (c command) requireRelayedFor(member domain.ID, decision domain.Decision, d domain.Dossier) error {
	byMember, err := store.ByMember(c.ctx, c.tx)
	if err != nil {
		return err
	}
	if byMember(domain.Principal{ID: d.Owner, Kind: domain.PrincipalL3}).ID == member {
		return nil
	}
	holder := domain.Principal{ID: member, Kind: domain.PrincipalL3}
	refused := forbidden(fmt.Sprintf("%s may not give this verdict; relay the words of %s, the owner of the item, or of a member who holds their grant for it", member, d.Owner))
	// A relayed approval is a full one, so only an acceptance grant carries it.
	if decision == domain.DecisionApprove {
		id, err := c.grants().accepting(func(domain.AuthorizationGrant) domain.Principal { return holder }, d, c.at)
		if err == nil && id == "" {
			return refused
		}
		return err
	}
	grants, err := c.tx.Grants(c.ctx, nil)
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if grant.Scope != "verdict" && grant.Scope != "verdict:"+string(decision) {
			continue
		}
		if err := c.grants().check(grant, holder, d, c.at); !errors.Is(err, ErrForbidden) {
			return err
		}
	}
	return refused
}

// grantReader decides what a grant allows, for a command and for what the views say about it.
type grantReader struct {
	ctx context.Context
	r   store.Reader
}

func (c command) grants() grantReader { return grantReader{c.ctx, c.tx} }

// accepting returns the first grant under which the approval of the given supervisor confirms d, or "".
func (g grantReader) accepting(supervisor func(domain.AuthorizationGrant) domain.Principal, d domain.Dossier, at time.Time) (domain.ID, error) {
	grants, err := g.r.Grants(g.ctx, nil)
	if err != nil {
		return "", err
	}
	for _, grant := range grants {
		if ok, err := g.accepts(grant, supervisor(grant), d, at); err != nil || ok {
			return grant.ID, err
		}
	}
	return "", nil
}

func (g grantReader) hasOpenOwnerOnlyAsk(dossierID domain.ID) (bool, error) {
	asks, err := g.r.Asks(g.ctx, &dossierID)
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
	return c.grants().accepts(grant, v.Principal, d, v.CreatedAt)
}

// accepts reports whether an acceptance grant lets its grantee's approval confirm item d
// at time at (SPEC §7.5).
func (g grantReader) accepts(grant domain.AuthorizationGrant, supervisor domain.Principal, d domain.Dossier, at time.Time) (bool, error) {
	err := g.check(grant, supervisor, d, at)
	if err == nil {
		err = g.checkAcceptance(grant, d)
	}
	if errors.Is(err, ErrForbidden) {
		return false, nil
	}
	return err == nil, err
}

// checkAcceptance holds the conditions an acceptance grant adds to check: exclusions, no
// irreversible item, no open owner-only Ask.
func (g grantReader) checkAcceptance(grant domain.AuthorizationGrant, d domain.Dossier) error {
	isAcceptance, excluded, err := domain.ParseAcceptanceGrantScope(grant.Scope)
	if err != nil || !isAcceptance {
		return errGrantDecision
	}
	if domain.AcceptanceGrantExcludes(excluded, d) {
		return forbidden("the grant excludes the task type or a tag of this item; leave the verdict to the owner")
	}
	effects, err := g.r.SideEffects(g.ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return err
	}
	if domain.DeriveRisk(d, domain.HasIrreversibleEffect(effects)).Class == domain.RiskIrreversible {
		return forbidden("the item is irreversible; only the owner approves it")
	}
	ownerAsk, err := g.hasOpenOwnerOnlyAsk(d.ID)
	if err != nil {
		return err
	}
	if ownerAsk {
		return forbidden("the item has an open question that only the owner answers; approve after the answer")
	}
	return nil
}

// check holds the conditions common to every grant scope. It checks the grantee first:
// nobody else learns anything about the grant.
func (g grantReader) check(grant domain.AuthorizationGrant, supervisor domain.Principal, d domain.Dossier, at time.Time) error {
	byMember, err := store.ByMember(g.ctx, g.r)
	if err != nil {
		return err
	}
	if byMember(domain.Principal{ID: grant.GranteeID, Kind: domain.PrincipalL3}) != byMember(supervisor) {
		return errGrantNotHeld
	}
	// at can be the time of an earlier verdict, which a later grant does not cover.
	if at.Before(grant.CreatedAt) || !credentialActive(grant.ExpiresAt, grant.RevokedAt, at) {
		return forbidden("the grant has ended; ask the owner of the item for a new one")
	}
	// The owner of an older item can be the supervisor under its earlier name.
	if byMember(domain.Principal{ID: d.Owner, Kind: domain.PrincipalL3}).ID != grant.HumanID {
		return forbidden("the grant covers only items of the person who gave it; use a grant of the owner of this item")
	}
	if !grantCoversRepos(grant, d) {
		return forbidden("the grant does not cover the repositories of this item; use one that does or leave the verdict to the owner")
	}
	return nil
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
		ev.Detail.ReasonCode = verdictDenied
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
		if ask.ID != answeringAsk && ask.State == domain.AskOpen && ask.RootCauseKey == domain.AboutVerdictCheck.Key(string(v.ID)) {
			if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, ""); err != nil {
				return domain.Verdict{}, err
			}
		}
	}
	return v, c.touch(d)
}

// verdictDenied is the reason of what follows when a person takes a relayed verdict back.
const verdictDenied = "verdict_denied"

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
			domain.EventDetail{ReasonCode: verdictDenied, RelatedIDs: []domain.ID{v.ID}})
		if err != nil {
			return err
		}
	}
	_, err := c.settle(d, "", nil, false)
	return err
}

func (c command) answerVerdictSpotCheck(ask domain.Ask, option *string) error {
	topic, id := ask.About()
	if topic != domain.AboutVerdictCheck {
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
