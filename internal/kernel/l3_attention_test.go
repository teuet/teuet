package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A hosted session that waits on a prompt for five minutes is told to its member, who alone can
// answer it, once and until the session goes on, exits or is not heard of (SPEC §7.8).
func TestHostedL3PromptIsToldUntilItIsOver(t *testing.T) {
	for name, end := range map[string]func(*hostL3Fixture, domain.ID){
		"active again": func(f *hostL3Fixture, node domain.ID) {
			check(f.t, f.heartbeatHostL3(node, domain.HostedL3Report{MemberID: owner.ID, Epoch: 1, SessionID: "sess-1"}))
		},
		"exited": func(f *hostL3Fixture, node domain.ID) {
			check(f.t, f.heartbeatHostL3(node, domain.HostedL3Report{MemberID: owner.ID, Epoch: 1, SessionID: "sess-1", Exited: true}))
		},
		"host gone": func(f *hostL3Fixture, _ domain.ID) { f.clock.at = f.clock.at.Add(2 * time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newHostL3Fixture(t)
			node := f.registerNode("node-a")
			_ = unwrap(f.requestHostL3(node.ID, owner.ID))(t)
			start := f.clock.at
			wait := func(after time.Duration, kind domain.L3AttentionKind) []domain.Alert {
				f.clock.at = start.Add(after)
				check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{MemberID: owner.ID, Epoch: 1, SessionID: "sess-1", AttentionKind: kind}))
				check(t, f.svc.Sweep(t.Context()))
				return openNotices(t, f.fixture, noticeL3Attention)
			}
			shown := func(name, want string) {
				t.Helper()
				lease := unwrap(f.svc.L3Status(t.Context(), owner))(t)
				equal(t, name+" in l3 status", lease.Waiting, want)
				equal(t, name+" is no problem", lease.Problem, "")
				warning := "supervisor of " + string(owner.ID) + " on node node-a: " + want
				warnings := unwrap(f.svc.Now(t.Context(), owner.ID))(t).Warnings
				equal(t, name+" in status", slices.Contains(warnings, warning), want != "")
			}
			equal(t, "told at once", len(wait(0, domain.L3AttentionAwaitingApproval)), 0)
			since := start.UTC().Format(time.RFC3339) + ", news paused"
			shown("an approval", "waiting for approval since "+since)
			equal(t, "told after 4 minutes", len(wait(4*time.Minute, domain.L3AttentionAwaitingApproval)), 0)
			told := wait(5*time.Minute, domain.L3AttentionAwaitingApproval)
			equal(t, "told after 5 minutes", len(told), 1)
			equal(t, "addressee", told[0].Addressee, owner.ID)
			for _, want := range []string{"#/fleet", "tmux attach -t =teuet-l3-" + string(owner.ID)} {
				if !strings.Contains(told[0].Message, want) {
					t.Fatalf("message %q lacks %q", told[0].Message, want)
				}
			}
			again := wait(6*time.Minute, domain.L3AttentionAwaitingInput)
			equal(t, "told once", len(again) == 1 && again[0].ID == told[0].ID, true)
			shown("an input", "waiting for input since "+since)
			equal(t, "shown to the person", noticeShown(t, f.fixture, told[0].ID), true)
			end(f, node.ID)
			shown("the end", "")
			check(t, f.svc.Sweep(t.Context()))
			equal(t, "told when it is over", len(openNotices(t, f.fixture, noticeL3Attention)), 0)
		})
	}
}
