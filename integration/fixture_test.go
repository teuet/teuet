// Package integration exercises the Phase 0 release gate through L0 and the CLI.
package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

var epoch = time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
var owner = domain.Principal{ID: "test-owner", Kind: domain.PrincipalHuman}

type clock struct{ at time.Time }

func (c *clock) Now() time.Time { return c.at }

type ids struct {
	prefix string
	seq    atomic.Uint64
}

var fixturePrefixes sync.Map // the prefixes now in use

// newIDs gives each caller its own prefix, also when a test restarts L0 on the same ledger.
// The prefix follows from the test's name because L0 hashes IDs to choose audits and
// trials: a prefix that depended on scheduling would change what a test sees.
func newIDs(t *testing.T) *ids {
	t.Helper()
	for n := 0; ; n++ {
		sum := sha256.Sum256(fmt.Appendf(nil, "%s#%d", t.Name(), n))
		text := strconv.FormatUint(binary.BigEndian.Uint64(sum[:])|1<<63, 36)
		prefix := text[len(text)-4:]
		if _, taken := fixturePrefixes.LoadOrStore(prefix, true); !taken {
			t.Cleanup(func() { fixturePrefixes.Delete(prefix) })
			return &ids{prefix: prefix}
		}
	}
}

func (i *ids) NewID() domain.ID {
	return domain.ID(fmt.Sprintf("%s%04d", i.prefix, i.seq.Add(1)))
}

type ledger struct {
	t    *testing.T
	db   store.Database
	path string
	time *clock
	l0   kernel.Service
	git  observer.Observer
	cas  string
	kr   domain.ID
}

func service(db store.Store, c *clock, id *ids) kernel.Service {
	return kernel.New(db, c, id, kernel.Config{}, steer.New(id), work.New(id))
}

func newLedger(t *testing.T) *ledger {
	t.Helper()
	return newLedgerWithIDs(t, newIDs(t))
}

func newLedgerWithIDs(t *testing.T, id *ids) *ledger {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "ledger.sqlite")
	db := openTestLedger(t, path)
	c := &clock{at: epoch}
	cas := filepath.Join(root, "cas")
	f := &ledger{t: t, db: db, path: path, time: c, l0: service(db, c, id), git: observer.NewGit(cas), cas: cas}

	o, err := f.l0.CreateObjective(t.Context(), owner, "Verify the local release", 1)
	check(t, err)
	kr, err := f.l0.CreateKeyResult(t.Context(), owner, o.ID, "Observe and accept evidence")
	check(t, err)
	f.kr = kr.ID
	return f
}

