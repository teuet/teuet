package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

type pushedNote struct {
	tier domain.InboxTier
	text string
}

func openKnownSQLite(t *testing.T) (store.Store, Service, *manualClock, *[]pushedNote) {
	t.Helper()
	db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "known.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock := &manualClock{at: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	var pushed []pushedNote
	var mu sync.Mutex
	cfg := Config{
		LocalOwner: "alice",
		Notifier: func(_ context.Context, tier domain.InboxTier, text string) (bool, string, error) {
			mu.Lock()
			pushed = append(pushed, pushedNote{tier: tier, text: text})
			mu.Unlock()
			return true, "", nil
		},
	}
	svc := New(db, clock, &sequentialIDs{}, cfg, nil, nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	for _, m := range []UpsertMemberRequest{
		{MemberID: "alice", Timezone: "UTC"},
		{MemberID: "bob", Timezone: "UTC"},
	} {
		if _, err := svc.UpsertMember(t.Context(), alice, m); err != nil {
			t.Fatalf("UpsertMember %s: %v", m.MemberID, err)
		}
	}
	for _, tok := range []IssueTokenRequest{
		{Principal: domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}, Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("alice-l3-tok"))},
		{Principal: domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}, Owner: bob.ID, TokenHash: domain.SHA256Hex([]byte("bob-l3-tok"))},
	} {
		issuer := domain.Principal{ID: tok.Owner, Kind: domain.PrincipalHuman}
		if _, err := svc.IssueToken(t.Context(), issuer, tok); err != nil {
			t.Fatalf("IssueToken %s: %v", tok.Principal.ID, err)
		}
	}
	return db, svc, clock, &pushed
}

func createKnownFixtureItem(t *testing.T, svc Service) domain.ID {
	t.Helper()
	ctx := t.Context()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	obj, err := svc.CreateObjective(ctx, alice, "Release 1.0", 0)
	if err != nil {
		t.Fatalf("CreateObjective: %v", err)
	}
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Keep tests green")
	if err != nil {
		t.Fatalf("CreateKeyResult: %v", err)
	}
	dos, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Investigate flaky runner"},
	})
	if err != nil {
		t.Fatalf("CreateDossier: %v", err)
	}
	return dos.ID
}

func TestKnownConcurrentAdd(t *testing.T) {
	ctx := t.Context()
	_, svc, _, _ := openKnownSQLite(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}

	start := make(chan struct{})
	type res struct {
		page domain.KnownPage
		err  error
	}
	results := make(chan res, 2)
	for _, tc := range []struct {
		actor domain.Principal
		text  string
	}{
		{alice, "Freeze migrations until release cut"},
		{bob, "Staging DB resets nightly at 02:00 UTC"},
	} {
		go func() {
			<-start
			page, err := svc.KnownMutate(ctx, tc.actor, KnownMutationRequest{
				Action: "add", ExpectedVersion: ptr(0), Text: tc.text,
			})
			results <- res{page, err}
		}()
	}
	close(start)
	r1, r2 := <-results, <-results
	var wins, conflicts int
	for _, r := range []res{r1, r2} {
		switch {
		case r.err == nil && r.page.Version == 1:
			wins++
		case errors.Is(r.err, store.ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected concurrent result: page=%+v err=%v", r.page, r.err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent adds: wins=%d conflicts=%d, want 1 and 1", wins, conflicts)
	}
	// Re-reading and retrying with expected_version=1 succeeds.
	page, err := svc.KnownMutate(ctx, bob, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), Text: "Second entry after conflict",
	})
	if err != nil || page.Version != 2 || len(page.Entries) != 2 {
		t.Fatalf("retry add: page=%+v err=%v", page, err)
	}
}

func TestKnownSizeLimitAndChinese(t *testing.T) {
	ctx := t.Context()
	_, svc, _, _ := openKnownSQLite(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}

	// Fill with Chinese text (3 bytes per rune): 900 runes = 2700 bytes, fits under 3072.
	zhFit := strings.Repeat("限", 900)
	page, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(0), Text: zhFit,
	})
	if err != nil {
		t.Fatalf("Chinese entry under 3 KB failed: %v", err)
	}
	if page.Bytes <= 2700 || page.Bytes > domain.KnownMaxBytes {
		t.Fatalf("page.Bytes = %d, want in (2700, %d]", page.Bytes, domain.KnownMaxBytes)
	}

	// Adding another 200 Chinese runes (600 bytes) exceeds 3072 bytes: must refuse with size and hint, nothing cut.
	zhOver := strings.Repeat("禁", 200)
	_, err = svc.KnownMutate(ctx, alice, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), Text: zhOver,
	})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "remove or shorten something first") {
		t.Fatalf("over-limit Chinese write err = %v, want ErrInvalid with 'remove or shorten something first'", err)
	}
	// Existing page is untouched.
	after, err := svc.KnownShow(ctx)
	if err != nil || after.Version != 1 || len(after.Entries) != 1 || after.Entries[0].Text != zhFit {
		t.Fatalf("page modified after refused write: %+v err=%v", after, err)
	}
}

