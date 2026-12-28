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
	"github.com/teuet/teuet/internal/steer"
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

func TestPostgresMetricsReadsReplica(t *testing.T) {
	primary, replica := newPostgres(t), newPostgres(t)
	f := newCLI(t)
	stop := f.start("1h", "--pg", replica)
	repo := decodeJSON[domain.Repository](t, f.runJSON("repo", "add", "--path", newGitRepo(t).root))
	stop()

	f.start("1h", "--pg", primary, "--pg-replica", replica)
	report := decodeJSON[struct {
		RepoIDs []domain.ID `json:"repo_ids"`
	}](t, f.runJSON("metrics"))
	if len(report.RepoIDs) != 1 || report.RepoIDs[0] != repo.ID {
		t.Fatalf("metrics repositories = %v, want [%s] from the replica", report.RepoIDs, repo.ID)
	}
}

// Two servers share one Postgres. The leading one is killed while people create items on both.
// The other takes over and handles scheduled work, and no item is lost or handled twice.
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
	scheduled := func(c *api.Client, due time.Time) domain.ID {
		t.Helper()
		d, err := create(c)
		check(t, err)
		awaitM3(t, "the item to park", func() bool { // the leader works on it as well
			view, err := c.DossierView(ctx, d.ID)
			check(t, err)
			req := parkRequest(view.Dossier)
			req.Payload.Park.ReactivateWhen = &due
			_, err = c.ApplySteer(ctx, req)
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

	before := scheduled(first, time.Now().Add(100*time.Millisecond))
	awaitM3(t, "the first server to reactivate its item", func() bool { return reactivations()[before] > 0 })
	equal(t, "the standby leads", leads(second), false)

	var mu sync.Mutex
	created := map[domain.ID]bool{before: true}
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
	after := scheduled(second, time.Now())
	created[after] = true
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

// A ledger with open items moves while its server is stopped. The server goes on with the copy: it
// closes an item, continues the event cursors and knows the node and the person by their old tokens.
func TestPostgresServerContinuesMovedLedger(t *testing.T) {
	dsn, f, ctx := newPostgres(t), newCLI(t), t.Context()
	path := filepath.Join(f.home, "ledger.sqlite")
	local, err := api.NewClient(api.ClientConfig{UnixSocket: filepath.Join(f.home, "watch.sock")})
	check(t, err)
	stop := f.start("100ms")
	o, err := local.CreateObjective(ctx, "Outgrow the first store", 1)
	check(t, err)
	kr, err := local.CreateKeyResult(ctx, o.ID, "Lose nothing")
	check(t, err)
	create := func() domain.Dossier {
		t.Helper()
		d, err := local.CreateDossier(ctx, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Go on"}})
		check(t, err)
		return d
	}
	first, second := create(), create()
	person, _, _ := strings.Cut(string(f.run("--text", "token", "mint", "--member", string(owner.ID))), "\n")
	nodeToken := filepath.Join(f.home, "node-token")
	f.run("node", "register", "--id", "node-a", "--runtime", "fake", "--token-file", nodeToken)
	node, err := os.ReadFile(nodeToken)
	check(t, err)

	if _, stderr, err := f.invoke("ledger", "move", "--pg", dsn); err == nil || !strings.Contains(stderr, "a server uses this ledger: stop it") {
		t.Fatalf("a move beside a running server returned %v: %s", err, stderr)
	}
	stop()
	before, err := os.ReadFile(path)
	check(t, err)
	if out := string(f.run("--text", "ledger", "move", "--pg", dsn)); !strings.Contains(out, "Postgres has the same rows and contents") {
		t.Fatalf("the move printed %s", out)
	}
	compared := decodeJSON[struct {
		Same   bool
		Tables []store.TableComparison
	}](t, f.runJSON("ledger", "compare", "--pg", dsn))
	equal(t, "the copy is the same", compared.Same && len(compared.Tables) > 0, true)
	var last int64
	for _, table := range compared.Tables {
		if table.Table == "outbox" {
			last = table.Postgres.Rows // nothing was pruned
		}
	}

	f.start("100ms", "--pg", dsn, "--listen", "127.0.0.1:0")
	log, err := os.ReadFile(f.watcherLog)
	check(t, err)
	_, address, _ := strings.Cut(string(log), "watch.sock, ")
	address, _, _ = strings.Cut(address, "\n")
	remote := func(token string) *api.Client {
		t.Helper()
		client, err := api.NewClient(api.ClientConfig{BaseURL: "http://" + address, Token: strings.TrimSpace(token)})
		check(t, err)
		return client
	}
	_, err = remote(string(node)).Heartbeat(ctx, kernel.HeartbeatRequest{NodeID: "node-a"})
	check(t, err)
	awaitM3(t, "the item to close", func() bool { // the server works on it as well
		view, err := local.DossierView(ctx, first.ID)
		check(t, err)
		_, err = local.ApplySteer(ctx, steer.Request{DossierID: first.ID, BaseRev: &view.Dossier.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel})
		return err == nil
	})
	state := func(id domain.ID) domain.DossierState {
		view, err := remote(person).DossierView(ctx, id)
		check(t, err)
		return view.Dossier.State
	}
	equal(t, "state of the closed item", state(first.ID), domain.DossierCancelled)
	equal(t, "the other item is open", state(second.ID) != domain.DossierCancelled, true)
	third := create()
	equal(t, "number of the next item", third.Ordinal, second.Ordinal+1)
	events, err := local.Outbox(ctx, last, 1)
	check(t, err)
	equal(t, "cursor of the next event", events[0].Cursor, last+1)
	after, err := os.ReadFile(path)
	check(t, err)
	equal(t, "the SQLite ledger is untouched", string(after) == string(before), true)

	if _, stderr, err := f.invoke("ledger", "move"); err == nil || !strings.Contains(stderr, "--pg is required") {
		t.Fatalf("a move without a database returned %v: %s", err, stderr)
	}
}
