package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestWordsToASupervisorAreNeverForgotten(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	ids := &sequentialIDs{}
	svc := openJournalTestService(t, path, ids)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	bobL3 := domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}
	for person, l3 := range map[domain.Principal]domain.Principal{alice: aliceL3, bob: bobL3} {
		unwrap(svc.UpsertMember(ctx, person, UpsertMemberRequest{MemberID: person.ID, Timezone: "UTC"}))(t)
		unwrap(svc.IssueToken(ctx, person, IssueTokenRequest{Owner: person.ID, Principal: l3, TokenHash: domain.SHA256Hex([]byte(l3.ID))}))(t)
	}
	say := func(actor domain.Principal, text string) domain.WaitNotice {
		t.Helper()
		return unwrap(svc.SayToSupervisor(ctx, actor, SayToSupervisorRequest{To: alice.ID, Text: text}))(t)
	}
	words := []domain.WaitNotice{
		say(alice, "Hold the release until Monday"),
		say(alice, "Ask bob about the parser"),
		say(bobL3, "Please land the schema first; mail carol@example.invalid"),
	}
	equal(t, "handles", words[0].Handle+" "+words[1].Handle+" "+words[2].Handle, "say-1 say-2 say-3")
	equal(t, "a person's own words", words[0].Kind, noticeWord)
	equal(t, "another supervisor's words are a request", words[2].Kind, noticeRequest)
	equal(t, "author", words[2].Author, bobL3)
	if strings.Contains(words[2].Text, "carol@") {
		t.Fatalf("words are not redacted: %q", words[2].Text)
	}

	same := func(name string, got, want []domain.WaitNotice) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s = %+v, want %+v", name, got, want)
		}
	}
	woke := unwrap(svc.WaitInbox(ctx, aliceL3, WaitInboxRequest{}))(t)
	same("wait returns them", woke.Notices, words)
	forBob := unwrap(svc.SayToSupervisor(ctx, alice, SayToSupervisorRequest{To: bob.ID, Text: "Is the parser done?"}))(t)
	same("bob's supervisor hears only its own", unwrap(svc.WaitInbox(ctx, bobL3, WaitInboxRequest{}))(t).Notices, []domain.WaitNotice{forBob})

	// The compacted or new session has only the brief, also after L0 restarted.
	svc = openJournalTestService(t, path, ids)
	open := func() []domain.WaitNotice {
		t.Helper()
		return unwrap(svc.L3Brief(ctx, aliceL3, ""))(t).Words
	}
	same("brief after the restart", open(), words)
	brief := unwrap(svc.L3Brief(ctx, aliceL3, ""))(t)
	equal(t, "a wait from the cursor of the brief repeats nothing", waitCheckNow(t, svc, alice.ID, brief.Cursor).Count, 0)
	equal(t, "the brief is read after the words", brief.Cursor > woke.Cursor, true)

	version := 0
	setJournal := func(content string, ready bool) error {
		journal, err := svc.L3JournalSet(ctx, aliceL3, L3JournalRequest{Content: content, Ready: ready, ExpectedVersion: &version})
		if err == nil {
			version = journal.Version
		}
		return err
	}
	refused := func(content string, missing, settled []string) {
		t.Helper()
		err := setJournal(content, true)
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("ready journal %q: %v, want ErrInvalid", content, err)
		}
		for _, handle := range missing {
			if !strings.Contains(err.Error(), handle+" from ") {
				t.Fatalf("refusal does not name %s: %v", handle, err)
			}
		}
		for _, handle := range settled {
			if strings.Contains(err.Error(), handle+" from ") {
				t.Fatalf("refusal names %s, which has a destination: %v", handle, err)
			}
		}
	}
	refused("status", []string{"say-1", "say-2", "say-3"}, nil)
	refused("say-10 is not the first one", []string{"say-1", "say-2", "say-3"}, nil)
	check(t, setJournal("a draft is always kept", false))

	closing := SayToSupervisorRequest{Close: "say-2", Text: "Asked on the parser item"}
	for name, actor := range map[string]domain.Principal{"another person": bob, "another supervisor": bobL3} {
		if _, err := svc.SayToSupervisor(ctx, actor, SayToSupervisorRequest{To: alice.ID, Close: "say-2", Text: "Not mine"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s closed a word of alice's supervisor: %v", name, err)
		}
		if _, err := svc.SayToSupervisor(ctx, actor, closing); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s closed alice's word: %v", name, err)
		}
	}
	unwrap(svc.SayToSupervisor(ctx, aliceL3, closing))(t)
	if _, err := svc.SayToSupervisor(ctx, aliceL3, closing); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("closed twice: %v", err)
	}
	refused("todo: say-1.", []string{"say-3"}, []string{"say-1", "say-2"})
	check(t, setJournal("todo: say-1, then say-3", true))
	same("a word in the journal keeps its own text in the brief", open(), []domain.WaitNotice{words[0], words[2]})
	refused("the next journal forgot them", []string{"say-1", "say-3"}, []string{"say-2"})
	equal(t, "a closed word does not wake again", len(unwrap(svc.WaitInbox(ctx, aliceL3, WaitInboxRequest{}))(t).Notices), 2)
	equal(t, "handles are not reused", say(bob, "One more").Handle, "say-4")
}

