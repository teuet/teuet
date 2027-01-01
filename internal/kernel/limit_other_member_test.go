package kernel

import (
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

var (
	limitAlice    = domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	limitAliceSup = domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	limitBob      = domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
)

func TestRuntimeLimitOfAnotherMember(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	join := func(member domain.Principal) {
		t.Helper()
		id := member.ID + "-node"
		unwrap(f.svc.RegisterNode(ctx, member, RegisterNodeRequest{
			ID: id, Owner: member.ID, TokenHash: domain.SHA256Hex([]byte(id)), Runtimes: []string{"fake"},
		}))(t)
		node := domain.Principal{ID: id, Kind: domain.PrincipalNode}
		unwrap(f.svc.ReportProbe(ctx, node, ReportProbeRequest{PoolID: "pool-" + id, NodeID: id, Runtime: "fake", OK: true}))(t)
	}
	set := func(by domain.Principal, most *int, pin bool) error {
		return f.svc.SetRunLimit(ctx, by, "fake", most, domain.Setting{Pin: pin})
	}

	join(limitBob)
	check(t, set(limitBob, new(0), true))
	equal(t, "no machine of alice yet", errors.Is(set(limitAlice, nil, false), ErrForbidden), true)
	join(limitAlice)
	check(t, set(limitAliceSup, new(1), false))
	check(t, set(limitBob, new(0), true))
	check(t, set(limitAlice, new(1), false))

	// A person's limit still holds against their own supervisor, and its author may still lift it.
	if err := set(limitAliceSup, nil, false); err == nil || !strings.Contains(err.Error(), "alice set this") {
		t.Fatalf("supervisor lifted the limit of its person: %v", err)
	}
	check(t, set(limitAlice, nil, false))
	equal(t, "a new limit needs every machine", errors.Is(set(limitAlice, new(0), false), ErrForbidden), true)
}

func TestKeyResultLimitOfAnotherMember(t *testing.T) {
	for _, by := range []domain.Principal{limitAlice, limitAliceSup} {
		t.Run(string(by.Kind), func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			set := func(actor domain.Principal, most *int) error {
				return f.svc.SetRunLimit(ctx, actor, f.kr.ID, most, domain.Setting{Pin: true})
			}
			check(t, set(limitBob, new(0)))
			draft := f.draft()
			draft.Owner = limitAlice.ID
			unwrap(f.svc.CreateDossier(ctx, limitAlice, draft))(t)
			check(t, set(by, new(1)))
			equal(t, "bob has no authority over alice's item", errors.Is(set(limitBob, nil), ErrForbidden), true)
			check(t, set(by, nil))
		})
	}
}
