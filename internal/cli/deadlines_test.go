package cli

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestDeadlineCLIAndExistingLedger(t *testing.T) {
	requireTestServer(t)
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
	// Build a pre-0014 ledger forward so its schema and recorded history agree.
	raw, err := sql.Open("sqlite", path)
	fail(err)
	_, err = raw.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	fail(err)
	_, err = raw.ExecContext(ctx, "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0)) STRICT")
	fail(err)
	migrationsDir := filepath.Join("..", "store", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	fail(err)
	for _, entry := range entries {
		if entry.Name() >= "0014_goal_dates.sql" {
			continue
		}
		script, err := os.ReadFile(filepath.Join(migrationsDir, entry.Name()))
		fail(err)
		_, err = raw.ExecContext(ctx, string(script))
		fail(err)
		prefix, _, _ := strings.Cut(entry.Name(), "_")
		version, err := strconv.ParseInt(prefix, 10, 64)
		fail(err)
		_, err = raw.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", version)
		fail(err)
	}
	_, err = raw.ExecContext(ctx, "PRAGMA foreign_keys = ON")
	fail(err)
	_, err = raw.ExecContext(ctx, `
		INSERT INTO objectives (id, title, priority, created_by, created_at, created_by_kind, ordinal, handle)
			VALUES ('obj-1', 'Objective', 1, 'alice', 1, 'human', 1, 'O1');
		INSERT INTO key_results (id, objective_id, title, paused, created_by, created_at, created_by_kind, ordinal, handle)
			VALUES ('kr-1', 'obj-1', 'Result', 0, 'alice', 1, 'human', 1, 'O1.KR1');
		INSERT INTO dossiers (id, kr_id, owner, rev, intent_rev, intent_goal, acceptance_json, intent_sha256, weight, repo_targets_json, state, waiting_on, attempts_json, rework_count, policy_pack_ver, approach, ordinal, handle, intent_title, created_by, created_by_kind, created_at, last_event_at)
			VALUES ('dos-1', 'kr-1', 'alice', 1, 1, 'Deliver', '[]', ?, 'light', '[]', 'open', 'none', '[]', 0, 'default', '', 1, 'O1.KR1.W1', 'Deliver', 'alice', 'human', 1, 1);
	`, strings.Repeat("0", 64))
	fail(err)
	fail(raw.Close())

	db, svc := open()
	t.Cleanup(func() { fail(db.Close()) })
	fail(svc.Sweep(ctx))
	for _, command := range []string{"goals", "status", "show O1.KR1.W1"} {
		result := run(svc, command)
		wire, err := json.Marshal(result.data)
		fail(err)
		if strings.Contains(string(wire), `"due_on"`) || strings.Contains(string(wire), `"deadline"`) ||
			strings.Contains(string(wire), `"starts_on"`) || strings.Contains(string(wire), `"expected":{"points"`) {
			t.Fatalf("unset fields appeared in %s: %s", command, wire)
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
	run(remote, "kr edit O1.KR1 --target 12 --current 8 --due 2026-01-01 --recheck 25")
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
	requireText("goals", "[overdue]", "[due soon]", `target="12"`, `current="8"`, `recheck="25"`)
	requireText("goals", "starts unknown", "no expected values given", "key results met=0 of 1")
	run(remote, "objective edit O1 --starts 2026-01-01")
	run(remote, "kr edit O1.KR1 --starts 2025-12-01 --expected 2025-12-01=0,2026-01-01=10")
	requireText("goals", "starts 2026-01-01", "starts 2025-12-01", "expected today=10 difference=-2 (set by alice on ")
	run(remote, "kr edit O1.KR1 --starts none --expected none --reason Unknown")
	if output := run(remote, "goals").text; strings.Contains(output, "expected today") {
		t.Errorf("removed expected values still shown in %s", output)
	}
	run(remote, "kr edit O1.KR1 --recheck none")
	if output := run(remote, "goals").text; strings.Contains(output, "recheck=") {
		t.Errorf("removed rate still shown in %s", output)
	}
	requireText("show O1.KR1.W1", "due 2026-01-05 [due soon]")
	run(remote, "dossier retitle O1.KR1.W1 --due none --reason Align")
	requireText("show O1.KR1.W1", "due 2026-01-01 (inherited) [overdue]")
}
