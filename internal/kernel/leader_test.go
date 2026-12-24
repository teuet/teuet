package kernel

import (
	"context"
	"testing"

	"github.com/teuet/teuet/internal/store"
)

type testLease struct{ lost, released chan struct{} }

func (l testLease) Lost() <-chan struct{} { return l.lost }
func (l testLease) Release()              { close(l.released) }

type testElector struct{ lease store.LeaderLease }

func (e testElector) TryAcquire(context.Context) (store.LeaderLease, error) { return e.lease, nil }

func TestLeadEndsTermWhenLeaseIsLost(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	lease := testLease{lost: make(chan struct{}), released: make(chan struct{})}
	terms := 0
	Lead(ctx, testElector{lease}, func(term context.Context) {
		terms++
		close(lease.lost)
		<-term.Done()
		equal(t, "the server goes on", ctx.Err(), error(nil))
		stop()
	}, func(err error) { t.Errorf("election: %v", err) })
	equal(t, "terms", terms, 1)
	<-lease.released
}

func TestViewsReadTheReplica(t *testing.T) {
	primary, replica := newFixture(t), newFixture(t)
	primary.svc.(*service).cfg.ReadDB = replica.db
	d := replica.create()
	view, err := primary.svc.DossierView(t.Context(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "item of the replica", view.Dossier.ID, d.ID)
	if _, err := primary.svc.Dossier(t.Context(), d.ID); err == nil {
		t.Fatal("a decision read the replica")
	}
}
