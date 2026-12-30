package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"github.com/teuet/teuet/internal/work"
)

func TestLedgerSpaceReader(t *testing.T) {
	home := t.TempDir()
	if (watchConfig{postgres: "postgres"}).ledgerSpaceReader(home) != nil {
		t.Fatal("Postgres should have no disk reader")
	}
	read := (watchConfig{}).ledgerSpaceReader(home)
	if _, err := read(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing ledger: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ledgerName), []byte("ledger"), 0600); err != nil {
		t.Fatal(err)
	}
	space, err := read()
	if err != nil || space.Directory != home || space.Size != 6 {
		t.Fatalf("ledger space = %+v, %v", space, err)
	}
}

func TestBuildKernelConfigProposerCheckInterval(t *testing.T) {
	for _, tt := range []struct {
		name string
		scan time.Duration
		want time.Duration
	}{
		{"default", 0, 10 * time.Minute},
		{"normal", 5 * time.Second, 10 * time.Minute},
		{"one second", time.Second, 10 * time.Minute},
		{"sub-second", 50 * time.Millisecond, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := buildKernelConfig(nil, tt.scan)
			if cfg.ProposerCheckInterval != tt.want {
				t.Errorf("ProposerCheckInterval = %s, want %s", cfg.ProposerCheckInterval, tt.want)
			}
		})
	}
}

func startTestWatcher(t *testing.T, home string, s *operator, ticks <-chan time.Time) func() {
	requireTestServer(t)
	t.Helper()
	lock, err := acquireWriter(home)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := listenLocked(home)
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	soon := s.requestScan()
	go func() {
		err := serve(ctx, []httpEndpoint{{listener, testAPIHandler(s)}}, func(ctx context.Context) error {
			s.maintain(ctx, ticks, soon, io.Discard)
			return nil
		})
		listener.Close()
		done <- errors.Join(err, lock.Close())
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(testcmd.WaitTimeout):
			t.Error("watcher failed to stop")
		}
	})
	t.Cleanup(stop)
	return stop
}

type stoppingKernel struct {
	kernel.Service
	entered chan struct{}
}

func (k stoppingKernel) RegisterNode(ctx context.Context, _ domain.Principal, _ kernel.RegisterNodeRequest) (domain.Node, error) {
	close(k.entered)
	<-ctx.Done()
	return domain.Node{}, ctx.Err()
}

func (stoppingKernel) Sweep(context.Context) error { return nil }

func (stoppingKernel) Repositories(context.Context) ([]domain.Repository, error) { return nil, nil }

func TestStoppingWatcherRejectsNoCommand(t *testing.T) {
	home := newTestLedgerHome(t)
	entered := make(chan struct{})
	stop := startTestWatcher(t, home, &operator{l0: stoppingKernel{entered: entered}, actor: testActor, clock: fixedClock{}}, nil)
	failed := make(chan error, 1)
	go func() {
		_, err := commandResponse(t.Context(), home, request{Directory: home, Registration: &nodeRegistration{
			ID: "node-alice", TokenHash: hashToken("token"), QuotaSharing: domain.QuotaOwnOnly,
		}})
		failed <- err
	}()
	<-entered
	stop()
	if err := <-failed; !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want a lost connection", err)
	}
}

type scanKernel struct {
	kernel.Service
	mu      sync.Mutex
	repos   []domain.Repository
	ingests chan observer.Scan
	sweeps  chan time.Time
	clock   domain.Clock
	ids     domain.IDGenerator
}

func (k *scanKernel) RegisterRepository(_ context.Context, p domain.Principal, root string) (domain.Repository, error) {
	if p != testActor {
		return domain.Repository{}, kernel.ErrForbidden
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	repo := domain.Repository{ID: k.ids.NewID(), Root: root, Rev: 1, RegisteredAt: k.clock.Now()}
	k.repos = append(k.repos, repo)
	return repo, nil
}

func (k *scanKernel) Repositories(context.Context) ([]domain.Repository, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]domain.Repository{}, k.repos...), nil
}

