package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestL3ManualSwitchCLI(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(home, "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := kernel.New(db, fixedClock{}, localIDs{testActor.ID}, kernel.Config{}, nil, nil)
	const token = "fixture-human"
	_, err = svc.IssueToken(ctx, testActor, kernel.IssueTokenRequest{Principal: testActor, Owner: testActor.ID, TokenHash: api.TokenHash(token)})
	if err != nil {
		t.Fatal(err)
	}
	o, err := svc.CreateObjective(ctx, testActor, "objective", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, testActor, o.ID, "result")
	if err != nil {
		t.Fatal(err)
	}
	server, err := api.NewServer(api.Config{Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer ts.Close()
	file := filepath.Join(home, "human.token")
	if err := writePrivateLine(file, token); err != nil {
		t.Fatal(err)
	}
	run := func(want int, session string, args ...string) string {
		t.Helper()
		argv := []string{"--home", home, "--server", ts.URL, "--token-file", file, "--json"}
		if session != "" {
			argv = append(argv, "--l3-session", filepath.Join(home, session))
		}
		var out, stderr bytes.Buffer
		if code := Run(ctx, append(argv, args...), nil, &out, &stderr); code != want {
			t.Fatalf("%v exit %d, want %d: %s", args, code, want, stderr.String())
		}
		if want != 0 && !strings.Contains(stderr.String(), "stale") {
			t.Fatalf("unexpected failure: %s", stderr.String())
		}
		return out.String()
	}
	status := func(epoch int64, mode string) {
		t.Helper()
		var l struct {
			Epoch int64
			Mode  string
		}
		data := run(0, "", "l3", "status")
		if json.Unmarshal([]byte(data), &l) != nil || l.Epoch != epoch || l.Mode != mode || strings.Contains(data, "proof") {
			t.Fatalf("status %s", data)
		}
	}
	status(0, "")
	run(0, "", "l3", "switch", "--new-session", filepath.Join(home, "first"), "--runtime", "alpha", "--expected-epoch", "0")
	status(1, "manual")
	run(1, "", "l3", "switch", "--new-session", filepath.Join(home, "second"), "--runtime", "beta", "--expected-epoch", "0")
	run(0, "first", "l3", "renew")
	dispatch := []string{"do", "--detach", "--kr", string(kr.ID), "--no-repo", "Ship"}
	run(0, "first", dispatch...)
	run(0, "", "l3", "switch", "--new-session", filepath.Join(home, "second"), "--runtime", "beta", "--expected-epoch", "1")
	run(1, "first", "l3", "pause", "--expected-epoch", "2")
	run(1, "first", "l3", "switch", "--mode", "hosted", "--runtime", "alpha", "--expected-epoch", "2")
	status(2, "manual")
	// MCP uses the same authenticated client and must not refresh a stale proof.
	line := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dispatch","arguments":{"kr_id":%q,"owner":%q,"intent":{"goal":"Ship"}}}}`, kr.ID, testActor.ID)
	withStdin(t, line+"\n")
	var reply, stderr bytes.Buffer
	args := []string{"--home", home, "--server", ts.URL, "--token-file", file, "--l3-session", filepath.Join(home, "first"), "mcp"}
	if code := Run(ctx, args, nil, &reply, &stderr); code != 0 || !strings.Contains(reply.String(), "stale") {
		t.Fatalf("stale MCP dispatch: exit %d %s %s", code, stderr.String(), reply.String())
	}
	run(1, "first", dispatch...)
	run(1, "", dispatch...)
	run(0, "second", dispatch...)
	run(0, "", "l3", "pause", "--expected-epoch", "2")
	status(3, "paused")
	run(1, "second", "l3", "renew")
	run(1, "second", dispatch...)
	run(0, "", "l3", "switch", "--mode", "hosted", "--expected-epoch", "3")
	status(4, "hosted")
}

func TestL3SessionDefaultsFromEnvironment(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "token")
	if err := writePrivateLine(token, "fixture-token"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alice", "bob"} {
		session := "1." + strings.Repeat(name, 12)
		file := filepath.Join(home, name)
		if err := writePrivateLine(file, session); err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(api.L3SessionHeader) != session {
				t.Error("wrong session header")
			}
			fmt.Fprint(w, "{}")
		}))
		defer ts.Close()
		args := []string{"--home", home, "--server", ts.URL, "--token-file", token}
		if name == "alice" {
			t.Setenv("TEUET_L3_SESSION", file)
		} else {
			args = append(args, "--l3-session", file)
		}
		var out, stderr bytes.Buffer
		if Run(t.Context(), append(args, "l3", "renew"), nil, &out, &stderr) != 0 || strings.Contains(out.String()+stderr.String(), session) {
			t.Fatalf("renew failed or exposed %s's proof", name)
		}
	}
}