func TestKnownPersonVerificationAndSupervisorRemoval(t *testing.T) {
	ctx := t.Context()
	_, svc, _, pushed := openKnownSQLite(t)
	s := svc.(*service)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	bobL3 := domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}

	// 1. Unverified person entry by supervisor is refused when no verifier is set.
	_, err := svc.KnownMutate(ctx, aliceL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(0), Text: "Do not touch billing schema",
		Source: domain.KnownSourcePerson, Whose: "alice", SourceMsgID: "msg-1", Quote: "Do not touch billing schema",
	})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "supervisor conclusion") {
		t.Fatalf("unverified person entry without verifier = %v, want ErrInvalid suggesting supervisor conclusion", err)
	}

	// 2. Configure verifier: wrong msg fails, matching msg succeeds.
	s.cfg.VerifyMessage = func(_ context.Context, human domain.ID, msgID, quote string, _ time.Time) (bool, error) {
		return human == "alice" && msgID == "msg-ok" && quote == "Keep API v1 frozen", nil
	}
	if _, err := svc.KnownMutate(ctx, aliceL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(0), Text: "Keep API v1 frozen",
		Source: domain.KnownSourcePerson, Whose: "alice", SourceMsgID: "msg-bad", Quote: "Keep API v1 frozen",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unverified msg err = %v, want ErrInvalid", err)
	}
	page, err := svc.KnownMutate(ctx, aliceL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(0), Text: "Keep API v1 frozen",
		Source: domain.KnownSourcePerson, Whose: "alice", SourceMsgID: "msg-ok", Quote: "Keep API v1 frozen",
	})
	if err != nil || page.Version != 1 || page.Entries[0].Source != domain.KnownSourcePerson || page.Entries[0].Whose != "alice" {
		t.Fatalf("verified person entry: page=%+v err=%v", page, err)
	}

	// 3. Supervisor conclusion requires --item naming an existing item (no verifier needed).
	itemID := createKnownFixtureItem(t, svc)
	if _, err := svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), Text: "CI runner 3 is flaky on race tests",
		Source: domain.KnownSourceSupervisor,
	}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "--item") {
		t.Fatalf("supervisor conclusion without --item err = %v, want ErrInvalid naming --item", err)
	}
	missing := domain.ID("dos-missing")
	if _, err := svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), Text: "CI runner 3 is flaky on race tests",
		Source: domain.KnownSourceSupervisor, DossierID: &missing,
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("supervisor conclusion with missing item err = %v, want ErrNotFound", err)
	}
	page, err = svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), Text: "CI runner 3 is flaky on race tests",
		Source: domain.KnownSourceSupervisor, DossierID: &itemID,
	})
	if err != nil || page.Version != 2 || page.Entries[1].Source != domain.KnownSourceSupervisor {
		t.Fatalf("supervisor conclusion: page=%+v err=%v", page, err)
	}

	// 4. Another member's supervisor (bob-l3) cannot remove alice's person entry without a reason.
	if _, err := svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "remove", ExpectedVersion: ptr(2), EntryID: "k1",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("remove without reason err = %v, want ErrInvalid", err)
	}

	// 5. With a reason, bob-l3 can remove it, and alice is notified + sees it in brief + Activity shows it.
	page, err = svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "remove", ExpectedVersion: ptr(2), EntryID: "k1", Reason: "API v1 freeze ended after release",
	})
	if err != nil || page.Version != 3 || len(page.Entries) != 1 {
		t.Fatalf("remove with reason: page=%+v err=%v", page, err)
	}
	if len(*pushed) == 0 || !strings.Contains((*pushed)[0].text, "API v1 freeze ended") {
		t.Fatalf("expected notification to alice with reason, got %+v", *pushed)
	}
	// Audit row for the push names alice as addressee.
	pushRows, err := svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventInboxPushRequested}})
	if err != nil || len(pushRows) == 0 {
		t.Fatalf("expected EventInboxPushRequested audit row, got %+v err=%v", pushRows, err)
	}

	// Alice's brief carries the current known page AND bob-l3's recent change.
	brief, err := svc.L3Brief(ctx, alice, "")
	if err != nil {
		t.Fatalf("L3Brief: %v", err)
	}
	if brief.Known == nil || brief.Known.Version != 3 {
		t.Fatalf("brief.Known = %+v, want v3", brief.Known)
	}
	if len(brief.RecentKnownChanges) == 0 || brief.RecentKnownChanges[0].Author.ID != "bob-l3" ||
		!strings.Contains(brief.RecentKnownChanges[0].Reason, "API v1 freeze ended") {
		t.Fatalf("brief.RecentKnownChanges = %+v, want bob-l3 removal with reason", brief.RecentKnownChanges)
	}

	// Activity (TeamView.Decisions) carries a line with who, what, and why.
	team, err := svc.TeamView(ctx, TeamFilter{})
	if err != nil {
		t.Fatalf("TeamView: %v", err)
	}
	found := false
	for _, d := range team.Decisions.Items {
		if d.Kind == "known" && d.Actor == "bob-l3" && len(d.Items) > 0 && strings.Contains(d.Items[0].Text, "API v1 freeze ended") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected Activity line for bob-l3 known removal, got %+v", team.Decisions.Items)
	}

	// History shows the relayed person's quote and message ID next to the text on both add and remove.
	hist, err := svc.KnownHistory(ctx)
	if err != nil || len(hist) != 3 {
		t.Fatalf("KnownHistory = %+v (err=%v), want 3 versions", hist, err)
	}
	for _, idx := range []int{0, 2} {
		if !strings.Contains(hist[idx].Diff, "msg-ok") || !strings.Contains(hist[idx].Diff, `"Keep API v1 frozen"`) {
			t.Fatalf("history[%d] missing relayed quote/msgID: %q", idx, hist[idx].Diff)
		}
	}
}

