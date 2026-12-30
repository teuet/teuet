package cli

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

func TestNodeRetireCLIAndViews(t *testing.T) {
	requireTestServer(t)
	ctx := t.Context()
	home := testutil.SocketDir(t)
	db, err := store.OpenSQLite(ctx, filepath.Join(home, "retirement.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock, ids := fixedClock{}, localIDs{testActor.ID}
	svc := kernel.New(db, clock, ids, kernel.Config{}, nil, nil)
	const humanToken = "human-fixture"
	_, err = svc.IssueToken(ctx, testActor, kernel.IssueTokenRequest{
		Principal: testActor, Owner: testActor.ID, TokenHash: api.TokenHash(humanToken),
	})
	if err != nil {
		t.Fatal(err)
	}
	register := func(token string) domain.Node {
		t.Helper()
		n, err := svc.RegisterNode(ctx, testActor, kernel.RegisterNodeRequest{TokenHash: api.TokenHash(token)})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	retiring := register("retiring-fixture")
	active := register("active-fixture")
	server, err := api.NewServer(api.Config{Service: svc, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler(api.TransportHTTP))
	t.Cleanup(httpServer.Close)
	tokenFile := filepath.Join(home, "human.token")
	if err := writePrivateLine(tokenFile, humanToken); err != nil {
		t.Fatal(err)
	}
	run := func(wantCode int, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		argv := append([]string{"--home", home, "--server", httpServer.URL, "--token-file", tokenFile, "--text"}, args...)
		if code := Run(ctx, argv, nil, &stdout, &stderr); code != wantCode {
			t.Fatalf("%v exited %d, want %d, stdout=%q stderr=%q", args, code, wantCode, &stdout, &stderr)
		}
		return stdout.String()
	}
	run(2, "node", "retire")
	retiringID, activeID := nodeDisplayID(retiring.ID), nodeDisplayID(active.ID)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	if _, err := svc.IssueToken(ctx, bob, kernel.IssueTokenRequest{
		Principal: bob, Owner: bob.ID, TokenHash: api.TokenHash("bob-fixture"),
	}); err != nil {
		t.Fatal(err)
	}
	var refusal bytes.Buffer
	args := []string{"--home", home, "--server", httpServer.URL, "--token-file", joinTokenFile(t, "bob-fixture"), "node", "retire", retiringID}
	want := "teuet: only the node owner or, for a lost node, the team owner can retire it. " +
		"Ask them to run `teuet node retire " + quoteJoinHome(retiringID) + "` with their own credentials\n"
	if code := Run(ctx, args, nil, &refusal, &refusal); code != 1 || refusal.String() != want {
		t.Errorf("retirement refusal exit=%d: %s", code, &refusal)
	}
	if out := run(0, "node", "retire", retiringID, "--reason", "empty registration"); !strings.Contains(out, retiringID+" retired") {
		t.Fatalf("retirement output = %q", out)
	}
	if _, err := svc.AuthenticateToken(ctx, retiring.TokenHash); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("idle node token authentication = %v, want ErrForbidden", err)
	}
	if out := run(0, "team"); strings.Contains(out, retiringID) || !strings.Contains(out, activeID) {
		t.Fatalf("team should show only the active node, output = %q", out)
	}
	if out := run(0, "team", "--all"); !strings.Contains(out, retiringID) || !strings.Contains(out, activeID) || !strings.Contains(out, "retired") {
		t.Fatalf("team --all should show both nodes and mark retirement, output = %q", out)
	}

	startTestWatcher(t, home, &operator{l0: svc, actor: testActor, clock: clock}, nil)
	var stdout, stderr bytes.Buffer
	if code := Run(ctx, []string{"--home", home, "node", "retire", string(active.ID)}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("local retirement exited %d, stdout=%q stderr=%q", code, &stdout, &stderr)
	}
	if _, err := svc.AuthenticateToken(ctx, active.TokenHash); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("locally retired node token authentication = %v, want ErrForbidden", err)
	}
}
