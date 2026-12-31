package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestAskRequestFromRefusalCommand(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := kernel.New(db, fixedClock{}, localIDs{"test"}, kernel.Config{}, nil, nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	obj, err := svc.CreateObjective(ctx, alice, "Cooperate", 1)
	if err != nil {
		t.Fatal(err)
	}
	krAlice, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Alice KR")
	if err != nil {
		t.Fatal(err)
	}
	aliceItem, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: krAlice.ID, Owner: alice.ID, Intent: domain.IntentDraft{Title: "Shared API", Goal: "Build shared API"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bob tries to change Alice's item via CLI and gets a refusal naming the request command.
	opBob := &operator{l0: svc, actor: bob, clock: fixedClock{}}
	_, err = runOperatorArgs(ctx, opBob, []string{"dossier", "retitle", string(aliceItem.ID), "--title", "Bob title"})
	if err == nil {
		t.Fatal("expected refusal when bob retitles alice's item")
	}
	start := strings.Index(err.Error(), "`teuet ")
	end := strings.LastIndex(err.Error(), "`")
	if start < 0 || end <= start+len("`teuet ") {
		t.Fatalf("refusal %q did not quote a teuet command", err.Error())
	}
	quoted := err.Error()[start+len("`teuet ") : end]
	// Substitute a concrete goal into the quoted command and run it directly.
	quoted = strings.Replace(quoted, `"..."`, `"Add pagination"`, 1)
	args := append(splitQuotedArgs(quoted), "--action-token", "pagination")
	res, err := runOperatorArgs(ctx, opBob, args)
	if err != nil {
		t.Fatalf("running refusal command %v failed: %v", args, err)
	}
	ask, ok := res.data.(domain.Ask)
	if !ok || ask.Addressee != alice.ID || ask.State != domain.AskOpen {
		t.Fatalf("unexpected result from refusal command: %#v", res.data)
	}
	if !strings.Contains(res.text, "alice") || !strings.Contains(res.text, "bob") {
		t.Fatalf("output %q must name both people", res.text)
	}

	replay, err := runOperatorArgs(ctx, opBob, args)
	if err != nil {
		t.Fatal(err)
	}
	if replay.data.(domain.Ask).ID != ask.ID {
		t.Fatalf("retry returned %v, want %s", replay.data, ask.ID)
	}

	// Alice accepts with --kr and --goal change via CLI.
	opAlice := &operator{l0: svc, actor: alice, clock: fixedClock{}}
	ansRes, err := runOperatorArgs(ctx, opAlice, []string{
		"ask", "answer", "--ask", string(ask.ID), "--option", "accept",
		"--kr", string(krAlice.ID), "--goal", "Add cursor pagination",
		"--check", "go test ./api/...",
	})
	if err != nil {
		t.Fatalf("alice accept via CLI failed: %v", err)
	}
	if !strings.Contains(ansRes.text, "with changes") || !strings.Contains(ansRes.text, "Add cursor pagination") {
		t.Fatalf("accept output %q missing diff summary", ansRes.text)
	}
}

func runOperatorArgs(ctx context.Context, s *operator, args []string) (opResult, error) {
	parsed, err := parseOperator(args)
	if err != nil {
		return opResult{}, err
	}
	return parsed.run(ctx, s, "")
}

func splitQuotedArgs(cmd string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, r := range cmd {
		switch {
		case r == '"':
			inQuote = !inQuote
		case r == ' ' && !inQuote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
