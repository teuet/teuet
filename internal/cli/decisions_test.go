package cli

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestDecisionsCLILocalAndRemote(t *testing.T) {
	ctx := t.Context()
	clock := fixedClock{}
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	ids := localIDs{owner: alice.ID}
	fail := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.OpenSQLite(ctx, ":memory:")
	fail(err)
	t.Cleanup(func() { fail(db.Close()) })
	svc := kernel.New(db, clock, ids, kernel.Config{}, steer.New(ids), nil)

	runAs := func(ledger operatorLedger, actor domain.Principal, args ...string) opResult {
		t.Helper()
		parsed, err := parseOperator(args)
		fail(err)
		out, err := parsed.run(ctx, &operator{l0: ledger, actor: actor, clock: clock}, ".")
		fail(err)
		return out
	}

	runAs(svc, alice, "objective", "add", "--title", "Platform")
	kr1 := runAs(svc, alice, "kr", "add", "--objective", "O1", "--title", "Storage").data.(domain.KeyResult).ID
	kr2 := runAs(svc, alice, "kr", "add", "--objective", "O1", "--title", "Other").data.(domain.KeyResult).ID
	for _, item := range []struct {
		actor domain.Principal
		kr    domain.ID
		goal  string
	}{
		{alice, kr1, "First item"},
		{bob, kr1, "Second item"},
		{alice, kr2, "Other KR item"},
	} {
		_, err = svc.CreateDossier(ctx, item.actor, domain.DossierDraft{KRID: item.kr, Owner: item.actor.ID, Intent: domain.IntentDraft{Goal: item.goal}})
		fail(err)
	}

	// Local CLI: record a decision on W1 and one on KR2.
	r1 := runAs(svc, alice, "say", "O1.KR1.W1", "--decision", "Use SQLite WAL mode")
	dec1 := r1.data.(steer.Result).Steer
	if dec1.Live {
		t.Fatalf("say --decision set Live=true on steer %s", dec1.ID)
	}
	dec1ID := dec1.ID
	rSay := runAs(svc, alice, "say", "O1.KR1.W1", "ordinary live note")
	if !rSay.data.(steer.Result).Steer.Live {
		t.Fatalf("ordinary say did not set Live=true")
	}
	runAs(svc, alice, "say", "O1.KR2.W1", "--decision", "Keep logs in JSON")

	localAll := runAs(svc, alice, "decisions").text
	if !strings.Contains(localAll, "Use SQLite WAL mode") || !strings.Contains(localAll, "Keep logs in JSON") || !strings.Contains(localAll, "alice") {
		t.Fatalf("local decisions = %q", localAll)
	}
	localKR1 := runAs(svc, alice, "decisions", "--kr", "O1.KR1").text
	if !strings.Contains(localKR1, "Use SQLite WAL mode") || strings.Contains(localKR1, "Keep logs in JSON") {
		t.Fatalf("local decisions --kr O1.KR1 = %q", localKR1)
	}

	// Remote API: Bob replaces Alice's decision from W2 and queries decisions over HTTP.
	_, err = svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID})
	fail(err)
	_, err = svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: bob.ID})
	fail(err)
	rawToken := strings.Repeat("b", 64)
	_, err = svc.IssueToken(ctx, bob, kernel.IssueTokenRequest{Owner: bob.ID, Principal: bob, TokenHash: api.TokenHash(rawToken)})
	fail(err)
	server, err := api.NewServer(api.Config{Service: svc, Clock: clock})
	fail(err)
	ts := httptest.NewServer(server.Handler(api.TransportHTTP))
	t.Cleanup(ts.Close)
	client, err := api.NewClient(api.ClientConfig{BaseURL: ts.URL, Token: rawToken})
	fail(err)
	remote := remoteLedger{client}

	runAs(remote, bob, "say", "O1.KR1.W2", "--decision", "Use Postgres for shared ledger", "--replaces", string(dec1ID))
	remoteKR1 := runAs(remote, bob, "decisions", "--kr", "O1.KR1").text
	if strings.Contains(remoteKR1, "Use SQLite WAL mode") {
		t.Fatalf("replaced decision still listed over remote API:\n%s", remoteKR1)
	}
	if !strings.Contains(remoteKR1, "Use Postgres for shared ledger") || !strings.Contains(remoteKR1, "bob") {
		t.Fatalf("remote decisions --kr O1.KR1 = %q", remoteKR1)
	}

	message := runAs(remote, bob, "say", "--rework", "O1.KR1.W2", "Revisit storage assumptions")
	result := message.data.(steer.Result)
	if !result.Steer.Payload.Rework || result.DeliveryTakenBack {
		t.Fatalf("rework request on an open item = %+v", result)
	}
	item := shortID(result.Steer.DossierID)
	want := "item " + item + ": message kept. See `teuet show " + item + "`"
	repeat := runAs(remote, bob, "say", "--rework", "O1.KR1.W2", "Check the migration too")
	for _, reply := range []string{message.text, repeat.text} {
		if strings.TrimSpace(reply) != want {
			t.Fatalf("say result = %q", reply)
		}
	}

	running := runAs(targetedSay{svc}, alice, "say", "O1.KR1.W1", "Check the index")
	if !strings.Contains(running.text, "stopped and queued to continue with the message") {
		t.Fatalf("say to a running worker = %q, want notice of the continuation", running.text)
	}

	// Saying on a confirmed or cancelled item must not suggest --rework.
	for _, tc := range []struct {
		name    string
		state   domain.DossierState
		want    []string
		notWant []string
	}{
		{"confirmed", domain.DossierConfirmed, []string{"teuet reopen ", "--reason", "--evidence"}, []string{"--rework"}},
		{"cancelled", domain.DossierCancelled, []string{"cancelled"}, []string{"--rework", "reopen"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{KRID: kr2, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Item " + tc.name}})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Update(ctx, func(tx store.Tx) error {
				next := d
				next.Rev++
				next.State = tc.state
				if tc.state == domain.DossierConfirmed {
					now := clock.Now()
					hash := domain.Hash(strings.Repeat("a", 64))
					if err := tx.InsertArtifact(ctx, domain.Artifact{
						SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash),
						Size: 1, RetentionClass: "evidence", SecretScan: domain.ScanClean,
					}, domain.AuditRow{
						EventID: ids.NewID(), Kind: domain.EventArtifactRecorded, EntityKind: domain.EntityArtifact,
						EntityID: domain.ID(hash), Actor: alice, At: now,
					}); err != nil {
						return err
					}
					next.ConfirmedAt = &now
					next.ConfirmBasis = new(domain.ConfirmHuman)
					next.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: d.Intent.Rev, DeliveredAt: now}
				}
				return tx.UpdateDossier(ctx, d.Rev, next, domain.AuditRow{
					EventID: ids.NewID(), Kind: domain.EventDossierStateChanged, EntityKind: domain.EntityDossier,
					EntityID: d.ID, DossierID: &d.ID, DossierRev: &next.Rev, Actor: alice, At: clock.Now(),
				})
			}); err != nil {
				t.Fatal(err)
			}
			reply := runAs(svc, alice, "say", string(d.ID), "After the end")
			for _, w := range tc.want {
				if !strings.Contains(reply.text, w) {
					t.Errorf("say on %s item = %q, want %q", tc.name, reply.text, w)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(reply.text, nw) {
					t.Errorf("say on %s item = %q, must not contain %q", tc.name, reply.text, nw)
				}
			}
		})
	}

	// Words to a supervisor need no item (SPEC §7.8).
	runAs(remote, bob, "say", "--to", "alice", "Please land the schema first")
	if brief := runAs(svc, alice, "l3", "brief").text; !strings.Contains(brief, "request say-1 from bob: Please land the schema first") {
		t.Fatalf("brief does not list the request:\n%s", brief)
	}
	if text := runAs(svc, alice, "say", "--close", "say-1", "Now O1.KR1.W3").text; strings.TrimSpace(text) != "say-1 closed" {
		t.Fatalf("close = %q", text)
	}
	if brief := runAs(svc, alice, "l3", "brief").text; strings.Contains(brief, "say-1") {
		t.Fatalf("brief lists a closed request:\n%s", brief)
	}
}

type targetedSay struct{ operatorLedger }

func (l targetedSay) ApplySteer(ctx context.Context, actor domain.Principal, req steer.Request) (steer.Result, error) {
	res, err := l.operatorLedger.ApplySteer(ctx, actor, req)
	if err == nil {
		res.Steer.TargetRunID = new(domain.ID("run-1"))
		res.EndedRuns = []domain.ID{"run-1"}
	}
	return res, err
}