func TestKnownReplaceAndHistory(t *testing.T) {
	ctx := t.Context()
	_, svc, _, _ := openKnownSQLite(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}

	if _, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{Action: "add", ExpectedVersion: ptr(0), Text: "First rule"}); err != nil {
		t.Fatalf("add v1: %v", err)
	}
	replaced, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), ReplacesID: "k1", Text: "Updated rule", Reason: "clarify",
	})
	if err != nil || replaced.Version != 2 || len(replaced.Entries) != 1 || replaced.Entries[0].ID != "k2" || replaced.Entries[0].Text != "Updated rule" {
		t.Fatalf("replace v2: %+v err=%v", replaced, err)
	}
	if _, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{Action: "remove", ExpectedVersion: ptr(2), EntryID: "k2", Reason: "obsolete"}); err != nil {
		t.Fatalf("remove v3: %v", err)
	}
	// edit and restore are removed in favor of immutable entries + add --replaces.
	for _, action := range []string{"edit", "restore"} {
		if _, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{Action: action, ExpectedVersion: ptr(3)}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("action %q = %v, want ErrInvalid", action, err)
		}
	}
	history, err := svc.KnownHistory(ctx)
	if err != nil || len(history) != 3 {
		t.Fatalf("history = %+v (err=%v), want 3 versions", history, err)
	}
	if history[1].Action != "add" || !strings.Contains(history[1].Diff, "replaced k1 with [k2]") || history[1].Author.ID != "alice" {
		t.Fatalf("history[1] = %+v", history[1])
	}
}

func TestKnownSecretRefused(t *testing.T) {
	ctx := t.Context()
	_, svc, _, _ := openKnownSQLite(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}

	for _, secret := range []string{
		"Use key -----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----",
		"Token is ghp_1234567890abcdef1234567890abcdef1234",
	} {
		if _, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{
			Action: "add", ExpectedVersion: ptr(0), Text: secret,
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("secret %q: err = %v, want ErrInvalid", secret, err)
		}
	}
}

