package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestL3SessionHTTP(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := t.Context()
	const token, bob = "planner-fixture", "bob-fixture"
	for raw, req := range map[string]kernel.IssueTokenRequest{
		token: {Owner: f.owner.ID, Principal: domain.Principal{Kind: domain.PrincipalL3, ID: f.owner.ID}},
		bob:   {Owner: "bob", Principal: domain.Principal{Kind: domain.PrincipalHuman, ID: "bob"}},
	} {
		req.TokenHash = TokenHash(raw)
		issuer := domain.Principal{Kind: domain.PrincipalHuman, ID: req.Owner}
		if _, err := f.svc.IssueToken(ctx, issuer, req); err != nil {
			t.Fatal(err)
		}
	}
	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	proof, hash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, auth, body string, want int, sessions ...string) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/v1/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		for _, session := range sessions {
			req.Header.Add("X-Teuet-L3-Session", session)
		}
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != want || strings.Contains(res.Body.String(), string(hash)) || strings.Contains(res.Body.String(), proof) {
			t.Fatalf("%s: unsafe response or status %d, want %d", path, res.Code, want)
		}
		var resp rpcEnvelope
		if err := json.Unmarshal(res.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Code
	}
	status := func(auth string, member domain.ID, epoch int64) int64 {
		t.Helper()
		res := hit(h, "GET", "/api/v1/l3/status", auth, "")
		var l domain.HostedL3Lease
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &l) != nil || l.MemberID != member || l.Epoch != epoch ||
			strings.Contains(res.Body.String(), "proof") || strings.Contains(res.Body.String(), string(hash)) {
			t.Fatal("status did not isolate the member and proof")
		}
		return l.Epoch
	}
	acquire := fmt.Sprintf(`{"mode":"manual","runtime":"alpha","expected_epoch":0,"proof_hash":%q}`, hash)
	post("l3/switch", token, acquire, 403)
	post("l3/switch", f.ownerRaw, `{"mode":"paused","expected_epoch":0,"member_id":"bob"}`, 400)
	post("l3/switch", f.ownerRaw, `{"mode":"paused"}`, 422)
	post("l3/switch", f.ownerRaw, acquire, 200)
	post("l3/switch", f.ownerRaw, acquire, 409)
	status(token, f.owner.ID, 1)
	status(bob, "bob", 0)
	const body = `{"content":"next steps","expected_version":0}`
	session := "1." + proof
	post("l3/journal", token, body, 409)
	post("l3/journal", f.ownerRaw, body, 409, "1."+string(hash))
	post("l3/journal", token, body, 400, session, session)
	post("l3/journal", token, body, 200, session)
	if code := post("l3/journal", token, body, 409, session); code != "conflict" {
		t.Fatalf("current session, stale version: %s", code)
	}
	post("l3/switch", f.ownerRaw, `{"mode":"paused","expected_epoch":1}`, 403, session)
	post("l3/switch", bob, `{"mode":"paused","expected_epoch":0}`, 409, session)
	post("l3/journal", bob, body, 409, session)

	next, digest, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	post("l3/switch", f.ownerRaw, fmt.Sprintf(`{"mode":"manual","runtime":"beta","expected_epoch":1,"proof_hash":%q}`, digest), 200)
	epoch := status(token, f.owner.ID, 2)
	pause := fmt.Sprintf(`{"mode":"paused","expected_epoch":%d}`, epoch)
	host := fmt.Sprintf(`{"mode":"hosted","runtime":"alpha","expected_epoch":%d}`, epoch)
	const objective = `{"title":"Deliver","priority":1}`
	post("objectives", f.ownerRaw, objective, 200)
	for _, stale := range []string{session, fmt.Sprintf("%d.%s", epoch, proof)} {
		post("l3/switch", f.ownerRaw, pause, 409, stale)
		post("l3/switch", f.ownerRaw, host, 409, stale)
		post("objectives", f.ownerRaw, objective, 409, stale)
		post("l3/renew", token, "{}", 409, stale)
		if code := post("l3/journal", token, `{"content":"replace","expected_version":1}`, 409, stale); code != "stale_epoch" {
			t.Fatalf("stale session, current version: %s", code)
		}
	}
	status(bob, "bob", 0)
	post("objectives", f.ownerRaw, `{"title":"Learn","priority":2}`, 200, "2."+next)
	post("l3/switch", f.ownerRaw, pause, 200)
	post("l3/switch", f.ownerRaw, pause, 409)
	status(token, f.owner.ID, 3)
	journal, err := f.svc.L3JournalShow(ctx, f.owner, "")
	if err != nil || journal.Version != 1 || journal.Content != "next steps" {
		t.Fatal("rejected journal write changed content")
	}
	rows, err := f.svc.Outbox(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	audit, err := f.svc.Audit(ctx, store.AuditFilter{})
	// Three credentials, three selections, one journal and two objectives.
	if err != nil || len(audit) != 9 || len(rows) != len(audit) {
		t.Fatalf("audit=%d outbox=%d err=%v", len(audit), len(rows), err)
	}
	data, err := json.Marshal(rows)
	ledger := ledgerBytes(t, f.path)
	if err != nil || bytes.Contains(data, []byte(hash)) || bytes.Contains(data, []byte(digest)) ||
		bytes.Contains(ledger, []byte(proof)) || bytes.Contains(ledger, []byte(next)) {
		t.Fatal("session material exposed")
	}
}

