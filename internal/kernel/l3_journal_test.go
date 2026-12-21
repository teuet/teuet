package kernel

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func openJournalTestService(t *testing.T, path string, ids *sequentialIDs) Service {
	t.Helper()
	db := unwrap(store.OpenSQLite(t.Context(), path))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	return New(db, clock, ids, Config{}, nil, nil)
}

func TestJournalExpectedVersion(t *testing.T) {
	t.Run("missing base on creation", func(t *testing.T) {
		svc := openJournalTestService(t, ":memory:", &sequentialIDs{})
		ctx := t.Context()
		if _, err := svc.L3JournalSet(ctx, owner, L3JournalRequest{Content: "Undrafted notes"}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("missing expected version on first write: got %v, want ErrInvalid", err)
		}
		if _, err := svc.L3JournalShow(ctx, owner, ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("journal after rejected creation: got %v, want ErrNotFound", err)
		}
		equal(t, "audit rows", len(unwrap(svc.Audit(ctx, store.AuditFilter{}))(t)), 0)
		equal(t, "outbox rows", len(unwrap(svc.Outbox(ctx, 0, 10))(t)), 0)
	})

	svc := openJournalTestService(t, ":memory:", &sequentialIDs{})
	ctx := t.Context()
	first := unwrap(svc.L3JournalSet(ctx, owner, L3JournalRequest{
		Owner: owner.ID, Content: "Draft notes", ExpectedVersion: ptr(0),
	}))(t)
	equal(t, "first version", first.Version, 1)
	equal(t, "initial show", unwrap(svc.L3JournalShow(ctx, owner, ""))(t), first)

	second := unwrap(svc.L3JournalSet(ctx, owner, L3JournalRequest{
		Content: "Ready notes", Ready: true, ExpectedVersion: &first.Version,
	}))(t)
	equal(t, "successor version", second.Version, 2)
	equal(t, "successor readiness", second.Ready, true)
	equal(t, "successor author", second.CreatedBy, owner)

	for _, tc := range []struct {
		name     string
		actor    domain.Principal
		expected *int
		ready    bool
		content  string
		want     error
	}{
		{"stale draft", owner, ptr(1), false, "Old draft", store.ErrConflict},
		{"stale ready", owner, ptr(1), true, "Old ready notes", store.ErrConflict},
		{"future version", owner, ptr(3), true, "Future notes", store.ErrConflict},
		{"missing version", owner, nil, true, "Unversioned notes", ErrInvalid},
		{"negative version", owner, ptr(-1), true, "Invalid notes", ErrInvalid},
		{"blank content", owner, ptr(2), false, "  ", ErrInvalid},
		{"other owner", domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, ptr(2), true, "Someone else's notes", ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.L3JournalSet(ctx, tc.actor, L3JournalRequest{
				Owner: owner.ID, Content: tc.content, Ready: tc.ready, ExpectedVersion: tc.expected,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("set: got %v, want %v", err, tc.want)
			}
			if tc.want == store.ErrConflict && !strings.Contains(err.Error(), "current version is 2") {
				t.Fatalf("conflict omitted current version: %v", err)
			}
			equal(t, "latest journal", unwrap(svc.L3JournalShow(ctx, owner, ""))(t), second)
			equal(t, "audit rows", len(unwrap(svc.Audit(ctx, store.AuditFilter{}))(t)), 2)
			equal(t, "outbox rows", len(unwrap(svc.Outbox(ctx, 0, 10))(t)), 2)
		})
	}
}

func TestConcurrentJournalWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	first := openJournalTestService(t, path, &sequentialIDs{})
	second := openJournalTestService(t, path, &sequentialIDs{seq: 100})
	ctx := t.Context()
	base := unwrap(first.L3JournalSet(ctx, owner, L3JournalRequest{
		Content: "Shared draft", ExpectedVersion: ptr(0),
	}))(t)

	type result struct {
		journal domain.L3Journal
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for content, svc := range map[string]Service{"Alice's notes": first, "Bob's notes": second} {
		go func() {
			<-start
			journal, err := svc.L3JournalSet(ctx, owner, L3JournalRequest{
				Content: content, Ready: true, ExpectedVersion: &base.Version,
			})
			results <- result{journal, err}
		}()
	}
	close(start)

	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	check(t, winner.err)
	if !errors.Is(loser.err, store.ErrConflict) {
		t.Fatalf("second writer: got %v, want conflict", loser.err)
	}
	equal(t, "winning successor", winner.journal.Version, base.Version+1)
	equal(t, "latest journal", unwrap(first.L3JournalShow(ctx, owner, ""))(t), winner.journal)
	equal(t, "audit rows", len(unwrap(first.Audit(ctx, store.AuditFilter{}))(t)), 2)
	equal(t, "outbox rows", len(unwrap(first.Outbox(ctx, 0, 10))(t)), 2)
}

func TestL3JournalForbiddenForNonPlanners(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	node := domain.Principal{ID: "node-a", Kind: domain.PrincipalNode}
	if _, err := f.svc.L3JournalSet(ctx, node, L3JournalRequest{Owner: owner.ID, Content: "x", ExpectedVersion: ptr(0)}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("set by a node principal: err = %v, want ErrForbidden", err)
	}
	if _, err := f.svc.L3JournalShow(ctx, node, owner.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("show by a node principal: err = %v, want ErrForbidden", err)
	}
}