func TestKnownWorkerForbiddenAndNoPage(t *testing.T) {
	ctx := t.Context()
	_, svc, _, _ := openKnownSQLite(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	worker := domain.Principal{ID: "run-1", Kind: domain.PrincipalRun}
	node := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}

	// Empty / no page.
	page, err := svc.KnownShow(ctx)
	if err != nil || page.Version != 0 || len(page.Entries) != 0 || page.Bytes != 0 {
		t.Fatalf("empty KnownShow = %+v err=%v", page, err)
	}
	if rendered := domain.RenderKnown(page); rendered != "" {
		t.Fatalf("RenderKnown(empty) = %q, want empty", rendered)
	}
	board, err := svc.BoardView(ctx)
	if err != nil || board.Known != nil {
		t.Fatalf("empty BoardView.Known = %+v err=%v, want nil", board.Known, err)
	}
	brief, err := svc.L3Brief(ctx, alice, "")
	if err != nil || brief.Known != nil {
		t.Fatalf("empty L3Brief.Known = %+v err=%v, want nil", brief.Known, err)
	}

	// Workers and nodes may not write.
	for _, actor := range []domain.Principal{worker, node} {
		if _, err := svc.KnownMutate(ctx, actor, KnownMutationRequest{
			Action: "add", ExpectedVersion: ptr(0), Text: "Should fail",
		}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("KnownMutate(%s) = %v, want ErrForbidden", actor.Kind, err)
		}
	}

	// Reserved space:known cannot be touched via L3JournalSet or L3JournalShow or UpsertMember.
	if _, err := svc.L3JournalSet(ctx, alice, L3JournalRequest{
		Owner: domain.KnownMemberID, Content: "hack", ExpectedVersion: ptr(0),
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("L3JournalSet(space:known) = %v, want ErrForbidden", err)
	}
	if _, err := svc.L3JournalShow(ctx, alice, domain.KnownMemberID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("L3JournalShow(space:known) = %v, want ErrForbidden", err)
	}
	if _, err := svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: domain.KnownMemberID, Timezone: "UTC"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpsertMember(space:known) = %v, want ErrInvalid", err)
	}
}

func TestKnownReplaceAttributionVerification(t *testing.T) {
	ctx := t.Context()
	_, svc, _, pushed := openKnownSQLite(t)
	s := svc.(*service)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bobL3 := domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}

	// Alice adds an entry in her own name.
	page, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(0), Text: "Freeze migrations",
	})
	if err != nil || page.Version != 1 {
		t.Fatalf("alice add: page=%+v err=%v", page, err)
	}

	// 1. bob-l3 replacing Alice's entry in Alice's name without verified words -> refused, page unchanged.
	_, err = svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), ReplacesID: "k1", Text: "Resume migrations",
		Source: domain.KnownSourcePerson, Whose: "alice", Reason: "release done",
	})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "supervisor conclusion") {
		t.Fatalf("unverified replace in person's name err = %v, want ErrInvalid mentioning supervisor conclusion", err)
	}
	after, err := svc.KnownShow(ctx)
	if err != nil || after.Version != 1 || after.Entries[0].Text != "Freeze migrations" || after.Entries[0].Whose != "alice" {
		t.Fatalf("page changed after refused replace: %+v err=%v", after, err)
	}

	// 2. bob-l3 replacing Alice's entry without person flags writes a supervisor conclusion by bob-l3,
	// takes over nothing from k1, and notifies Alice.
	itemID := createKnownFixtureItem(t, svc)
	page, err = svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(1), ReplacesID: "k1", Text: "Resume migrations",
		DossierID: &itemID, Reason: "release done",
	})
	if err != nil || page.Version != 2 || len(page.Entries) != 1 {
		t.Fatalf("supervisor replace: page=%+v err=%v", page, err)
	}
	got := page.Entries[0]
	if got.ID != "k2" || got.Source != domain.KnownSourceSupervisor || got.Whose != "bob-l3" || got.SourceMsgID != "" || got.Quote != "" {
		t.Fatalf("supervisor replace entry = %+v, want k2 supervisor by bob-l3 with no old evidence", got)
	}
	if len(*pushed) != 1 || !strings.Contains((*pushed)[0].text, "release done") {
		t.Fatalf("expected notification to alice on supervisor replace, got %+v", *pushed)
	}

	// 3. Verified relayed person add shows the person's quote next to the text.
	s.cfg.VerifyMessage = func(_ context.Context, human domain.ID, msgID, quote string, _ time.Time) (bool, error) {
		return human == "alice" && msgID == "msg-1" && quote == "Hold schema", nil
	}
	page, err = svc.KnownMutate(ctx, bobL3, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(2), ReplacesID: "k2", Text: "Hold schema until release",
		Source: domain.KnownSourcePerson, Whose: "alice", SourceMsgID: "msg-1", Quote: "Hold schema", Reason: "alice confirmed",
	})
	if err != nil || page.Version != 3 || len(page.Entries) != 1 {
		t.Fatalf("verified relay replace: page=%+v err=%v", page, err)
	}
	if rendered := domain.RenderKnown(page); !strings.Contains(rendered, `"Hold schema"`) {
		t.Fatalf("RenderKnown missing person quote next to text:\n%s", rendered)
	}

	// 4. Alice replacing her own entry writes a fresh person entry with no stale relay quote.
	page, err = svc.KnownMutate(ctx, alice, KnownMutationRequest{
		Action: "add", ExpectedVersion: ptr(3), ReplacesID: "k3", Text: "Hold schema until Friday", Reason: "clarify date",
	})
	if err != nil || page.Version != 4 || len(page.Entries) != 1 {
		t.Fatalf("alice self-replace: page=%+v err=%v", page, err)
	}
	if e := page.Entries[0]; e.ID != "k4" || e.Source != domain.KnownSourcePerson || e.Whose != "alice" || e.SourceMsgID != "" || e.Quote != "" {
		t.Fatalf("alice self-replace entry = %+v, want k4 person alice with no stale relay quote", e)
	}
}