func TestL3HostPullHTTP(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := t.Context()
	const nodeToken = "node-fixture"
	node, err := f.svc.RegisterNode(ctx, f.owner, kernel.RegisterNodeRequest{ID: "node-a", TokenHash: TokenHash(nodeToken)})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP))
	defer server.Close()
	host := newTestClient(t, server.URL, nodeToken)
	human := newTestClient(t, server.URL, f.ownerRaw)
	proof, hash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	req := map[string]any{"NodeID": node.ID, "MemberID": f.owner.ID, "Instance": "first", "Runtime": "alpha", "ProofHash": hash, "Epoch": 0, "Acquire": true}
	register := func() (struct{ L3Epoch int64 }, error) {
		return send[struct{ L3Epoch int64 }](ctx, host, "/node/heartbeat", map[string]any{"NodeID": node.ID, "Instance": "first", "Hosting": true, "HostRuntime": "alpha"})
	}
	if _, err := register(); err != nil {
		t.Fatal(err)
	}
	pull := func() (domain.HostedL3Lease, error) {
		return send[domain.HostedL3Lease](ctx, host, "/node/host-l3", req)
	}
	lease, err := pull()
	if err != nil || lease.Epoch != 1 || lease.NodeID != node.ID {
		t.Fatalf("pull: %v", err)
	}
	req["Epoch"], req["Acquire"] = lease.Epoch, false
	if _, err := pull(); err != nil {
		t.Fatal(err)
	}
	if _, err := human.CreateObjective(ctx, "Plan", 1); err != nil {
		t.Fatalf("person beside the host: %v", err)
	}
	if _, err := human.L3JournalSet(ctx, kernel.L3JournalRequest{Content: "Plan", ExpectedVersion: new(0)}); !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("unbound human credential: %v", err)
	}
	plan := func(epoch int64, secret string, want int) {
		t.Helper()
		headers := http.Header{"X-Teuet-L3-Session": {fmt.Sprintf("%d.%s", epoch, secret)}}
		res, err := human.request(ctx, "POST", "/api/v1/objectives", nil, objectiveRequest{Title: "Plan", Priority: 1}, headers)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("hosted write: %d, want %d", res.StatusCode, want)
		}
	}
	plan(1, proof, 200)
	if err := human.json(ctx, "POST", "/api/v1/l3/switch", nil, map[string]any{"mode": "paused", "expected_epoch": lease.Epoch}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pull(); !errors.Is(err, kernel.ErrHostL3LeaseHeld) {
		t.Fatalf("renew after pause: %v", err)
	}
	plan(1, proof, 409)
	req["Epoch"], req["Acquire"] = 0, true
	if _, err := pull(); !errors.Is(err, kernel.ErrHostL3LeaseHeld) {
		t.Fatalf("acquire during pause: %v", err)
	}
	if _, err := send[domain.HostedL3Lease](ctx, human, "/api/v1/l3/switch", map[string]any{"mode": "hosted", "runtime": "alpha", "expected_epoch": 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := pull(); !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("replayed acquisition after reselect: %v", err)
	}
	reg, err := register()
	if err != nil || reg.L3Epoch != 3 {
		t.Fatalf("host registration: %+v %v", reg, err)
	}
	fresh, digest, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	req["Epoch"], req["ProofHash"] = reg.L3Epoch, digest
	if lease, err = pull(); err != nil || lease.Epoch != 4 {
		t.Fatalf("fresh grant after pause: %v", err)
	}
	plan(lease.Epoch, proof, 409)
	plan(lease.Epoch, fresh, 200)
	release := kernel.HostL3Request{
		NodeID: node.ID, MemberID: f.owner.ID, Instance: "first", Runtime: "alpha",
		Epoch: lease.Epoch, ProofHash: digest, Release: true,
	}
	released, err := host.RequestHostL3(ctx, release)
	if err != nil || released.Epoch != lease.Epoch+1 || released.Mode != domain.L3Hosted || released.Runtime != "alpha" || released.NodeID != "" {
		t.Fatalf("release: %+v, %v", released, err)
	}
	plan(lease.Epoch, fresh, 409)
	if _, err := host.RequestHostL3(ctx, release); !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("repeat release: %v", err)
	}
}

