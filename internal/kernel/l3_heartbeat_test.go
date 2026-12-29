package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// TestL3LastSeenUpdatesOnAuthenticatedCall shows an authenticated L3-token API call — any one,
// including `l3 wait` (which goes through the same AuthenticateToken path) — advances the
// principal's last_seen_at in the unaudited heartbeat table, with no audit row (SPEC §7.6,
// §7.8, K1).
func TestL3LastSeenUpdatesOnAuthenticatedCall(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	l3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	hash := domain.SHA256Hex([]byte("l3 credential"))
	unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
		Principal: l3, Owner: owner.ID, TokenHash: hash,
	}))(t)

	baselineEvents := len(f.db.tx.events)
	if _, ok := f.db.tx.l3heartbeats[l3.ID]; ok {
		t.Fatal("l3 heartbeat recorded before any authenticated call")
	}

	auth := unwrap(f.svc.AuthenticateToken(ctx, hash))(t)
	equal(t, "authenticated principal", auth.Principal, l3)
	equal(t, "authenticated owner", auth.Owner, owner.ID)

	hb, ok := f.db.tx.l3heartbeats[l3.ID]
	if !ok {
		t.Fatal("AuthenticateToken did not record an l3 heartbeat")
	}
	if want := utc(f.clock.at); !hb.LastSeenAt.Equal(want) {
		t.Fatalf("l3 heartbeat last_seen_at = %v, want %v", hb.LastSeenAt, want)
	}
	equal(t, "no audit row written for the heartbeat", len(f.db.tx.events), baselineEvents)

	// A later authenticated call advances last_seen_at again.
	f.clock.at = f.clock.at.Add(time.Hour)
	unwrap(f.svc.AuthenticateToken(ctx, hash))(t)
	hb2, ok := f.db.tx.l3heartbeats[l3.ID]
	want := utc(f.clock.at)
	if !ok || !hb2.LastSeenAt.Equal(want) {
		t.Fatalf("second heartbeat last_seen_at = %v, want %v", hb2.LastSeenAt, want)
	}

	// A human-token call never touches the l3 heartbeat table.
	humanHash := domain.SHA256Hex([]byte("human credential"))
	human2 := domain.Principal{ID: "human-2", Kind: domain.PrincipalHuman}
	unwrap(f.svc.IssueToken(ctx, human2, IssueTokenRequest{
		Principal: human2, Owner: human2.ID, TokenHash: humanHash,
	}))(t)
	unwrap(f.svc.AuthenticateToken(ctx, humanHash))(t)
	if _, ok := f.db.tx.l3heartbeats["human-2"]; ok {
		t.Fatal("a human-token call recorded an l3 heartbeat")
	}
}

// TestTeamViewL3PresenceCountsHostedSession shows the Team view's L3 presence (SPEC §7.6,
// §7.8): a hosted L3 session authenticates with the member's human token, not a distinct L3
// principal token, so it never advances l3_heartbeats. A live hosted_l3_heartbeats row (seen
// recently, no unavailable reason, session started) must still read as present, not
// "never_seen", so the portal agrees with the l3_absent detector.
func TestTeamViewL3PresenceCountsHostedSession(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID}))(t)
	put(&f.db.tx.nodes, "node", domain.Node{ID: "node", Owner: owner.ID})
	put(&f.db.tx.heartbeats, "node", domain.NodeHeartbeat{NodeID: "node", HostSeenAt: utc(f.clock.at)})

	seenAt := utc(f.clock.at.Add(-time.Minute))
	expires := utc(f.clock.at.Add(time.Minute))
	put(&f.db.tx.hostedL3Leases, owner.ID, domain.HostedL3Lease{
		Mode: domain.L3Hosted, MemberID: owner.ID, NodeID: "node", Runtime: "claude", Epoch: 1, ExpiresAt: expires,
	})
	check(t, f.db.tx.RecordHostedL3Heartbeat(ctx, domain.HostedL3Heartbeat{
		MemberID: owner.ID, NodeID: "node", Epoch: 1, SessionID: "sess-1",
		StartedAt: seenAt.Add(-time.Hour), LastSeenAt: seenAt,
	}))

	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	var status *domain.TeamMemberStatus
	for i := range team.Members {
		if team.Members[i].Member.ID == owner.ID {
			status = &team.Members[i]
		}
	}
	if status == nil {
		t.Fatalf("owner missing from team view members: %+v", team.Members)
	}
	if status.HostedL3 == nil || status.HostedL3.Runtime != "claude" || status.HostedL3.NodeID != "node" {
		t.Errorf("hosted status = %+v, want node and runtime from the lease", status.HostedL3)
	}
	if status.L3LastSeen.Unavailable != "" {
		t.Fatalf("L3LastSeen = %+v, want present from the live hosted session", status.L3LastSeen)
	}
	if status.L3LastSeen.Stale {
		t.Fatalf("L3LastSeen marked stale despite a hosted heartbeat seen a minute ago: %+v", status.L3LastSeen)
	}
	if status.L3LastSeen.Value == nil || !status.L3LastSeen.Value.Equal(seenAt) {
		t.Fatalf("L3LastSeen value = %+v, want %v", status.L3LastSeen.Value, seenAt)
	}
	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL)
	team = unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	for _, member := range team.Members {
		if member.Member.ID != owner.ID {
			continue
		}
		if member.HostedL3 != nil {
			t.Errorf("offline host appears as hosted: %+v", member.HostedL3)
		}
		if member.L3LastSeen.Value != nil || member.L3LastSeen.Unavailable == "" {
			t.Errorf("offline host still appears as active L3: %+v", member.L3LastSeen)
		}
	}
}
