package kernel

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestHostedUsageWithoutSessionOrigin(t *testing.T) {
	f := newFixture(t)
	_, err := write(t.Context(), f.svc.(*service), l0, func(c command) ([]domain.HostedUsageReading, error) {
		return c.recordHostedUsage(domain.HostedL3Report{MemberID: owner.ID, Usage: []domain.HostedTokenUsage{
			{Session: "example", Tokens: new(int64(100))},
		}}, nil)
	})
	check(t, err)
	rows := unwrap(f.db.tx.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}}))(t)
	equal(t, "baseline rows", len(rows), 1)
	if got := rows[0].Detail.TokenIncrease.Tokens; got != nil {
		t.Fatalf("first reading with unknown origin booked %d tokens", *got)
	}
	equal(t, "baseline tokens", *rows[0].Detail.HostedTokenUsage.Tokens, int64(100))
	equal(t, "missing origin reason", rows[0].Detail.HostedTokenUsage.Unavailable, "session_origin_unavailable")
}

func TestHostedTokenUsageAcrossRestart(t *testing.T) {
	f := newFixture(t)
	at := domain.UTC(f.clock.at)
	report := func(member, session string, minutes int, tokens int64, final, startedWhileHosted bool) {
		t.Helper()
		model := "example-old"
		if final {
			model = "example-new"
		}
		_, err := write(t.Context(), f.svc.(*service), l0, func(c command) (struct{}, error) {
			c.at = at.Add(time.Duration(minutes) * time.Minute)
			_, err := c.recordHostedUsage(domain.HostedL3Report{
				MemberID: domain.ID(member), Usage: []domain.HostedTokenUsage{
					{Session: session, Model: model, Tokens: &tokens, Final: final, StartedWhileHosted: &startedWhileHosted,
						TokenParts: domain.TokenParts{Input: new(tokens), Output: new(int64(0)), CacheRead: new(int64(0))}},
				},
			}, nil)
			return struct{}{}, err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	report("alice", "example-a", 0, 100, false, false) // Adopted with history.
	report("alice", "example-a", 30, 130, false, false)
	report("alice", "example-a", 30, 140, true, false)
	report("alice", "example-a", 31, 140, true, false)
	report("alice", "example-a", 91, 120, false, false)
	report("alice", "example-a", 92, 160, false, false) // A restarted host has no prior reading.
	report("alice", "example-b", 93, 10, false, true)   // The replacement session started while hosted.
	report("bob", "example-a", 94, 5, false, true)
	rows := unwrap(f.db.tx.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}}))(t)
	equal(t, "recorded increases", len(rows), 5)
	equal(t, "adopted baseline", *rows[0].Detail.HostedTokenUsage.Tokens, int64(100))
	equal(t, "baseline token increase", rows[0].Detail.TokenIncrease.Tokens, nil)
	equal(t, "baseline input increase", rows[0].Detail.TokenIncrease.Input, nil)
	for i, want := range []int64{40, 20, 10, 5} {
		equal(t, "token increase", *rows[i+1].Detail.TokenIncrease.Tokens, want)
		equal(t, "input increase", *rows[i+1].Detail.TokenIncrease.Input, want)
	}
	equal(t, "model at the latest report", rows[1].Detail.TokenIncrease.Model, "example-new")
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
	equal(t, "hosted heartbeat unchanged", reflect.DeepEqual(f.db.tx.hostedL3Heartbeats[alice.ID], before), true)
	equal(t, "old host binding", f.db.tx.heartbeats[old.NodeID].HostSeenAt, oldHB.HostSeenAt)
	equal(t, "new host binding", f.db.tx.heartbeats[replacement.NodeID].HostSeenAt, newHB.HostSeenAt)
}

