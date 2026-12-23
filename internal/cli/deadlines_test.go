package cli

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestDeadlineCLIAndExistingLedger(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	clock := fixedClock{}
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	ids := localIDs{owner: alice.ID}
	fail := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(ledger operatorLedger, command string) opResult {
		t.Helper()
		parsed, err := parseOperator(strings.Fields(command))
		fail(err)
		output, err := parsed.run(ctx, &operator{l0: ledger, actor: alice, clock: clock}, ".")
		fail(err)
		return output
	}
	open := func() (store.Database, kernel.Service) {
		t.Helper()
		db, err := store.OpenSQLite(ctx, path)
		fail(err)
		return db, kernel.New(db, clock, ids, kernel.Config{}, nil, nil)
	}
	db, svc := open()
	run(svc, "objective add --title Objective")
	run(svc, "kr add --objective O1 --title Result")
	run(svc, "dossier add --kr O1.KR1 --goal Deliver --no-repo")
	snapshots := func(svc kernel.Service) [3][2]string {
		t.Helper()
		var values [3][2]string
		for i, command := range []string{"goals", "now", "dossier show O1.KR1.W1"} {
			result := run(svc, command)
			wire, err := json.Marshal(result.data)
			fail(err)
			if strings.Contains(string(wire), `"due_on"`) || strings.Contains(string(wire), `"deadline"`) {
				t.Fatalf("unset fields appeared in %s: %s", command, wire)
			}
			values[i] = [2]string{result.text, string(wire)}
		}
		return values
	}
	before := snapshots(svc)
	fail(db.Close())

	// Recreate the previous schema around the existing rows and reopen through the migration runner.
	raw, err := sql.Open("sqlite", path)
	fail(err)
	_, err = raw.ExecContext(ctx, `
  ALTER TABLE objectives DROP COLUMN owner;
  ALTER TABLE objectives DROP COLUMN due_on;
  ALTER TABLE key_results DROP COLUMN owner;
  ALTER TABLE key_results DROP COLUMN due_on;
  ALTER TABLE key_results DROP COLUMN target_value;
  ALTER TABLE key_results DROP COLUMN current_value;
  ALTER TABLE dossiers DROP COLUMN due_on;

  ALTER TABLE dossier_dependencies DROP COLUMN kind;
  ALTER TABLE dossiers DROP COLUMN order_json;
  ALTER TABLE dossiers DROP COLUMN first_json;
  DROP TABLE run_limits;
  ALTER TABLE runs DROP COLUMN input_tokens;
  ALTER TABLE runs DROP COLUMN cache_read_tokens;
  ALTER TABLE runs DROP COLUMN output_tokens;
  ALTER TABLE runs DROP COLUMN turns;
  DELETE FROM schema_migrations WHERE version >= 14;
 `)
	fail(err)
	fail(raw.Close())
	db, svc = open()
	t.Cleanup(func() { fail(db.Close()) })
	fail(svc.Sweep(ctx))
	if after := snapshots(svc); after != before {
		for i := range before {
			if after[i] != before[i] {
				t.Errorf("view %d changed after upgrade\nBefore: %v\nAfter: %v", i, before[i], after[i])
			}
		}
	}

	_, err = svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID})
	fail(err)
	rawToken := strings.Repeat("a", 64)
	_, err = svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Owner: alice.ID, Principal: alice, TokenHash: api.TokenHash(rawToken)})
	fail(err)
	server, err := api.NewServer(api.Config{Service: svc, Clock: clock})
	fail(err)
	http := httptest.NewServer(server.Handler(api.TransportHTTP))
	t.Cleanup(http.Close)
	client, err := api.NewClient(api.ClientConfig{BaseURL: http.URL, Token: rawToken})
	fail(err)
	remote := remoteLedger{client}
	run(remote, "objective edit O1 --owner alice --due 2026-01-04")
	run(remote, "kr edit O1.KR1 --target 12 --current 8 --due 2026-01-01")
	run(remote, "dossier retitle O1.KR1.W1 --due 2026-01-05")
	requireText := func(command string, expected ...string) {
		t.Helper()
		output := run(remote, command).text
		for _, want := range expected {
			if !strings.Contains(output, want) {
				t.Errorf("%s missing %q in %s", command, want, output)
			}
		}
	}
	requireText("goals", "[overdue]", "[due soon]", `target="12"`, `current="8"`)
	requireText("now", "O1.KR1", "[overdue]")
	requireText("dossier show O1.KR1.W1", "due 2026-01-05 [due soon]")
	run(remote, "dossier retitle O1.KR1.W1 --due none --reason Align")
	requireText("dossier show O1.KR1.W1", "due 2026-01-01 (inherited) [overdue]")
}