func (k *scanKernel) Sweep(ctx context.Context) error {
	select {
	case k.sweeps <- k.clock.Now():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (k *scanKernel) Ingest(ctx context.Context, scan observer.Scan) error {
	k.mu.Lock()
	for i, repo := range k.repos {
		if repo.ID == scan.RepoID {
			if repo.Rev != scan.BaseRev {
				k.mu.Unlock()
				return errors.New("stale repository scan")
			}
			k.repos[i].Rev++
			k.repos[i].RefTips = scan.Tips
		}
	}
	k.mu.Unlock()
	select {
	case k.ingests <- scan:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type scanGit struct {
	observer.Observer
	mu       sync.Mutex
	tip      string
	badRepo  domain.ID
	artifact domain.Artifact
}

func (g *scanGit) Discover(_ context.Context, path string) (string, error) { return path, nil }

func (g *scanGit) Scan(_ context.Context, repo domain.Repository) (observer.Scan, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if repo.ID == g.badRepo {
		return observer.Scan{}, errors.New("fixture Git scan failure")
	}
	result := observer.Scan{RepoID: repo.ID, BaseRev: repo.Rev, Tips: []domain.GitTip{{Ref: "HEAD", OID: g.tip}}}
	if len(repo.RefTips) == 0 || repo.RefTips[0].OID != g.tip {
		result.Commits = []observer.Commit{{OID: g.tip, Artifact: g.artifact}}
	}
	return result, nil
}

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case value := <-c:
		return value
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for watcher")
		var zero T
		return zero
	}
}

func TestWatch(t *testing.T) {
	requireTestServer(t)
	home := testutil.SocketDir(t)
	k := &scanKernel{
		repos:   []domain.Repository{{ID: "repo-old", Root: "/fixture/old", Rev: 4, RefTips: []domain.GitTip{{Ref: "HEAD", OID: "checkpoint"}}}},
		ingests: make(chan observer.Scan, 8), sweeps: make(chan time.Time, 8),
		clock: fixedClock{}, ids: &testIDs{remaining: []domain.ID{"repo-new"}},
	}
	g := &scanGit{tip: "while-stopped"}
	ticks := make(chan time.Time, 1)
	stop := startTestWatcher(t, home, &operator{l0: k, git: g, actor: testActor}, ticks)
	if got := receive(t, k.sweeps); got != testTime {
		t.Fatalf("startup sweep time = %s", got)
	}
	if scan := receive(t, k.ingests); scan.RepoID != "repo-old" || scan.BaseRev != 4 || scan.Commits[0].OID != "while-stopped" {
		t.Fatalf("startup scan = %+v", scan)
	}

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "repo", "add", "--path", "/fixture/new", "--json"}
	if status := Run(t.Context(), args, nil, &stdout, &stderr); status != 0 {
		t.Fatalf("repo add status = %d: %s", status, &stderr)
	}
	var added domain.Repository
	if err := json.Unmarshal(stdout.Bytes(), &added); err != nil || added.ID != "repo-new" || added.RegisteredAt != testTime {
		t.Fatalf("registered repo = %+v: %v", added, err)
	}
	if scan := receive(t, k.ingests); scan.RepoID != "repo-old" || len(scan.Commits) != 0 {
		t.Fatalf("repeat scan = %+v", scan)
	}
	if scan := receive(t, k.ingests); scan.RepoID != "repo-new" || scan.BaseRev != 1 || scan.Commits[0].OID != "while-stopped" {
		t.Fatalf("registration scan = %+v", scan)
	}

	g.mu.Lock()
	g.tip = "while-running"
	g.mu.Unlock()
	ticks <- testTime
	_ = receive(t, k.sweeps)
	for range 2 {
		if scan := receive(t, k.ingests); len(scan.Commits) != 1 || scan.Commits[0].OID != "while-running" {
			t.Fatalf("interval scan = %+v", scan)
		}
	}
	stop()
	g.mu.Lock()
	g.tip = "before-restart"
	g.mu.Unlock()
	startTestWatcher(t, home, &operator{l0: k, git: g, actor: testActor}, ticks)
	_ = receive(t, k.sweeps)
	for _, wantRev := range []domain.Revision{7, 3} {
		if scan := receive(t, k.ingests); scan.BaseRev != wantRev || len(scan.Commits) != 1 || scan.Commits[0].OID != "before-restart" {
			t.Fatalf("restart scan = %+v, expected revision %d", scan, wantRev)
		}
	}
}

func startCommandSocket(t *testing.T, home string, s *operator) {
	t.Helper()
	requireTestServer(t)
	lock, err := acquireWriter(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	listener, err := listenLocked(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	server := &http.Server{Handler: testAPIHandler(s)}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
}

func TestSocketRouting(t *testing.T) {
	home := testutil.SocketDir(t)
	l0 := &routes{steerResult: steer.Result{Outcome: steer.Stale, CurrentRev: 3, Delta: []domain.AuditRow{{EventID: "delta-1"}}}}
	startCommandSocket(t, home, &operator{l0: l0, actor: testActor, clock: fixedClock{}, git: &gitRoutes{}})
	for _, test := range []struct {
		args string
		code int
		out  string
		more []string
	}{
		{args: "objective add --title Plan", code: 0, out: `objective ective-1 created: "Plan"`},
		{args: "objective add --title Plan --json", code: 0, out: `"objective-1"`},
		{args: "--json objective add --title Plan", code: 0, out: `"objective-1"`},
		{args: "events --after 41 --limit 2", code: 0, out: "#42", more: []string{"5m ago", "dossier.created", "dossier:d-1", "by test-owner"}},
		{args: "events --after 41 --limit 2 --json", code: 0, out: `"cursor": 42`},
		{args: "steer --scope cancel --dossier d-1 --base-rev 1", code: 1, out: "steer rejected (stale) on dossier d-1: current rev 3, delta events [delta-1]"},
		{args: "steer --scope cancel --dossier d-1 --base-rev 1 --json", code: 1, out: `"delta-1"`},
	} {
		t.Run(test.args, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := append([]string{"--home", home}, strings.Fields(test.args)...)
			if got := Run(t.Context(), args, nil, &stdout, &stderr); got != test.code || !strings.Contains(stdout.String(), test.out) {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", got, &stdout, &stderr)
			}
			for _, want := range test.more {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout = %q, missing %q", &stdout, want)
				}
			}
			if test.code == 1 && !strings.Contains(stderr.String(), "stale steer") {
				t.Fatalf("stderr = %q", &stderr)
			}
		})
	}
	// Non-TTY pipe defaults to JSON for machine consumers; global or trailing --text forces one-line human summaries.
	for _, tc := range []struct {
		name     string
		cmdArgs  []string
		wantJSON string
		wantText string
	}{
		{name: "objective add", cmdArgs: []string{"objective", "add", "--title", "Piped"}, wantJSON: `"objective-1"`, wantText: `objective ective-1 created: "Piped" (priority 0)`},
		{name: "kr add", cmdArgs: []string{"kr", "add", "--objective", "o-1", "--title", "Piped KR"}, wantJSON: `"kr-1"`, wantText: `kr kr-1 created under objective o-1: "Piped KR"`},
		{name: "repo add", cmdArgs: []string{"repo", "add", "--path", "/fixture/canonical"}, wantJSON: `"repo-1"`, wantText: `repo repo-1 registered: /fixture/canonical`},
	} {
		runPiped := func(t *testing.T, args []string) string {
			t.Helper()
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			status := Run(t.Context(), args, nil, w, &stderr)
			w.Close()
			data, readErr := io.ReadAll(r)
			r.Close()
			if readErr != nil || status != 0 {
				t.Fatalf("args=%v status=%d err=%v stdout=%q stderr=%q", args, status, readErr, data, &stderr)
			}
			return string(data)
		}
		t.Run(tc.name+" pipe defaults to JSON", func(t *testing.T) {
			out := runPiped(t, append([]string{"--home", home}, tc.cmdArgs...))
			if !strings.Contains(out, tc.wantJSON) || !json.Valid([]byte(out)) {
				t.Fatalf("pipe stdout = %q, want valid JSON containing %q", out, tc.wantJSON)
			}
		})
		t.Run(tc.name+" global --text forces one-line summary", func(t *testing.T) {
			out := runPiped(t, append([]string{"--home", home, "--text"}, tc.cmdArgs...))
			if !strings.Contains(out, tc.wantText) || strings.Count(out, "\n") != 1 {
				t.Fatalf("global --text stdout = %q, want one-line summary containing %q", out, tc.wantText)
			}
		})
		t.Run(tc.name+" trailing --text forces one-line summary", func(t *testing.T) {
			args := append([]string{"--home", home}, tc.cmdArgs...)
			args = append(args, "--text")
			out := runPiped(t, args)
			if !strings.Contains(out, tc.wantText) || strings.Count(out, "\n") != 1 {
				t.Fatalf("trailing --text stdout = %q, want one-line summary containing %q", out, tc.wantText)
			}
		})
	}
	client := &http.Client{Transport: unixTransport(home)}
	defer client.CloseIdleConnections()
	for _, body := range []string{
		`{"args":["status"],"directory":"/fixture","principal":{"kind":"human"}}`,
		`{"args":["objective","add","--title","Plan","--actor","another"],"directory":"/fixture"}`,
		`{"args":["ingest"],"directory":"/fixture"}`,
		`{"args":["start-run"],"directory":"/fixture"}`,
		`{"args":["receipt"],"directory":"/fixture"}`,
		`{"args":["status"],"directory":"relative"}`,
		`{"args":["status"],"directory":"/fixture"} {}`,
	} {
		res, err := client.Post("http://teuet/command", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("mutable or invalid request %s returned %d", body, res.StatusCode)
		}
	}
}

func TestNoWatcher(t *testing.T) {
	requireTestServer(t)
	home := t.TempDir()
	var stderr bytes.Buffer
	if status := Run(t.Context(), []string{"--home", home, "status"}, nil, io.Discard, &stderr); status != 1 || !strings.Contains(stderr.String(), "start teuet watch") {
		t.Fatalf("status = %d, stderr = %q", status, &stderr)
	}
	if _, err := os.Stat(filepath.Join(home, ledgerName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("client created a ledger: %v", err)
	}
}

// Without the copy in S3 the ledger would name a commit that no other machine can read.
func TestScanCopiesCommitsToS3BeforeIntake(t *testing.T) {
	content, digest := cas.Envelope(domain.ArtifactCommit, 1, []byte("commit-1\n"))
	k := &scanKernel{repos: []domain.Repository{{ID: "repo", Rev: 1}}, ingests: make(chan observer.Scan, 1)}
	bucket, err := cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}) // stands in for S3: only the interface matters
	if err != nil {
		t.Fatal(err)
	}
	s := &operator{l0: k, git: &scanGit{tip: "commit-1", artifact: domain.Artifact{SHA256: digest}}, casRoot: t.TempDir(), s3: bucket}
	s.scan(t.Context(), io.Discard)
	if len(k.ingests) != 0 {
		t.Fatal("a commit that was not copied reached the ledger")
	}
	if err := os.WriteFile(filepath.Join(s.casRoot, string(digest)), content, 0o600); err != nil {
		t.Fatal(err)
	}
	s.scan(t.Context(), io.Discard)
	receive(t, k.ingests)
	if got, err := bucket.Get(t.Context(), digest); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("copied commit = %q, %v", got, err)
	}
}

