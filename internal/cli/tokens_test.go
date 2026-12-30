package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// TestInviteMintPrintsJoinURL covers the one-link team join: `token mint --invite` must print,
// alongside the raw token, a join URL of the form <server>/join#member=<member>&token=<token> so
// the invited person only needs to click one link, with the member it was minted for already in
// the fragment. Both stay in the fragment (never sent to the server, K5).
func TestInviteMintPrintsJoinURL(t *testing.T) {
	home := t.TempDir()
	tokenPath := filepath.Join(home, "bearer.token")
	if err := writePrivateLine(tokenPath, "bearer-fixture"); err != nil {
		t.Fatal(err)
	}
	const serverURL = "http://127.0.0.1:12345"
	fake := &teamClientFake{}
	dial := func(cfg api.ClientConfig) (commandClient, error) {
		if cfg.BaseURL != serverURL || cfg.Token != "bearer-fixture" {
			t.Fatalf("wrong target: %+v", cfg)
		}
		return fake, nil
	}
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		argv := append([]string{"--home", home, "--server", serverURL, "--token-file", tokenPath}, args...)
		if code := runCLI(t.Context(), argv, &stdout, &stderr, dial, watchDeps{}, nil); code != 0 {
			t.Fatalf("%v exit=%d stdout=%q stderr=%q", args, code, &stdout, &stderr)
		}
		return stdout.String()
	}

	out := run("token", "mint", "--invite", "--member", "member-1")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("want a token line and a join line, got %q", out)
	}
	rawToken, joinLine := lines[0], lines[1]
	wantJoin := "join: " + serverURL + "/join#member=member-1&token=" + rawToken
	if joinLine != wantJoin {
		t.Fatalf("join line = %q, want %q", joinLine, wantJoin)
	}
	if api.TokenHash(rawToken) != fake.issue.TokenHash {
		t.Fatal("printed token does not match the hash sent to the server")
	}
	if !fake.issue.Scope.InviteOnly || fake.issue.Owner != "member-1" {
		t.Fatalf("invite request malformed: %+v", fake.issue)
	}

	var minted struct {
		Token   string `json:"token"`
		JoinURL string `json:"join_url"`
	}
	if err := json.Unmarshal([]byte(run("token", "mint", "--invite", "--member", "member-1", "--json")), &minted); err != nil {
		t.Fatal(err)
	}
	if minted.JoinURL != serverURL+"/join#member=member-1&token="+minted.Token {
		t.Fatalf("json join_url = %q for token %q", minted.JoinURL, minted.Token)
	}

	// A non-invite mint carries no join URL: it isn't a single-use team invite.
	out = run("token", "mint", "--kind", "viewer", "--principal", "viewer-1")
	if strings.Contains(out, "join:") {
		t.Fatalf("a non-invite mint printed a join URL: %q", out)
	}
}

type readyWriter struct {
	once sync.Once
	ch   chan struct{}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.ch) })
	return len(p), nil
}

// TestLocalInviteMintPrintsJoinURL verifies that `teuet token mint --invite` run directly on the
// server host over its local Unix socket (without --server) still prints `join: <public-url>/join#...`
// using the listen or --cas-url public URL recorded by `teuet serve`.
func TestLocalInviteMintPrintsJoinURL(t *testing.T) {
	requireTestServer(t)
	for _, tc := range []struct {
		name      string
		extraArgs []string
		wantBase  string // empty means match the ephemeral listen URL
	}{
		{name: "listen address", extraArgs: nil},
		{name: "explicit cas-url", extraArgs: []string{"--cas-url", "https://fleet.example.com"}, wantBase: "https://fleet.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := testutil.SocketDir(t)
			if err := initialize(t.Context(), home, testActor.ID, store.OpenSQLite); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"--listen", "127.0.0.1:0", "--interval", "1h"}, tc.extraArgs...)
			cfg, err := parseWatchArgs("serve", args)
			if err != nil {
				t.Fatal(err)
			}
			deps := defaultWatchDeps()
			baseHandler := deps.handler
			var publicURL string
			deps.handler = func(apiCfg api.Config) (func(api.TransportKind) http.Handler, error) {
				publicURL = apiCfg.PublicURL
				return baseHandler(apiCfg)
			}
			ready := &readyWriter{ch: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			var watchErr error
			go func() {
				watchErr = watch(ctx, home, cfg, ready, deps)
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
				if watchErr != nil && !t.Failed() {
					t.Errorf("watch exit: %v", watchErr)
				}
			})
			select {
			case <-done:
				t.Fatalf("watch exited before listening: %v", watchErr)
			case <-ready.ch:
			case <-time.After(testcmd.WaitTimeout):
				t.Fatal("watch did not start")
			}

			wantBase := tc.wantBase
			if wantBase == "" {
				wantBase = publicURL
			}
			if wantBase == "" || !strings.HasPrefix(wantBase, "http") {
				t.Fatalf("expected recorded HTTP(S) base URL, got %q", wantBase)
			}

			run := func(cliArgs ...string) string {
				t.Helper()
				var stdout, stderr bytes.Buffer
				argv := append([]string{"--home", home}, cliArgs...)
				if code := runCLI(t.Context(), argv, &stdout, &stderr, dialCommand, watchDeps{}, nil); code != 0 {
					t.Fatalf("%v exit=%d stdout=%q stderr=%q", cliArgs, code, &stdout, &stderr)
				}
				return stdout.String()
			}

			out := run("token", "mint", "--invite", "--member", "member-1")
			lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
			if len(lines) != 2 {
				t.Fatalf("want a token line and a join line over Unix socket, got %q", out)
			}
			rawToken, joinLine := lines[0], lines[1]
			wantJoin := "join: " + wantBase + "/join#member=member-1&token=" + rawToken
			if joinLine != wantJoin {
				t.Fatalf("join line = %q, want %q", joinLine, wantJoin)
			}

			var minted struct {
				Token   string `json:"token"`
				JoinURL string `json:"join_url"`
			}
			if err := json.Unmarshal([]byte(run("token", "mint", "--invite", "--member", "member-1", "--json")), &minted); err != nil {
				t.Fatal(err)
			}
			if minted.JoinURL != wantBase+"/join#member=member-1&token="+minted.Token {
				t.Fatalf("json join_url = %q for token %q, want base %q", minted.JoinURL, minted.Token, wantBase)
			}
		})
	}
}
