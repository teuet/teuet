package cli

import (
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
	svc := kernel.New(db, fixedClock{}, ids, kernel.NewFleetConfig(db, fixedClock{}, ids, nil, 0), nil, nil)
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
}
