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
)

func TestNodeRetireCLIAndViews(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(home, "retirement.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock, ids := fixedClock{}, localIDs{testActor.ID}
	svc := kernel.New(db, clock, ids, kernel.NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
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
	if out := run(0, "node", "retire", retiringID, "--reason", "empty registration"); !strings.Contains(out, retiringID+" retired") {
		t.Fatalf("retirement output = %q", out)
	}
	if _, err := svc.AuthenticateToken(ctx, retiring.TokenHash); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("idle node token authentication = %v, want ErrForbidden", err)
	}
	for _, view := range []string{"now", "team"} {
		if out := run(0, view); strings.Contains(out, retiringID) || !strings.Contains(out, activeID) {
			t.Fatalf("%s should show only the active node, output = %q", view, out)
		}
		if out := run(0, view, "--all"); !strings.Contains(out, retiringID) || !strings.Contains(out, activeID) || !strings.Contains(out, "retired") {
			t.Fatalf("%s --all should show both nodes and mark retirement, output = %q", view, out)
		}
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