func TestKnownPushIdentityAndWithoutNotifier(t *testing.T) {
	ctx := t.Context()
	db, svc, _, _ := openKnownSQLite(t)
	s := svc.(*service)
	s.cfg.Notifier = nil // No notifier configured: requests must still be recorded.

	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	bobL3 := domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}

	// Alice adds k1 and k2; Bob adds k3.
	if _, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{Action: "add", ExpectedVersion: ptr(0), Text: "Alice rule 1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.KnownMutate(ctx, alice, KnownMutationRequest{Action: "add", ExpectedVersion: ptr(1), Text: "Alice rule 2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.KnownMutate(ctx, bob, KnownMutationRequest{Action: "add", ExpectedVersion: ptr(2), Text: "Bob rule 1"}); err != nil {
		t.Fatal(err)
	}

	// Two successive qualifying changes to Alice's entries by bob-l3 (remove + replace) -> two distinct push requests even with Notifier == nil.
	itemID := createKnownFixtureItem(t, svc)
	if _, err := svc.KnownMutate(ctx, bobL3, KnownMutationRequest{Action: "remove", ExpectedVersion: ptr(3), EntryID: "k1", Reason: "first change"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.KnownMutate(ctx, bobL3, KnownMutationRequest{Action: "add", ExpectedVersion: ptr(4), ReplacesID: "k2", Text: "Supervisor replacement", DossierID: &itemID, Reason: "second change"}); err != nil {
		t.Fatal(err)
	}
	// alice-l3 replaces Bob's entry -> one push request for Bob.
	if _, err := svc.KnownMutate(ctx, aliceL3, KnownMutationRequest{Action: "add", ExpectedVersion: ptr(5), ReplacesID: "k3", Text: "Alice supervisor note", DossierID: &itemID, Reason: "third change"}); err != nil {
		t.Fatal(err)
	}

	pushes, err := svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventInboxPushRequested}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pushes) != 3 {
		t.Fatalf("expected 3 push requests without notifier, got %d: %+v", len(pushes), pushes)
	}
	if pushes[0].EntityID == pushes[1].EntityID || pushes[1].EntityID == pushes[2].EntityID {
		t.Fatalf("expected distinct push EntityIDs, got %q, %q, %q", pushes[0].EntityID, pushes[1].EntityID, pushes[2].EntityID)
	}

	// A repeat of the same change (same version + recipient) deduplicates without adding a duplicate row.
	if err := db.Update(ctx, func(tx store.Tx) error {
		dup := pushes[0]
		dup.EventID = "ev-retry-known-push"
		return inbox.QueuePush(ctx, tx, dup, domain.InboxP1, "retry", "alice")
	}); err != nil {
		t.Fatalf("retry QueuePush: %v", err)
	}
	pushes, err = svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventInboxPushRequested}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pushes) != 3 {
		t.Fatalf("retry created duplicate push: got %d, want 3", len(pushes))
	}

	recipients := map[domain.ID]int{}
	for _, row := range pushes {
		for _, ch := range row.Detail.Changes {
			if ch.Field == "recipient" {
				var rec domain.ID
				_ = json.Unmarshal(ch.After, &rec)
				recipients[rec]++
			}
		}
	}
	if recipients["alice"] != 2 || recipients["bob"] != 1 {
		t.Fatalf("push recipients = %+v, want alice=2 bob=1", recipients)
	}
}

