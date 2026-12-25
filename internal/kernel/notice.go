package kernel

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// HostL3AttentionAfter is how long a hosted L3 session waits on a prompt before its member is told
// (SPEC §7.8, attention signal).
const HostL3AttentionAfter = 5 * time.Minute

// landedNoticeFor is how long an unwanted landing is shown: nothing in the ledger ends it.
const landedNoticeFor = 48 * time.Hour

// What a notice is about, the head of its root cause key. One about a stopped merge starts with
// the reason of the stop.
const (
	noticeL3Attention     = "l3_attention" // <member>
	noticeExternal        = "external_change"
	noticeNodeConfig      = "node_config" // <node>, as the two below
	noticeUpgrade         = "upgrade_available"
	noticeUpgradeRollback = "upgrade_rollback"
)

// tell opens or updates the alert for what a member has to know and nobody has to choose (SPEC §7.4).
func (c command) tell(key string, to domain.ID, message string, items ...domain.ID) error {
	c.actor = l0
	_, err := c.upsertOperationalAlert(domain.AlertNotice, key, to, domain.InboxP1, message, items, nil)
	return err
}

// endNotices resolves the open notices whose cause is over.
func (c command) endNotices(over func(topic, rest string, notice domain.Alert) bool) error {
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	c.actor = l0
	for _, a := range alerts {
		topic, rest, _ := strings.Cut(a.RootCauseKey, ":")
		if a.Kind != domain.AlertNotice || !over(topic, rest, a) {
			continue
		}
		if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, c.actor, a, c.at, "condition_cleared"); err != nil {
			return err
		}
	}
	return nil
}

// storedNotice reports whether an older version asked somebody to acknowledge what is a notice about
// a sign-in, a session or a node today. Such a question names no item.
func storedNotice(ask domain.Ask) bool {
	return ask.State == domain.AskOpen && ask.Kind == domain.AskAuthorization && len(ask.DossierIDs) == 0 &&
		slices.Equal(ask.Options, []string{"acknowledge"})
}

// endStoredNotices withdraws the stored notices whose cause is over.
func (c command) endStoredNotices(over func(ask domain.Ask) bool) error {
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	c.actor = l0
	for _, ask := range asks {
		if !storedNotice(ask) || !over(ask) {
			continue
		}
		if _, err := c.closeAskWithReason(ask, domain.AskWithdrawn, nil, nil, false, "", "condition_cleared"); err != nil {
			return err
		}
	}
	return nil
}