// A session under a joined profile uses the person's credential; its proof still names the supervisor.
func TestShowUnderAJoinedProfileNamesTheItem(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.OpenSQLite(ctx, filepath.Join(home, ledgerName))
	check(err)
	defer db.Close()
	svc := kernel.New(db, fixedClock{}, localIDs{testActor.ID}, kernel.Config{}, nil, nil)
	const token = "fixture-human"
	_, err = svc.IssueToken(ctx, testActor, kernel.IssueTokenRequest{Principal: testActor, Owner: testActor.ID, TokenHash: api.TokenHash(token)})
	check(err)
	o, err := svc.CreateObjective(ctx, testActor, "objective", 1)
	check(err)
	kr, err := svc.CreateKeyResult(ctx, testActor, o.ID, "result")
	check(err)
	d, err := svc.CreateDossier(ctx, testActor, domain.DossierDraft{KRID: kr.ID, Owner: testActor.ID, Intent: domain.IntentDraft{Goal: "Ship"}})
	check(err)
	server, err := api.NewServer(api.Config{Service: svc})
	check(err)
	ts := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer ts.Close()
	profile, err := json.Marshal(remoteProfile{Server: ts.URL, MemberID: testActor.ID, NodeID: "node", TokenDir: "join-example"})
	check(err)
	check(writePrivateLine(filepath.Join(home, remoteName), string(profile)))
	check(os.Mkdir(filepath.Join(home, "join-example"), 0o700))
	check(writePrivateLine(joinedTokenPath(home, "join-example", domain.PrincipalHuman), token))
	run := func(args ...string) {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := Run(ctx, append([]string{"--home", home}, args...), nil, &out, &stderr); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr.String())
		}
	}
	reads := func(want int) {
		t.Helper()
		rows, err := svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSupervisorReadItem}})
		check(err)
		if len(rows) != want || want > 0 && (!rows[0].Detail.BySupervisor || !slices.Equal(rows[0].Detail.RelatedIDs, []domain.ID{d.ID})) {
			t.Fatalf("recorded reads: %+v, want %d", rows, want)
		}
	}
	session := filepath.Join(home, "session")
	run("l3", "switch", "--new-session", session, "--runtime", "alpha", "--expected-epoch", "0")
	run("show", string(d.ID))
	reads(0)
	t.Setenv("TEUET_L3_SESSION", session)
	run("show", string(d.ID))
	reads(1)
}

func TestL3StatusSaysTheProblemAndTheWait(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(domain.HostedL3Lease{MemberID: "alice", Mode: domain.L3Hosted, Problem: "no session is up: exit status 64",
			Waiting: "waiting for approval since 2026-01-02T00:00:00Z, news paused"})
	}))
	defer ts.Close()
	home := t.TempDir()
	file := filepath.Join(home, "token")
	if err := writePrivateLine(file, "fixture"); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := Run(t.Context(), []string{"--home", home, "--server", ts.URL, "--token-file", file, "l3", "status", "--text"}, nil, &out, &stderr)
	if code != 0 || !strings.HasSuffix(out.String(), "\nproblem: no session is up: exit status 64\nwaiting for approval since 2026-01-02T00:00:00Z, news paused\n") {
		t.Fatalf("exit %d: %s%s", code, out.String(), stderr.String())
	}
}
