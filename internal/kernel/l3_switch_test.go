package kernel_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// Drive the real kernel through its authenticated wire contract, including
// when the tests run against a server that predates member selection.
type plannerFixture struct {
	store.Database
	t           *testing.T
	path        string
	at          time.Time
	seq         int
	beforeWrite func()
	svc         kernel.Service
	handler     http.Handler
}

func (f *plannerFixture) Now() time.Time { return f.at }

func (f *plannerFixture) NewID() domain.ID {
	f.seq++
	return domain.ID(fmt.Sprintf("id-%04d", f.seq))
}

func require[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

var alice = domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}

func newPlannerFixture(t *testing.T) *plannerFixture {
	f := &plannerFixture{t: t, path: filepath.Join(t.TempDir(), "ledger.db"), at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.restart()
	t.Cleanup(func() { f.Close() })
	for raw, p := range map[string]domain.Principal{
		"alice": alice, "bob": {ID: "bob", Kind: domain.PrincipalHuman}, "planner": {ID: alice.ID, Kind: domain.PrincipalL3},
	} {
		issuer := domain.Principal{ID: p.ID, Kind: domain.PrincipalHuman}
		require(f.svc.IssueToken(t.Context(), issuer, kernel.IssueTokenRequest{Principal: p, Owner: p.ID, TokenHash: api.TokenHash(raw)}))(t)
	}
	return f
}

func (f *plannerFixture) restart() {
	if f.Database != nil {
		if err := f.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	f.Database = require(store.OpenSQLite(f.t.Context(), f.path))(f.t)
	cfg := kernel.Config{}
	db := kernel.BeforeWriteForTest(f.Database, func() {
		if before := f.beforeWrite; before != nil {
			f.beforeWrite = nil
			before()
		}
	})
	f.svc = kernel.New(db, f, f, cfg, steer.New(f), nil)
	f.handler = require(api.NewServer(api.Config{Service: f.svc}))(f.t).Handler(api.TransportHTTP)
}

type selection struct {
	Epoch         int64
	NodeID        domain.ID `json:"node_id"`
	ExpiresAt     time.Time `json:"expires_at"`
	Mode, Runtime string
	Code          string
	ID            domain.ID
}

func (f *plannerFixture) call(token, session, path string, body any, want string) selection {
	f.t.Helper()
	method := "POST"
	if body == nil {
		method = "GET"
	}
	req := httptest.NewRequest(method, "/api/v1/"+path, bytes.NewReader(require(json.Marshal(body))(f.t)))
	req.Header.Set("Authorization", "Bearer "+token)
	if session != "" {
		req.Header.Set("X-Teuet-L3-Session", session)
	}
	res := httptest.NewRecorder()
	f.handler.ServeHTTP(res, req)
	var result selection
	if json.Unmarshal(res.Body.Bytes(), &result) != nil || result.Code != want || (res.Code == 200) != (want == "") {
		f.t.Fatalf("%s: status %d code %q, want %q", path, res.Code, result.Code, want)
	}
	return result
}

func choice(epoch int64, mode, runtime, proof string) map[string]any {
	req := map[string]any{"expected_epoch": epoch, "mode": mode, "runtime": runtime}
	if proof != "" {
		req["proof_hash"] = api.TokenHash(proof)
	}
	return req
}

func (f *plannerFixture) pull(r kernel.HostPullForTest, want error) int64 {
	f.t.Helper()
	lease, err := f.svc.RequestHostL3(f.t.Context(), domain.Principal{ID: r.NodeID, Kind: domain.PrincipalNode}, r.Request(f.t))
	if !errors.Is(err, want) {
		f.t.Fatalf("pull at %d: %v, want %v", r.Epoch, err, want)
	}
	return lease.Epoch
}

func TestL3MemberSwitchFence(t *testing.T) {
	f := newPlannerFixture(t)
	ctx := t.Context()
	for _, id := range []domain.ID{"node-a", "node-b"} {
		require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: id, TokenHash: api.TokenHash(string(id))}))(t)
	}
	beat := func(id domain.ID, instance string) {
		req := kernel.HostingForTest(t, instance)
		req.NodeID = id
		require(f.svc.Heartbeat(ctx, domain.Principal{ID: id, Kind: domain.PrincipalNode}, req))(t)
	}
	selectMode := func(epoch int64, mode, runtime string) selection {
		t.Helper()
		l := f.call("alice", "", "l3/switch", choice(epoch, mode, runtime, ""), "")
		if l.Epoch != epoch+1 || l.Mode != mode {
			t.Fatal("wrong selection")
		}
		return l
	}
	first := strings.Repeat("a", 32)
	a := kernel.HostPullForTest{Acquire: true, NodeID: "node-a", MemberID: alice.ID, Runtime: "alpha", Instance: "first", ProofHash: api.TokenHash(first)}
	b := kernel.HostPullForTest{Acquire: true, NodeID: "node-b", MemberID: alice.ID, Runtime: "alpha", Instance: "second", ProofHash: api.TokenHash("second")}
	f.pull(a, kernel.ErrStaleEpoch)
	beat(a.NodeID, a.Instance)
	beat(b.NodeID, b.Instance)
	foreign := a
	foreign.MemberID = "bob"
	f.pull(foreign, kernel.ErrForbidden)
	initial := a
	a.Epoch, a.Acquire = f.pull(a, nil), false
	if a.Epoch != 1 || f.pull(a, nil) != 1 {
		t.Fatal("renewal changed epoch")
	}
	b.Epoch = a.Epoch
	f.pull(b, kernel.ErrHostL3LeaseHeld)
	impostor := a
	impostor.ProofHash = b.ProofHash
	f.pull(impostor, kernel.ErrStaleEpoch)
	old := "1." + first
	journal := kernel.L3JournalRequest{Content: "initial", ExpectedVersion: new(0)}
	f.call("alice", old, "l3/journal", journal, "")
	journal.Content, journal.ExpectedVersion = "stale", new(1)
	release := a.Request(t)
	release.Release = true
	require(f.svc.RequestHostL3(ctx, domain.Principal{ID: a.NodeID, Kind: domain.PrincipalNode}, release))(t)
	beat(a.NodeID, "replacement")
	f.pull(a, kernel.ErrStaleEpoch)
	f.call("alice", old, "l3/journal", journal, "stale_epoch")
	beat(a.NodeID, a.Instance)
	f.pull(a, kernel.ErrStaleEpoch)
	f.call("alice", old, "l3/journal", journal, "stale_epoch")
	selectMode(2, "hosted", "beta")
	f.pull(a, kernel.ErrHostL3LeaseHeld)
	next := initial
	next.Runtime, next.Epoch, next.ProofHash = "beta", 3, api.TokenHash("beta")
	if f.pull(next, nil) != 4 {
		t.Fatal("wrong beta epoch")
	}
	selectMode(4, "hosted", "alpha")
	f.pull(a, kernel.ErrStaleEpoch)
	f.pull(initial, kernel.ErrStaleEpoch)
	f.pull(b, kernel.ErrStaleEpoch)
	fresh := strings.Repeat("n", 32)
	next.Runtime, next.Epoch, next.ProofHash = "alpha", 5, api.TokenHash(fresh)
	next.Epoch, next.Acquire = f.pull(next, nil), false
	f.pull(next, nil)
	status := f.call("planner", "", "l3/status", nil, "")
	f.call("planner", fmt.Sprintf("%d.%s", status.Epoch, first), "l3/journal", journal, "stale_epoch")
	f.call("planner", fmt.Sprintf("%d.%s", status.Epoch, fresh), "l3/journal", journal, "")
	journal.ExpectedVersion = new(2)
	f.pull(a, kernel.ErrStaleEpoch)
	a.Epoch = next.Epoch
	f.pull(a, kernel.ErrStaleEpoch)
	f.call("alice", old, "l3/journal", journal, "stale_epoch")
	f.at = f.at.Add(dispatch.LeaseTTL)
	f.call("planner", fmt.Sprintf("%d.%s", status.Epoch, fresh), "l3/journal", journal, "stale_epoch")
	if f.pull(next, nil) != 6 {
		t.Fatal("a late renewal that nobody overtook must keep the session")
	}
	f.call("planner", fmt.Sprintf("%d.%s", status.Epoch, fresh), "l3/journal", journal, "")
	f.at = f.at.Add(dispatch.LeaseTTL)
	beat(a.NodeID, a.Instance)
	f.pull(initial, kernel.ErrStaleEpoch)
	overtaken := next
	next.Acquire, next.ProofHash = true, api.TokenHash("after expiry")
	if f.pull(next, nil) != 7 {
		t.Fatal("same-node acquisition reused epoch")
	}
	f.pull(overtaken, kernel.ErrStaleEpoch)

	proof := strings.Repeat("m", 32)
	results := make(chan int, 2)
	body := require(json.Marshal(choice(7, "manual", "alpha", proof)))(t)
	for range 2 {
		go func() {
			req := httptest.NewRequest("POST", "/api/v1/l3/switch", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer alice")
			res := httptest.NewRecorder()
			f.handler.ServeHTTP(res, req)
			results <- res.Code
		}()
	}
	x, y := <-results, <-results
	if min(x, y) != 200 || max(x, y) != 409 {
		t.Fatalf("concurrent switch: %d %d", x, y)
	}
	f.pull(next, kernel.ErrHostL3LeaseHeld)
	f.restart()
	f.at = f.at.Add(time.Minute)
	renewed := f.call("planner", "8."+proof, "l3/renew", struct{}{}, "")
	if renewed.NodeID != "" || renewed.Epoch != 8 || renewed.Mode != "manual" || renewed.ExpiresAt != f.at.Add(dispatch.LeaseTTL) {
		t.Fatal("invalid manual renewal")
	}
	f.at = renewed.ExpiresAt
	f.call("alice", "8."+proof, "l3/renew", struct{}{}, "stale_epoch")
	beat(b.NodeID, b.Instance)
	f.pull(b, kernel.ErrStaleEpoch) // The ended session blocks nobody, but this host saw an older epoch.
	paused := selectMode(8, "paused", "")
	f.restart()
	if paused.Runtime != "alpha" || f.call("alice", "", "l3/status", nil, "") != paused {
		t.Fatal("selection lost on restart")
	}
	f.pull(b, kernel.ErrHostL3LeaseHeld)
	if f.call("bob", "", "l3/status", nil, "").Epoch != 0 {
		t.Fatal("another member affected")
	}
	f.call("planner", "", "l3/switch", choice(9, "paused", "", ""), "forbidden")
}