// Close the empty ledger before copying it so SQLite checkpoints its schema to the main file.
var emptyLedger = sync.OnceValues(func() ([]byte, error) {
	path := filepath.Join(binaryDir, "empty-ledger.sqlite")
	db, err := store.OpenSQLite(context.Background(), path)
	if err != nil {
		return nil, err
	}
	if err := db.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

func openTestLedger(t *testing.T, path string) store.Database {
	t.Helper()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		copyEmptyLedger(t, path)
	} else {
		check(t, err)
	}
	db, err := store.OpenSQLite(t.Context(), path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	return db
}

func copyEmptyLedger(t *testing.T, path string) {
	t.Helper()
	schema, err := emptyLedger()
	check(t, err)
	check(t, os.WriteFile(path, schema, 0o600))
}

func decodeJSON[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var value T
	check(t, json.Unmarshal(raw, &value))
	return value
}

func (f *ledger) draft(goal string) domain.DossierDraft {
	return domain.DossierDraft{KRID: f.kr, Owner: owner.ID, Intent: domain.IntentDraft{Goal: goal}}
}

func (f *ledger) create(draft domain.DossierDraft) domain.Dossier {
	f.t.Helper()
	d, err := f.l0.CreateDossier(f.t.Context(), owner, draft)
	check(f.t, err)
	return d
}

func (f *ledger) dossier(id domain.ID) domain.Dossier {
	f.t.Helper()
	d, err := f.l0.Dossier(f.t.Context(), id)
	check(f.t, err)
	return d
}

func (f *ledger) now() domain.NowView {
	f.t.Helper()
	v, err := f.l0.Now(f.t.Context(), "")
	check(f.t, err)
	return v
}

func (f *ledger) repository(id domain.ID) domain.Repository {
	f.t.Helper()
	var repo domain.Repository
	f.view(func(r store.Reader) (err error) {
		repo, err = r.Repository(f.t.Context(), id)
		return err
	})
	return repo
}

func (f *ledger) scan(id domain.ID) observer.Scan {
	f.t.Helper()
	s, err := f.git.Scan(f.t.Context(), f.repository(id))
	check(f.t, err)
	return s
}

func (f *ledger) view(read func(store.Reader) error) {
	f.t.Helper()
	check(f.t, f.db.View(f.t.Context(), read))
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t *testing.T, label string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func readValue[T any](t *testing.T, label string, reading domain.Reading[T]) T {
	t.Helper()
	if reading.Value == nil || reading.Unavailable != "" || reading.Freshness == nil || reading.Basis == nil {
		t.Fatalf("%s missing value, freshness or basis: %+v", label, reading)
	}
	equal(t, label+" basis", *reading.Basis, domain.BasisMeasured)
	return *reading.Value
}

func unavailable[T any](t *testing.T, label string, reading domain.Reading[T]) {
	t.Helper()
	if reading.Value != nil || reading.Unavailable == "" || reading.Freshness == nil {
		t.Fatalf("%s should be unavailable with a reason and freshness: %+v", label, reading)
	}
}

func pairedEvents(t *testing.T, db store.Store) []domain.AuditRow {
	t.Helper()
	ctx := t.Context()
	var audit []domain.AuditRow
	check(t, db.View(ctx, func(r store.Reader) error {
		var err error
		audit, err = r.Audit(ctx, store.AuditFilter{})
		if err != nil {
			return err
		}
		seen := make(map[domain.ID]bool)
		const pageSize = 3
		var cursor int64
		var outbox []domain.AuditRow
		for {
			page, err := r.Outbox(ctx, cursor, pageSize)
			if err != nil {
				return err
			}
			if len(page) > pageSize {
				t.Fatalf("outbox returned %d rows for limit %d", len(page), pageSize)
			}
			for _, row := range page {
				if row.Cursor <= cursor || row.Event.EventID == "" || seen[row.Event.EventID] {
					t.Fatalf("invalid or repeated outbox row after cursor %d: %+v", cursor, row)
				}
				seen[row.Event.EventID] = true
				cursor = row.Cursor
				outbox = append(outbox, row.Event)
			}
			if len(page) == 0 {
				break
			}
		}
		for i := range audit {
			audit[i].Position = 0 // outbox rows have a cursor instead
		}
		// Retention prunes only the oldest outbox rows (SPEC §11.2).
		if len(outbox) > len(audit) || !reflect.DeepEqual(outbox, audit[len(audit)-len(outbox):]) {
			t.Fatalf("%d outbox events do not pair, in order, with the newest of %d audit rows", len(outbox), len(audit))
		}
		return nil
	}))
	return audit
}

func revisionEvent(t *testing.T, audit []domain.AuditRow, dossier domain.Dossier) domain.AuditRow {
	t.Helper()
	for _, row := range audit {
		if row.DossierID != nil && *row.DossierID == dossier.ID && row.DossierRev != nil && *row.DossierRev == dossier.Rev {
			return row
		}
	}
	t.Fatalf("missing paired audit event for dossier %s rev %d", dossier.ID, dossier.Rev)
	return domain.AuditRow{}
}

func hasEvent(audit []domain.AuditRow, kind domain.EventKind, id domain.ID) bool {
	return slices.ContainsFunc(audit, func(row domain.AuditRow) bool {
		return row.Kind == kind && row.EntityID == id
	})
}

func sqlLedger(t *testing.T, path string, readOnly bool) *sql.DB {
	t.Helper()
	dsn := path
	if readOnly {
		dsn = "file:" + path + "?mode=ro"
	}
	db, err := sql.Open("sqlite", dsn)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	return db
}

// SQLite's independent read path checks both directions of the pairing.
func checkSQLPairs(t *testing.T, db *sql.DB) {
	t.Helper()
	const query = `SELECT
		(SELECT count(*) FROM audit_events a LEFT JOIN outbox o USING (event_id) WHERE o.event_id IS NULL)
		+ (SELECT count(*) FROM outbox o LEFT JOIN audit_events a USING (event_id) WHERE a.event_id IS NULL),
		(SELECT count(*) FROM outbox)`
	var unmatched, total int
	check(t, db.QueryRowContext(t.Context(), query).Scan(&unmatched, &total))
	equal(t, "unpaired SQLite rows", unmatched, 0)
	if total == 0 {
		t.Fatal("outbox is empty")
	}
}

type gitRepo struct {
	t    *testing.T
	root string
}

func gitEnvKeys() []string {
	var keys []string
	for _, env := range os.Environ() {
		name, _, _ := strings.Cut(env, "=")
		if strings.HasPrefix(name, "GIT_") {
			keys = append(keys, name)
		}
	}
	return keys
}

func newGitRepo(t *testing.T) gitRepo {
	t.Helper()
	return newGitRepoAt(t, t.TempDir())
}

func newGitRepoAt(t *testing.T, root string) gitRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("the Phase 0 release gate requires Git: %v", err)
	}
	g := gitRepo{t: t, root: filepath.Join(root, "checkout")}
	check(t, os.Mkdir(g.root, 0o700))
	g.run("init", "--quiet", "--initial-branch=main", "--object-format=sha1")
	// Keep repository-local defaults for commands that clear the Git environment.
	config, err := os.OpenFile(filepath.Join(g.root, ".git", "config"), os.O_WRONLY|os.O_APPEND, 0)
	check(t, err)
	_, err = fmt.Fprintf(config, "\n[core]\n\thooksPath = %q\n[user]\n\tname = alice\n\temail = alice@example.invalid\n",
		filepath.ToSlash(filepath.Join(root, "empty-hooks")))
	closeErr := config.Close()
	check(t, err)
	check(t, closeErr)
	return g
}

func (g gitRepo) run(args ...string) string {
	g.t.Helper()
	out, err := merge.RunGitCombined(g.t.Context(), func() *exec.Cmd {
		c := exec.CommandContext(g.t.Context(), "git", args...)
		c.Dir = g.root
		return c
	})
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (g gitRepo) commit(message string, gitOptions ...string) string {
	g.t.Helper()
	// Change the worktree as an ordinary developer would. The fixture has no
	// reference trailers, hooks, credentials, or external Git configuration.
	path := filepath.Join(g.root, "fixture.txt")
	check(g.t, os.WriteFile(path, []byte(message+"\n"), 0o600))
	g.run("add", "fixture.txt")
	g.run(append(gitOptions, "commit", "--quiet", "-m", message)...)
	return g.run("rev-parse", "HEAD")
}

func (g gitRepo) commitAt(message string, when time.Time) string {
	g.t.Helper()
	path := filepath.Join(g.root, "fixture.txt")
	check(g.t, os.WriteFile(path, []byte(message+"\n"), 0o600))
	g.run("add", "fixture.txt")
	ts := when.UTC().Format(time.RFC3339)
	out, err := merge.RunGitCombined(g.t.Context(), func() *exec.Cmd {
		c := exec.CommandContext(g.t.Context(), "git", "commit", "--quiet", "-m", message)
		c.Dir = g.root
		c.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+ts, "GIT_COMMITTER_DATE="+ts)
		return c
	})
	if err != nil {
		g.t.Fatalf("git commit at %s: %v\n%s", ts, err, out)
	}
	return g.run("rev-parse", "HEAD")
}

func checkEnvelope(t *testing.T, root string, art domain.Artifact, oid string) {
	t.Helper()
	var found int
	check(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != string(art.SHA256) {
			return err
		}
		found++
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(content, []byte("commit\x001\x00"+oid+"\n")) {
			t.Errorf("CAS object %s does not contain exactly the schema 1 commit envelope", art.SHA256)
		}
		return nil
	}))
	equal(t, "stored CAS blobs for the hash", found, 1)
	equal(t, "CAS ref", art.CASRef, "cas:sha256:"+string(art.SHA256))
	equal(t, "observed type", art.Type, domain.ArtifactCommit)
	equal(t, "observed schema", art.SchemaVer, 1)
	if art.SecretScan != domain.ScanClean && art.SecretScan != domain.ScanRedacted {
		t.Fatalf("artifact stored with unsafe scan status %q", art.SecretScan)
	}
}

func parkRequest(d domain.Dossier) steer.Request {
	return steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerPark, BaseRev: &d.Rev,
		Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "Await the follow-up"}},
	}
}

func (f *ledger) register(g gitRepo) domain.Repository {
	f.t.Helper()
	return f.registerWithOptions(g, work.RegisterRequest{All: true})
}

func (f *ledger) registerWithOptions(g gitRepo, req work.RegisterRequest) domain.Repository {
	f.t.Helper()
	ctx := f.t.Context()
	root, err := f.git.Discover(ctx, g.root)
	check(f.t, err)
	req.Root = root
	repo, err := f.l0.RegisterRepositoryWithOptions(ctx, owner, req)
	check(f.t, err)
	return repo
}

func park(ctx context.Context, svc kernel.Service, d domain.Dossier) (steer.Result, error) {
	return svc.ApplySteer(ctx, owner, parkRequest(d))
}
