package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestHostedTokenUsageAcrossRestart(t *testing.T) {
	f := newFixture(t)
	at := domain.UTC(f.clock.at)
	report := func(member, session string, minutes int, tokens int64, final bool) {
		t.Helper()
		_, err := write(t.Context(), f.svc.(*service), l0, func(c command) (struct{}, error) {
			c.at = at.Add(time.Duration(minutes) * time.Minute)
			return struct{}{}, c.recordHostedUsage(domain.HostedL3Report{
				MemberID: domain.ID(member), Usage: []domain.HostedTokenUsage{
					{Session: session, Tokens: &tokens, Final: final, TokenParts: domain.TokenParts{Input: new(tokens), Output: new(int64(0)), CacheRead: new(int64(0))}},
				},
			})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	report("alice", "example-a", 0, 100, false)
	report("alice", "example-a", 30, 130, false)
	report("alice", "example-a", 30, 140, true)
	report("alice", "example-a", 31, 140, true)
	report("alice", "example-a", 91, 120, false)
	report("alice", "example-a", 92, 160, false)
	report("alice", "example-b", 93, 10, false)
	report("bob", "example-a", 94, 5, false)
	rows := unwrap(f.db.tx.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}}))(t)
	equal(t, "recorded increases", len(rows), 5)
	for i, want := range []int64{100, 40, 20, 10, 5} {
		equal(t, "token increase", *rows[i].Detail.TokenIncrease.Tokens, want)
	}
}

func TestHeartbeatRecordsOnlyFinalUsageAfterHostedTakeover(t *testing.T) {
	f := newHostL3Fixture(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	for _, id := range []domain.ID{"alice-old", "alice-new"} {
		unwrap(f.svc.RegisterNode(t.Context(), alice, RegisterNodeRequest{
			ID: id, TokenHash: domain.SHA256Hex([]byte(id)),
		}))(t)
	}
	old := unwrap(f.requestHostL3("alice-old", alice.ID))(t)
	beat := func(lease domain.HostedL3Lease, member domain.ID, runtime string, tokens int64, final bool) {
		t.Helper()
		unwrap(f.svc.Heartbeat(t.Context(), domain.Principal{Kind: domain.PrincipalNode, ID: lease.NodeID}, HeartbeatRequest{
			NodeID: lease.NodeID, Instance: string(lease.NodeID), HostRuntime: &runtime,
			HostedL3: &domain.HostedL3Report{MemberID: member, Epoch: lease.Epoch, SessionID: string(lease.NodeID),
				Usage: []domain.HostedTokenUsage{{Session: "alice-session", Tokens: &tokens, Final: final}}},
		}))(t)
	}
	beat(old, alice.ID, old.Runtime, 100, false)
	f.clock.at = old.ExpiresAt.Add(time.Hour)
	replacement := unwrap(f.requestHostL3("alice-new", alice.ID))(t)
	beat(replacement, alice.ID, replacement.Runtime, 100, false)
	before := f.db.tx.hostedL3Heartbeats[alice.ID]
	leaseBefore := f.db.tx.hostedL3Leases[alice.ID]
	oldHB := f.db.tx.heartbeats[old.NodeID]
	newHB := f.db.tx.heartbeats[replacement.NodeID]
	f.clock.at = f.clock.at.Add(time.Second)
	beat(old, alice.ID, old.Runtime, 200, false)
	beat(old, alice.ID, "unselected", 140, true)
	beat(old, alice.ID, old.Runtime, 140, true)
	beat(old, "bob", old.Runtime, 300, true)
	future := old
	future.Epoch = replacement.Epoch + 1
	beat(future, alice.ID, old.Runtime, 400, true)
	rows := unwrap(f.db.tx.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}}))(t)
	equal(t, "recorded increases", len(rows), 2)
	equal(t, "old host's final increase", *rows[1].Detail.TokenIncrease.Tokens, int64(40))
	equal(t, "recorded member", rows[1].EntityID, alice.ID)
	equal(t, "lease", f.db.tx.hostedL3Leases[alice.ID], leaseBefore)
	equal(t, "hosted heartbeat", f.db.tx.hostedL3Heartbeats[alice.ID], before)
	equal(t, "old host binding", f.db.tx.heartbeats[old.NodeID].HostSeenAt, oldHB.HostSeenAt)
	equal(t, "new host binding", f.db.tx.heartbeats[replacement.NodeID].HostSeenAt, newHB.HostSeenAt)
}

func TestWeeklyTokenDigest(t *testing.T) {
	cohort := func(count int, mean float64) domain.TokenReport {
		return domain.TokenReport{
			Confirmed: domain.ConfirmedTokenCost{Count: count, Mean: &mean},
			Stages:    []domain.TokenGroup{{Name: "rework", TokenTally: domain.TokenTally{Tokens: new(int64(float64(count) * mean))}}},
		}
	}
	for _, tc := range []struct {
		a, b domain.TokenReport
		want string
	}{
		{cohort(6, 150), cohort(5, 100), "150 vs 100 (+50.0%), largest change: rework"},
		{cohort(5, 100), cohort(6, 200), "100 vs 200 (-50.0%), largest change: rework"},
		{cohort(4, 100), cohort(5, 200), "fewer than five measured items"},
	} {
		if got := weeklyTokenLine(tc.a, tc.b); !strings.Contains(got, tc.want) {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
}
