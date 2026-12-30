package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/store"
)

func TestInviteOnServerUsesPublicURL(t *testing.T) {
	home := newTestLedgerHome(t)
	const publicURL = "https://fleet.example.invalid"
	cfg, err := parseWatchArgs("serve", []string{"--listen", "127.0.0.1:0", "--cas-url", publicURL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	deps := defaultWatchDeps()
	newHandler := deps.handler
	ready := make(chan struct{})
	deps.handler = func(cfg api.Config) (func(api.TransportKind) http.Handler, error) {
		handler, err := newHandler(cfg)
		close(ready)
		return handler, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- watch(ctx, home, cfg, io.Discard, deps) }()
	t.Cleanup(func() {
		cancel()
		if err := receive(t, done); err != nil {
			t.Error(err)
		}
	})
	receive(t, ready)

	var out, errs strings.Builder
	args := []string{"--home", home, "--json", "invite", "carol"}
	if code := Run(t.Context(), args, nil, &out, &errs); code != 0 {
		t.Fatalf("invite exit = %d: %s", code, errs.String())
	}
	var made invitation
	if err := json.Unmarshal([]byte(out.String()), &made); err != nil {
		t.Fatal(err)
	}
	prefix := publicURL + "/join#member=carol&token="
	if !strings.HasPrefix(made.Link, prefix) || len(made.Link) == len(prefix) {
		t.Fatalf("invite link must start with %s and contain a token", prefix)
	}
}

func TestInvitePrintsOneTextAndKeepsTheSecretOutOfTheLedger(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	verified := false
	svc := kernel.New(db, fixedClock{}, &relayedSeqIDs{}, kernel.Config{
		VerifyMessage: func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return verified, nil },
	}, nil, nil)
	tokens := map[domain.PrincipalKind]string{}
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	for _, kind := range []domain.PrincipalKind{domain.PrincipalHuman, domain.PrincipalL3} {
		raw := "alice-secret-" + string(kind)
		if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{
			Principal: domain.Principal{ID: alice.ID, Kind: kind}, Owner: alice.ID, TokenHash: api.TokenHash(raw),
		}); err != nil {
			t.Fatal(err)
		}
		tokens[kind] = joinTokenFile(t, raw)
	}
	server, err := api.NewServer(api.Config{Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer web.Close()
	run := func(kind domain.PrincipalKind, wantCode int, args ...string) string {
		t.Helper()
		var out, errs strings.Builder
		code := Run(ctx, append([]string{"--server", web.URL, "--token-file", tokens[kind]}, args...), strings.NewReader(""), &out, &errs)
		if code != wantCode {
			t.Fatalf("%v exit = %d, want %d: %s", args, code, wantCode, errs.String())
		}
		return out.String() + errs.String()
	}

	var made invitation
	if err := json.Unmarshal([]byte(run(domain.PrincipalHuman, 0, "--json", "invite", "carol")), &made); err != nil {
		t.Fatal(err)
	}
	link, secret, ok := strings.Cut(made.Link, "&token=")
	if !ok || secret == "" || link != web.URL+"/join#member=carol" || !made.SingleUse || made.ExpiresAt == nil {
		t.Fatalf("invitation = %+v", made)
	}
	if !strings.HasSuffix(made.UnixCommand, "install.sh | sh -s -- --join '"+made.Link+"'") ||
		!strings.HasSuffix(made.WindowsCommand, "install.ps1'))) -Join '"+made.Link+"'") {
		t.Fatalf("commands = %q and %q", made.UnixCommand, made.WindowsCommand)
	}

	words := []string{"--text", "invite", "dave", "--on-behalf-of", "alice", "--source-msg-id", "m1", "--quote", "Invite dave"}
	if got := run(domain.PrincipalL3, 1, words...); !strings.Contains(got, "run the same command as a person") {
		t.Fatalf("refusal does not name the way out: %s", got)
	}
	verified = true
	text := run(domain.PrincipalL3, 0, words...)
	for _, want := range []string{"/join#member=dave&token=", "--join '", "-Join '", "works once", "UTC", "On a shared machine, run teuet join alone and paste the link"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}

	for _, quote := range []string{"Invite erin like " + made.Link, "Invite erin like " + secret} {
		got := run(domain.PrincipalL3, 1, "invite", "erin", "--on-behalf-of", "alice", "--source-msg-id", "m2", "--quote", quote)
		if !strings.Contains(got, "the quote holds an invitation link") || strings.Contains(got, secret) {
			t.Fatal("a quote with an invitation must be refused without repeating it")
		}
	}

	list := run(domain.PrincipalL3, 0, "--text", "invite", "list") + run(domain.PrincipalHuman, 0, "--json", "invite", "list")
	if !strings.Contains(list, "carol made ") || !strings.Contains(list, "dave made ") {
		t.Fatalf("list = %s", list)
	}
	list += run(domain.PrincipalL3, 0, "--json", "invite", "revoke", "carol")
	home := t.TempDir()
	var out strings.Builder
	args := []string{"--home", home, "join", made.Link, "--runtime", "fake=adapter"}
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})
	if code := runCLI(ctx, args, &out, &out, dialCommand, watchDeps{}, discover); code == 0 ||
		!strings.Contains(out.String(), "revoked") || !strings.Contains(out.String(), "new invitation") ||
		!strings.Contains(out.String(), "teuet --home "+quoteJoinHome(home)+" join") || strings.Contains(out.String(), secret) {
		t.Errorf("revoked link exit=%d: %s", code, &out)
	}
	if again := run(domain.PrincipalHuman, 1, "invite", "revoke", "carol"); !strings.Contains(again, "no unused invitation for carol") {
		t.Fatalf("second revoke = %s", again)
	}
	if strings.Contains(list, secret) || strings.Contains(list, string(api.TokenHash(secret))) {
		t.Fatal("list or revoke shows the secret or its digest")
	}
	files, err := filepath.Glob(filepath.Join(dir, "ledger.db*"))
	if err != nil {
		t.Fatal(err)
	}
	var ledger []byte
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		ledger = append(ledger, data...)
	}
	if strings.Contains(string(ledger), secret) || !strings.Contains(string(ledger), string(api.TokenHash(secret))) {
		t.Fatal("the ledger must hold the digest of the invitation and not its secret")
	}
}