func TestDueDateAndWaitOwnershipHTTP(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := t.Context()
	alice := f.owner
	bob := domain.Principal{Kind: domain.PrincipalHuman, ID: "bob"}
	aliceSup := domain.Principal{Kind: domain.PrincipalL3, ID: "alice"}
	bobSup := domain.Principal{Kind: domain.PrincipalL3, ID: "bob"}

	for _, m := range []domain.ID{alice.ID, bob.ID} {
		if _, err := f.svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: m, Timezone: "UTC"}); err != nil {
			t.Fatal(err)
		}
	}
	const bobRaw, aliceSupRaw, bobSupRaw = "bob-tok", "alice-l3-tok", "bob-l3-tok"
	for raw, req := range map[string]kernel.IssueTokenRequest{
		bobRaw:      {Owner: bob.ID, Principal: bob},
		aliceSupRaw: {Owner: alice.ID, Principal: aliceSup},
		bobSupRaw:   {Owner: bob.ID, Principal: bobSup},
	} {
		req.TokenHash = TokenHash(raw)
		issuer := domain.Principal{Kind: domain.PrincipalHuman, ID: req.Owner}
		if _, err := f.svc.IssueToken(ctx, issuer, req); err != nil {
			t.Fatal(err)
		}
	}

	obj, err := f.svc.CreateObjective(ctx, alice, "Ship ownership", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := f.svc.CreateKeyResult(ctx, alice, obj.ID, "Keep boundaries")
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Check HTTP paths"},
	})
	if err != nil {
		t.Fatal(err)
	}

	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)

	// 1. Hosted L3 on duty: owner human may still edit due_on via API; unproven L3 and stranger cannot.
	if res := hit(h, "POST", "/api/v1/l3/switch", f.ownerRaw, `{"mode":"hosted","runtime":"alpha","expected_epoch":0}`); res.Code != 200 {
		t.Fatalf("switch hosted: %d %s", res.Code, res.Body.String())
	}
	res := hit(h, "POST", "/api/v1/dossiers/"+string(d.ID)+"/title", f.ownerRaw, `{"due_on":"2030-04-01","reason":"owner schedule"}`)
	if res.Code != 200 {
		t.Fatalf("owner human due_on edit while hosted L3 on duty: %d %s", res.Code, res.Body.String())
	}
	var updated domain.Dossier
	if err := json.Unmarshal(res.Body.Bytes(), &updated); err != nil || updated.DueOn != "2030-04-01" {
		t.Fatalf("updated due_on = %q, err = %v", updated.DueOn, err)
	}
	if res := hit(h, "POST", "/api/v1/dossiers/"+string(d.ID)+"/title", aliceSupRaw, `{"due_on":"2030-04-02","reason":"unproven L3"}`); res.Code != 409 {
		t.Fatalf("unproven L3 due_on edit: %d, want 409", res.Code)
	}
	if res := hit(h, "POST", "/api/v1/dossiers/"+string(d.ID)+"/title", bobRaw, `{"due_on":"2030-04-03","reason":"stranger"}`); res.Code != 403 {
		t.Fatalf("stranger due_on edit: %d, want 403", res.Code)
	}

	// 2. Wait notices are bound to the authenticated caller's owner side for remarks and transfers.
	outboxHead := func() int64 {
		rows, err := f.svc.Outbox(ctx, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return 0
		}
		return rows[len(rows)-1].Cursor
	}

	remarkCursor := outboxHead()
	if res := hit(h, "POST", "/api/v1/dossiers/"+string(d.ID)+"/steer", bobRaw,
		fmt.Sprintf(`{"dossier_id":%q,"kind":"append_only","scope":"info","payload":{"note":"bob-private-remark"}}`, d.ID)); res.Code != 200 {
		t.Fatalf("bob remark: %d %s", res.Code, res.Body.String())
	}
	if res := hit(h, "GET", fmt.Sprintf("/api/v1/l3/wait?owner=%s&after=%d&timeout=1", alice.ID, remarkCursor), bobSupRaw, ""); res.Code != 403 {
		t.Fatalf("bob-l3 wait for alice remark: %d, want 403", res.Code)
	}
	res = hit(h, "GET", fmt.Sprintf("/api/v1/l3/wait?after=%d&timeout=1", remarkCursor), aliceSupRaw, "")
	if res.Code != 200 {
		t.Fatalf("alice-l3 wait for remark: %d %s", res.Code, res.Body.String())
	}
	var remarkWait domain.WaitInboxResult
	if err := json.Unmarshal(res.Body.Bytes(), &remarkWait); err != nil || len(remarkWait.Notices) != 1 || remarkWait.Notices[0].Text != "bob-private-remark" {
		t.Fatalf("alice-l3 remark wait = %+v, err = %v", remarkWait, err)
	}

	transferCursor := outboxHead()
	if _, err := f.svc.TransferDossier(ctx, alice, d.ID, bob.ID, "moving to bob"); err != nil {
		t.Fatal(err)
	}
	if res := hit(h, "GET", fmt.Sprintf("/api/v1/l3/wait?owner=bob&after=%d&timeout=1", transferCursor), aliceSupRaw, ""); res.Code != 403 {
		t.Fatalf("alice-l3 wait for bob transfer: %d, want 403", res.Code)
	}
	res = hit(h, "GET", fmt.Sprintf("/api/v1/l3/wait?after=%d&timeout=1", transferCursor), bobSupRaw, "")
	if res.Code != 200 {
		t.Fatalf("bob-l3 wait for transfer: %d %s", res.Code, res.Body.String())
	}
	var transferWait domain.WaitInboxResult
	if err := json.Unmarshal(res.Body.Bytes(), &transferWait); err != nil || len(transferWait.Notices) != 1 || transferWait.Notices[0].Text != "moving to bob" {
		t.Fatalf("bob-l3 transfer wait = %+v, err = %v", transferWait, err)
	}
}