func TestWhoMaySpeakToASupervisor(t *testing.T) {
	ctx := t.Context()
	svc := openJournalTestService(t, ":memory:", &sequentialIDs{})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	unwrap(svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: alice.ID, Timezone: "UTC"}))(t)
	unwrap(svc.IssueToken(ctx, alice, IssueTokenRequest{Owner: alice.ID, Principal: aliceL3, TokenHash: domain.SHA256Hex([]byte("alice-l3"))}))(t)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	bobL3 := domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}
	token := unwrap(svc.IssueToken(ctx, bob, IssueTokenRequest{Owner: bob.ID, Principal: bobL3, TokenHash: domain.SHA256Hex([]byte("bob-l3"))}))(t)
	check(t, svc.RevokeToken(ctx, bob, token.ID))
	for _, tc := range []struct {
		name  string
		actor domain.Principal
		to    domain.ID
		text  string
		want  error
	}{
		{"node", domain.Principal{ID: "node", Kind: domain.PrincipalNode}, alice.ID, "Hello", ErrForbidden},
		{"run", domain.Principal{ID: "run", Kind: domain.PrincipalRun}, alice.ID, "Hello", ErrForbidden},
		{"supervisor with a revoked token", bobL3, alice.ID, "Hello", ErrForbidden},
		{"the supervisor itself", aliceL3, alice.ID, "Hello", ErrInvalid},
		{"nobody of that name", bob, "carol", "Hello", ErrInvalid},
		{"no words", bob, alice.ID, "  ", ErrInvalid},
		{"a secret", bob, alice.ID, "use ghp_" + strings.Repeat("a1B2", 9), ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.SayToSupervisor(ctx, tc.actor, SayToSupervisorRequest{To: tc.to, Text: tc.text}); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	equal(t, "nothing recorded", len(unwrap(svc.L3Brief(ctx, aliceL3, ""))(t).Words), 0)
}

// Each word is passed on by itself to a person who has no supervisor.
func TestWordsWithoutASupervisorReachThePerson(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	svc := New(db, &manualClock{at: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}, &sequentialIDs{}, Config{
		Notifier: func(context.Context, domain.InboxTier, string) (bool, string, error) { return true, "", nil },
	}, nil, nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	unwrap(svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: alice.ID, Timezone: "UTC"}))(t)
	for _, text := range []string{"The parser is done", "The schema is next"} {
		unwrap(svc.SayToSupervisor(ctx, bob, SayToSupervisorRequest{To: alice.ID, Text: text}))(t)
	}
	pushes := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventInboxPushRequested}}))(t)
	equal(t, "notifications", len(pushes), 2)
}
