package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func (f *hostL3Fixture) attentionAsks(member domain.ID) []domain.Ask {
	key := l3AttentionRootCause(member)
	var out []domain.Ask
	for _, a := range f.db.tx.asks {
		if a.RootCauseKey == key {
			out = append(out, a)
		}
	}
	return out
}

// TestHostedL3ApprovalWaitOpensSingleAsk verifies that two attention signals within 6 min
// open exactly one P1 authorization Ask to the member, with root cause l3_attention:<member>,
// a deep link, and the `teuet node attach` command.
func TestHostedL3ApprovalWaitOpensSingleAsk(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	member := domain.ID("member-1")
	_ = unwrap(f.requestHostL3(node.ID, member))(t)

	// First attention signal at t=0: starts the 5-minute wait, does not open an Ask yet.
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", AttentionKind: domain.L3AttentionAwaitingApproval,
	}))
	equal(t, "asks at t=0", len(f.attentionAsks(member)), 0)

	// Still under 5 min (t=4m): no Ask yet.
	f.clock.at = f.clock.at.Add(4 * time.Minute)
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", AttentionKind: domain.L3AttentionAwaitingApproval,
	}))
	equal(t, "asks at t=4m", len(f.attentionAsks(member)), 0)

	// Past 5 min (t=5m30s): opens one P1 authorization Ask to the member.
	f.clock.at = f.clock.at.Add(90 * time.Second)
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", AttentionKind: domain.L3AttentionAwaitingApproval,
	}))
	asks := f.attentionAsks(member)
	equal(t, "asks at t=5m30s", len(asks), 1)
	ask := asks[0]
	equal(t, "ask.Kind", ask.Kind, domain.AskAuthorization)
	equal(t, "ask.Tier", ask.Tier, domain.InboxP1)
	equal(t, "ask.Addressee", ask.Addressee, member)
	equal(t, "ask.RootCauseKey", ask.RootCauseKey, "l3_attention:"+string(member))
	equal(t, "ask.State", ask.State, domain.AskOpen)
	if !strings.Contains(ask.Question, "#/fleet") {
		t.Fatalf("ask.Question = %q, want Fleet deep link (#/fleet)", ask.Question)
	}
	if !strings.Contains(ask.Question, "teuet node attach") {
		t.Fatalf("ask.Question = %q, want `teuet node attach` command", ask.Question)
	}

	// Another attention signal at t=6m still keeps exactly one Ask open.
	f.clock.at = f.clock.at.Add(30 * time.Second)
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", AttentionKind: domain.L3AttentionAwaitingInput,
	}))
	asks = f.attentionAsks(member)
	equal(t, "asks at t=6m", len(asks), 1)
	equal(t, "same ask ID", asks[0].ID, ask.ID)
}

// TestHostedL3ActivityClosesAttentionAsk verifies that a later activity report from the
// hosted L3 session closes the open attention Ask as answered and clears the wait state.
func TestHostedL3ActivityClosesAttentionAsk(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	member := domain.ID("member-1")
	_ = unwrap(f.requestHostL3(node.ID, member))(t)

	// Signal attention, then cross the 5-minute threshold so the Ask opens.
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", AttentionKind: domain.L3AttentionAwaitingApproval,
	}))
	f.clock.at = f.clock.at.Add(6 * time.Minute)
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", AttentionKind: domain.L3AttentionAwaitingApproval,
	}))
	asks := f.attentionAsks(member)
	equal(t, "open asks before activity", len(asks), 1)
	equal(t, "state before activity", asks[0].State, domain.AskOpen)

	// Session reports activity again (alive, no attention signal): Ask closes as answered.
	f.clock.at = f.clock.at.Add(time.Minute)
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1",
	}))
	asks = f.attentionAsks(member)
	equal(t, "asks after activity", len(asks), 1)
	equal(t, "state after activity", asks[0].State, domain.AskAnswered)
	if asks[0].ClosedAt == nil {
		t.Fatal("ClosedAt = nil, want non-nil timestamp")
	}

	hb := unwrap(f.db.tx.HostedL3Heartbeat(f.t.Context(), member))(f.t)
	equal(t, "hb.AttentionKind cleared", hb.AttentionKind, domain.L3AttentionKind(""))
	equal(t, "hb.AttentionSince cleared", hb.AttentionSince, time.Time{})
}
