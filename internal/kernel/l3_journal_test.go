package kernel

import (
	"context"
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestL3JournalSetAndShowVersioned covers SPEC §8.3's requirement 1: `teuet l3 journal set`
// stores one versioned journal artifact per member, append-only — the next version is always
// the prior latest's version plus one, never edited in place — and `teuet l3 journal show`
// returns the latest.
func TestL3JournalSetAndShowVersioned(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	if _, err := f.svc.L3JournalShow(ctx, owner, owner.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("show before any set: err = %v, want store.ErrNotFound", err)
	}

	v1 := unwrap(f.svc.L3JournalSet(ctx, owner, L3JournalRequest{
		Owner: owner.ID, Content: "status: on track\ntodos:\n- finish the draft", Ready: false,
	}))(t)
	equal(t, "first version", v1.Version, 1)
	equal(t, "first version not ready", v1.Ready, false)

	shown := unwrap(f.svc.L3JournalShow(ctx, owner, owner.ID))(t)
	equal(t, "show returns the only version", shown.Version, 1)
	equal(t, "show returns its content", shown.Content, v1.Content)

	v2 := unwrap(f.svc.L3JournalSet(ctx, owner, L3JournalRequest{
		Owner: owner.ID, Content: "status: shipped\nlessons:\n- rebase early", Ready: true,
	}))(t)
	equal(t, "second version", v2.Version, 2)
	equal(t, "second version ready", v2.Ready, true)

	shown = unwrap(f.svc.L3JournalShow(ctx, owner, owner.ID))(t)
	equal(t, "show returns the latest version", shown.Version, 2)
	equal(t, "show returns the latest content", shown.Content, v2.Content)
	equal(t, "show returns the latest ready flag", shown.Ready, true)

	if _, err := f.svc.L3JournalSet(ctx, owner, L3JournalRequest{Owner: owner.ID, Content: "  "}); err == nil {
		t.Fatal("set with blank content: want an error")
	}
}

// TestL3JournalSetRejectsMismatchedOwner covers SPEC §8.3's requirement 1's write-side access
// rule: a caller may only ever set its own journal. An explicit --owner naming someone else is
// forbidden even though the write path would otherwise happily store it under that owner's
// member record.
func TestL3JournalSetRejectsMismatchedOwner(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	other := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}

	if _, err := f.svc.L3JournalSet(ctx, other, L3JournalRequest{Owner: owner.ID, Content: "x"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("set by %q naming owner %q: err = %v, want ErrForbidden", other.ID, owner.ID, err)
	}
	if _, err := f.svc.L3JournalShow(ctx, owner, owner.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("show after a rejected set: err = %v, want store.ErrNotFound (nothing was ever stored)", err)
	}

	// Setting its own journal, explicitly or implicitly, still works.
	unwrap(f.svc.L3JournalSet(ctx, other, L3JournalRequest{Owner: other.ID, Content: "x"}))(t)
	unwrap(f.svc.L3JournalSet(ctx, other, L3JournalRequest{Content: "y"}))(t)
}

// TestL3JournalForbiddenForNonPlanners covers the same requirement's access rule: only a
// human or an L3 principal may set or read a journal, the same canPlan gate `l3 brief` uses.
func TestL3JournalForbiddenForNonPlanners(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	node := domain.Principal{ID: "node-a", Kind: domain.PrincipalNode}
	if _, err := f.svc.L3JournalSet(ctx, node, L3JournalRequest{Owner: owner.ID, Content: "x"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("set by a node principal: err = %v, want ErrForbidden", err)
	}
	if _, err := f.svc.L3JournalShow(ctx, node, owner.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("show by a node principal: err = %v, want ErrForbidden", err)
	}
}
