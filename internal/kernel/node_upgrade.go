package kernel

import (
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// nodeUpgradeAskDeadline bounds both self-upgrade owner Asks (SPEC requirement 2, 4): neither
// is time-critical the way a device login or a hosted-L3 attention prompt is, so a week is
// long enough to reach the owner without ever auto-expiring a real notice unanswered.
const nodeUpgradeAskDeadline = 7 * 24 * time.Hour

const nodeUpgradeAskAcknowledgeOption = "acknowledge"

const nodeUpgradeAvailableAskPrefix = "upgrade_available:"

func nodeUpgradeAvailableRootCause(nodeID domain.ID) string {
	return nodeUpgradeAvailableAskPrefix + string(nodeID)
}

func nodeUpgradeAvailableQuestion(nodeID domain.ID, version string) string {
	return fmt.Sprintf(
		"Node %s has upgrade %s available but its policy is set to notify, not auto-upgrade. "+
			"Run `teuet node upgrade --to %s` on that node, or set upgrade_policy to auto in its node.json.",
		nodeID, version, version,
	)
}

// openNodeUpgradeAvailableAsk opens one P1 Ask to a notify-policy node's owner the first time
// it reports being behind the advertised target version, deduping on root cause
// upgrade_available:<nodeID> (SPEC requirement 1, 2): a node that keeps reporting the same
// still-open fact every heartbeat never piles up a second Ask. Dedup also matches a closed
// (e.g. acknowledged) Ask whose question already names this exact version, one item per
// node and version, so an owner's acknowledgment does not reopen within the next heartbeat;
// a newer target version still raises a fresh Ask.
func (c command) openNodeUpgradeAvailableAsk(nodeID, owner domain.ID, version string) (domain.Ask, error) {
	key := nodeUpgradeAvailableRootCause(nodeID)
	question := nodeUpgradeAvailableQuestion(nodeID, version)
	existing, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return domain.Ask{}, err
	}
	for _, a := range existing {
		if a.Kind != domain.AskAuthorization || a.RootCauseKey != key {
			continue
		}
		if a.State == domain.AskOpen || a.Question == question {
			return a, nil
		}
	}
	return c.openAsk(domain.Ask{
		Kind:           domain.AskAuthorization,
		Addressee:      owner,
		RootCauseKey:   key,
		Question:       nodeUpgradeAvailableQuestion(nodeID, version),
		Options:        []string{nodeUpgradeAskAcknowledgeOption},
		Deadline:       c.at.Add(nodeUpgradeAskDeadline),
		TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier:           domain.InboxP1,
		State:          domain.AskOpen,
		OpenedAt:       c.at,
	})
}

const nodeUpgradeRollbackAskPrefix = "upgrade_rollback:"

func nodeUpgradeRollbackRootCause(nodeID domain.ID) string {
	return nodeUpgradeRollbackAskPrefix + string(nodeID)
}

func nodeUpgradeRollbackQuestion(nodeID domain.ID, reason string) string {
	return fmt.Sprintf("Node %s's self-upgrade failed: %s", nodeID, reason)
}

// openNodeUpgradeRollbackAsk opens one P1 Ask to an auto-policy node's owner once it reports a
// failed upgrade attempt, deduped on any already-open Ask with root cause
// upgrade_rollback:<nodeID>.
func (c command) openNodeUpgradeRollbackAsk(nodeID, owner domain.ID, reason string) (domain.Ask, error) {
	key := nodeUpgradeRollbackRootCause(nodeID)
	existing, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return domain.Ask{}, err
	}
	for _, a := range existing {
		if a.State == domain.AskOpen && a.Kind == domain.AskAuthorization && a.RootCauseKey == key {
			return a, nil
		}
	}
	return c.openAsk(domain.Ask{
		Kind:           domain.AskAuthorization,
		Addressee:      owner,
		RootCauseKey:   key,
		Question:       nodeUpgradeRollbackQuestion(nodeID, reason),
		Options:        []string{nodeUpgradeAskAcknowledgeOption},
		Deadline:       c.at.Add(nodeUpgradeAskDeadline),
		TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier:           domain.InboxP1,
		State:          domain.AskOpen,
		OpenedAt:       c.at,
	})
}
