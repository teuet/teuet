package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestCLIRelayedGoalsRemoteSupervisorAndRevert(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	var verifyAllow bool
	cfg := kernel.Config{
		VerifyMessage: func(_ context.Context, human domain.ID, msg, quote string, _ time.Time) (bool, error) {
			return verifyAllow && human == alice.ID && msg == "msg-42" && quote == "Ship release", nil
		},
	}
	svc := kernel.New(db, fixedClock{}, &relayedSeqIDs{}, cfg, nil, nil)
	if _, err := svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID}); err != nil {
		t.Fatal(err)
	}
	const aliceTok = "alice-human-secret-token"
	const l3Tok = "alice-l3-secret-token"
	if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{
		Principal: alice, Owner: alice.ID, TokenHash: api.TokenHash(aliceTok),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{
		Principal: aliceL3, Owner: alice.ID, TokenHash: api.TokenHash(l3Tok),
	}); err != nil {
		t.Fatal(err)
	}

	server, err := api.NewServer(api.Config{Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer httpSrv.Close()

	writeTok := func(name, tok string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	aliceTokFile := writeTok("alice.token", aliceTok)
	l3TokFile := writeTok("alice-l3.token", l3Tok)

	runRemote := func(mode, tokenFile string, args ...string) (string, string, int) {
		var out, errBuf strings.Builder
		full := append([]string{mode, "--server", httpSrv.URL, "--token-file", tokenFile}, args...)
		code := Run(ctx, full, strings.NewReader(""), &out, &errBuf)
		return out.String(), errBuf.String(), code
	}

	extractRevertID := func(out string) string {
		t.Helper()
		const prefix = "To take it back: teuet okr revert "
		idx := strings.Index(out, prefix)
		if idx < 0 {
			t.Fatalf("missing revert command in:\n%s", out)
		}
		return strings.TrimSpace(out[idx+len(prefix):])
	}

	const wantHint = "run the same command as a person without --on-behalf-of, --source-msg-id and --quote"

	// 1. Unverified remote supervisor -> refused naming the reason and how a person runs it.
	verifyAllow = false
	_, errText, code := runRemote("--text", l3TokFile, "objective", "add", "--title", "Ship release", "--priority", "1",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release")
	if code == 0 || !strings.Contains(errText, "the check did not confirm that this person wrote the quoted message") || !strings.Contains(errText, wantHint) {
		t.Fatalf("unverified refusal = (%d, %q), want unconfirmed reason and %q", code, errText, wantHint)
	}

	// 2. Emergency refused for supervisor naming reason and how a person runs it.
	verifyAllow = true
	_, errText, code = runRemote("--text", l3TokFile, "objective", "add", "--title", "Urgent", "--emergency",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release")
	if code == 0 || !strings.Contains(errText, "emergency objective stays with the person") || !strings.Contains(errText, wantHint) {
		t.Fatalf("emergency refusal = (%d, %q), want reason and hint", code, errText)
	}

	// 3. Verified remote supervisor adds Objective (JSON output carries event_id and tell) and edits it (text output).
	createJSON, errText, code := runRemote("--json", l3TokFile, "objective", "add", "--title", "Ship release", "--priority", "1",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release")
	if code != 0 {
		t.Fatalf("verified objective add (%d): %s", code, errText)
	}
	var createPayload struct {
		ID      domain.ID `json:"id"`
		EventID domain.ID `json:"event_id"`
		Tell    string    `json:"tell"`
	}
	if err := json.Unmarshal([]byte(createJSON), &createPayload); err != nil {
		t.Fatalf("decode create JSON %q: %v", createJSON, err)
	}
	if createPayload.EventID == "" || !strings.Contains(createPayload.Tell, "Tell alice:") ||
		!strings.Contains(createPayload.Tell, "teuet okr revert "+string(createPayload.EventID)) {
		t.Fatalf("unexpected JSON create payload: %+v", createPayload)
	}

	editOut, errText, code := runRemote("--text", l3TokFile, "objective", "edit", "O1", "--title", "Ship release v2",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release")
	if code != 0 {
		t.Fatalf("verified objective edit (%d): %s", code, errText)
	}
	editEventID := extractRevertID(editOut)
	if editEventID == string(createPayload.EventID) {
		t.Fatalf("expected distinct event IDs for create and edit, both got %q", editEventID)
	}

	krJSON, errText, code := runRemote("--json", l3TokFile, "kr", "add", "--objective", "O1", "--title", "Cut tag",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release")
	if code != 0 {
		t.Fatalf("verified kr add (%d): %s", code, errText)
	}
	var krPayload struct {
		EventID domain.ID `json:"event_id"`
		Tell    string    `json:"tell"`
	}
	if err := json.Unmarshal([]byte(krJSON), &krPayload); err != nil {
		t.Fatalf("decode kr JSON %q: %v", krJSON, err)
	}
	if krPayload.EventID == "" || !strings.Contains(krPayload.Tell, "teuet okr revert "+string(krPayload.EventID)) {
		t.Fatalf("unexpected kr JSON payload: %+v", krPayload)
	}

	// Taking back the earlier create event is refused because O1 was edited since.
	if _, errText, code = runRemote("--text", aliceTokFile, "okr", "revert", string(createPayload.EventID)); code == 0 || !strings.Contains(errText, "teuet objective edit O1") {
		t.Fatalf("revert superseded create = (%d, %q), want refusal naming teuet objective edit O1", code, errText)
	}

	// Taking back the last change (editEventID) succeeds; running it again says already taken back.
	out, errText, code := runRemote("--text", aliceTokFile, "okr", "revert", editEventID)
	if code != 0 || !strings.Contains(out, "reverted relayed goal change") {
		t.Fatalf("remote okr revert (%d, %q, %q)", code, out, errText)
	}
	if _, errText, code = runRemote("--text", aliceTokFile, "okr", "revert", editEventID); code == 0 || !strings.Contains(errText, "already taken back") {
		t.Fatalf("second revert = (%d, %q), want already taken back", code, errText)
	}
	// Taking back the untouched KR creation closes it.
	if _, errText, code = runRemote("--text", aliceTokFile, "okr", "revert", string(krPayload.EventID)); code != 0 {
		t.Fatalf("remote okr revert kr (%d): %s", code, errText)
	}

	// Same-value relay returns event_id and tell in both text and JSON.
	sameText, errText, code := runRemote("--text", l3TokFile, "objective", "edit", "O1", "--title", "Ship release",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release")
	if code != 0 {
		t.Fatalf("same-value objective edit text (%d): %s", code, errText)
	}
	if sameEvID := extractRevertID(sameText); sameEvID == "" || !strings.Contains(sameText, "Tell alice:") {
		t.Fatalf("same-value edit text missing event_id/tell:\n%s", sameText)
	}
	sameJSON, errText, code := runRemote("--json", l3TokFile, "objective", "priority", "--objective", "O1", "--priority", "1",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release")
	if code != 0 {
		t.Fatalf("same-value objective priority JSON (%d): %s", code, errText)
	}
	var samePayload struct {
		OK      bool      `json:"ok"`
		EventID domain.ID `json:"event_id"`
		Tell    string    `json:"tell"`
	}
	if err := json.Unmarshal([]byte(sameJSON), &samePayload); err != nil {
		t.Fatalf("decode same-value JSON %q: %v", sameJSON, err)
	}
	if !samePayload.OK || samePayload.EventID == "" || !strings.Contains(samePayload.Tell, "teuet okr revert "+string(samePayload.EventID)) {
		t.Fatalf("same-value JSON missing event_id/tell: %+v", samePayload)
	}

	// No verifier configured on a remote server -> refused naming missing message check and the hint.
	noVerDB, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "nover.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer noVerDB.Close()
	noVerSvc := kernel.New(noVerDB, fixedClock{}, &relayedSeqIDs{}, kernel.Config{}, nil, nil)
	if _, err := noVerSvc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := noVerSvc.IssueToken(ctx, alice, kernel.IssueTokenRequest{
		Principal: aliceL3, Owner: alice.ID, TokenHash: api.TokenHash(l3Tok),
	}); err != nil {
		t.Fatal(err)
	}
	noVerAPI, err := api.NewServer(api.Config{Service: noVerSvc})
	if err != nil {
		t.Fatal(err)
	}
	noVerHTTP := httptest.NewServer(noVerAPI.Handler(api.TransportHTTP))
	defer noVerHTTP.Close()
	var outBuf, noVerErr strings.Builder
	code = Run(ctx, []string{"--text", "--server", noVerHTTP.URL, "--token-file", l3TokFile,
		"objective", "add", "--title", "No check", "--priority", "1",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-42", "--quote", "Ship release"},
		strings.NewReader(""), &outBuf, &noVerErr)
	if code == 0 || !strings.Contains(noVerErr.String(), "no message check is set up on this server") || !strings.Contains(noVerErr.String(), wantHint) {
		t.Fatalf("no-verifier refusal = (%d, %q), want missing-check reason and %q", code, noVerErr.String(), wantHint)
	}
}

func TestCLIRelayedGoalsLocalExactEventRevert(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	svc := kernel.New(db, fixedClock{}, &relayedSeqIDs{}, kernel.Config{
		VerifyMessage: func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil },
	}, nil, nil)
	if _, err := svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{
		Principal: aliceL3, Owner: alice.ID, TokenHash: domain.Hash(strings.Repeat("c", 64)),
	}); err != nil {
		t.Fatal(err)
	}

	execOp := func(actor domain.Principal, args ...string) (opResult, error) {
		parsed, err := parseOperator(args)
		if err != nil {
			return opResult{}, err
		}
		return parsed.run(ctx, &operator{l0: svc, actor: actor}, "")
	}

	createRes, err := execOp(aliceL3, "objective", "add", "--title", "Local goal",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-1", "--quote", "Local goal")
	if err != nil {
		t.Fatalf("local objective add: %v", err)
	}
	editRes, err := execOp(aliceL3, "objective", "edit", "O1", "--title", "Local goal v2",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-1", "--quote", "Local goal")
	if err != nil {
		t.Fatalf("local objective edit: %v", err)
	}
	// JSON data and text carry the exact same event_id and tell line.
	rawEdit, err := json.Marshal(editRes.data)
	if err != nil {
		t.Fatal(err)
	}
	var editJSON struct {
		OK      bool      `json:"ok"`
		EventID domain.ID `json:"event_id"`
		Tell    string    `json:"tell"`
	}
	if err := json.Unmarshal(rawEdit, &editJSON); err != nil {
		t.Fatal(err)
	}
	if !editJSON.OK || editJSON.EventID == "" || !strings.HasSuffix(editRes.text, "\n"+editJSON.Tell) {
		t.Fatalf("text/JSON mismatch: text=%q json=%+v", editRes.text, editJSON)
	}

	const prefix = "To take it back: teuet okr revert "
	createEventID := strings.TrimSpace(createRes.text[strings.Index(createRes.text, prefix)+len(prefix):])
	// Reverting create is refused because edit came after it.
	if _, err := execOp(alice, "okr", "revert", createEventID); err == nil || !strings.Contains(err.Error(), "teuet objective edit O1") {
		t.Fatalf("local revert superseded create: got %v, want refusal", err)
	}
	// Reverting the last change (edit) succeeds; repeating it says already taken back.
	if _, err := execOp(alice, "okr", "revert", string(editJSON.EventID)); err != nil {
		t.Fatalf("local revert edit: %v", err)
	}
	if _, err := execOp(alice, "okr", "revert", string(editJSON.EventID)); err == nil || !strings.Contains(err.Error(), "already taken back") {
		t.Fatalf("local second revert: got %v, want already taken back", err)
	}

	// Saving an existing goal alias via `alias set` blocks taking back an earlier relayed title edit.
	if _, err := execOp(alice, "alias", "set", "--kind", "objective", "--target", "O1", "--alias", "local-goal"); err != nil {
		t.Fatalf("initial alias set: %v", err)
	}
	edit2Res, err := execOp(aliceL3, "objective", "edit", "O1", "--title", "Local goal v3",
		"--on-behalf-of", "alice", "--source-msg-id", "msg-1", "--quote", "Local goal")
	if err != nil {
		t.Fatalf("second relayed objective edit: %v", err)
	}
	edit2EventID := strings.TrimSpace(edit2Res.text[strings.Index(edit2Res.text, prefix)+len(prefix):])
	if _, err := execOp(alice, "alias", "set", "--kind", "objective", "--target", "O1", "--alias", "local-goal"); err != nil {
		t.Fatalf("same-value alias set: %v", err)
	}
	if _, err := execOp(alice, "okr", "revert", edit2EventID); err == nil || !strings.Contains(err.Error(), "teuet objective edit O1") {
		t.Fatalf("revert after same-value alias set: got %v, want refusal naming edit command", err)
	}
}

type relayedSeqIDs struct{ n int }

func (s *relayedSeqIDs) NewID() domain.ID {
	s.n++
	return domain.ID(fmt.Sprintf("id-rg-%03d", s.n))
}
