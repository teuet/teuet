package cli

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestRecallCommand(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := kernel.New(db, fixedClock{}, &testIDs{remaining: []domain.ID{"e1", "e2"}}, kernel.Config{}, nil, nil)
	server, err := api.NewServer(api.Config{Service: svc, LocalOwner: &testActor})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler(api.TransportUnix))
	defer httpServer.Close()
	run := func(args ...string) (string, error) {
		t.Helper()
		op, err := parseOperator(args)
		if err != nil {
			return "", err
		}
		var out bytes.Buffer
		err = runRemoteOperator(ctx, clientTarget{ClientConfig: api.ClientConfig{BaseURL: httpServer.URL}}, op, &out, false, dialCommand)
		return out.String(), err
	}
	if _, err := run("known", "add", "--expected-version", "0", "isolate_user_config stays on"); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{
		"IsolateUserConfig other": "isolate_user_config stays on [What holds now, k1",
		"absent":                  "nothing recorded about this",
	} {
		if got, err := run(append([]string{"recall", "--text"}, strings.Fields(args)...)...); err != nil || !strings.Contains(got, want) {
			t.Errorf("recall %s = %q, %v", args, got, err)
		}
	}
	for _, args := range [][]string{{"recall"}, {"recall", "--limit", "0", "word"}} {
		if _, err := run(args...); err == nil {
			t.Errorf("%v is accepted", args)
		}
	}
}
