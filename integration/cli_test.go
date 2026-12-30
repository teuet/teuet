package integration

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type cliFixture struct {
	t          *testing.T
	bin, home  string
	dir        string
	watcherLog string
	tick       time.Duration // between two attempts of poll, 25ms when zero
}

const fixtureVersion = "v0.1.0"

var (
	binaryDir      string
	machineOverlay string
	buildTeuet     = sync.OnceValues(func() (string, error) {
		return buildBinary("teuet", "./cmd/teuet", "-ldflags", "-X github.com/teuet/teuet/internal/cli.Version="+fixtureVersion)
	})
	buildFake = sync.OnceValues(func() (string, error) { return buildBinary("fake", "./plugins/runtime/fake") })
)

func TestMain(m *testing.M) {
	if !serverTestPlatform() {
		return
	}
	nodeagent.CurrentMachine = func() nodeagent.Machine { // whatever the host is doing
		return nodeagent.Machine{Cores: 16, MemoryTotal: 64 << 30, MemoryAvailable: 60 << 30}
	}
	var err error
	// Keep runtime sockets short.
	binaryDir, err = os.MkdirTemp(testutil.ShortTempDir(), "teuet-integration-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(binaryDir)
	machineOverlay, err = writeMachineOverlay()
	if err != nil {
		log.Fatal(err)
	}
	configureFixtures()
	m.Run()
}

// Binaries run in child processes and cannot inherit TestMain's CurrentMachine.
func writeMachineOverlay() (string, error) {
	const source = `package nodeagent

func init() {
	CurrentMachine = func() Machine {
		return Machine{Cores: 16, MemoryTotal: 64 << 30, MemoryAvailable: 60 << 30,
			cpuSome60: new(0.0), memoryFull60: new(0.0)}
	}
}
`
	fixture := filepath.Join(binaryDir, "machine.go")
	if err := os.WriteFile(fixture, []byte(source), 0o600); err != nil {
		return "", err
	}
	target, err := filepath.Abs("../internal/nodeagent/machine_fixture.go")
	if err != nil {
		return "", err
	}
	overlay, err := json.Marshal(struct{ Replace map[string]string }{map[string]string{target: fixture}})
	if err != nil {
		return "", err
	}
	path := filepath.Join(binaryDir, "machine-overlay.json")
	return path, os.WriteFile(path, overlay, 0o600)
}

// Install the common environment once so independent fixtures can run in parallel.
func configureFixtures() {
	for _, key := range []string{"TEUET_L3_SESSION", "TEUET_HOME", "TEUET_HOST_L3_MEMBER", "TEUET_PG", "TEUET_PG_REPLICA"} {
		if err := os.Unsetenv(key); err != nil {
			log.Fatal(err)
		}
	}
	for _, key := range gitEnvKeys() {
		if err := os.Unsetenv(key); err != nil {
			log.Fatal(err)
		}
	}
	instructions := filepath.Join(binaryDir, "instructions.md")
	if err := os.WriteFile(instructions, []byte("Fixture instructions"), 0o600); err != nil {
		log.Fatal(err)
	}
	for key, value := range map[string]string{
		"GIT_CONFIG_GLOBAL":                    filepath.Join(binaryDir, "unused-gitconfig"),
		"GIT_AUTHOR_NAME":                      "alice",
		"GIT_AUTHOR_EMAIL":                     "alice@example.invalid",
		"GIT_AUTHOR_DATE":                      "2001-02-03T04:05:06Z",
		"GIT_COMMITTER_NAME":                   "bob",
		"GIT_COMMITTER_EMAIL":                  "bob@example.invalid",
		"GIT_COMMITTER_DATE":                   "2001-02-03T04:05:06Z",
		"TEUET_FAKE_INSTRUCTION_SURFACE_FILES": instructions,
	} {
		if err := os.Setenv(key, value); err != nil {
			log.Fatal(err)
		}
	}
	testcmd.IsolateGitConfig()
}

func buildBinary(name, pkg string, flags ...string) (string, error) {
	path := filepath.Join(binaryDir, name)
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitTimeout)
	defer cancel()
	args := []string{"build", "-buildvcs=false", "-o", path}
	if pkg == "./cmd/teuet" {
		args = append(args, "-overlay", machineOverlay)
	}
	cmd := exec.CommandContext(ctx, "go", append(append(args, flags...), pkg)...)
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", pkg, err, out)
	}
	return path, nil
}