func TestScanContinuesAfterGitFailure(t *testing.T) {
	k := &scanKernel{
		repos:   []domain.Repository{{ID: "unreadable", Rev: 1}, {ID: "readable", Rev: 1}},
		ingests: make(chan observer.Scan, 4),
	}
	g := &scanGit{tip: "commit-1", badRepo: "unreadable"}
	s := &operator{l0: k, git: g}
	var log bytes.Buffer
	s.scan(t.Context(), &log)
	if scan := receive(t, k.ingests); scan.RepoID != "readable" || scan.BaseRev != 1 {
		t.Fatalf("scan after Git failure = %+v", scan)
	}
	if !strings.Contains(log.String(), `Git scan failed for repository "unreadable"`) || strings.Contains(log.String(), "fixture Git scan failure") {
		t.Fatalf("scan diagnostic = %q", &log)
	}
	g.badRepo = ""
	s.scan(t.Context(), &log)
	if scan := receive(t, k.ingests); scan.RepoID != "unreadable" || scan.BaseRev != 1 || len(scan.Commits) != 1 {
		t.Fatalf("retry from original checkpoint = %+v", scan)
	}
	if scan := receive(t, k.ingests); scan.RepoID != "readable" || scan.BaseRev != 2 || len(scan.Commits) != 0 {
		t.Fatalf("successful repository retained checkpoint = %+v", scan)
	}
}

