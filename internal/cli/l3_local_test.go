package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

func TestLocalPlannerSession(t *testing.T) {
	ctx, home := t.Context(), newTestLedgerHome(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.OpenSQLite(ctx, filepath.Join(home, ledgerName))
	check(err)
	defer db.Close()
	ids := localIDs{testActor.ID}
	svc := kernel.New(db, fixedClock{}, ids, kernel.Config{}, nil, work.New(ids))
	op := &operator{l0: svc, actor: testActor}
	server, err := api.NewServer(api.Config{Service: svc, LocalOwner: &testActor, LocalCommand: http.HandlerFunc(op.handleCommand)})
	check(err)
	listener, err := listenLocked(home)
	check(err)
	httpd := &http.Server{Handler: server.Handler(api.TransportUnix)}
	go httpd.Serve(listener)
	defer httpd.Close()

	first, active := filepath.Join(home, "first"), filepath.Join(home, "active")
	bad := filepath.Join(home, "invalid")
	check(writePrivateLine(bad, "malformed-proof"))
	secrets := []string{"malformed-proof"}
	run := func(want, session string, args ...string) {
		t.Helper()
		argv := []string{"--home", home, "--json"}
		if session != "" {
			argv = append(argv, "--l3-session", session)
		}
		var out, stderr bytes.Buffer
		code := Run(ctx, append(argv, args...), nil, &out, &stderr)
		for _, secret := range secrets {
			if strings.Contains(out.String()+stderr.String(), secret) {
				t.Fatal("session leaked")
			}
		}
		if (code == 0) != (want == "") || !strings.Contains(stderr.String(), want) {
			t.Fatalf("%s: exit %d, want %q, got %s", args[0], code, want, stderr.String())
		}
	}
	renumber := []string{"objective", "renumber"}
	prune := []string{"okr", "prune", "--apply"}
	run("", "", renumber...)
	run("", "", prune...)
	o, err := svc.CreateObjective(ctx, testActor, "Plan", 1)
	check(err)
	kr, err := svc.CreateKeyResult(ctx, testActor, o.ID, "Result")
	check(err)
	d, err := svc.CreateDossier(ctx, testActor, domain.DossierDraft{KRID: kr.ID, Owner: testActor.ID, Intent: domain.IntentDraft{Goal: "Decide"}})
	check(err)
	ask, err := svc.OpenAsk(ctx, testActor, kernel.AskRequest{Kind: domain.AskFieldAcceptance, Addressee: testActor.ID, DossierIDs: []domain.ID{d.ID}, Question: "Ready?", Options: []string{"yes", "no"}})
	check(err)
	repo, err := svc.RegisterRepository(ctx, testActor, t.TempDir())
	check(err)
	runGit(t, repo.Root, "init", "-b", "topic")
	runGit(t, repo.Root, "commit", "--allow-empty", "-m", "change")
	scan, err := observer.NewGit(filepath.Join(home, casName)).Scan(ctx, repo)
	check(err)
	check(svc.Ingest(ctx, scan))
	claim := []string{"claim", "--ref", "refs/heads/topic", "--kr", string(kr.ID), "--goal", "Deliver"}
	for i, file := range []string{first, active} {
		run("", "", "l3", "switch", "--runtime", "alpha", "--expected-epoch", strconv.Itoa(i), "--new-session", file)
		raw, err := readTokenFile(file)
		check(err)
		_, proof, _ := strings.Cut(raw, ".")
		secrets = append(secrets, proof)
	}
	run("", active, "l3", "renew")
	run("", "", "okr", "prune")
	before, err := svc.Audit(ctx, store.AuditFilter{})
	check(err)
	commands := [][]string{renumber, prune, claim}
	for _, argv := range commands {
		run("stale", first, argv...)
		run("invalid", bad, argv...)
		run("local Unix socket", active, append([]string{"--server", "https://example.invalid", "--token-file", bad}, argv...)...)
		run("local Unix socket", active, append([]string{"--token-file", bad}, argv...)...)
	}
	run("stale", "", claim...)
	after, err := svc.Audit(ctx, store.AuditFilter{})
	check(err)
	if len(before) != len(after) {
		t.Fatal("rejected commands wrote events")
	}
	run("", "", renumber...)
	run("", "", prune...)
	for _, argv := range commands {
		run("", active, argv...)
	}

	// Session authority is limited to the local planning operations.
	answer := []string{"ask", "answer", "--ask", string(ask.ID), "--option", "yes"}
	body, err := json.Marshal(request{Args: answer, Directory: home})
	check(err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://teuet/command", bytes.NewReader(body))
	check(err)
	raw, err := readTokenFile(active)
	check(err)
	req.Header.Set("X-Teuet-L3-Session", raw)
	client := &http.Client{Transport: unixTransport(home)}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	check(err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("session used owner command: %d", resp.StatusCode)
	}
	run("", "", answer...)
}