func fakeBinary(t *testing.T) string {
	t.Helper()
	path, err := buildFake()
	check(t, err)
	return path
}

// cliTempDir leaves room for the watcher socket inside a project ledger.
func cliTempDir(t *testing.T) string {
	t.Helper()
	const projectSocket = "/.teuet/projects/checkout-0123456789abcdef/watch.sock"
	if len(os.TempDir())+1+10+len(projectSocket) >= 104 {
		return testutil.SocketDir(t)
	}
	dir, err := os.MkdirTemp("", "")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(dir)) })
	return dir
}

func newCLI(t *testing.T) *cliFixture {
	t.Helper()
	bin, err := buildTeuet()
	check(t, err)
	f := &cliFixture{t: t, bin: bin, home: filepath.Join(cliTempDir(t), "home")}
	f.initLedger(owner.ID)
	return f
}

// initLedger starts from the migrated schema and leaves owner and policy setup to the CLI.
func (f *cliFixture) initLedger(ownerID domain.ID) {
	f.t.Helper()
	check(f.t, os.Mkdir(f.home, 0o700))
	copyEmptyLedger(f.t, filepath.Join(f.home, "ledger.sqlite"))
	f.run("init", "--owner", string(ownerID))
}

func (f *cliFixture) invoke(args ...string) (out []byte, stderr string, err error) {
	ctx, cancel := context.WithTimeout(f.t.Context(), testutil.WaitTimeout)
	defer cancel()
	var messages bytes.Buffer
	cmd := exec.CommandContext(ctx, f.bin, append([]string{"--home", f.home}, args...)...)
	cmd.Dir = f.dir
	cmd.Stderr = &messages
	out, err = cmd.Output()
	return out, messages.String(), err
}

func (f *cliFixture) run(args ...string) []byte {
	f.t.Helper()
	out, stderr, err := f.invoke(args...)
	if err != nil {
		f.t.Fatalf("teuet %v: %v\n%s\n%s", args, err, stderr, out)
	}
	return out
}

func (f *cliFixture) runJSON(args ...string) []byte {
	f.t.Helper()
	return f.run(append([]string{"--json"}, args...)...)
}

func cliJSON[T any](f *cliFixture, args ...string) T {
	f.t.Helper()
	return decodeJSON[T](f.t, f.run(args...))
}

