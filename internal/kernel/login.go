package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// loginAskAcknowledgeOption is the sole option on a device-login authorization Ask: a human may
// close it early after signing in, and ReportProbe (closeLoginAsks) closes it the same way, with
// no human action, once the next probe actually confirms the credential works again.
const loginAskAcknowledgeOption = "acknowledge"

// loginAskRootCause matches audit.CredentialAlert's root cause key exactly (SPEC §8.1): the
// device-login Ask and the pool's credential_invalid Alert dedupe and resolve together.
func loginAskRootCause(poolID domain.ID) string {
	return "credential_invalid:" + string(poolID)
}

// loginChallengeHash is the only trace of the device-login URL the ledger ever carries: a
// human cannot use it to sign in, only to tell which challenge an Ask answers (SPEC §8.1, K5).
func loginChallengeHash(deviceURL string) string {
	sum := sha256.Sum256([]byte(deviceURL))
	return hex.EncodeToString(sum[:])
}

func loginChallengeQuestion(poolID domain.ID, hash string, expiresAt time.Time) string {
	return fmt.Sprintf(
		"Credential pool %s needs a device login to clear a credential_invalid failure (challenge %s, expires %s UTC). "+
			"The sign-in link was sent separately through the notifier; acknowledge once signed in.",
		poolID, hash[:12], expiresAt.UTC().Format(time.RFC3339),
	)
}

// ReportLoginChallenge opens the owner-facing authorization Ask for a pool's device-login
// challenge (SPEC §8.1): the node's own non-interactive login attempt could not complete
// without a human, so its adapter returned this URL and expiry. DeviceURL crosses this one RPC
// and is forwarded to the notifier once, right here; it is never written to the ledger. The
// stored Ask carries only a hash of it and the expiry (as its Deadline), so a repeated report of
// the same still-open challenge joins the one Ask its root cause key already dedupes on
// (ask.go openAsk), rather than opening a second one or re-notifying.
func (s *service) ReportLoginChallenge(ctx context.Context, actor domain.Principal, req ReportLoginChallengeRequest) (domain.Ask, error) {
	if actor != l0 && (actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID) {
		return domain.Ask{}, ErrForbidden
	}
	if !hasText(string(req.PoolID)) || !hasText(string(req.NodeID)) || !hasText(req.DeviceURL) {
		return domain.Ask{}, invalid("login challenge requires a pool ID, node ID, and device login URL")
	}
	expiresAt := utc(req.ExpiresAt)
	hash := loginChallengeHash(req.DeviceURL)

	var ask domain.Ask
	isNew := false
	err := s.update(ctx, actor, func(c command) error {
		if !expiresAt.After(c.at) {
			return invalid("login challenge is already expired")
		}
		node, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return err
		}
		if pool, err := c.tx.Pool(ctx, req.PoolID); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return err
			}
		} else if pool.NodeID != req.NodeID {
			return ErrForbidden
		}
		key := loginAskRootCause(req.PoolID)
		existing, err := c.tx.Asks(ctx, nil)
		if err != nil {
			return err
		}
		isNew = true
		for _, a := range existing {
			if a.State == domain.AskOpen && a.RootCauseKey == key {
				isNew = false
				break
			}
		}
		prevActor := c.actor
		c.actor = l0
		opened, err := c.openAsk(domain.Ask{
			Kind: domain.AskAuthorization, Addressee: node.Owner, RootCauseKey: key,
			Question: loginChallengeQuestion(req.PoolID, hash, expiresAt), Options: []string{loginAskAcknowledgeOption},
			Deadline: expiresAt, TimeoutDefault: domain.TimeoutKeepWaiting,
			Tier: domain.InboxP0, State: domain.AskOpen, OpenedAt: c.at,
		})
		c.actor = prevActor
		if err != nil {
			return err
		}
		ask = opened
		return nil
	})
	if err != nil {
		return domain.Ask{}, err
	}
	if isNew && s.cfg.Notifier != nil {
		_, _, _ = s.cfg.Notifier(ctx, domain.InboxP0, fmt.Sprintf("%s Sign in: %s", ask.Question, req.DeviceURL))
	}
	return ask, nil
}

// closeLoginAsks answers any open device-login authorization Ask for poolID once a probe
// confirms the credential works again (ReportProbe, fleet.go): the passing probe is the
// evidence, so no human action is required to clear it (SPEC §8.1).
func (c command) closeLoginAsks(poolID domain.ID) error {
	key := loginAskRootCause(poolID)
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	option := loginAskAcknowledgeOption
	for _, ask := range asks {
		if ask.State != domain.AskOpen || ask.Kind != domain.AskAuthorization || ask.RootCauseKey != key {
			continue
		}
		if _, err := c.closeAsk(ask, domain.AskAnswered, &option, nil, false, ""); err != nil {
			return err
		}
	}
	return nil
}