// sweepNotices tells members of hosted sessions that wait on a prompt, and ends the notices whose
// cause the ledger shows to be over.
func (c command) sweepNotices() error {
	hosted, err := c.tx.HostedL3Heartbeats(c.ctx)
	if err != nil {
		return err
	}
	stalled := map[string]bool{}
	for _, hb := range hosted {
		if hb.AttentionKind == "" || c.at.Before(hb.AttentionSince.Add(HostL3AttentionAfter)) || c.at.Sub(hb.LastSeenAt) >= audit.L3AbsentAfter {
			continue
		}
		lease, err := l3Lease(c.ctx, c.tx, hb.MemberID)
		if err != nil {
			return err
		}
		if lease.Mode != domain.L3Hosted || lease.Epoch != hb.Epoch {
			continue
		}
		stalled[string(hb.MemberID)] = true
		session := hb.SessionID
		if session == "" {
			session = "teuet-l3-" + string(hb.MemberID)
		}
		if err := c.tell(noticeL3Attention+":"+string(hb.MemberID), hb.MemberID, fmt.Sprintf(
			"Hosted L3 session for %s on node %s is waiting (%s). "+
				"Inspect in Fleet (#/fleet) or attach from the hosting node with `teuet node attach %s` to respond; "+
				"teuet never answers prompts automatically.", hb.MemberID, hb.NodeID, hb.AttentionKind, session)); err != nil {
			return err
		}
	}
	retired, err := c.retiredNodes()
	if err != nil {
		return err
	}
	if err := c.endStoredNotices(func(ask domain.Ask) bool {
		topic, rest, _ := strings.Cut(ask.RootCauseKey, ":")
		switch topic {
		case noticeL3Attention:
			return !stalled[rest]
		case noticeNodeConfig, noticeUpgrade, noticeUpgradeRollback:
			return retired[domain.ID(rest)] != nil
		}
		return false
	}); err != nil {
		return err
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	held := map[string]bool{}
	for _, d := range dossiers {
		if d.WaitingOn == domain.WaitL3 {
			held[mergeStop(d)] = true
		}
	}
	return c.endNotices(func(topic, rest string, a domain.Alert) bool {
		switch topic {
		case noticeL3Attention:
			return !stalled[rest]
		case domain.SignInNoticeTopic:
			expires, err := strconv.ParseInt(rest[strings.LastIndex(rest, ":")+1:], 10, 64)
			return err == nil && c.at.Unix() >= expires
		case noticeExternal:
			return strings.HasSuffix(rest, ":landed") && c.at.Sub(a.OpenedAt) >= landedNoticeFor
		case dispatch.MergeScopeRejected, dispatch.MergeRetryLimit, dispatch.MergeRemoteRefused:
			return !held[rest]
		}
		return false
	})
}

// mergeStop names the goal revision whose merge is not tried again.
func mergeStop(d domain.Dossier) string { return fmt.Sprintf("%s:%d", d.ID, d.Intent.Rev) }

// nodeNotices returns what a heartbeat changes in the notices about its node, by root cause key:
// the new message, or none when the cause is over. Another service on the machine reports no
// configuration. A stored notice that says something else keeps its key among the changes.
func nodeNotices(req HeartbeatRequest, observer bool, target string, open []domain.Alert, asks []domain.Ask) map[string]string {
	next := map[string]string{}
	set := func(topic, message string) { next[topic+":"+string(req.NodeID)] = message }
	if !observer {
		problem, _ := domain.RedactText(strings.TrimSpace(req.ConfigError))
		if problem != "" {
			problem = fmt.Sprintf("Node %s reported a problem: %s", req.NodeID, problem)
		}
		set(noticeNodeConfig, problem)
	}
	if up := req.Upgrade; up != nil {
		message := ""
		if up.Available != "" {
			message = fmt.Sprintf("Node %s has upgrade %s available but its policy is set to notify, not auto-upgrade. "+
				"Run `teuet node upgrade --to %s` on that node, or set upgrade_policy to auto in its node.json.",
				req.NodeID, up.Available, up.Available)
		}
		set(noticeUpgrade, message)
		// A node reports a failed upgrade once.
		if up.RollbackReason != "" {
			set(noticeUpgradeRollback, fmt.Sprintf("Node %s's self-upgrade failed: %s", req.NodeID, up.RollbackReason))
		} else if up.Version == target || up.Policy != "auto" {
			set(noticeUpgradeRollback, "")
		}
	}
	now := map[string]string{}
	for _, a := range open {
		if a.Kind == domain.AlertNotice {
			now[a.RootCauseKey] = a.Message
		}
	}
	maps.DeleteFunc(next, func(key, message string) bool {
		return now[key] == message && !slices.ContainsFunc(asks, func(ask domain.Ask) bool {
			return storedNotice(ask) && ask.RootCauseKey == key && ask.Question != message
		})
	})
	return next
}

// recordNodeNotices applies what nodeNotices found.
func (c command) recordNodeNotices(owner domain.ID, changed map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(changed)) {
		if changed[key] == "" {
			continue
		}
		if err := c.tell(key, owner, changed[key]); err != nil {
			return err
		}
	}
	if err := c.endStoredNotices(func(ask domain.Ask) bool {
		message, ok := changed[ask.RootCauseKey]
		return ok && message != ask.Question
	}); err != nil {
		return err
	}
	return c.endNotices(func(_, _ string, a domain.Alert) bool {
		message, ok := changed[a.RootCauseKey]
		return ok && message == ""
	})
}