// A supervisor that holds its person's credential is still a supervisor.
func TestSupervisorSessionCannotInviteAsItsPerson(t *testing.T) {
	f := newPlannerFixture(t)
	proof := strings.Repeat("p", 32)
	f.call("alice", "", "l3/switch", choice(0, "manual", "alpha", proof), "")
	invite := kernel.InviteRequest{MemberID: "carol", TokenHash: api.TokenHash("invite")}
	token := kernel.IssueTokenRequest{Principal: alice, Owner: "carol", TokenHash: api.TokenHash("invite"), Scope: domain.TokenScope{InviteOnly: true}}
	f.call("alice", "1."+proof, "invites", invite, "forbidden")
	f.call("alice", "1."+proof, "tokens", token, "forbidden")
	f.call("planner", "1."+proof, "tokens", token, "forbidden")
	f.call("alice", "", "invites", invite, "")
}

func TestStalePlannerCannotWrite(t *testing.T) {
	f := newPlannerFixture(t)
	ctx := t.Context()
	obj := require(f.svc.CreateObjective(ctx, alice, "Objective", 1))(t)
	other := require(f.svc.CreateObjective(ctx, alice, "Other", 2))(t)
	kr := require(f.svc.CreateKeyResult(ctx, alice, obj.ID, "Result"))(t)
	draft := domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Deliver"}}
	create := func() domain.Dossier { return require(f.svc.CreateDossier(ctx, alice, draft))(t) }
	d := create()
	delivered := kernel.DeliverForTest(t, f.Database, f.svc, create(), f.Now())
	ask := require(f.svc.OpenAsk(ctx, alice, kernel.AskRequest{Kind: domain.AskFieldAcceptance, Addressee: alice.ID, DossierIDs: []domain.ID{create().ID}, Question: "Ready?", Options: []string{"yes", "no"}}))(t)
	first, second := strings.Repeat("a", 32), strings.Repeat("b", 32)
	old, active := "1."+first, "2."+second
	takeover := func(epoch int64, proof string) {
		f.call("alice", "", "l3/switch", choice(epoch, "manual", "alpha", proof), "")
	}
	takeover(0, first)
	replay := kernel.VerdictRequest{DossierID: delivered.ID, ArtifactSHA256: delivered.Delivery.ArtifactSHA256, IntentRev: delivered.Intent.Rev,
		Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, IdempotencyKey: "approved"}
	f.call("alice", old, "verdicts", replay, "forbidden")
	recorded := f.call("alice", "", "verdicts", replay, "")
	// Advance authority after authentication, before the mutation gets its writer lock.
	f.beforeWrite = func() { takeover(1, second) }
	f.call("planner", old, "dossiers", draft, "stale_epoch")
	journal := kernel.L3JournalRequest{Content: "keep", ExpectedVersion: new(0)}
	f.call("planner", active, "l3/journal", journal, "")
	before := len(require(f.svc.Audit(ctx, store.AuditFilter{}))(t))
	if recorded.ID == "" || f.call("alice", "", "verdicts", replay, "").ID != recorded.ID {
		t.Fatal("person's replay lost verdict")
	}
	f.call("alice", active, "verdicts", replay, "forbidden")
	f.call("alice", old, "verdicts", replay, "stale_epoch")
	f.call("planner", active, "l3/journal", journal, "conflict")
	journal.Content, journal.ExpectedVersion = "replace", new(1)
	status := f.call("alice", "", "l3/status", nil, "")
	for _, req := range []map[string]any{choice(status.Epoch, "paused", "", ""), choice(status.Epoch, "hosted", "beta", "")} {
		f.call("alice", active, "l3/switch", req, "forbidden")
		for _, proof := range []string{old, "2." + first} {
			f.call("alice", proof, "l3/switch", req, "stale_epoch")
		}
	}
	if f.call("alice", "", "l3/status", nil, "") != status {
		t.Fatal("selection changed")
	}
	reject := func(actor, session string) {
		t.Helper()
		post := func(path string, body any) { t.Helper(); f.call(actor, session, path, body, "stale_epoch") }
		v := replay
		v.IdempotencyKey = "another"
		if actor != "alice" {
			v.Provenance = domain.VerdictL3Delegated
		}
		// A person changes goals without a proof, but a stale one is still refused.
		if actor == "alice" && session != "" {
			post("objectives", map[string]any{"title": "new", "priority": 1})
			post("key-results", map[string]any{"objective_id": obj.ID, "title": "new"})
			post("objectives/"+string(obj.ID)+"/priority", map[string]int{"priority": 3})
		}
		if actor != "alice" || session != "" {
			post("objectives/"+string(obj.ID)+"/edit", map[string]string{"title": "change"})
			post("objectives/"+string(obj.ID)+"/closed", map[string]bool{"closed": true})
			post("key-results/"+string(kr.ID)+"/edit", map[string]string{"title": "change"})
			post("key-results/"+string(kr.ID)+"/closed", map[string]bool{"closed": true})
			post("key-results/"+string(kr.ID)+"/move", map[string]any{"objective_id": other.ID})
		}
		post("dossiers", draft)
		post("dossiers/"+string(d.ID)+"/steer", steer.Request{DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel})
		if actor != "alice" || session != "" {
			post("verdicts", v)
		}
		post("dossiers/"+string(d.ID)+"/dependencies", map[string]any{"base_rev": d.Rev, "dependencies": []domain.ID{delivered.ID}})
		post("l3/journal", journal)
	}
	for _, actor := range []string{"planner", "alice"} {
		for _, session := range []string{"", old, "2." + first, "1." + second} {
			reject(actor, session)
		}
	}
	f.call("bob", active, "dossiers", draft, "stale_epoch")
	f.at = f.at.Add(dispatch.LeaseTTL)
	reject("alice", active)
	if len(require(f.svc.Audit(ctx, store.AuditFilter{}))(t)) != before || len(require(f.svc.Outbox(ctx, 0, 100))(t)) != before {
		t.Fatal("rejected writes changed audit or outbox")
	}
	if err := f.View(ctx, func(r store.Reader) error {
		if len(require(r.Dossiers(ctx))(t)) != 3 || require(r.Dossier(ctx, d.ID))(t).Rev != d.Rev ||
			require(r.KeyResult(ctx, kr.ID))(t).Title != kr.Title || require(r.LatestL3Journal(ctx, alice.ID))(t).Version != 1 {
			t.Fatal("stale write changed planning state")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	require(f.svc.AnswerAsk(ctx, alice, kernel.AskAnswer{AskID: ask.ID, Option: "yes"}))(t)
	draft.Owner = "bob"
	f.call("bob", "", "dossiers", draft, "")
}

// Goals belong to the person, so alice edits them without a session proof whatever the selected
// writer. Dispatch stays with that writer, and her edits leave its lease alone.
func TestPersonChangesGoalsBesideHostedSupervisor(t *testing.T) {
	for _, mode := range []string{"hosted", "manual", "paused"} {
		t.Run(mode, func(t *testing.T) {
			f := newPlannerFixture(t)
			ctx := t.Context()
			ok := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			proof := strings.Repeat("p", 32)
			session := "1." + proof
			switch mode {
			case "manual":
				f.call("alice", "", "l3/switch", choice(0, mode, "alpha", proof), "")
			case "paused":
				f.call("alice", "", "l3/switch", choice(0, mode, "", ""), "")
			case "hosted":
				node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
				require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: api.TokenHash("node")}))(t)
				host := kernel.HostingForTest(t, "host")
				host.NodeID = node.ID
				require(f.svc.Heartbeat(ctx, node, host))(t)
				f.pull(kernel.HostPullForTest{Acquire: true, NodeID: node.ID, MemberID: alice.ID, Runtime: "alpha", Instance: "host", ProofHash: api.TokenHash(proof)}, nil)
			}
			before := f.call("alice", "", "l3/status", nil, "")
			if before.Mode != mode || before.Epoch != 1 {
				t.Fatalf("selection = %+v, want %s at epoch 1", before, mode)
			}

			o := require(f.svc.CreateObjective(ctx, alice, "Ship", 1))(t)
			other := require(f.svc.CreateObjective(ctx, alice, "Learn", 2))(t)
			kr := require(f.svc.CreateKeyResult(ctx, alice, o.ID, "Result"))(t)
			ok(f.svc.EditObjective(ctx, alice, o.ID, "Ship it"))
			ok(f.svc.SetObjectivePriority(ctx, alice, o.ID, 3))
			ok(f.svc.RenumberObjectives(ctx, alice))
			ok(f.svc.EditKeyResult(ctx, alice, kr.ID, "Better result"))
			ok(f.svc.MoveKeyResult(ctx, alice, kr.ID, other.ID))
			for _, closed := range []bool{true, false} {
				ok(f.svc.SetObjectiveClosed(ctx, alice, o.ID, closed))
				ok(f.svc.SetKeyResultClosed(ctx, alice, kr.ID, closed, ""))
			}
			require(f.svc.OKRPrune(ctx, alice, true))(t)
			ok(f.View(ctx, func(r store.Reader) error {
				gotO, gotKR := require(r.Objective(ctx, o.ID))(t), require(r.KeyResult(ctx, kr.ID))(t)
				if gotO.Title != "Ship it" || gotO.Priority != 3 || gotO.Closed ||
					gotKR.Title != "Better result" || gotKR.ObjectiveID != other.ID || gotKR.Closed {
					t.Fatalf("goals after edits: %+v %+v", gotO, gotKR)
				}
				return nil
			}))

			draft := domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Deliver"}}
			f.call("alice", "", "dossiers", draft, "stale_epoch")
			f.call("planner", "", "key-results/"+string(kr.ID)+"/edit", map[string]string{"title": "planner"}, "stale_epoch")
			if f.call("alice", "", "l3/status", nil, "") != before {
				t.Fatal("a goal edit changed the lease")
			}
			if mode != "paused" {
				f.call("planner", session, "dossiers", draft, "")
			}
			// The replaced supervisor still sends its old session with alice's credential.
			f.call("alice", "", "l3/switch", choice(1, "manual", "beta", strings.Repeat("q", 32)), "")
			f.call("alice", session, "key-results/"+string(kr.ID)+"/edit", map[string]string{"title": "late"}, "stale_epoch")
		})
	}
}