// The serve loop's idle cycle (sweep, then scan) adds no audit or outbox rows,
// yet repository freshness keeps advancing. The first and each changed scan are audited.
func TestIdleCycleWritesNoEventsAndStaysFresh(t *testing.T) {
	requireTestServer(t)
	ctx := t.Context()
	home, checkout := t.TempDir(), t.TempDir()
	path := filepath.Join(home, ledgerName)
	db, err := store.OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()

	const interval = 30 * time.Second
	clock, ids := &stubClock{at: testTime}, localIDs{testActor.ID}
	l0 := kernel.New(db, clock, ids, buildKernelConfig(nil, interval), steer.New(ids), work.New(ids))
	s := &operator{l0: l0, git: observer.NewGit(filepath.Join(home, casName)), actor: testActor, clock: clock}
	runGit(t, checkout, "init", "-b", "main")
	runGit(t, checkout, "commit", "--allow-empty", "-m", "initial")
	root, err := s.git.Discover(ctx, checkout)
	if err == nil {
		_, err = l0.RegisterRepository(ctx, testActor, root)
	}
	if err != nil {
		t.Fatal(err)
	}

	var audit, outbox, scanned int
	cycle := func() (newAudit, newOutbox, newScans int) {
		t.Helper()
		if err := s.local().Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		if s.scan(ctx, &stderr); stderr.Len() != 0 {
			t.Fatal(stderr.String())
		}
		before := [3]int{audit, outbox, scanned}
		if err := ledger.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM audit_events), (SELECT count(*) FROM outbox),
			(SELECT count(*) FROM audit_events WHERE kind = 'repository.scanned')`).Scan(&audit, &outbox, &scanned); err != nil {
			t.Fatal(err)
		}
		return audit - before[0], outbox - before[1], scanned - before[2]
	}
	if _, _, scans := cycle(); scans != 1 {
		t.Fatalf("first scan recorded %d repository.scanned events, want 1", scans)
	}
	// Each idle cycle comes after the previous scan would have gone stale.
	for range 2 {
		clock.at = clock.at.Add(domain.ScanStaleIntervals*interval + time.Second)
		if a, o, _ := cycle(); a != 0 || o != 0 {
			t.Fatalf("idle cycle wrote %d audit and %d outbox rows", a, o)
		}
		view, err := l0.Now(ctx, "")
		if err != nil || view.Repositories.Value == nil || len(*view.Repositories.Value) != 1 {
			t.Fatalf("Now repositories = %+v, %v", view.Repositories, err)
		}
		if last := (*view.Repositories.Value)[0].LastSuccess; last.Value == nil || !last.Value.Equal(clock.at) || last.Stale {
			t.Fatalf("idle scan freshness = %+v, want fresh at %s", last, clock.at)
		}
	}
	runGit(t, checkout, "commit", "--allow-empty", "-m", "change")
	clock.at = clock.at.Add(interval)
	if a, o, scans := cycle(); scans != 1 || a != o {
		t.Fatalf("changed scan wrote %d audit, %d outbox and %d repository.scanned rows", a, o, scans)
	}
}

func TestAnnounceWatch(t *testing.T) {
	requireTestServer(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var b bytes.Buffer
	announceWatch(&b, "/h", []httpEndpoint{{listener: l}})
	if want := "teuet: watching /h; listening on " + l.Addr().String() + "\n"; b.String() != want {
		t.Fatalf("got %q, want %q", b.String(), want)
	}
}

func TestServeReportsLedgerUpgradeOnce(t *testing.T) {
	requireTestServer(t)
	home := testutil.SocketDir(t)
	path := filepath.Join(home, ledgerName)
	if err := writePrivateLine(filepath.Join(home, ownerName), "alice"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(readRepoFile(t, "internal/store/migrations/0001_baseline.sql") + `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0)) STRICT;
		INSERT INTO schema_migrations VALUES (1);`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	// Stop startup after the ledger opens so the output can be checked synchronously.
	stop := errors.New("stop before serving")
	deps := defaultWatchDeps()
	deps.localCAS = func(cas.LocalConfig) (cas.Store, error) { return nil, stop }
	for start := range 2 {
		var output bytes.Buffer
		if status := runCLI(t.Context(), []string{"--home", home, "serve"}, io.Discard, &output, dialCommand, deps, nil); status != 1 ||
			!strings.Contains(output.String(), stop.Error()) {
			t.Fatalf("serve exit %d: %s", status, &output)
		}
		version, err := store.SQLiteSchemaVersion(t.Context(), path)
		if err != nil || version <= 1 {
			t.Fatalf("ledger version = %d, %v", version, err)
		}
		copyPath := path + ".before-upgrade-v1"
		if version, err := store.SQLiteSchemaVersion(t.Context(), copyPath); version != 1 || err != nil {
			t.Fatalf("copy version = %d, %v", version, err)
		}
		line := fmt.Sprintf("Upgraded SQLite ledger from schema v1 to v%d. Backup: %s", version, copyPath)
		if count := strings.Count(output.String(), line); count != 1-start {
			t.Fatalf("serve start %d reported %d upgrades: %s", start+1, count, &output)
		}
	}
}
