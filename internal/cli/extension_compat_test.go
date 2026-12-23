package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestExtensionsOnExistingLedger(t *testing.T) {
	ctx := t.Context()
	home := newTestLedgerHome(t)
	path := filepath.Join(home, ledgerName)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	ids := localIDs{alice.ID}
	clock := fixedClock{}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.OpenSQLite(ctx, path)
	check(err)
	kcfg := kernel.NewFleetConfig(db, clock, ids, nil, 0)
	svc := kernel.New(db, clock, ids, kcfg, nil, nil)
	obj, err := svc.CreateObjective(ctx, alice, "Plan", 1)
	check(err)
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Result")
	check(err)
	d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Decide"}})
	check(err)
	req := kernel.AskRequest{
		Kind: domain.AskProductTradeoff, Tier: domain.InboxP0, Question: "Review Ask",
		Addressee: alice.ID, DossierIDs: []domain.ID{d.ID},
	}
	ask, err := svc.OpenAsk(ctx, alice, req)
	check(err)
	// A pending 0.3.0 delivery stored only its text and tier.
	const oldDelivery = "old-delivery"
	check(db.Update(ctx, func(tx store.Tx) error {
		return tx.AppendEvent(ctx, domain.AuditRow{
			EventID: oldDelivery, Kind: domain.EventInboxPushRequested, EntityKind: domain.EntityAsk,
			EntityID: ask.ID, DossierID: &d.ID, Actor: alice, At: clock.Now(),
			Detail: domain.EventDetail{
				ReasonCode: "P0",
				Changes:    []domain.FieldChange{{Field: "text", After: json.RawMessage(`"Review Ask"`)}},
			},
		})
	}))
	readOutput := func(t *testing.T, svc kernel.Service) [2]string {
		startCommandSocket(t, home, &operator{l0: svc, actor: alice, clock: clock})
		return [2]string{runRenderCommand(t, home, "status"), runRenderCommand(t, home, "--json", "status")}
	}
	var before [2]string
	t.Run("before reopening", func(t *testing.T) { before = readOutput(t, svc) })
	if !strings.Contains(before[0], req.Question) {
		t.Fatalf("missing existing Ask from the status: %s", before[0])
	}
	check(db.Close())

	db, err = store.OpenSQLite(ctx, path)
	check(err)
	defer db.Close()
	kcfg = kernel.NewFleetConfig(db, clock, ids, nil, 0)
	svc = kernel.New(db, clock, ids, kcfg, nil, nil)
	t.Run("no extension configured", func(t *testing.T) {
		if after := readOutput(t, svc); after != before {
			t.Fatalf("Now output changed after reopening: %q, want %q", after, before)
		}
	})

	// The 0.3.0 command reads the old fields and replies with the same handshake and result.
	capture := filepath.Join(t.TempDir(), "stdin.jsonl")
	const notifier = `read -r line || exit 1
case "$line" in
  *'"tier":"P0","text":"Review Ask"'*) ;;
  *) exit 1 ;;
esac
printf '%s\n' "$line" >> "$1"
printf '%s\n' '{"kind":"notifier","contract_version":"1.0","capabilities":[]}' '{"accepted":true}'`
	kcfg.Notifier = commandNotifier("sh", []string{"-c", notifier, "notifier", capture})
	kcfg.LocalOwner = alice.ID
	svc = kernel.New(db, clock, ids, kcfg, nil, nil)
	for _, tc := range []struct {
		addressee domain.ID
		rootCause string
	}{
		{"operator", "role-delivery"},
		{"alice", "member-delivery"},
	} {
		req.Addressee, req.RootCauseKey = tc.addressee, tc.rootCause
		_, err = svc.OpenAsk(ctx, alice, req)
		check(err)
	}
	data, err := os.ReadFile(capture)
	check(err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 {
		t.Fatalf("notifier received %d requests, want 3", len(lines))
	}
	old := `{"delivery_id":"old-delivery","link":"#/now?ask=` + string(ask.ID) + `","tier":"P0","text":"Review Ask"}`
	if lines[0] != old {
		t.Fatalf("pending request = %s, want %s", lines[0], old)
	}
	role := contractJSON[map[string]json.RawMessage](t, []byte(lines[1]))
	member := contractJSON[map[string]json.RawMessage](t, []byte(lines[2]))
	if _, present := role["recipient"]; present || string(member["recipient"]) != `"alice"` {
		t.Fatalf("unexpected recipients in %s and %s", lines[1], lines[2])
	}
	rows, err := svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventInboxPushed}})
	check(err)
	if len(rows) != len(lines) {
		t.Fatalf("acknowledged deliveries = %d, want %d", len(rows), len(lines))
	}
}