func TestSupervisorTokensOfAnItem(t *testing.T) {
	f, ctx := newFixture(t), t.Context()
	supervisor := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	routeTestSupervisor(t, f, supervisor, owner.ID)
	a, b := f.create(), f.create()
	step := func(d time.Duration) { f.clock.at = f.clock.at.Add(d) }
	var total int64
	var seen []domain.HostedUsageReading
	report := func(tokens int64) {
		t.Helper()
		step(time.Minute)
		total += tokens
		seen = unwrap(write(ctx, f.svc.(*service), l0, func(c command) ([]domain.HostedUsageReading, error) {
			return c.recordHostedUsage(domain.HostedL3Report{MemberID: owner.ID,
				Usage: []domain.HostedTokenUsage{{Session: "example", Tokens: new(total), StartedWhileHosted: new(false)}}}, seen)
		}))(t)
		step(time.Minute)
	}
	names := func(actor domain.Principal, items ...domain.Dossier) {
		t.Helper()
		for _, d := range items {
			_, err := write(ctx, f.svc.(*service), actor, func(c command) (struct{}, error) {
				return struct{}{}, c.tx.AppendEvent(c.ctx, c.event(domain.EventDossierSteered, domain.EntityDossier, d.ID, &d.ID))
			})
			check(t, err)
		}
	}
	spent := func(d domain.Dossier) domain.ItemTokens {
		t.Helper()
		return unwrap(f.svc.DossierView(ctx, d.ID))(t).Tokens
	}
	work := func(tokens *int64) {
		t.Helper()
		id, at := f.ids.NewID(), f.clock.at
		put(&f.db.tx.runs, id, domain.Run{ID: id, DossierID: &a.ID, Role: domain.RunWorker, IntentRev: 1, LeaseEpoch: 1, NodeID: "node",
			QueuedAt: at, LeasedAt: &at, EndedAt: &at, Outcome: new(domain.RunSucceeded), Tokens: tokens})
	}
	names(supervisor, a)
	report(1000) // the first reading of a session has no start
	names(owner, a)
	report(1) // named by a person only
	names(supervisor, a, a)
	report(300)
	names(supervisor, a, b)
	report(50) // two items: no ground for either
	equal(t, "tokens of the item", spent(a), domain.ItemTokens{Supervisor: 300})
	equal(t, "tokens of the other item", spent(b), domain.ItemTokens{})
	work(new(int64(1000)))
	names(supervisor, a)
	report(1)
	equal(t, "accounted use after the next reading", spent(a), domain.ItemTokens{Workers: 1000, Supervisor: 301})

	work(new(int64(1000)))
	work(nil)
	equal(t, "a round without a number", spent(a), domain.ItemTokens{Workers: 2000, WorkersMissing: 1, Supervisor: 301})
}

func TestSupervisorTokensAcrossAnUnmeasuredReading(t *testing.T) {
	f, ctx := newFixture(t), t.Context()
	supervisor := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	routeTestSupervisor(t, f, supervisor, owner.ID)
	d := f.create()
	var seen []domain.HostedUsageReading
	report := func(usage domain.HostedTokenUsage) {
		t.Helper()
		f.clock.at = f.clock.at.Add(2 * time.Hour)
		usage.Session = "example"
		seen = unwrap(write(ctx, f.svc.(*service), l0, func(c command) ([]domain.HostedUsageReading, error) {
			return c.recordHostedUsage(domain.HostedL3Report{MemberID: owner.ID, Usage: []domain.HostedTokenUsage{usage}}, seen)
		}))(t)
	}
	report(domain.HostedTokenUsage{Tokens: new(int64(100))})
	report(domain.HostedTokenUsage{Unavailable: "transcript_unavailable"})
	f.clock.at = f.clock.at.Add(time.Minute)
	_, err := write(ctx, f.svc.(*service), supervisor, func(c command) (struct{}, error) {
		return struct{}{}, c.tx.AppendEvent(c.ctx, c.event(domain.EventDossierSteered, domain.EntityDossier, d.ID, &d.ID))
	})
	check(t, err)
	report(domain.HostedTokenUsage{Tokens: new(int64(500))})
	equal(t, "no ground over a gap", unwrap(f.svc.DossierView(ctx, d.ID))(t).Tokens.Supervisor, int64(0))
}

