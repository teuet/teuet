package cli

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestKnownCLIHelpAndRoundTrip(t *testing.T) {
	ctx := t.Context()

	// Help text states the scope in two lines.
	var helpOut, helpErr bytes.Buffer
	if code := Run(ctx, []string{"known", "--help"}, strings.NewReader(""), &helpOut, &helpErr); code != 0 {
		t.Fatalf("known --help exit=%d stderr=%s", code, helpErr.String())
	}
	lines := strings.Split(strings.TrimSpace(helpOut.String()), "\n")
	if len(lines) < 2 || !strings.Contains(lines[0], "true now") || !strings.Contains(lines[1], "repository") {
		t.Fatalf("known --help should state the scope in two lines, got:\n%s", helpOut.String())
	}

	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := kernel.New(db, fixedClock{}, &testIDs{remaining: []domain.ID{"e1", "e2", "e3", "e4", "e5", "e6"}}, kernel.Config{}, nil, nil)
	server, err := api.NewServer(api.Config{Service: svc, LocalOwner: &testActor})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler(api.TransportUnix))
	defer httpServer.Close()
	target := clientTarget{ClientConfig: api.ClientConfig{BaseURL: httpServer.URL}}

	run := func(args ...string) string {
		t.Helper()
		op, err := parseOperator(args)
		if err != nil {
			t.Fatalf("parseOperator(%v): %v", args, err)
		}
		var stdout bytes.Buffer
		if err := runRemoteOperator(ctx, target, op, &stdout, op.output == outputJSON, dialCommand); err != nil {
			t.Fatalf("runRemoteOperator(%v): %v", args, err)
		}
		return stdout.String()
	}

	// Empty show.
	if got := run("known", "--text"); !strings.Contains(got, "empty") {
		t.Fatalf("empty known = %q", got)
	}

	// Add v1.
	raw := run("known", "add", "--json", "--expected-version", "0", "Freeze schema changes until Monday")
	var page domain.KnownPage
	if err := json.Unmarshal([]byte(raw), &page); err != nil || page.Version != 1 || len(page.Entries) != 1 {
		t.Fatalf("add v1: %q err=%v", raw, err)
	}

	// Replace v1 entry with v2.
	replaced := run("known", "add", "--text", "--expected-version", "1", "--replaces", "k1", "--reason", "extended window", "Freeze schema changes until Tuesday")
	if !strings.Contains(replaced, "[k2]") || !strings.Contains(replaced, "Freeze schema changes until Tuesday") {
		t.Fatalf("replace v2 = %q", replaced)
	}

	// History lists v1 and v2.
	hist := run("known", "history", "--text")
	if !strings.Contains(hist, "v1") || !strings.Contains(hist, "v2") || !strings.Contains(hist, "extended window") {
		t.Fatalf("history = %q", hist)
	}

	// L3 brief carries the current space context.
	brief := run("l3", "brief", "--text")
	if !strings.Contains(brief, "Space context (what holds now, v2):") || !strings.Contains(brief, "Freeze schema changes until Tuesday") {
		t.Fatalf("l3 brief missing space context:\n%s", brief)
	}

	// Remove v3 leaves page empty.
	empty := run("known", "remove", "--text", "--expected-version", "2", "--reason", "window lifted", "k2")
	if !strings.Contains(empty, "empty") {
		t.Fatalf("remove v3 = %q, want empty", empty)
	}
}
