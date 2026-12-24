package integration

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// newPostgres makes an empty schema for one test and returns its DSN.
func newPostgres(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEUET_PG_URL")
	if dsn == "" {
		t.Skip("TEUET_PG_URL is unset")
	}
	admin, err := pgx.Connect(t.Context(), dsn)
	check(t, err)
	t.Cleanup(func() { check(t, admin.Close(context.Background())) })
	name := "teuet_integration_" + strings.ToLower(rand.Text())
	_, err = admin.Exec(t.Context(), "CREATE SCHEMA "+name)
	check(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE")
		check(t, err)
	})
	own, err := url.Parse(dsn)
	check(t, err)
	q := own.Query()
	q.Set("search_path", name)
	own.RawQuery = q.Encode()
	return own.String()
}

func openPostgres(t *testing.T, dsn string) store.Database {
	t.Helper()
	db, err := store.OpenPostgres(t.Context(), dsn)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	return db
}

// Two servers share one Postgres. The leading one is killed while people create items on both and
// while scheduled work is due; the other takes over, and no item is lost or handled twice.
func TestPostgresServerTakesOver(t *testing.T) {
	dsn := newPostgres(t)
	ctx := t.Context()
	serve := func() (*api.Client, func()) {
		f := newCLI(t)
		stop := f.start("100ms", "--pg", dsn)
		client, err := api.NewClient(api.ClientConfig{UnixSocket: filepath.Join(f.home, "watch.sock")})
		check(t, err)
		return client, stop
	}
	leads := func(c *api.Client) bool {
		health, err := c.Health(ctx)
		check(t, err)
		equal(t, "mode of a shared ledger", health.Mode, "team")
		return health.IsLeader
	}
	first, kill := serve()
	awaitM3(t, "the first server to lead", func() bool { return leads(first) })
	second, _ := serve()

	o, err := first.CreateObjective(ctx, "Keep working when a server dies", 1)
	check(t, err)
	kr, err := second.CreateKeyResult(ctx, o.ID, "Lose nothing")
	check(t, err)
	create := func(c *api.Client) (domain.Dossier, error) {
		return c.CreateDossier(ctx, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Survive"}})
	}
	scheduled := func(due time.Time) domain.ID {
		t.Helper()
		d, err := create(first)
		check(t, err)
		awaitM3(t, "the item to park", func() bool { // the leader works on it as well
			view, err := first.DossierView(ctx, d.ID)
			check(t, err)
			req := parkRequest(view.Dossier)
			req.Payload.Park.ReactivateWhen = &due
			_, err = first.ApplySteer(ctx, req)
			return err == nil
		})
		return d.ID
	}
	db := openPostgres(t, dsn)
	reactivations := func() map[domain.ID]int {
		found := map[domain.ID]int{}
		for _, row := range pairedEvents(t, db) {
			if row.Detail.ReasonCode == "scheduled_reactivation" && row.DossierRev != nil {
				found[row.EntityID]++
			}
		}
		return found
	}

	before := scheduled(time.Now().Add(100 * time.Millisecond))
	awaitM3(t, "the first server to reactivate its item", func() bool { return reactivations()[before] > 0 })
	equal(t, "the standby leads", leads(second), false)
	after := scheduled(time.Now().Add(time.Second))

	var mu sync.Mutex
	created := map[domain.ID]bool{before: true, after: true}
	var writers sync.WaitGroup
	midway := make(chan struct{})
	for _, client := range []*api.Client{first, second} {
		writers.Go(func() {
			for n := range 40 {
				d, err := create(client)
				if err != nil && client == first {
					return // killed
				}
				if err != nil {
					t.Errorf("create an item on the surviving server: %v", err)
					return
				}
				mu.Lock()
				created[d.ID] = true
				mu.Unlock()
				if client == first && n == 5 {
					close(midway)
				}
			}
		})
	}
	<-midway
	kill()
	writers.Wait()
	awaitM3(t, "the second server to lead", func() bool { return leads(second) })
	awaitM3(t, "the second server to reactivate the item", func() bool { return reactivations()[after] > 0 })

	if got := reactivations(); len(got) != 2 || got[before] != 1 || got[after] != 1 {
		t.Fatalf("scheduled reactivations by item = %v, want one each", got)
	}
	check(t, db.View(ctx, func(r store.Reader) error {
		dossiers, err := r.Dossiers(ctx)
		check(t, err)
		kept := map[domain.ID]bool{}
		for _, d := range dossiers {
			kept[d.ID] = true
		}
		for id := range created {
			if !kept[id] {
				t.Errorf("item %s was lost", id)
			}
		}
		// The killed server may have committed one item whose answer never arrived.
		if len(kept) > len(created)+1 {
			t.Errorf("%d items exist, %d were created", len(kept), len(created))
		}
		return nil
	}))
}

// Nodes ask both servers for work at the same time, and every run is leased once.
func TestPostgresServersLeaseEachRunOnce(t *testing.T) {
	const items, node = 8, domain.ID("node-a")
	dsn := newPostgres(t)
	server := func() *fleet {
		f := openFleet(t, t.TempDir())
		f.db = openPostgres(t, dsn)
		f.configure(kernel.Config{})
		return f
	}
	a, b := server(), server()
	o, err := a.l0.CreateObjective(a.ctx(), owner, "Share the work", 1)
	check(t, err)
	_, err = b.l0.CreateKeyResult(b.ctx(), owner, o.ID, "Do it once")
	check(t, err)
	a.registerNode(node, nil)
	b.reportProbe(node, "pool-a", 100, true, "", nil)
	for n := range items {
		[]*fleet{a, b}[n%2].openDossier("Do one thing", nil, nil, nil)
	}
	a.sweep()
	b.sweep()

	leased := make(chan domain.Run, 10*items)
	var pulls sync.WaitGroup
	for _, f := range []*fleet{a, b, a, b} {
		pulls.Go(func() {
			for {
				res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), kernel.PullLeaseRequest{NodeID: node})
				if err != nil {
					t.Errorf("pull: %v", err)
				}
				if err != nil || !res.Leased {
					return
				}
				leased <- *res.Run
			}
		})
	}
	pulls.Wait()
	close(leased)
	runs, dossiers := map[domain.ID]bool{}, map[domain.ID]bool{}
	for run := range leased {
		if runs[run.ID] || dossiers[*run.DossierID] {
			t.Errorf("run %s of item %s was leased twice", run.ID, *run.DossierID)
		}
		runs[run.ID], dossiers[*run.DossierID] = true, true
	}
	equal(t, "items leased", len(dossiers), items)
	pairedEvents(t, a.db)
}
