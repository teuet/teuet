package kernel

import (
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestWhoMayChangeAnOrder(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	l3 := domain.Principal{ID: "supervisor", Kind: domain.PrincipalL3}
	peer := domain.Principal{ID: "other-supervisor", Kind: domain.PrincipalL3}
	l2 := domain.Principal{ID: "coordinator-run", Kind: domain.PrincipalRun}
	for _, tc := range []struct {
		name   string
		by     domain.Principal
		pin    bool
		change domain.Principal
		ok     bool
	}{
		{"person keeps from supervisor", alice, false, l3, false},
		{"person keeps from coordinator", alice, false, l2, false},
		{"person changes own", alice, true, alice, true},
		{"supervisor default yields to coordinator", l3, false, l2, true},
		{"supervisor default yields to supervisor", l3, false, peer, true},
		{"pin holds against coordinator", l3, true, l2, false},
		{"pin holds against supervisor", l3, true, peer, false},
		{"pin yields to its author", l3, true, l3, true},
		{"pin yields to person", l3, true, alice, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			for _, sup := range []domain.Principal{l3, peer} {
				unwrap(f.svc.IssueToken(ctx, alice, IssueTokenRequest{
					Owner: alice.ID, Principal: sup, TokenHash: domain.SHA256Hex([]byte(sup.ID)),
				}))(t)
			}
			put(&f.db.tx.runs, l2.ID, domain.Run{ID: l2.ID, Role: domain.RunCoordinator, ShardKey: "KR:" + string(f.kr.ID) + "#1", LeaseEpoch: 1, StartedAt: f.clock.at})
			createOwned := func() domain.Dossier {
				draft := f.draft()
				draft.Owner = alice.ID
				return unwrap(f.svc.CreateDossier(ctx, alice, draft))(t)
			}
			first, later := createOwned(), createOwned()
			change := func(by domain.Principal, set domain.Setting, most int, after ...domain.ID) [3]error {
				_, order := f.svc.SetDependencies(ctx, by, later.ID, f.dossier(later.ID).Rev, domain.Order{After: after, Setting: set})
				_, place := f.svc.SetFirst(ctx, by, later.ID, set)
				return [3]error{order, place, f.svc.SetRunLimit(ctx, by, f.kr.ID, &most, set)}
			}
			for _, err := range change(tc.by, domain.Setting{Reason: "shared files", Pin: tc.pin}, 2, first.ID) {
				check(t, err)
			}
			for _, err := range change(tc.change, domain.Setting{}, 3) {
				equal(t, "accepted", err == nil, tc.ok)
				if err != nil && !strings.Contains(err.Error(), "shared files") {
					t.Fatalf("refusal %q does not give the reason", err)
				}
			}
			equal(t, "goal revision", f.dossier(later.ID).Intent.Rev, later.Intent.Rev)
		})
	}

	t.Run("coordinator stays in its key result", func(t *testing.T) {
		f := newFixture(t)
		ctx := t.Context()
		put(&f.db.tx.runs, l2.ID, domain.Run{ID: l2.ID, Role: domain.RunCoordinator, ShardKey: "KR:elsewhere", LeaseEpoch: 1, StartedAt: f.clock.at})
		_, err := f.svc.SetFirst(ctx, l2, f.create().ID, domain.Setting{})
		equal(t, "refused", errors.Is(err, ErrForbidden), true)
	})
}

func TestOrderRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	a := f.create()
	b := f.create(a.ID)
	c := f.create(b.ID)
	_, err := f.svc.SetDependencies(ctx, owner, a.ID, a.Rev, domain.Order{After: []domain.ID{c.ID}})
	want := strings.Join([]string{a.Handle.Handle, c.Handle.Handle, b.Handle.Handle, a.Handle.Handle}, " after ")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
		t.Fatalf("cycle error = %v, want the path %q", err, want)
	}
	other := f.create()
	_, err = f.svc.SetDependencies(ctx, owner, other.ID, other.Rev, domain.Order{After: []domain.ID{a.ID}, AtMerge: true})
	equal(t, "an item without a merge", errors.Is(err, ErrInvalid), true)
	f.start(other, domain.RunWorker)
	_, err = f.svc.SetDependencies(ctx, owner, other.ID, f.dossier(other.ID).Rev, domain.Order{After: []domain.ID{a.ID}})
	equal(t, "a running worker keeps its delivery", errors.Is(err, ErrInvalid), true)
	equal(t, "unknown limit scope", errors.Is(f.svc.SetRunLimit(ctx, owner, "nothing", new(1), domain.Setting{}), ErrInvalid), true)
}