func TestHostRegistrationRacesSelection(t *testing.T) {
	f := newPlannerFixture(t)
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	require(f.svc.RegisterNode(t.Context(), alice, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: api.TokenHash("node")}))(t)
	register := func(instance, runtime string) int64 {
		t.Helper()
		req := kernel.HostingForTest(t, instance)
		req.NodeID = node.ID
		body := require(json.Marshal(map[string]string{"HostRuntime": runtime}))(t)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		return kernel.RegistrationEpochForTest(t, require(f.svc.Heartbeat(t.Context(), node, req))(t))
	}
	host := kernel.HostPullForTest{Acquire: true, NodeID: node.ID, MemberID: alice.ID, Runtime: "beta", Instance: "selected", ProofHash: api.TokenHash("selected")}
	// The owner selects and starts beta while alpha is waiting for the writer.
	f.beforeWrite = func() {
		f.call("alice", "", "l3/switch", choice(0, "hosted", host.Runtime, ""), "")
		host.Epoch = register(host.Instance, host.Runtime)
		host.Epoch, host.Acquire = f.pull(host, nil), false
	}
	if register("late", "alpha") != 0 || f.beforeWrite != nil {
		t.Fatal("late registration ignored the new selection")
	}
	if register("empty", "") != 0 || f.pull(host, nil) != host.Epoch {
		t.Fatal("late registration interrupted the selected host")
	}
	_, err := f.svc.Heartbeat(t.Context(), node, kernel.HeartbeatRequest{
		NodeID: node.ID, Instance: "replacement", Hosting: true, HostRuntime: &host.Runtime,
	})
	if err != kernel.ErrHostL3LeaseHeld {
		t.Fatalf("registration against the live selection: %v", err)
	}
	f.pull(host, nil)
}