func TestSupervisorTokensBetweenHeartbeats(t *testing.T) {
	f := &hostL3Fixture{newFixture(t)}
	supervisor := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	routeTestSupervisor(t, f.fixture, supervisor, owner.ID)
	a, b := f.create(), f.create()
	node := f.registerNode("node")
	lease := unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	proof := domain.SHA256Hex([]byte(node.ID)) // see requestHostL3
	ctx := WithL3Session(t.Context(), lease.Epoch, proof)
	reportUsage := func(usage domain.HostedTokenUsage) {
		t.Helper()
		usage.Session, usage.StartedWhileHosted = "example", new(true)
		check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{MemberID: owner.ID, Epoch: lease.Epoch, SessionID: "session",
			Usage: []domain.HostedTokenUsage{usage}}))
	}
	report := func(total int64) {
		t.Helper()
		f.clock.at = f.clock.at.Add(10 * time.Second)
		reportUsage(domain.HostedTokenUsage{Tokens: &total})
		f.clock.at = f.clock.at.Add(10 * time.Second)
	}
	spent := func(what string, d domain.Dossier, want int64) {
		t.Helper()
		equal(t, what, unwrap(f.svc.DossierView(ctx, d.ID))(t).Tokens.Supervisor, want)
	}
	retitle := func(d domain.Dossier) {
		t.Helper()
		unwrap(f.svc.RetitleDossier(ctx, supervisor, d.ID, "Another title"))(t)
	}

	reportUsage(domain.HostedTokenUsage{Unavailable: "transcript_unavailable"})
	report(100) // The first measured reading starts at zero even after a missing reading.
	report(500) // skipped as an event, yet it bounds the next interval
	retitle(a)
	report(510)
	spent("only what followed the reported usage", a, 10)

	check(t, f.svc.RecordItemRead(ctx, supervisor, a.ID))
	report(530)
	spent("after a read", a, 30)
	check(t, f.svc.RecordItemRead(ctx, supervisor, a.ID))
	retitle(b)
	report(600)
	spent("a read and a command on another item", a, 30)
	spent("the other item", b, 0)
	var recorded int64
	for _, row := range unwrap(f.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}}))(t) {
		if n := row.Detail.TokenIncrease.Tokens; n != nil {
			recorded += *n
		}
	}
	equal(t, "every token is recorded once", recorded, int64(600))

	reads := func() int {
		return len(unwrap(f.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSupervisorReadItem}}))(t))
	}
	equal(t, "reads", reads(), 2)
	check(t, f.svc.RecordItemRead(WithL3Session(t.Context(), lease.Epoch+1, proof), supervisor, a.ID))
	equal(t, "a replaced supervisor's read is no ground", reads(), 2)
	if err := f.svc.RecordItemRead(t.Context(), owner, a.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a person's read: %v", err)
	}

	check(t, f.svc.RecordItemRead(ctx, supervisor, a.ID))
	report(600)
	report(700)
	spent("a read before an unchanged reading", a, 30)

	// The host's session proof names the supervisor also when the command uses the person's credential.
	check(t, f.svc.RecordItemRead(ctx, owner, a.ID))
	report(705)
	spent("a read with the person's credential", a, 35)
	check(t, f.svc.RecordItemRead(ctx, owner, a.ID))
	unwrap(f.svc.RetitleDossier(ctx, owner, b.ID, "One more title"))(t)
	report(800)
	spent("a read, then a command on another item", a, 35)
	spent("the other item after both", b, 0)
}

func TestHostedCacheWritesAcrossUpgrade(t *testing.T) {
	parts := func(input int64, write *int64, read int64) domain.TokenParts {
		return domain.TokenParts{Input: &input, CacheWrite: write, CacheRead: &read, Output: new(int64(0))}
	}
	old := domain.HostedTokenUsage{Tokens: new(int64(100)), TokenParts: parts(80, nil, 20)}
	upgraded := domain.HostedTokenUsage{Tokens: new(int64(150)), TokenParts: parts(5, new(int64(105)), 40)}
	up := hostedIncrease(&old, &upgraded)
	equal(t, "tokens across the upgrade", *up.Tokens, int64(50))
	equal(t, "increase across the upgrade", reflect.DeepEqual(up.TokenParts, parts(30, nil, 20)), true)
	next := domain.HostedTokenUsage{Tokens: new(int64(200)), TokenParts: parts(6, new(int64(144)), 50)}
	up = hostedIncrease(&upgraded, &next)
	equal(t, "increase after the upgrade", reflect.DeepEqual(up.TokenParts, parts(1, new(int64(39)), 10)), true)
}

func TestSessionCacheWritesAcrossUpgrade(t *testing.T) {
	split := domain.TokenParts{Input: new(int64(5)), CacheWrite: new(int64(105)), CacheRead: new(int64(40))}
	var run domain.Run
	subtractSessionUsage(&run, RunReceipt{Tokens: new(int64(150)), TokenParts: split},
		&domain.SessionUsage{Tokens: new(int64(100)), TokenParts: domain.TokenParts{Input: new(int64(80)), CacheRead: new(int64(20))}})
	equal(t, "input with its writes", *run.Input, int64(30))
	equal(t, "unknown writes", run.CacheWrite == nil, true)
	subtractSessionUsage(&run, RunReceipt{Tokens: new(int64(200)), TokenParts: domain.TokenParts{
		Input: new(int64(6)), CacheWrite: new(int64(144)), CacheRead: new(int64(50))}},
		&domain.SessionUsage{Tokens: new(int64(150)), TokenParts: split})
	equal(t, "input", *run.Input, int64(1))
	equal(t, "writes", *run.CacheWrite, int64(39))
}
