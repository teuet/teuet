package cli

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestAutonomySetsVendorWait(t *testing.T) {
	db, err := store.OpenSQLite(t.Context(), filepath.Join(newTestLedgerHome(t), ledgerName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ids := localIDs{testActor.ID}
	svc := kernel.New(db, fixedClock{}, ids, kernel.Config{}, nil, nil)
	run := func(actor domain.Principal, args ...string) (string, error) {
		parsed, err := parseOperator(append([]string{"autonomy"}, args...))
		if err != nil {
			return "", err
		}
		result, err := parsed.run(t.Context(), &operator{l0: svc, actor: actor, clock: fixedClock{}}, "")
		return result.text, err
	}
	policy := func() domain.AutonomyPolicy {
		t.Helper()
		_, a, err := activeAutonomy(t.Context(), &operator{l0: svc})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	shows := func(want string) {
		t.Helper()
		if out, err := run(testActor, "show"); err != nil || !strings.Contains(out, "a review waits for another vendor: "+want+"\n") {
			t.Fatalf("show = %q, %v, want %q", out, err, want)
		}
	}

	if _, err := run(testActor, "set", "--max-irreversible", "7"); err != nil {
		t.Fatal(err)
	}
	want := policy()
	shows("30 min")
	for _, tc := range []struct {
		value   string
		minutes int
		text    string
	}{{"45", 45, "45 min"}, {"0", 0, "30 min"}, {"-1", -1, "without end"}} {
		if _, err := run(testActor, "set", "--other-vendor-wait", tc.value); err != nil {
			t.Fatal(err)
		}
		want.OtherVendorWaitMinutes = tc.minutes
		if got := policy(); !reflect.DeepEqual(got, want) {
			t.Fatalf("after %s: policy = %+v, want %+v", tc.value, got, want)
		}
		shows(tc.text)
	}

	if _, err := run(testActor, "set", "--other-vendor-wait", "-2"); err == nil {
		t.Fatal("-2 was accepted")
	}
	for _, kind := range []domain.PrincipalKind{domain.PrincipalL3, domain.PrincipalNode, domain.PrincipalRun} {
		if _, err := run(domain.Principal{ID: "bob", Kind: kind}, "set", "--other-vendor-wait", "0"); !errors.Is(err, kernel.ErrForbidden) {
			t.Fatalf("%s: err = %v, want ErrForbidden", kind, err)
		}
	}
	if got := policy(); !reflect.DeepEqual(got, want) {
		t.Fatalf("a refused change was stored: %+v", got)
	}

	if out, err := run(testActor, "show"); err != nil || !strings.Contains(out, "learned routing: off (recording only)\n") || strings.Contains(out, "tolerance") {
		t.Fatalf("default show = %q, %v", out, err)
	}
	if _, err := run(testActor, "set", "--tolerance", "reversible"); err == nil {
		t.Fatal("--tolerance was accepted")
	}
	for _, tc := range []struct {
		value string
		on    bool
		text  string
	}{{"on", true, "on"}, {"off", false, "off (recording only)"}} {
		if _, err := run(testActor, "set", "--learned-routing", tc.value); err != nil {
			t.Fatal(err)
		}
		v := tc.on
		want.LearnedRouting = &v
		if got := policy(); !reflect.DeepEqual(got, want) {
			t.Fatalf("after --learned-routing %s: policy = %+v, want %+v", tc.value, got, want)
		}
		if out, err := run(testActor, "show"); err != nil || !strings.Contains(out, "learned routing: "+tc.text+"\n") {
			t.Fatalf("show after %s = %q, %v", tc.value, out, err)
		}
	}
	if _, err := run(testActor, "set", "--learned-routing", "maybe"); err == nil {
		t.Fatal("invalid --learned-routing was accepted")
	}
	if _, err := run(domain.Principal{ID: "bob", Kind: domain.PrincipalL3}, "set", "--learned-routing", "on"); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("l3 --learned-routing: err = %v, want ErrForbidden", err)
	}
}

type interleavedAutonomyL0 struct {
	operatorLedger
	afterRead func()
}

func (i *interleavedAutonomyL0) EvolutionView(ctx context.Context) (domain.EvolutionView, error) {
	view, err := i.operatorLedger.EvolutionView(ctx)
	if err == nil && i.afterRead != nil {
		fn := i.afterRead
		i.afterRead = nil
		fn()
	}
	return view, err
}

func TestAutonomyInterleavedEditsPreserveLearnedRouting(t *testing.T) {
	db, err := store.OpenSQLite(t.Context(), filepath.Join(newTestLedgerHome(t), ledgerName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	ids := localIDs{alice.ID}
	svc := kernel.New(db, fixedClock{}, ids, kernel.Config{}, nil, nil)
	run := func(l0 operatorLedger, actor domain.Principal, args ...string) (string, error) {
		parsed, err := parseOperator(append([]string{"autonomy"}, args...))
		if err != nil {
			return "", err
		}
		res, err := parsed.run(t.Context(), &operator{l0: l0, actor: actor, clock: fixedClock{}}, "")
		return res.text, err
	}

	// Alice enables learned routing.
	if out, err := run(svc, alice, "set", "--learned-routing", "on"); err != nil || !strings.Contains(out, "learned routing: on") {
		t.Fatalf("alice enable = %q, %v", out, err)
	}

	// Alice owns the space; another member may not change the policy.
	if _, err := run(svc, bob, "set", "--learned-routing", "off"); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("bob disable: err = %v, want ErrForbidden", err)
	}

	// Alice starts a vendor-wait edit (reads policy with learned_routing=true);
	// before it writes, a second edit by Alice switches learned_routing off.
	wrapped := &interleavedAutonomyL0{
		operatorLedger: svc,
		afterRead: func() {
			if _, err := run(svc, alice, "set", "--learned-routing", "off"); err != nil {
				t.Errorf("concurrent disable: %v", err)
			}
		},
	}
	out, err := run(wrapped, alice, "set", "--other-vendor-wait", "45")
	if err != nil {
		t.Fatalf("alice vendor-wait edit: %v", err)
	}
	if !strings.Contains(out, "a review waits for another vendor: 45 min") || !strings.Contains(out, "learned routing: off (recording only)") {
		t.Fatalf("alice output did not reflect stored policy: %q", out)
	}

	_, got, err := activeAutonomy(t.Context(), &operator{l0: svc})
	if err != nil {
		t.Fatal(err)
	}
	if got.OtherVendorWaitMinutes != 45 || got.LearnedRouting == nil || *got.LearnedRouting {
		t.Fatalf("stored autonomy = %+v, want wait=45 and learned_routing=false", got)
	}
}