func TestDesktopHeartbeatAfterQualification(t *testing.T) {
	f := newPlannerFixture(t)
	ctx := t.Context()
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: api.TokenHash("node")}))(t)
	require(f.svc.Heartbeat(ctx, node, kernel.HeartbeatRequest{NodeID: node.ID, Instance: "qualification"}))(t)
	f.at = f.at.Add(dispatch.LeaseTTL + time.Second)
	require(f.svc.Heartbeat(ctx, node, kernel.HeartbeatRequest{NodeID: node.ID}))(t)
	if err := f.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.View(ctx, func(r store.Reader) error {
		hb := require(r.NodeHeartbeat(ctx, node.ID))(t)
		if !hb.LastSeenAt.Equal(f.at) || require(r.Node(ctx, node.ID))(t).LostAt != nil {
			t.Fatal("ordinary heartbeat without an instance failed to keep the node live")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHostedWorkerHeartbeats(t *testing.T) {
	f := newPlannerFixture(t)
	ctx := t.Context()
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: api.TokenHash("node")}))(t)
	beat := func(req kernel.HeartbeatRequest) kernel.HeartbeatResult {
		t.Helper()
		req.NodeID = node.ID
		return require(f.svc.Heartbeat(ctx, node, req))(t)
	}
	worker := kernel.HeartbeatRequest{Instance: "worker", Build: "worker-build"}
	host := kernel.HostingForTest(t, "host")
	proof := strings.Repeat("h", 32)
	selected := f.call("alice", "", "l3/switch", choice(0, "hosted", "alpha", ""), "")
	reg := kernel.RegistrationEpochForTest(t, beat(host))
	if reg != selected.Epoch {
		t.Fatal("registration did not observe selection")
	}
	beat(worker)
	pull := kernel.HostPullForTest{Acquire: true, NodeID: node.ID, MemberID: alice.ID, Runtime: "alpha", Instance: host.Instance, Epoch: reg, ProofHash: api.TokenHash(proof)}
	pull.Epoch, pull.Acquire = f.pull(pull, nil), false
	host.HostedL3 = &domain.HostedL3Report{MemberID: alice.ID, Epoch: pull.Epoch, SessionID: "current"}
	session := fmt.Sprintf("%d.%s", pull.Epoch, proof)
	plan := func(want string) {
		t.Helper()
		f.call("alice", session, "objectives", map[string]any{"title": "Plan", "priority": 1}, want)
	}
	for range 12 {
		f.at = f.at.Add(30 * time.Second)
		if f.pull(pull, nil) != pull.Epoch {
			t.Fatal("renewal changed epoch")
		}
		beat(host)
		beat(worker)
		plan("")
	}
	wrong := pull
	wrong.Instance = worker.Instance
	f.pull(wrong, kernel.ErrStaleEpoch)
	beat(kernel.HeartbeatRequest{Instance: "old", HostedL3: host.HostedL3})
	beat(worker)
	plan("")
	if err := f.View(ctx, func(r store.Reader) error {
		hb := require(r.NodeHeartbeat(ctx, node.ID))(t)
		report := require(r.HostedL3Heartbeat(ctx, alice.ID))(t)
		if hb.Instance != worker.Instance || hb.SupersededInstance != "" || hb.Build != worker.Build || report.LastSeenAt != f.at || len(require(r.Alerts(ctx, nil))(t)) != 0 {
			t.Fatal("shared service lost a heartbeat or raised a duplicate alert")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Genuine worker alternation still raises a P0 across hosted reports once past the grace window.
	second := kernel.HeartbeatRequest{Instance: "second-worker"}
	beat(host)
	beat(second)
	for range 6 {
		f.at = f.at.Add(time.Minute)
		f.pull(pull, nil)
		beat(host)
		beat(worker)
		beat(host)
		beat(second)
	}
	beat(host)
	beat(worker)
	if err := f.View(ctx, func(r store.Reader) error {
		alerts := require(r.Alerts(ctx, nil))(t)
		if len(alerts) != 1 || alerts[0].Kind != domain.AlertNodeDuplicate || alerts[0].Tier != domain.InboxP0 {
			t.Fatal("hosted reports masked alternating workers")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The grant can outlive the last hosted heartbeat. Worker activity cannot extend it.
	f.at = f.at.Add(time.Minute)
	beat(worker)
	f.pull(pull, nil)
	f.at = f.at.Add(time.Minute)
	beat(worker)
	plan("stale_epoch")
	// The host comes back later than the lease lasted, and nobody took over.
	f.pull(pull, nil)
	plan("")
	beat(host)
	f.at = f.at.Add(2 * time.Minute)
	host.HostedL3 = nil
	host.Instance = "replacement"
	reg = kernel.RegistrationEpochForTest(t, beat(host))
	old := pull
	pull.Instance, pull.Epoch, pull.Acquire = host.Instance, reg, true
	proof = strings.Repeat("r", 32)
	pull.ProofHash = api.TokenHash(proof)
	pull.Epoch, pull.Acquire = f.pull(pull, nil), false
	f.pull(old, kernel.ErrStaleEpoch)
	plan("stale_epoch")
	session = fmt.Sprintf("%d.%s", pull.Epoch, proof)
	plan("")
	host.Draining = true
	beat(host)
	f.pull(pull, nil) // A draining worker heartbeat cannot release a supervisor grant.
	release := pull.Request(t)
	release.Release = true
	require(f.svc.RequestHostL3(ctx, node, release))(t)
	beat(worker)
	f.pull(pull, kernel.ErrStaleEpoch)
	plan("stale_epoch")
	host.Draining = false
	reg = kernel.RegistrationEpochForTest(t, beat(host))
	f.pull(pull, kernel.ErrStaleEpoch)
	plan("stale_epoch")
	pull.Epoch, pull.Acquire, pull.ProofHash = reg, true, api.TokenHash("fresh")
	if f.pull(pull, nil) != reg+1 {
		t.Fatal("fresh grant after drain did not advance the epoch")
	}
}

func TestHostedReportFence(t *testing.T) {
	for _, scenario := range []string{"current", "pause", "switch", "expiry", "open", "close", "instance"} {
		t.Run(scenario, func(t *testing.T) {
			f := newPlannerFixture(t)
			ctx := t.Context()
			node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
			require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: api.TokenHash("node")}))(t)
			host := kernel.HostPullForTest{Acquire: true, NodeID: node.ID, MemberID: alice.ID, Runtime: "alpha", Instance: "first", ProofHash: api.TokenHash("first")}
			beat := func(instance, build string, report *domain.HostedL3Report) {
				t.Helper()
				req := kernel.HostingForTest(t, instance)
				req.NodeID, req.Build, req.HostedL3 = node.ID, build, report
				if scenario == "current" {
					req.Runtimes = []string{"alpha"} // Combined worker and host.
				}
				require(f.svc.Heartbeat(ctx, node, req))(t)
			}
			beat(host.Instance, "", nil)
			host.Epoch, host.Acquire = f.pull(host, nil), false
			report := domain.HostedL3Report{MemberID: alice.ID, Epoch: host.Epoch, SessionID: "original"}
			if scenario == "open" || scenario == "close" {
				report.AttentionKind = domain.L3AttentionAwaitingInput
				beat(host.Instance, "", &report)
				for range 5 {
					f.at = f.at.Add(time.Minute)
					beat(host.Instance, "", nil)
					f.pull(host, nil)
				}
				if scenario == "close" {
					beat(host.Instance, "", &report)
					report.AttentionKind = ""
				}
			} else {
				report.RestartAttempted = true
				for range 2 {
					beat(host.Instance, "", &report)
				}
			}
			// Interleave just before the report obtains its writer transaction.
			var prior domain.HostedL3Heartbeat
			var cursor int64
			f.beforeWrite = func() {
				switch scenario {
				case "expiry":
					f.at = f.at.Add(dispatch.LeaseTTL)
				case "instance":
					release := host.Request(t)
					release.Release = true
					require(f.svc.RequestHostL3(ctx, node, release))(t)
					beat("replacement", "", nil)
				case "switch":
					f.call("alice", "", "l3/switch", choice(host.Epoch, "hosted", "alpha", ""), "")
					host.Acquire, host.Epoch, host.ProofHash = true, host.Epoch+1, api.TokenHash("next")
					host.Epoch, host.Acquire = f.pull(host, nil), false
					beat(host.Instance, "", &domain.HostedL3Report{MemberID: alice.ID, Epoch: host.Epoch, SessionID: "next"})
				case "pause", "open", "close":
					f.call("alice", "", "l3/switch", choice(host.Epoch, "paused", "", ""), "")
				}
				if err := f.View(ctx, func(r store.Reader) error {
					prior = require(r.HostedL3Heartbeat(ctx, alice.ID))(t)
					cursor = require(r.LatestCursor(ctx))(t)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			report.SessionID = "late"
			beat(host.Instance, "new-build", &report)
			if f.beforeWrite != nil {
				t.Fatal("report never entered the writer transaction")
			}
			if err := f.View(ctx, func(r store.Reader) error {
				hb := require(r.HostedL3Heartbeat(ctx, alice.ID))(t)
				alerts := require(r.Alerts(ctx, nil))(t)
				if scenario == "current" {
					if hb.SessionID != "late" || hb.RestartCount != 3 || len(alerts) != 1 || alerts[0].Kind != domain.AlertHostedL3Failed {
						t.Fatal("valid third failure did not update liveness and raise P0")
					}
				} else if !reflect.DeepEqual(hb, prior) || len(alerts) != 0 || require(r.LatestCursor(ctx))(t) != cursor {
					t.Fatal("stale report changed liveness or emitted an event")
				}
				if scenario == "switch" && (hb.SessionID != "next" || hb.Epoch != host.Epoch || hb.RestartCount != 0) {
					t.Fatal("replacement session inherited stale facts")
				}
				if nodeHB := require(r.NodeHeartbeat(ctx, node.ID))(t); nodeHB.Build != "new-build" || scenario == "current" && nodeHB.Instance != host.Instance {
					t.Fatal("ordinary heartbeat dropped")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLiveHostedLeaseSurvivesSecondRegistration(t *testing.T) {
	f := newPlannerFixture(t)
	ctx := t.Context()
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: api.TokenHash("node")}))(t)
	beat := kernel.HeartbeatRequest{NodeID: node.ID, Instance: "first", Hosting: true, HostRuntime: new("alpha")}
	require(f.svc.Heartbeat(ctx, node, beat))(t)
	pull := kernel.HostPullForTest{NodeID: node.ID, MemberID: alice.ID, Runtime: "alpha", Instance: beat.Instance, Acquire: true, ProofHash: api.TokenHash("first")}
	pull.Epoch, pull.Acquire = f.pull(pull, nil), false

	f.at = f.at.Add(time.Minute)
	if again := require(f.svc.Heartbeat(ctx, node, beat))(t); again.L3Epoch != pull.Epoch {
		t.Fatalf("repeat registration changed the grant epoch to %d", again.L3Epoch)
	}
	if err := f.View(ctx, func(r store.Reader) error {
		hb, err := r.NodeHeartbeat(ctx, node.ID)
		if err == nil && !hb.HostSeenAt.Equal(f.at) {
			t.Fatalf("repeat registration did not refresh the host heartbeat: %v", hb.HostSeenAt)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	second := beat
	second.Instance = "second"
	reply, registrationErr := f.svc.Heartbeat(ctx, node, second)
	if registrationErr == nil {
		replacement := pull
		replacement.Instance, replacement.Acquire, replacement.Epoch, replacement.ProofHash = second.Instance, true, reply.L3Epoch, api.TokenHash("second")
		grant, acquireErr := f.svc.RequestHostL3(ctx, node, replacement.Request(t))
		_, renewErr := f.svc.RequestHostL3(ctx, node, pull.Request(t))
		t.Fatalf("second registration returned epoch %d; second acquire returned epoch %d (%v); first renewal returned %v", reply.L3Epoch, grant.Epoch, acquireErr, renewErr)
	}
	if registrationErr != kernel.ErrHostL3LeaseHeld {
		t.Fatal(registrationErr)
	}
	f.pull(pull, nil)

	release := pull.Request(t)
	release.Release = true
	require(f.svc.RequestHostL3(ctx, node, release))(t)
	reply = require(f.svc.Heartbeat(ctx, node, second))(t)
	pull.Instance, pull.Acquire, pull.Epoch, pull.ProofHash = second.Instance, true, reply.L3Epoch, api.TokenHash("second")
	if got := f.pull(pull, nil); got != reply.L3Epoch+1 {
		t.Fatalf("takeover after orderly drain returned epoch %d", got)
	}
	pull.Epoch, pull.Acquire = reply.L3Epoch+1, false
	paused := f.call("alice", "", "l3/switch", choice(pull.Epoch, "paused", "", ""), "")
	f.pull(pull, kernel.ErrHostL3LeaseHeld)
	second.Instance = "after-pause"
	reply = require(f.svc.Heartbeat(ctx, node, second))(t)
	pull.Instance, pull.Epoch, pull.Acquire = second.Instance, reply.L3Epoch, true
	pull.ProofHash = api.TokenHash("after-pause")
	f.pull(pull, kernel.ErrHostL3LeaseHeld)
	if got := f.call("alice", "", "l3/status", nil, ""); got != paused {
		t.Fatal("a restarted host changed the paused selection")
	}
}

func TestHostedLeaseConcurrentAcquireAndReleaseFence(t *testing.T) {
	f := newPlannerFixture(t)
	ctx := t.Context()
	pulls := [2]kernel.HostL3Request{}
	for i, id := range []domain.ID{"node-a", "node-b"} {
		require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: id, TokenHash: api.TokenHash(string(id))}))(t)
		node := domain.Principal{ID: id, Kind: domain.PrincipalNode}
		instance := string(id)
		reg := require(f.svc.Heartbeat(ctx, node, kernel.HeartbeatRequest{
			NodeID: id, Instance: instance, Hosting: true, HostRuntime: new("alpha"),
		}))(t)
		pulls[i] = kernel.HostL3Request{NodeID: id, MemberID: alice.ID, Runtime: "alpha",
			Instance: instance, Acquire: true, Epoch: reg.L3Epoch, ProofHash: api.TokenHash(instance)}
	}
	pull := func(req kernel.HostL3Request) (domain.HostedL3Lease, error) {
		return f.svc.RequestHostL3(ctx, domain.Principal{ID: req.NodeID, Kind: domain.PrincipalNode}, req)
	}
	type result struct {
		i   int
		err error
	}
	start := make(chan struct{})
	results := make(chan result, len(pulls))
	for i, req := range pulls {
		go func() {
			<-start
			_, err := pull(req)
			results <- result{i, err}
		}()
	}
	close(start)
	winner := -1
	for range pulls {
		res := <-results
		switch res.err {
		case nil:
			if winner != -1 {
				t.Fatal("two hosts acquired the lease")
			}
			winner = res.i
		case kernel.ErrStaleEpoch, kernel.ErrHostL3LeaseHeld:
		default:
			t.Fatalf("acquisition error: %v", res.err)
		}
	}
	if winner == -1 {
		t.Fatal("no host acquired the lease")
	}

	prior := require(f.svc.L3Status(ctx, alice))(t)
	grant := pulls[winner]
	grant.Acquire, grant.Release, grant.Epoch = false, true, prior.Epoch
	rejected := []kernel.HostL3Request{grant, grant, grant, grant}
	rejected[0].NodeID = pulls[1-winner].NodeID
	rejected[1].Instance = "other"
	rejected[2].Epoch--
	rejected[3].ProofHash = api.TokenHash("other")
	cursor := func() (at int64) {
		if err := f.View(ctx, func(r store.Reader) error {
			at = require(r.LatestCursor(ctx))(t)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := cursor()
	for _, req := range rejected {
		if _, err := pull(req); err != kernel.ErrStaleEpoch {
			t.Fatalf("release by stale holder: %v", err)
		}
	}
	if got := require(f.svc.L3Status(ctx, alice))(t); got != prior || cursor() != before {
		t.Fatal("a rejected release changed the lease or ledger")
	}
	released := require(pull(grant))(t)
	if released.Epoch != prior.Epoch+1 || released.NodeID != "" || released.Mode != prior.Mode || released.Runtime != prior.Runtime || released.ExpiresAt != f.at {
		t.Fatalf("released selection: %+v", released)
	}
	if _, err := pull(grant); err != kernel.ErrStaleEpoch {
		t.Fatalf("replayed release: %v", err)
	}
	if err := f.View(ctx, func(r store.Reader) error {
		outbox := require(r.Outbox(ctx, before, 10))(t)
		if len(outbox) != 1 || outbox[0].Event.Kind != domain.EventHostL3Leased || outbox[0].Event.Actor.ID != grant.NodeID {
			t.Fatalf("release outbox: %+v", outbox)
		}
		audit := require(r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostL3Leased}}))(t)
		if !slices.ContainsFunc(audit, func(row domain.AuditRow) bool { return row.EventID == outbox[0].Event.EventID }) {
			t.Fatal("release was not audited")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A host waits for a manual session or a pause, says what it waits for, and claims with one
// acquisition once nothing blocks it.
func TestWaitingHostTakesOverAfterManualSession(t *testing.T) {
	f := newPlannerFixture(t)
	ctx := t.Context()
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	require(f.svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: api.TokenHash("node")}))(t)
	try := func(instance string) (domain.HostedL3Lease, error) {
		t.Helper()
		reg := require(f.svc.Heartbeat(ctx, node, kernel.HeartbeatRequest{NodeID: node.ID, Instance: instance, Hosting: true, HostRuntime: new("alpha")}))(t)
		return f.svc.RequestHostL3(ctx, node, kernel.HostL3Request{NodeID: node.ID, MemberID: alice.ID, Runtime: "alpha",
			Instance: instance, Acquire: true, Epoch: reg.L3Epoch, ProofHash: api.TokenHash(instance)})
	}
	problem := func() string { return require(f.svc.L3Status(ctx, alice))(t).Problem }
	blocked := func(instance, cause, command string) {
		t.Helper()
		_, err := try(instance)
		if !errors.Is(err, kernel.ErrHostL3LeaseHeld) {
			t.Fatalf("blocked host: %v", err)
		}
		for _, words := range []string{err.Error(), problem()} {
			if !strings.Contains(words, cause) || !strings.Contains(words, "`"+command+"`") {
				t.Fatalf("%q does not name %q and %q", words, cause, command)
			}
		}
	}
	notices := func(open, all int) {
		t.Helper()
		if err := f.svc.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if err := f.View(ctx, func(r store.Reader) error {
			gotOpen, gotAll := 0, 0
			for _, a := range require(r.Alerts(ctx, nil))(t) {
				if a.RootCauseKey == "host_away:"+string(alice.ID) {
					gotAll++
					if a.State == domain.AlertOpen {
						gotOpen++
					}
				}
			}
			if gotOpen != open || gotAll != all {
				t.Fatalf("notices: %d open of %d, want %d of %d", gotOpen, gotAll, open, all)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	proof := func(epoch int64) string { return strings.Repeat("m", 32) + strconv.FormatInt(epoch, 10) }
	manual := func(epoch int64) {
		t.Helper()
		f.call("alice", "", "l3/switch", choice(epoch, "manual", "beta", proof(epoch+1)), "")
	}

	// A person who plans by hand without a host hears nothing about one.
	manual(0)
	if problem() != "" {
		t.Fatalf("problem without a host: %q", problem())
	}
	notices(0, 0)
	f.at = f.at.Add(dispatch.LeaseTTL)
	if lease := require(try("first"))(t); lease.Epoch != 2 {
		t.Fatalf("grant at epoch %d, want 2", lease.Epoch)
	}
	notices(0, 0)

	// The selection moves on many times while the host is stopped.
	for epoch := int64(2); epoch < 40; epoch++ {
		manual(epoch)
	}
	command := "teuet l3 switch --mode hosted --expected-epoch 40"
	blocked("second", "a manual session plans until "+f.at.Add(dispatch.LeaseTTL).Format(time.RFC3339), command)
	notices(1, 1)
	f.restart()
	f.at = f.at.Add(dispatch.LeaseTTL - time.Second)
	f.call("planner", "40."+proof(40), "l3/renew", struct{}{}, "")
	f.at = f.at.Add(dispatch.LeaseTTL - time.Second)
	blocked("second", "a manual session plans until "+f.at.Add(time.Second).Format(time.RFC3339), command)
	notices(1, 1)
	f.at = f.at.Add(time.Second)
	notices(1, 1) // not back yet
	if problem() != "" {
		t.Fatalf("problem after the session ended: %q", problem())
	}
	lease := require(try("second"))(t)
	if lease.Epoch != 41 || lease.Mode != domain.L3Hosted || lease.Runtime != "alpha" {
		t.Fatalf("grant after the manual session: %+v", lease)
	}
	notices(0, 1)
	f.call("planner", "40."+proof(40), "l3/renew", struct{}{}, "stale_epoch")
	f.call("planner", "40."+proof(40), "l3/journal", kernel.L3JournalRequest{Content: "late", ExpectedVersion: new(0)}, "stale_epoch")
	if err := f.View(ctx, func(r store.Reader) error {
		rows := require(r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostL3Leased}}))(t)
		if !slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
			return row.Actor.ID == node.ID && len(row.Detail.Changes) == 1 && bytes.Contains(row.Detail.Changes[0].After, []byte(`"epoch":41`))
		}) {
			t.Fatal("the takeover was not audited")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A pause does not end by itself, and the printed command ends it.
	since := f.at
	f.call("alice", "", "l3/switch", choice(41, "paused", "", ""), "")
	f.at = f.at.Add(24 * time.Hour)
	blocked("third", "planning is paused since "+since.Format(time.RFC3339), "teuet l3 switch --mode hosted --expected-epoch 42")
	notices(1, 2)
	f.call("alice", "", "l3/switch", choice(42, "hosted", "", ""), "")
	if lease := require(try("third"))(t); lease.Epoch != 44 || lease.Runtime != "alpha" {
		t.Fatalf("grant after the pause: %+v", lease)
	}
	notices(0, 2)

	// A mismatched host can explain the block without taking the binding.
	f.call("alice", "", "l3/switch", choice(44, "hosted", "beta", ""), "")
	blocked("fourth", "the selected runtime is beta and this host runs alpha", "teuet l3 switch --mode hosted --runtime 'alpha' --expected-epoch 45")
	notices(1, 3)
	notices(1, 3)
	f.call("alice", "", "l3/switch", choice(45, "hosted", "alpha", ""), "")
	require(try("fourth"))(t)
	notices(0, 3)
}