func TestKnownBriefSizeBoundAndChinese(t *testing.T) {
	ctx := t.Context()
	_, svc, _, _ := openKnownSQLite(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}

	// Three add/remove cycles with ~2800-byte entries (ASCII and Chinese) and long reasons.
	longReason := strings.Repeat("因为发布冻结需要保留旧协议兼容性", 40) // >1800 bytes of Chinese
	ver := 0
	var fullTexts []string
	for i := range 3 {
		var text string
		if i%2 == 0 {
			text = strings.Repeat("x", 2800)
		} else {
			text = strings.Repeat("禁", 900) // 2700 bytes of Chinese
		}
		fullTexts = append(fullTexts, text)
		page, err := svc.KnownMutate(ctx, bob, KnownMutationRequest{
			Action: "add", ExpectedVersion: ptr(ver), Text: text,
		})
		if err != nil {
			t.Fatalf("cycle %d add: %v", i, err)
		}
		ver = page.Version
		page, err = svc.KnownMutate(ctx, bob, KnownMutationRequest{
			Action: "remove", ExpectedVersion: ptr(ver), EntryID: page.Entries[0].ID, Reason: longReason,
		})
		if err != nil {
			t.Fatalf("cycle %d remove: %v", i, err)
		}
		ver = page.Version
	}

	brief, err := svc.L3Brief(ctx, alice, "")
	if err != nil {
		t.Fatalf("L3Brief: %v", err)
	}
	raw, err := json.Marshal(brief)
	if err != nil {
		t.Fatalf("marshal brief: %v", err)
	}
	if len(raw) > l3BriefRenderedCap {
		t.Fatalf("L3Brief JSON = %d bytes, exceeds %d byte cap", len(raw), l3BriefRenderedCap)
	}
	if len(brief.RecentKnownChanges) == 0 {
		t.Fatalf("expected bounded RecentKnownChanges, got none")
	}
	for _, ch := range brief.RecentKnownChanges {
		if !utf8.ValidString(ch.What) || !utf8.ValidString(ch.Reason) {
			t.Fatalf("invalid UTF-8 in change line: %+v", ch)
		}
		if len(ch.What) > knownChangeFieldCap || !strings.HasSuffix(ch.What, "...") {
			t.Fatalf("change What not bounded and marked with ...: len=%d val=%q", len(ch.What), ch.What)
		}
		if ch.Reason != "" && (len(ch.Reason) > knownChangeFieldCap || !strings.HasSuffix(ch.Reason, "...")) {
			t.Fatalf("change Reason not bounded and marked with ...: len=%d val=%q", len(ch.Reason), ch.Reason)
		}
	}

	// Full text stays available in `teuet known history`.
	history, err := svc.KnownHistory(ctx)
	if err != nil || len(history) != 6 {
		t.Fatalf("KnownHistory = %d rows (err=%v), want 6", len(history), err)
	}
	if !strings.Contains(history[0].Diff, fullTexts[0]) || !strings.Contains(history[2].Diff, fullTexts[1]) {
		t.Fatalf("KnownHistory did not retain full entry text")
	}

	// Backstop reduces/drops RecentKnownChanges and sets KnownChangesTruncated without cutting brief.Known.
	bigBrief := brief
	bigBrief.Known = &domain.KnownPage{
		Version: 7,
		Entries: []domain.KnownEntry{{ID: "k7", Text: strings.Repeat("a", 2800), Source: domain.KnownSourcePerson, Whose: "alice", Date: "2026-12-23"}},
	}
	bigBrief.Journal = &domain.L3JournalBrief{Version: 1, Body: strings.Repeat("j", 4000)}
	bigBrief.IntentGuidance = strings.Repeat("g", 4000)
	bigBrief.OpenAsks = []domain.Ask{{ID: "ask-1", Question: strings.Repeat("q", 3500)}}
	enforceL3BriefRenderedCap(&bigBrief)
	if bigBrief.IntentGuidance != "" {
		t.Fatalf("expected backstop to clear IntentGuidance")
	}
	if !bigBrief.KnownChangesTruncated || len(bigBrief.RecentKnownChanges) >= len(brief.RecentKnownChanges) {
		t.Fatalf("expected backstop to reduce RecentKnownChanges and set KnownChangesTruncated: truncated=%v len=%d",
			bigBrief.KnownChangesTruncated, len(bigBrief.RecentKnownChanges))
	}
	if len(bigBrief.Known.Entries[0].Text) != 2800 {
		t.Fatalf("backstop must never shorten Known page entries")
	}
}
