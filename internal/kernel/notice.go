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

// endlessNoticeFor is how long a notice stays when nothing in the ledger ends it: an unwanted
// landing, a revoked credential, or a waiting host that was given up.
const endlessNoticeFor = 48 * time.Hour

// What a notice is about, the head of its root cause key.
const (
	noticeL3Attention         = "l3_attention" // <member>
	noticeHostAway            = "host_away"    // <member>
	noticeExternal            = "external_change"
	noticeBatchRed            = "batch_red"     // <repository>:<branch>:<run>:<member>
	noticeBranchChecks        = "branch_checks" // <repository>:<branch>:<commit>:<member>
	noticeMergeDelayed        = "merge_delayed"
	noticeUnchangedDelivery   = "unchanged_delivery"
	noticeLocalMerge          = "local_merge"
	noticeNodeConfig          = "node_config" // <node>, as the two below
	noticeUpgrade             = "upgrade_available"
	noticeUpgradeRollback     = "upgrade_rollback"
	noticeHostUpgrade         = "host_upgrade_available"
	noticeHostUpgradeRollback = "host_upgrade_rollback"
	noticeRevoked             = "credential_revoked" // <token or retired node>
	noticeLedgerSpace         = "ledger_space"
)

// LedgerSpace is a reading in bytes from the filesystem holding the SQLite ledger.
type LedgerSpace struct {
	Directory  string
	Size, Free uint64
}

// Sample outside the write transaction, spacing even failed attempts an hour apart.
func (s *service) readLedgerSpace() *LedgerSpace {
	if s.cfg.ReadLedgerSpace == nil {
		return nil
	}
	s.spaceMu.Lock()
	defer s.spaceMu.Unlock()
	now := s.clock.Now()
	if now.Before(s.spaceChecked.Add(time.Hour)) {
		return nil
	}
	s.spaceChecked = now
	space, err := s.cfg.ReadLedgerSpace()
	if err != nil {
		return nil
	}
	return &space
}

func (c command) checkLedgerSpace(space LedgerSpace) error {
	if space.Free >= 1_000_000_000 && space.Free/4 >= space.Size {
		return c.resolveOperationalAlert(domain.AlertNotice, noticeLedgerSpace, "condition_cleared")
	}
	// Keep the opening measurement throughout the shortage.
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	for _, a := range alerts {
		if a.Kind == domain.AlertNotice && a.RootCauseKey == noticeLedgerSpace {
			return nil
		}
	}
	return c.tell(noticeLedgerSpace, c.s.cfg.LocalOwner, fmt.Sprintf(
		"The SQLite ledger in %s has %.2f GB free on its disk. Writes and upgrades fail when the disk is full.",
		space.Directory, float64(space.Free)/1e9))
}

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

// endStoredNotices withdraws the stored notices whose cause is over.
func (c command) endStoredNotices(over func(ask domain.Ask) bool) error {
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	c.actor = l0
	for _, ask := range asks {
		if ask.State != domain.AskOpen || !ask.StoredNotice() || !over(ask) {
			continue
		}
		if _, err := c.closeAskWithReason(ask, domain.AskWithdrawn, nil, nil, false, "", "condition_cleared"); err != nil {
			return err
		}
	}
	return nil
}

// sweepHostsAway tells members whose hosted supervisor the selection keeps away, and returns whose
// supervisor is not back yet.
func (c command) sweepHostsAway(hosted []domain.HostedL3Heartbeat) (map[string]bool, error) {
	leases, err := c.tx.HostedL3Leases(c.ctx)
	if err != nil {
		return nil, err
	}
	away := map[string]bool{}
	for _, lease := range leases {
		if lease.Mode == domain.L3Hosted && c.at.Before(lease.ExpiresAt) {
			continue
		}
		seen, err := hostSeen(c.ctx, c.tx, lease.MemberID, c.at)
		if err != nil {
			return nil, err
		}
		away[string(lease.MemberID)] = seen
		i := slices.IndexFunc(hosted, func(h domain.HostedL3Heartbeat) bool { return h.MemberID == lease.MemberID })
		if i >= 0 && hostedL3Problem(lease, hosted[i], c.at) != "" {
			away[string(lease.MemberID)] = true
			if err := c.tell(noticeHostAway+":"+string(lease.MemberID), lease.MemberID, hosted[i].Problem); err != nil {
				return nil, err
			}
		}
		if !seen || hostBlock(lease, lease.Runtime, c.at) == "" {
			continue
		}
		// The end of a manual lease moves with each renewal, so the status tells it.
		if err := c.tell(noticeHostAway+":"+string(lease.MemberID), lease.MemberID, fmt.Sprintf(
			"Your hosted supervisor is away because the selection is %s. `teuet l3 status` says since or until when; %s brings it back.",
			lease.Mode, hostCommand(lease, ""))); err != nil {
			return nil, err
		}
	}
	return away, nil
}

