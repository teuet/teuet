package kernel

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// A ledger of an older version holds questions about a sign-in, a session and a node that could only
// be acknowledged. They stay with the person and take their answer while the cause stands, and end
// with it.
func TestStoredNoticesEndWithTheirCause(t *testing.T) {
	const upgrade = "Node node-1 has upgrade v0.2.0 available but its policy is set to notify, not auto-upgrade. " +
		"Run `teuet node upgrade --to v0.2.0` on that node, or set upgrade_policy to auto in its node.json."
	questions := map[string]string{
		"credential_invalid:pool-a":        "Credential pool pool-a needs a device login.",
		"l3_attention:" + string(owner.ID): "Hosted L3 session is waiting.",
		"node_config:node-1":               "Node node-1 reported a problem: unknown_knob",
		"upgrade_available:node-1":         upgrade,
		"upgrade_rollback:node-1":          "Node node-1's self-upgrade failed: doctor failed",
		"node_config:node-2":               "Node node-2 reported a problem: unknown_knob",
		"something_else:untouched":         "Not a notice of teuet.",
	}
	const other = domain.ID("something_else:untouched")
	node := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
	bad := HeartbeatRequest{NodeID: node.ID, Instance: "host", Hosting: true, ConfigError: "unknown_knob",
		HostedL3: &domain.HostedL3Report{MemberID: owner.ID, Epoch: 1, SessionID: "sess-1", AttentionKind: domain.L3AttentionAwaitingApproval},
		Runtimes: []string{"fake"}, Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "notify", Available: "v0.2.0", RollbackReason: "doctor failed"}}

	for _, mode := range []string{"answered", "timed out", "over", "another problem", "retired", "paused", "manual"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "ledger.db")
			clock, ids := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}, &sequentialIDs{}
			var svc Service
			open := func() store.Database {
				db := unwrap(store.OpenSQLite(ctx, path))(t)
				svc = New(db, clock, ids, Config{BuildVersion: "v0.2.0"}, steer.New(ids), nil)
				return db
			}
			db := open()
			for _, id := range []domain.ID{"node-1", "node-2"} {
				unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{ID: id, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte(id)), Runtimes: []string{"fake"}}))(t)
			}
			probe := func(ok bool, class string) {
				unwrap(svc.ReportProbe(ctx, node, ReportProbeRequest{PoolID: "pool-a", NodeID: node.ID, Runtime: "fake", OK: ok, ErrorClass: class}))(t)
			}
			probe(false, "auth")
			check(t, db.Update(ctx, func(tx store.Tx) error {
				for key, question := range questions {
					ask := domain.Ask{ID: domain.ID(key), Kind: domain.AskAuthorization, Addressee: owner.ID, RootCauseKey: key,
						Question: question, Options: []string{"acknowledge"}, OpenedAt: clock.at, Deadline: clock.at.Add(24 * time.Hour),
						TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen}
					if err := tx.InsertAsk(ctx, ask, processorEvent(ids, domain.EventAskOpened, domain.EntityAsk, ask.ID, nil, clock.at)); err != nil {
						return err
					}
				}
				return nil
			}))
			check(t, db.Close())

			db = open()
			t.Cleanup(func() { check(t, db.Close()) })
			expect := func(when string, state domain.AskState, still ...domain.ID) {
				t.Helper()
				view := unwrap(svc.AttentionView(ctx, owner, ""))(t)
				for key := range questions {
					id, want := domain.ID(key), state
					if slices.Contains(still, id) {
						want = domain.AskOpen
					}
					equal(t, when+": "+key, unwrap(svc.Ask(ctx, id))(t).State, want)
					shown := slices.ContainsFunc(view.Owner, func(l domain.StatusLine) bool { return l.Ref == id })
					equal(t, when+": shown "+key, shown, want == domain.AskOpen)
				}
			}
			beat := func(req HeartbeatRequest) { unwrap(svc.Heartbeat(ctx, node, req))(t) }
			host := func(acquire bool) {
				res := unwrap(svc.Heartbeat(ctx, node, HeartbeatRequest{NodeID: node.ID, Instance: "host", Hosting: true}))(t)
				unwrap(svc.RequestHostL3(ctx, node, HostPullForTest{NodeID: node.ID, MemberID: owner.ID, Runtime: "alpha", Instance: "host",
					Epoch: RegistrationEpochForTest(t, res), Acquire: acquire, ProofHash: domain.SHA256Hex([]byte("host"))}.Request(t)))(t)
			}
			host(true)
			for range 6 {
				beat(bad)
				clock.at = clock.at.Add(time.Minute)
				host(false)
			}
			beat(bad)
			probe(false, "auth")
			check(t, svc.Sweep(ctx))
			expect("cause stands", domain.AskOpen)

			switch mode {
			case "timed out":
				clock.at = clock.at.Add(24 * time.Hour)
				check(t, svc.Sweep(ctx))
				expect("expired", domain.AskTimedOut)
			case "answered":
				for key := range questions {
					unwrap(svc.AnswerAsk(ctx, owner, AskAnswer{AskID: domain.ID(key), Option: "acknowledge"}))(t)
				}
				expect("answered", domain.AskAnswered)
			case "over":
				probe(true, "")
				beat(HeartbeatRequest{NodeID: node.ID, Instance: "host", Hosting: true, Runtimes: []string{"fake"},
					HostedL3: &domain.HostedL3Report{MemberID: owner.ID, Epoch: 1, SessionID: "sess-1"},
					Upgrade:  &domain.NodeUpgradeReport{Version: "v0.2.0", Policy: "notify"}})
				check(t, svc.Sweep(ctx))
				expect("cause over", domain.AskWithdrawn, other, "node_config:node-2")
			case "another problem":
				next := bad
				next.ConfigError = "bad_value"
				beat(next)
				equal(t, "the first problem", unwrap(svc.Ask(ctx, "node_config:node-1"))(t).State, domain.AskWithdrawn)
				equal(t, "the upgrade", unwrap(svc.Ask(ctx, "upgrade_available:node-1"))(t).State, domain.AskOpen)
			case "retired":
				check(t, svc.RetireNode(ctx, owner, RetireNodeRequest{NodeID: "node-2", Reason: "sold"}))
				check(t, svc.Sweep(ctx))
				equal(t, "of the retired node", unwrap(svc.Ask(ctx, "node_config:node-2"))(t).State, domain.AskWithdrawn)
				equal(t, "of the other node", unwrap(svc.Ask(ctx, "node_config:node-1"))(t).State, domain.AskOpen)
			case "paused", "manual":
				selection := L3SwitchRequest{ExpectedEpoch: &bad.HostedL3.Epoch, Mode: domain.L3Paused}
				if mode == "manual" {
					selection.Mode = domain.L3Manual
					selection.Runtime = "alpha"
					selection.ProofHash = domain.SHA256Hex([]byte("manual"))
				}
				unwrap(svc.SwitchL3(ctx, owner, selection))(t)
				check(t, svc.Sweep(ctx))
				id := domain.ID("l3_attention:" + string(owner.ID))
				equal(t, "the old session", unwrap(svc.Ask(ctx, id))(t).State, domain.AskWithdrawn)
				view := unwrap(svc.AttentionView(ctx, owner, ""))(t)
				equal(t, "the old session is shown", slices.ContainsFunc(view.Owner, func(l domain.StatusLine) bool { return l.Ref == id }), false)
			}
		})
	}
}
