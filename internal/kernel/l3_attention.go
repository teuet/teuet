package kernel

import (
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// HostL3AttentionAskAfter is how long a hosted L3 session must remain waiting on an
// attention signal (permission approval or input prompt) before L0 opens a P1 authorization
// Ask to the member (SPEC §8.3, attention signal).
const HostL3AttentionAskAfter = 5 * time.Minute

const (
	l3AttentionAskAcknowledgeOption = "acknowledge"
	l3AttentionAskDeadline          = 24 * time.Hour
)

const l3AttentionAskPrefix = "l3_attention:"

func l3AttentionRootCause(member domain.ID) string {
	return l3AttentionAskPrefix + string(member)
}

func l3AttentionQuestion(member, nodeID domain.ID, sessionID string, kind domain.L3AttentionKind) string {
	target := sessionID
	if target == "" {
		target = "teuet-l3-" + string(member)
	}
	return fmt.Sprintf(
		"Hosted L3 session for %s on node %s is waiting (%s). "+
			"Inspect in Fleet (#/fleet) or attach from the hosting node with `teuet node attach %s` to respond; "+
			"teuet never answers prompts automatically.",
		member, nodeID, kind, target,
	)
}

// applyHostedL3Attention folds a heartbeat's attention signal into the hosted-L3 heartbeat
// state and reports whether L0 should open or close the member's attention Ask (SPEC §8.3,
// attention signal; K2: pure, time-injected).
//
// An attention signal preserves the earliest AttentionSince across repeated signals while
// still waiting, and triggers opening a single P1 authorization Ask once the wait reaches
// HostL3AttentionAskAfter (5 min). An alive report with no attention kind signals activity,
// clearing the wait and closing any open attention Ask as answered.
func applyHostedL3Attention(hb, prior domain.HostedL3Heartbeat, report domain.HostedL3Report, now time.Time) (domain.HostedL3Heartbeat, bool, bool) {
	if report.AttentionKind != "" {
		hb.AttentionKind = report.AttentionKind
		if prior.AttentionSince.IsZero() {
			hb.AttentionSince = now
		} else {
			hb.AttentionSince = prior.AttentionSince
		}
		return hb, !now.Before(hb.AttentionSince.Add(HostL3AttentionAskAfter)), false
	}
	if report.Exited || (report.RestartAttempted && !report.RestartOK) {
		hb.AttentionKind, hb.AttentionSince = "", time.Time{}
		return hb, false, false
	}
	hadAttention := prior.AttentionKind != "" || !prior.AttentionSince.IsZero()
	hb.AttentionKind, hb.AttentionSince = "", time.Time{}
	return hb, false, hadAttention
}

// openL3AttentionAsk opens one P1 authorization Ask to member for a hosted L3 session that
// has been waiting on an attention signal past HostL3AttentionAskAfter, deduping on any
// already-open Ask with root cause l3_attention:<member> (SPEC §8.3).
func (c command) openL3AttentionAsk(member, nodeID domain.ID, sessionID string, kind domain.L3AttentionKind) (domain.Ask, error) {
	key := l3AttentionRootCause(member)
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
		Addressee:      member,
		RootCauseKey:   key,
		Question:       l3AttentionQuestion(member, nodeID, sessionID, kind),
		Options:        []string{l3AttentionAskAcknowledgeOption},
		Deadline:       c.at.Add(l3AttentionAskDeadline),
		TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier:           domain.InboxP1,
		State:          domain.AskOpen,
		OpenedAt:       c.at,
	})
}

// closeL3AttentionAsks closes any open hosted-L3 attention authorization Ask for member as
// answered once the session reports activity again (SPEC §8.3).
func (c command) closeL3AttentionAsks(member domain.ID) error {
	key := l3AttentionRootCause(member)
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	option := l3AttentionAskAcknowledgeOption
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