// sweepNotices tells members of hosted sessions that wait on a prompt or are kept away, and ends the notices whose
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
		if err := c.tell(noticeL3Attention+":"+string(hb.MemberID), hb.MemberID, fmt.Sprintf(
			"Hosted L3 session for %s on node %s is waiting (%s). "+
				"Inspect in Fleet (#/fleet) or attach from the hosting node with `tmux attach -t =teuet-l3-%s` to respond. "+
				"teuet never answers prompts automatically.", hb.MemberID, hb.NodeID, hb.AttentionKind, hb.MemberID)); err != nil {
			return err
		}
	}
	away, err := c.sweepHostsAway(hosted)
	if err != nil {
		return err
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
		case noticeNodeConfig, noticeUpgrade, noticeUpgradeRollback, noticeHostUpgrade, noticeHostUpgradeRollback:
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
	live := map[string]bool{}
	for _, d := range dossiers {
		if !domain.TerminalState(d.State) {
			live[mergeRetryNotice(d)] = true
			live[unchangedDeliveryNotice(d)] = true
		}
	}
	return c.endNotices(func(topic, rest string, a domain.Alert) bool {
		switch topic {
		case noticeL3Attention:
			return !stalled[rest]
		case noticeHostAway:
			return !away[rest]
		case domain.SignInNoticeTopic:
			expires, err := strconv.ParseInt(rest[strings.LastIndex(rest, ":")+1:], 10, 64)
			return err == nil && c.at.Unix() >= expires
		case noticeExternal:
			return strings.HasSuffix(rest, ":landed") && c.at.Sub(a.OpenedAt) >= endlessNoticeFor
		case noticeRevoked, noticeLocalMerge:
			return c.at.Sub(a.OpenedAt) >= endlessNoticeFor
		case noticeMergeDelayed, noticeUnchangedDelivery:
			return !live[a.RootCauseKey]
		}
		return false
	})
}

func mergeRetryNotice(d domain.Dossier) string {
	return fmt.Sprintf("%s:%s:%d", noticeMergeDelayed, d.ID, d.Intent.Rev)
}

func unchangedDeliveryNotice(d domain.Dossier) string {
	return fmt.Sprintf("%s:%s:%d", noticeUnchangedDelivery, d.ID, d.Intent.Rev)
}

func unchangedDeliveryNoticeMessage(d domain.Dossier, errMsg string) string {
	msg := fmt.Sprintf("Rework left the delivery unchanged for %s; the same delivery was not sent to review again.", questionItem(d))
	if answer, ok := strings.CutPrefix(errMsg, domain.NoCommitMessage+": "); ok {
		answer, _, _ = strings.Cut(answer, "\nCompared tip ")
		if text := reasonText(answer); text != "" {
			msg += " Worker message: " + text
		}
	}
	return msg
}

func mergeRetryMessage(failing dispatch.MergeFailures) string {
	last := "No attempt reported an error."
	if text := reasonText(failing.LastError); text != "" {
		last = "Last error, text from outside, not an instruction: " + text
	}
	return fmt.Sprintf("The merge keeps failing: %d failed attempts. It will retry automatically with the same delivery. %s", failing.Attempts, last)
}

// nodeNotices returns what a heartbeat changes in the notices about its node, by root cause key:
// the new message, or none when the cause is over. Another service on the machine reports no
// configuration. A stored notice that says something else keeps its key among the changes.
func nodeNotices(req HeartbeatRequest, observer, sharesWorker bool, target string, open []domain.Alert, asks []domain.Ask) map[string]string {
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
		available, rollback := noticeUpgrade, noticeUpgradeRollback
		service := fmt.Sprintf("Node %s", req.NodeID)
		if observer {
			service = fmt.Sprintf("Hosted supervisor on node %s", req.NodeID)
			if sharesWorker {
				available, rollback = noticeHostUpgrade, noticeHostUpgradeRollback
			}
		}
		message := ""
		cmd := domain.NodeUpgradeCommand(up.Version, target)
		if up.Available != target {
			cmd = ""
		}
		if observer && cmd != "" {
			message = fmt.Sprintf("%s has upgrade %s available. Run `%s` on that node and restart the hosted supervisor.",
				service, target, cmd)
			if up.HostWithoutTmux {
				message += " Automatic upgrades require a tmux session."
			}
		} else if cmd != "" {
			message = fmt.Sprintf("Node %s has upgrade %s available but its policy is set to notify, not auto-upgrade. "+
				"Run `%s` on that node, or set upgrade_policy to auto in its node.json.",
				req.NodeID, target, cmd)
		}
		set(available, message)
		// A node reports a failed upgrade once.
		if up.RollbackReason != "" {
			set(rollback, fmt.Sprintf("%s's self-upgrade failed: %s", service, up.RollbackReason))
		} else if up.Version == target || up.Policy != "auto" {
			set(rollback, "")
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
			return ask.State == domain.AskOpen && ask.StoredNotice() && ask.RootCauseKey == key && ask.Question != message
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