func (f *cliFixture) poll(description string, attempt func() bool) {
	f.t.Helper()
	deadline := time.NewTimer(testutil.WaitTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(cmp.Or(f.tick, 25*time.Millisecond))
	defer tick.Stop()
	for {
		if attempt() {
			return
		}
		select {
		case <-f.t.Context().Done():
			f.t.Fatal(f.t.Context().Err())
		case <-deadline.C:
			log, _ := os.ReadFile(f.watcherLog)
			f.t.Fatalf("timed out waiting for %s\nwatcher log:\n%s", description, tail(log, 4000))
		case <-tick.C:
		}
	}
}

func (f *cliFixture) start(interval string, flags ...string) func() {
	f.t.Helper()
	watch := f.startProcess("watch", nil, append([]string{"watch", "--interval", interval}, flags...)...)
	f.watcherLog = watch.logPath
	ctx, cancel := context.WithTimeout(f.t.Context(), testutil.WaitTimeout)
	defer cancel()
	client, err := api.NewClient(api.ClientConfig{UnixSocket: filepath.Join(f.home, "watch.sock")})
	check(f.t, err)
	f.poll("the watcher socket to serve Now", func() bool {
		select {
		case <-watch.done:
			log, _ := os.ReadFile(watch.logPath)
			f.t.Fatalf("watcher exited before serving Now\n%s", tail(log, 4000))
		default:
		}
		_, err := client.Now(ctx)
		return err == nil
	})
	return watch.stop
}

type testProcess struct {
	done    <-chan struct{}
	logPath string
	stop    func()
}

func (f *cliFixture) startProcess(name string, env []string, args ...string) testProcess {
	f.t.Helper()
	log, err := os.CreateTemp(f.home, name+"-*")
	check(f.t, err)
	f.t.Cleanup(func() { check(f.t, log.Close()) })
	cmd := exec.Command(f.bin, append([]string{"--home", f.home}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = log, log
	check(f.t, cmd.Start())
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	stop := sync.OnceFunc(func() {
		select {
		case <-done: // it exited on its own, as a --once node does; only a failure is news
			if waitErr != nil {
				f.t.Errorf("%s exited: %v", name, waitErr)
			}
			return
		default:
		}
		killErr := cmd.Process.Kill()
		if killErr != nil {
			f.t.Errorf("kill %s: %v", name, killErr)
		}
		select {
		case <-done:
			if killErr == nil && waitErr == nil {
				f.t.Errorf("%s exited successfully after SIGKILL", name)
			}
			if name == "watch" {
				waitWriterLock(f.t, f.home)
			}
		case <-time.After(testutil.WaitTimeout):
			f.t.Errorf("%s did not exit", name)
		}
	})
	f.t.Cleanup(stop)
	return testProcess{done: done, logPath: log.Name(), stop: stop}
}

func (f *cliFixture) startNode(id, runtime, pool string, models []domain.ModelCapability, env []string, repo domain.ID, g gitRepo, flags ...string) testProcess {
	f.t.Helper()
	f.writeNodeConfig(fmt.Sprintf(`{"runtimes":[%s],"repo_roots":{%q:%q}}`, fakeRuntimeJSON(f.t, runtime, pool, models), repo, g.root))
	return f.startProcess(id, env, append([]string{"node", "run", "--node", id,
		"--heartbeat-interval", "50ms", "--probe-interval", "50ms", "--poll-interval", "50ms",
	}, flags...)...)
}

func (f *cliFixture) writeNodeConfig(content string) {
	f.t.Helper()
	check(f.t, os.WriteFile(filepath.Join(f.home, nodeagent.NodeConfigName), []byte(content), 0o600))
}

func fixtureModels(tiers ...domain.ModelTier) []domain.ModelCapability {
	models := make([]domain.ModelCapability, 0, len(tiers))
	for _, tier := range tiers {
		models = append(models, domain.ModelCapability{Name: string(tier), Tier: tier})
	}
	return models
}

func fakeRuntimeJSON(t *testing.T, runtime, pool string, models []domain.ModelCapability) string {
	t.Helper()
	spec, err := json.Marshal(nodeagent.RuntimeSpec{
		Name: runtime, Command: fakeBinary(t), PoolID: domain.ID(pool), ModelCapabilities: models,
	})
	check(t, err)
	return string(spec)
}

func tail(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

type cliNow struct {
	Version int       `json:"contract_version"`
	AsOf    time.Time `json:"as_of"`
	Inbox   domain.Reading[[]struct {
		Asks []struct {
			ID         domain.ID
			Kind       domain.AskKind
			Tier       domain.InboxTier
			Deadline   time.Time
			DossierIDs []domain.ID `json:"dossier_ids"`
		}
		Evidence struct {
			EventIDs []domain.ID `json:"event_ids"`
		}
	}]
	Waiting domain.Reading[[]struct {
		DossierID  domain.ID           `json:"dossier_id"`
		State      domain.DossierState `json:"state"`
		WaitingOn  domain.WaitingOn    `json:"waiting_on"`
		ParkReason *domain.ParkReason  `json:"park_reason"`
	}]
	ActiveRuns domain.Reading[[]struct {
		ID         domain.ID
		DossierID  domain.ID `json:"dossier_id"`
		Role       domain.RunRole
		NodeID     domain.ID `json:"node_id"`
		LeaseEpoch int64     `json:"lease_epoch"`
		QueuedAt   time.Time `json:"queued_at"`
		Cost       domain.Reading[float64]
	}] `json:"active_runs"`
	Repositories domain.Reading[[]struct {
		RepoID      domain.ID                 `json:"repo_id"`
		LastSuccess domain.Reading[time.Time] `json:"last_success"`
	}]
	Detector domain.Reading[int]     `json:"detector_alerts"`
	Nodes    domain.Reading[int]     `json:"node_health"`
	Quota    domain.Reading[float64] `json:"quota"`
	Budget   domain.Reading[float64] `json:"budget_remaining_usd"`
}

type cliMeasurement struct {
	Name           metrics.Name
	Fraction       string
	Reading        domain.Reading[float64]
	ObservationIDs []domain.ID `json:"observation_ids"`
}

func (f *cliFixture) show(id domain.ID) domain.Dossier {
	view := cliJSON[struct {
		Dossier domain.Dossier `json:"dossier"`
	}](f, "dossier", "show", "--dossier", string(id))
	return view.Dossier
}

func (f *cliFixture) events(after int64) []domain.OutboxRow {
	f.t.Helper()
	return cliJSON[[]domain.OutboxRow](f, "events", "--after", strconv.FormatInt(after, 10), "--limit", "500")
}

// The CLI cannot register runs. Seed one through the trusted API before
// starting the watcher, then verify that Now renders its recorded fields.
func (f *cliFixture) seedRun() domain.Run {
	t := f.t
	t.Helper()
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(f.home, "ledger.sqlite"))
	check(t, err)
	defer func() { check(t, db.Close()) }()
	c := &clock{at: time.Now().UTC().Truncate(time.Microsecond)}
	l0 := service(db, c, newIDs(t))
	o, err := l0.CreateObjective(ctx, owner, "Validate the local run view", 1)
	check(t, err)
	kr, err := l0.CreateKeyResult(ctx, owner, o.ID, "Surface a trusted local run")
	check(t, err)
	fx := &ledger{t: t, db: db, time: c, l0: l0, kr: kr.ID}
	return fx.start(fx.create(fx.draft("Track an active execution")), domain.RunWorker)
}

// P0-01, P0-30, P0-36–42, P0-44–45, P0-48: a real CLI writer observes
// ordinary Git commits, catches up on startup, and serves L0's read models.
func TestCLIReleaseGate(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	history := g.commit("First commit before registration")
	g.run("branch", "independent")

	f := newCLI(t)
	run := f.seedRun()
	stop := f.start("50ms")
	dbPath := filepath.Join(f.home, "ledger.sqlite")
	db := sqlLedger(t, dbPath, true)
	_, stderr, err := f.invoke("watch", "--interval", "1h")
	if err == nil || !strings.Contains(stderr, "writer already owns") {
		t.Fatalf("second watcher did not fail on writer contention: %v, %s", err, stderr)
	}
	header := make([]byte, 16)
	file, err := os.Open(dbPath)
	check(t, err)
	_, err = file.ReadAt(header, 0)
	check(t, file.Close())
	check(t, err)
	equal(t, "SQLite file header", string(header), "SQLite format 3\x00")

	empty := cliJSON[cliNow](f, "status")
	equal(t, "empty inbox is a measured list", len(readValue(t, "inbox", empty.Inbox)), 0)
	o := cliJSON[domain.Objective](f, "objective", "add", "--title", "Release evidence")
	kr := cliJSON[domain.KeyResult](f, "kr", "add", "--objective", string(o.ID), "--title", "Observe local work")
	f.dir = f.home
	add := func(goal string, flags ...string) domain.Dossier {
		args := []string{"do", "--detach", "--kr", string(kr.ID), "--goal", goal}
		return doEventItem(t, f.runJSON(append(args, flags...)...), "created")
	}
	if _, stderr, err := f.invoke("dossier", "add", "--kr", string(kr.ID), "--goal", "Removed"); err == nil ||
		!strings.Contains(stderr, "teuet do --detach") || strings.Contains(strings.TrimSpace(stderr), "\n") {
		t.Fatalf("dossier add should fail in one line naming teuet do --detach: err=%v stderr=%q", err, stderr)
	}
	repo := cliJSON[domain.Repository](f, "repo", "add", "--path", g.root, "--all")
	target := add("Link evidence from the bound ref", "--check", `{"id":"human","kind":"human","spec":"Reviewed the current evidence","required":true}`)
	waiting := add("Wait for a dependency", "--depends-on", string(target.ID))
	parked := add("Keep this work parked")
	// Cost never gates dispatch, so the watcher's next sweep records that no node can
	// take the new work (waiting_on=node, a new revision). Read revisions after it.
	for _, d := range []*domain.Dossier{&target, &parked} {
		f.poll("the node wait on "+string(d.ID), func() bool {
			*d = f.show(d.ID)
			return d.WaitingOn == domain.WaitNode
		})
	}
	parkResult := cliJSON[steer.Result](f, "steer", "--dossier", string(parked.ID), "--scope", "park",
		"--base-rev", fmt.Sprint(parked.Rev), "--reason", "Defer until the next release")
	equal(t, "CLI park", parkResult.Outcome, steer.Applied)
	askDossier := add("Review field acceptance")
	ask := cliJSON[domain.Ask](f, "ask", "open", "--kind", "field_acceptance", "--dossier", string(askDossier.ID),
		"--question", "Is the fixture ready?", "--option", "ready", "--option", "hold", "--tier", "P1", "--timeout", "keep_waiting")
	f.pollObservations(db, "registration-time history", "true", 1)
	f.poll("the ref binding", func() bool {
		out, stderr, err := f.invoke("repo", "bind", "--repo", string(repo.ID), "--ref", "refs/heads/main",
			"--dossier", string(target.ID), "--base-rev", fmt.Sprint(target.Rev))
		if err != nil && strings.Contains(stderr, "stale repository revision") {
			return false // A background scan won the repository revision; retry the fresh CLI snapshot.
		}
		if err != nil {
			t.Fatalf("bind: %v, %s, %s", err, stderr, out)
		}
		return true
	})
	// Simulate a deliberate local change to a protected branch.
	boundOID := g.commit("A normal commit on the bound branch", "-c", "core.hooksPath="+os.DevNull)
	g.run("switch", "--quiet", "independent")
	onlineOID := g.commit("A normal commit on an independent branch", "-c", "core.hooksPath="+os.DevNull)
	var online cliNow
	var delivered domain.Dossier
	f.pollObservations(db, "the bound and the independent commit", "true", 3)
	f.poll("bound delivery from background observation", func() bool {
		online = cliJSON[cliNow](f, "status")
		delivered = f.show(target.ID)
		return delivered.State == domain.DossierDelivered
	})
	equal(t, "Now contract version", online.Version, domain.ReadContractVersion)
	if online.AsOf.IsZero() || delivered.Delivery == nil || delivered.ConfirmedAt != nil {
		t.Fatalf("watcher did not expose current, unconfirmed delivery: %+v", delivered)
	}
	groups := readValue(t, "inbox", online.Inbox)
	if len(groups) != 1 || len(groups[0].Asks) != 1 || len(groups[0].Evidence.EventIDs) == 0 {
		t.Fatalf("Now inbox should expose the Ask and its evidence: %+v", groups)
	}
	gotAsk := groups[0].Asks[0]
	if gotAsk.ID != ask.ID || gotAsk.Kind != ask.Kind || gotAsk.Tier != ask.Tier ||
		!gotAsk.Deadline.Equal(ask.Deadline) || !slices.Equal(gotAsk.DossierIDs, ask.DossierIDs) {
		t.Fatalf("Now Ask %+v does not match L0 Ask %+v", gotAsk, ask)
	}
	var foundWait, foundPark bool
	for _, row := range readValue(t, "waiting dossiers", online.Waiting) {
		if row.DossierID == waiting.ID {
			equal(t, "CLI wait reason", row.WaitingOn, waiting.WaitingOn)
			equal(t, "CLI wait state", row.State, waiting.State)
			equal(t, "actual dependency wait", row.WaitingOn, domain.WaitDeps)
			foundWait = true
		}
		if row.DossierID == parked.ID {
			equal(t, "CLI park state", row.State, domain.DossierParked)
			if row.ParkReason == nil || row.ParkReason.Text != "Defer until the next release" {
				t.Fatalf("CLI did not render the recorded park reason: %+v", row)
			}
			foundPark = true
		}
	}
	if !foundWait || !foundPark {
		t.Fatal("Now omitted the waiting or parked dossier")
	}
	runs := readValue(t, "active runs", online.ActiveRuns)
	if len(runs) != 1 || runs[0].ID != run.ID || runs[0].DossierID != *run.DossierID || runs[0].Role != run.Role ||
		runs[0].NodeID != run.NodeID || runs[0].LeaseEpoch != run.LeaseEpoch || !runs[0].QueuedAt.Equal(run.QueuedAt) {
		t.Fatalf("CLI active run %+v differs from L0 run %+v", runs, run)
	}
	unavailable(t, "run cost", runs[0].Cost)
	_ = readValue(t, "detector feed", online.Detector)
	unavailable(t, "node health", online.Nodes)
	unavailable(t, "quota", online.Quota)
	unavailable(t, "budget", online.Budget)
	repos := readValue(t, "repository freshness", online.Repositories)
	if len(repos) != 1 || repos[0].RepoID != repo.ID {
		t.Fatalf("Now repository scope = %+v, want %s", repos, repo.ID)
	}
	lastScan := readValue(t, "successful scan", repos[0].LastSuccess)

	observation := func(oid string) (id domain.ID, linked *domain.ID) {
		t.Helper()
		check(t, db.QueryRowContext(t.Context(),
			"SELECT id, auto_linked_dossier_id FROM observations WHERE repo_id = ? AND git_oid = ?", repo.ID, oid).Scan(&id, &linked))
		return id, linked
	}
	for _, oid := range []string{history, onlineOID} {
		if _, linked := observation(oid); linked != nil {
			t.Fatalf("commit %s outside the binding is linked to %s", oid, *linked)
		}
	}
	var artifact domain.Hash
	var linked domain.ID
	check(t, db.QueryRowContext(t.Context(),
		"SELECT artifact_sha256, auto_linked_dossier_id FROM observations WHERE repo_id = ? AND git_oid = ?",
		repo.ID, boundOID).Scan(&artifact, &linked))
	equal(t, "automatic evidence link target", linked, target.ID)
	equal(t, "automatic delivery artifact", artifact, delivered.Delivery.ArtifactSHA256)
	f.poll("a repeat background scan", func() bool {
		view := cliJSON[cliNow](f, "status")
		repos := readValue(t, "repository freshness", view.Repositories)
		return readValue(t, "repeat scan timestamp", repos[0].LastSuccess).After(lastScan)
	})
	equal(t, "repeat watch scan leaves delivery revision", f.show(target.ID).Rev, delivered.Rev)
	onlineEvents := f.events(0)
	if len(onlineEvents) == 0 {
		t.Fatal("watcher event stream is empty")
	}
	var observationEvents int
	for _, row := range onlineEvents {
		if row.Event.Kind == domain.EventObservationRecorded {
			observationEvents++
		}
	}
	equal(t, "events for Git observations while online", observationEvents, 3)
	cursor := onlineEvents[len(onlineEvents)-1].Cursor

	stop()
	offlineOID := g.commit("A normal commit while the watcher is down", "-c", "core.hooksPath="+os.DevNull)
	f.start("1h") // Only startup maintenance can catch the offline commit in this test.
	f.pollObservations(db, "startup catch-up after an unclean restart", "true", 4)
	offlineID, _ := observation(offlineOID)
	equal(t, "delivery revision after restart", f.show(target.ID).Rev, delivered.Rev)
	recoveredEvents := f.events(0)
	if len(recoveredEvents) < len(onlineEvents) {
		t.Fatal("restart lost committed outbox rows")
	}
	for i, row := range onlineEvents {
		equal(t, "recovered event cursor", recoveredEvents[i].Cursor, row.Cursor)
		equal(t, "recovered event ID", recoveredEvents[i].Event.EventID, row.Event.EventID)
	}
	var catchUpEvents int
	for _, row := range f.events(cursor) {
		if row.Cursor <= cursor {
			t.Fatalf("events after %d returned cursor %d", cursor, row.Cursor)
		}
		if row.Event.Kind == domain.EventObservationRecorded {
			catchUpEvents++
			equal(t, "startup observation", row.Event.EntityID, offlineID)
		}
	}
	equal(t, "new observations on startup", catchUpEvents, 1)

	cliJSON[domain.Verdict](f, "verdict", "--dossier", string(target.ID), "--intent-rev", fmt.Sprint(delivered.Intent.Rev),
		"--artifact", string(artifact), "--decision", "approve", "--reason", "Reviewed the current evidence", "--idempotency-key", "cli-approval")
	equal(t, "CLI confirmation after approval", f.show(target.ID).State, domain.DossierConfirmed)

	report := cliJSON[struct {
		Version      int `json:"metric_def_ver"`
		Measurements []cliMeasurement
		SessionScope domain.Reading[int] `json:"session_scope"`
		GitScope     string              `json:"git_scope"`
	}](f, "metrics")
	equal(t, "CLI metric definition", report.Version, metrics.DefinitionVersion)
	unavailable(t, "session scope", report.SessionScope)
	if !strings.Contains(report.GitScope, "outside the observation scope") {
		t.Fatalf("missing Git observation scope exclusion: %q", report.GitScope)
	}
	i := slices.IndexFunc(report.Measurements, func(m cliMeasurement) bool { return m.Name == metrics.LinkageRate })
	if i < 0 {
		t.Fatal("CLI metrics miss the linkage rate")
	}
	row := report.Measurements[i]
	if row.Fraction != "1/4" || len(row.ObservationIDs) != 4 || row.Reading.Value != nil ||
		row.Reading.Unavailable != "" || row.Reading.Basis == nil || *row.Reading.Basis != domain.BasisMeasured {
		t.Fatalf("CLI linkage rate = %+v, want measured fraction 1/4", row)
	}
	checkSQLPairs(t, db)
}

// pollObservations waits until the background scan recorded want observations that match where.
func (f *cliFixture) pollObservations(db *sql.DB, what, where string, want int) {
	f.t.Helper()
	f.poll(what, func() bool {
		var count int
		check(f.t, db.QueryRowContext(f.t.Context(), "SELECT count(*) FROM observations WHERE "+where).Scan(&count))
		return count == want
	})
}

func TestRetroWindow(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	now := time.Now().UTC()
	// Create 10 historical commits older than 7d (baseline) and 7 recent commits on refs/heads/feat.
	for i := range 10 {
		g.commitAt(fmt.Sprintf("Old baseline commit %d", i+1), now.Add(-time.Duration(30-i)*24*time.Hour))
	}
	g.run("switch", "--quiet", "-c", "feat")
	for i := range 7 {
		g.commitAt(fmt.Sprintf("Recent feature commit %d", i+1), now.Add(-time.Duration(7-i)*time.Hour))
	}

	f := newCLI(t)
	f.start("100ms")
	db := sqlLedger(t, filepath.Join(f.home, "ledger.sqlite"), true)

	// Verify global --text one-line summaries for objective add, kr add, repo add.
	objText := string(f.run("--text", "objective", "add", "--title", "Polish release"))
	if !strings.Contains(objText, `created: "Polish release"`) || strings.Count(objText, "\n") != 1 {
		t.Fatalf("objective add --text = %q", objText)
	}
	o := cliJSON[domain.Objective](f, "objective", "add", "--title", "Polish cohort")
	krText := string(f.run("--text", "kr", "add", "--objective", string(o.ID), "--title", "Verify bounded retro window"))
	if !strings.Contains(krText, `created under objective`) || strings.Count(krText, "\n") != 1 {
		t.Fatalf("kr add --text = %q", krText)
	}
	repoText := string(f.run("--text", "repo", "add", "--path", g.root))
	if !strings.Contains(repoText, "registered:") || !strings.Contains(repoText, "since ") || strings.Count(repoText, "\n") != 1 {
		t.Fatalf("repo add --text = %q", repoText)
	}

	// The 10 old commits are baseline, the 7 recent ones count.
	f.pollObservations(db, "bounded retro-registration scan", "baseline = 0", 7)
	f.pollObservations(db, "baseline observations", "baseline = 1", 10)

	// Metrics excludes the 10 baseline commits explicitly and counts only the 7 in-window commits.
	metricsReport := cliJSON[struct {
		BaselineExcluded        int    `json:"baseline_excluded"`
		BaselineExclusionReason string `json:"baseline_exclusion_reason"`
		Measurements            []cliMeasurement
	}](f, "metrics")
	equal(t, "baseline excluded count in metrics", metricsReport.BaselineExcluded, 10)
	if metricsReport.BaselineExclusionReason == "" {
		t.Fatal("metrics missing baseline_exclusion_reason")
	}
	metricsText := string(f.run("metrics", "--text"))
	if !strings.Contains(metricsText, "Baseline excluded: 10") {
		t.Fatalf("metrics --text missing baseline exclusion line:\n%s", metricsText)
	}
	i := slices.IndexFunc(metricsReport.Measurements, func(m cliMeasurement) bool { return m.Name == metrics.LinkageRate })
	if i < 0 || metricsReport.Measurements[i].Fraction != "0/7" {
		t.Fatalf("linkage rate = %+v, want 0/7", metricsReport.Measurements)
	}

	// Register a second repo with --since 20d and verify custom window boundary.
	g2 := newGitRepo(t)
	g2.commitAt("Older than 20d", now.Add(-25*24*time.Hour))
	g2.commitAt("Inside 20d", now.Add(-15*24*time.Hour))
	cliJSON[domain.Repository](f, "repo", "add", "--path", g2.root, "--since", "20d")
	f.pollObservations(db, "custom --since 20d scan", "baseline = 0", 8)
	checkSQLPairs(t, db)
}

// TestCLIQuickstartOrder follows the README quickstart: the repository is
// registered before the dossier, so the dossier targets it by default, and a
// human approve still confirms the human's own observed commit.
func TestCLIQuickstartOrder(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("Initial commit")
	f := newCLI(t)
	f.dir = f.home
	f.start("200ms")
	repo := cliJSON[domain.Repository](f, "repo", "add", "--path", g.root)
	o := cliJSON[domain.Objective](f, "objective", "add", "--title", "Ship Phase 0")
	kr := cliJSON[domain.KeyResult](f, "kr", "add", "--objective", string(o.ID), "--title", "Observe and accept local work")
	d := doEventItem(t, f.runJSON("do", "--detach", "--kr", string(kr.ID), "--goal", "Deliver first tracked change",
		"--check", `{"id":"human","kind":"human","spec":"Verified locally","required":true}`), "created")
	if len(d.RepoTargets) != 1 || d.RepoTargets[0].RepoID != repo.ID {
		t.Fatalf("sole repository was not the default target: %+v", d.RepoTargets)
	}
	f.poll("the ref binding", func() bool {
		d = f.show(d.ID)
		out, stderr, err := f.invoke("repo", "bind", "--repo", string(repo.ID), "--ref", "refs/heads/main",
			"--dossier", string(d.ID), "--base-rev", fmt.Sprint(d.Rev))
		if err != nil && strings.Contains(stderr, "stale") {
			return false
		}
		if err != nil {
			t.Fatalf("bind: %v, %s, %s", err, stderr, out)
		}
		return true
	})
	g.commit("Implement change", "-c", "core.hooksPath="+os.DevNull)
	f.poll("delivery", func() bool { return f.show(d.ID).State == domain.DossierDelivered })
	cliJSON[domain.Verdict](f, "approve", string(d.ID), "--reason", "Verified locally")
	f.poll("confirmation", func() bool { return f.show(d.ID).State == domain.DossierConfirmed })
}