// startedWait runs onStart once a wait is past the authentication of the route.
type startedWait struct {
	kernel.Service
	onStart func()
}

func (s startedWait) WaitInbox(ctx context.Context, actor domain.Principal, req kernel.WaitInboxRequest) (domain.WaitInboxResult, error) {
	s.onStart()
	return s.Service.WaitInbox(ctx, actor, req)
}

func TestWaitGivesNothingToATokenRevokedMeanwhile(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := t.Context()
	// Two tokens of one supervisor: the refusal goes by the token, not by the member.
	tokens := map[string]domain.ID{"active-l3-tok": "", "revoked-l3-tok": ""}
	for raw := range tokens {
		token, err := f.svc.IssueToken(ctx, f.owner, kernel.IssueTokenRequest{
			Owner: f.owner.ID, Principal: domain.Principal{Kind: domain.PrincipalL3, ID: f.owner.ID}, TokenHash: TokenHash(raw),
		})
		if err != nil {
			t.Fatal(err)
		}
		tokens[raw] = token.ID
	}
	obj, err := f.svc.CreateObjective(ctx, f.owner, "Ship the wait", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := f.svc.CreateKeyResult(ctx, f.owner, obj.ID, "Refuse revoked tokens")
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.svc.CreateDossier(ctx, f.owner, domain.DossierDraft{
		KRID: kr.ID, Owner: f.owner.ID, Intent: domain.IntentDraft{Goal: "Check the wait"},
	})
	if err != nil {
		t.Fatal(err)
	}
	const remark = "content of the wait"
	if _, err := f.svc.ApplySteer(ctx, domain.Principal{Kind: domain.PrincipalHuman, ID: "bob"}, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: new(remark)},
	}); err != nil {
		t.Fatal(err)
	}
	wait := func(raw string, onStart func()) *httptest.ResponseRecorder {
		h := newTestServer(t, Config{Service: startedWait{f.svc, onStart}}).Handler(TransportHTTP)
		return hit(h, "GET", "/api/v1/l3/wait?timeout=5", raw, "")
	}
	revoke := func() {
		if err := f.svc.RevokeToken(ctx, f.owner, tokens["revoked-l3-tok"]); err != nil {
			t.Error(err)
		}
	}
	if res := wait("revoked-l3-tok", revoke); res.Code != 403 || strings.Contains(res.Body.String(), remark) {
		t.Fatalf("token revoked during the wait: %d %s, want 403 without content", res.Code, res.Body.String())
	}
	if res := wait("active-l3-tok", func() {}); res.Code != 200 || !strings.Contains(res.Body.String(), remark) {
		t.Fatalf("active token: %d %s, want the remark", res.Code, res.Body.String())
	}
}
