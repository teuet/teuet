package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

// ReportLoginChallenge tells the owner of a node that a pool needs a device login (SPEC §8.1): the
// node's own login could not complete without a person, so its adapter returned this URL and expiry.
// DeviceURL crosses this one RPC and is forwarded to the notifier once, right here; the ledger keeps
// only its hash and expiry (K5). While one link is open, another report neither replaces it nor
// notifies again.
func (s *service) ReportLoginChallenge(ctx context.Context, actor domain.Principal, req ReportLoginChallengeRequest) (domain.Alert, error) {
	if actor != l0 && (actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID) {
		return domain.Alert{}, ErrForbidden
	}
	if !hasText(string(req.PoolID)) || !hasText(string(req.NodeID)) || !hasText(req.DeviceURL) {
		return domain.Alert{}, invalid("login challenge requires a pool ID, node ID, and device login URL")
	}
	expiresAt := utc(req.ExpiresAt)
	hash := string(domain.SHA256Hex([]byte(req.DeviceURL)))

	var notice domain.Alert
	var recipient domain.ID
	isNew := false
	err := s.update(ctx, actor, func(c command) error {
		if !expiresAt.After(c.at) {
			return invalid("login challenge is already expired")
		}
		node, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return err
		}
		poolID := &req.PoolID
		if pool, err := c.tx.Pool(ctx, req.PoolID); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			poolID = nil
		} else if pool.NodeID != req.NodeID {
			return ErrForbidden
		}
		open := domain.AlertOpen
		alerts, err := c.tx.Alerts(ctx, &open)
		if err != nil {
			return err
		}
		key := domain.SignInNoticeTopic + ":" + string(req.PoolID) + ":"
		if i := slices.IndexFunc(alerts, func(a domain.Alert) bool { return strings.HasPrefix(a.RootCauseKey, key) }); i >= 0 {
			notice = alerts[i]
			return nil
		}
		// The push below carries the link, so this one is not queued.
		notice, isNew, err = audit.ObserveAlert(ctx, c.tx, s.ids, l0, domain.Alert{
			Kind: domain.AlertNotice, RootCauseKey: key + strconv.FormatInt(expiresAt.Unix(), 10),
			Addressee: node.Owner, Tier: domain.InboxP0, PoolID: poolID,
			Message: fmt.Sprintf("Credential pool %s needs a device login to clear a credential_invalid failure (challenge %s, expires %s UTC). "+
				"The sign-in link was sent separately through the notifier.", req.PoolID, hash[:12], expiresAt.Format(time.RFC3339)),
		}, c.at)
		if err == nil && s.cfg.Notifier != nil {
			var member domain.TeamMember
			member, err = c.notificationMember(node.Owner)
			recipient = member.ID
		}
		return err
	})
	if err != nil {
		return domain.Alert{}, err
	}
	if isNew && s.cfg.Notifier != nil {
		_, _, _ = s.cfg.Notifier(inbox.WithRecipient(ctx, recipient), domain.InboxP0, fmt.Sprintf("%s Sign in: %s", notice.Message, req.DeviceURL))
	}
	return notice, nil
}
