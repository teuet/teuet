package integration

import (
	"bytes"
	"cmp"
	"context"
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
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

type cliFixture struct {
	t          *testing.T
	bin, home  string
	watcherLog string
	tick       time.Duration // between two attempts of poll, 25ms when zero
}

var (
	binaryDir  string
	buildTeuet = sync.OnceValues(func() (string, error) { return buildBinary("teuet", "./cmd/teuet") })
	buildFake  = sync.OnceValues(func() (string, error) { return buildBinary("fake", "./plugins/runtime/fake") })
)

func TestMain(m *testing.M) {
	nodeagent.CurrentMachine = func() nodeagent.Machine { // whatever the host is doing
		return nodeagent.Machine{Cores: 16, MemoryTotal: 64 << 30, MemoryAvailable: 60 << 30}
	}
	// The ledger home must be exactly 0700 (internal/cli/home.go). t.TempDir honors the
	// ambient umask, so a permissive CI umask (022) would create 0755 homes and fail that
	// check. Pin a restrictive umask so private-home tests are environment-independent.
	syscall.Umask(0o077)
	var err error
	binaryDir, err = os.MkdirTemp("", "teuet-integration-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(binaryDir)
	configureFixtures()
	m.Run()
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
		"GIT_CONFIG_NOSYSTEM":                  "1",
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
}

func buildBinary(name, pkg string) (string, error) {
	path := filepath.Join(binaryDir, name)
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", path, pkg)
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

func newCLI(t *testing.T) *cliFixture {
	t.Helper()
	bin, err := buildTeuet()
	check(t, err)
	f := &cliFixture{t: t, bin: bin, home: filepath.Join(testutil.SocketDir(t), "home")}
	f.run("init", "--owner", string(owner.ID))
	return f
}

func (f *cliFixture) invoke(args ...string) (out []byte, stderr string, err error) {
	ctx, cancel := context.WithTimeout(f.t.Context(), testutil.WaitTimeout)
	defer cancel()
	var messages bytes.Buffer
	cmd := exec.CommandContext(ctx, f.bin, append([]string{"--home", f.home}, args...)...)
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
	f.poll("the watcher socket to serve Now", func() bool {
		_, _, err := f.invoke("--json", "now")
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

func waitWriterLock(t *testing.T, home string) {
	t.Helper()
	lock, err := os.Open(filepath.Join(home, "writer.lock"))
	if err != nil {
		t.Errorf("open writer.lock: %v", err)
		return
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Errorf("close writer.lock: %v", err)
		}
	}()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if err == nil {
			break
		}
		if err != syscall.EINTR {
			t.Errorf("lock writer.lock: %v", err)
			return
		}
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Errorf("unlock writer.lock: %v", err)
	}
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

type cliUnclaimed struct {
	ID            domain.ID
	ObservationID domain.ID `json:"observation_id"`
	ExpiresAt     time.Time `json:"expires_at"`
	ClaimArgs     []string  `json:"claim_args"`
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
		StartedAt  time.Time `json:"started_at"`
		Cost       domain.Reading[float64]
	}] `json:"active_runs"`
	Unclaimed    domain.Reading[[]cliUnclaimed]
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
	l0 := service(db, c, &ids{prefix: "local-fixture"})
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
	g := newGitRepo(t)
	history := g.commit("First commit before registration")
	g.run("branch", "independent")

	f := newCLI(t)
	run := f.seedRun()
	stop := f.start("200ms")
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

	empty := cliJSON[cliNow](f, "now")
	equal(t, "empty inbox is a measured list", len(readValue(t, "inbox", empty.Inbox)), 0)
	o := cliJSON[domain.Objective](f, "objective", "add", "--title", "Release evidence")
	kr := cliJSON[domain.KeyResult](f, "kr", "add", "--objective", string(o.ID), "--title", "Observe local work")
	add := func(goal string, flags ...string) domain.Dossier {
		args := []string{"dossier", "add", "--kr", string(kr.ID), "--goal", goal}
		return cliJSON[domain.Dossier](f, append(args, flags...)...)
	}
	repo := cliJSON[domain.Repository](f, "repo", "add", "--path", g.root, "--all")
	check(t, merge.CheckRepositoryProtection(t.Context(), g.root))
	target := add("Link evidence from the bound ref")
	existing := add("Claim work from the independent ref")
	waiting := add("Wait for a dependency", "--depends-on", string(target.ID))
	parked := add("Keep this work parked")
	// Cost never gates dispatch, so the watcher's next sweep records that no node can
	// take the new work (waiting_on=node, a new revision). Read revisions after it.
	for _, d := range []*domain.Dossier{&target, &existing, &parked} {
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
	f.poll("registration-time history in Now", func() bool {
		view := cliJSON[cliNow](f, "now")
		return view.Unclaimed.Value != nil && len(*view.Unclaimed.Value) == 1
	})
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
	f.poll("bound delivery and unclaimed work from background observation", func() bool {
		online = cliJSON[cliNow](f, "now")
		delivered = f.show(target.ID)
		return delivered.State == domain.DossierDelivered && online.Unclaimed.Value != nil && len(*online.Unclaimed.Value) == 2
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
		runs[0].NodeID != run.NodeID || runs[0].LeaseEpoch != run.LeaseEpoch || !runs[0].StartedAt.Equal(run.StartedAt) {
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

	// The frozen Now contract has observation IDs. Resolve them through a
	// read-only join to verify the repository and OID behind the claim action.
	findItem := func(view cliNow, oid string) cliUnclaimed {
		t.Helper()
		var obsID domain.ID
		check(t, db.QueryRowContext(t.Context(),
			"SELECT id FROM observations WHERE repo_id = ? AND git_oid = ?", repo.ID, oid).Scan(&obsID))
		for _, row := range readValue(t, "unclaimed work", view.Unclaimed) {
			if row.ObservationID == obsID {
				if !slices.Equal(row.ClaimArgs, []string{"claim", "--item", string(row.ID)}) || !row.ExpiresAt.After(view.AsOf) {
					t.Fatalf("invalid claim action or expiry for %s: %+v", oid, row)
				}
				return row
			}
		}
		t.Fatalf("Now has no matching item for %s", oid)
		return cliUnclaimed{}
	}
	findItem(online, history)
	onlineItem := findItem(online, onlineOID)
	var artifact domain.Hash
	var linked domain.ID
	check(t, db.QueryRowContext(t.Context(),
		"SELECT artifact_sha256, auto_linked_dossier_id FROM observations WHERE repo_id = ? AND git_oid = ?",
		repo.ID, boundOID).Scan(&artifact, &linked))
	equal(t, "automatic evidence link target", linked, target.ID)
	equal(t, "automatic delivery artifact", artifact, delivered.Delivery.ArtifactSHA256)
	f.poll("a repeat background scan", func() bool {
		view := cliJSON[cliNow](f, "now")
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
	var restarted cliNow
	f.poll("startup catch-up after an unclean restart", func() bool {
		restarted = cliJSON[cliNow](f, "now")
		return restarted.Unclaimed.Value != nil && len(*restarted.Unclaimed.Value) == 3
	})
	findItem(restarted, history)
	equal(t, "unclaimed ID after restart", findItem(restarted, onlineOID).ID, onlineItem.ID)
	offlineItem := findItem(restarted, offlineOID)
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
			equal(t, "startup observation", row.Event.EntityID, offlineItem.ObservationID)
		}
	}
	equal(t, "new observations on startup", catchUpEvents, 1)

	args := append(slices.Clone(onlineItem.ClaimArgs), "--dossier", string(existing.ID), "--base-rev", fmt.Sprint(existing.Rev))
	firstClaim := cliJSON[work.ClaimResult](f, args...)
	equal(t, "CLI existing claim target", firstClaim.Dossier.ID, existing.ID)
	equal(t, "CLI existing claim delivery", firstClaim.Dossier.State, domain.DossierDelivered)
	args = append(slices.Clone(offlineItem.ClaimArgs), "--kr", string(kr.ID), "--goal", "Claim the offline change")
	secondClaim := cliJSON[work.ClaimResult](f, args...)
	equal(t, "CLI new claim delivery", secondClaim.Dossier.State, domain.DossierDelivered)
	afterClaims := cliJSON[cliNow](f, "now")
	equal(t, "only pre-registration history remains", len(readValue(t, "unclaimed", afterClaims.Unclaimed)), 1)
	findItem(afterClaims, history)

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
	for name, fraction := range map[metrics.Name]string{
		metrics.LinkageRate: "1/4", metrics.BackfillRate: "2/4", metrics.ExpiredRate: "0/4",
	} {
		i := slices.IndexFunc(report.Measurements, func(m cliMeasurement) bool { return m.Name == name })
		if i < 0 {
			t.Fatalf("CLI metrics missing %s", name)
		}
		row := report.Measurements[i]
		if row.Fraction != fraction || len(row.ObservationIDs) != 4 || row.Reading.Value != nil ||
			row.Reading.Unavailable != "" || row.Reading.Basis == nil || *row.Reading.Basis != domain.BasisMeasured {
			t.Fatalf("CLI %s = %+v, want measured fraction %s", name, row, fraction)
		}
	}
	checkSQLPairs(t, db)
}

func TestPolishRetroWindowUnclaimedGroupingAndClaimRef(t *testing.T) {
	g := newGitRepo(t)
	now := time.Now().UTC()
	// Create 10 historical commits older than 7d (baseline) and 7 recent commits on refs/heads/feat.
	for i := range 10 {
		g.commitAt(fmt.Sprintf("Old baseline commit %d", i+1), now.Add(-time.Duration(30-i)*24*time.Hour))
	}
	g.run("switch", "--quiet", "-c", "feat")
	recentOIDs := make([]string, 0, 7)
	for i := range 7 {
		oid := g.commitAt(fmt.Sprintf("Recent feature commit %d", i+1), now.Add(-time.Duration(7-i)*time.Hour))
		recentOIDs = append(recentOIDs, oid)
	}

	f := newCLI(t)
	f.start("100ms")
	db := sqlLedger(t, filepath.Join(f.home, "ledger.sqlite"), true)

	// Verify global --text one-line summaries for objective add, kr add, dossier add, repo add.
	objText := string(f.run("--text", "objective", "add", "--title", "Polish release"))
	if !strings.Contains(objText, `created: "Polish release"`) || strings.Count(objText, "\n") != 1 {
		t.Fatalf("objective add --text = %q", objText)
	}
	o := cliJSON[domain.Objective](f, "objective", "add", "--title", "Polish cohort")
	krText := string(f.run("--text", "kr", "add", "--objective", string(o.ID), "--title", "Verify bounded retro window"))
	if !strings.Contains(krText, `created under objective`) || strings.Count(krText, "\n") != 1 {
		t.Fatalf("kr add --text = %q", krText)
	}
	kr := cliJSON[domain.KeyResult](f, "kr", "add", "--objective", string(o.ID), "--title", "Claim by ref")
	dosText := string(f.run("--text", "dossier", "add", "--kr", string(kr.ID), "--goal", "Existing target"))
	if !strings.Contains(dosText, `created (rev 1, open): "Existing target"`) || strings.Count(dosText, "\n") != 1 {
		t.Fatalf("dossier add --text = %q", dosText)
	}
	repoText := string(f.run("--text", "repo", "add", "--path", g.root))
	if !strings.Contains(repoText, "registered:") || !strings.Contains(repoText, "since ") || strings.Count(repoText, "\n") != 1 {
		t.Fatalf("repo add --text = %q", repoText)
	}

	// Wait for initial scan: only the 7 recent commits become unclaimed; 10 old commits are baseline.
	f.poll("bounded retro-registration scan", func() bool {
		view := cliJSON[cliNow](f, "now")
		return view.Unclaimed.Value != nil && len(*view.Unclaimed.Value) == 7
	})
	var baselineCount, nonBaselineCount int
	check(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM observations WHERE baseline = 1").Scan(&baselineCount))
	check(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM observations WHERE baseline = 0").Scan(&nonBaselineCount))
	equal(t, "baseline observation count", baselineCount, 10)
	equal(t, "in-window observation count", nonBaselineCount, 7)

	// Text Now view groups >5 items on repo+ref and shows repo short ID, ref, short SHA, age, and "... 4 more".
	nowText := string(f.run("now", "--text"))
	for _, want := range []string{
		"Unclaimed (7)",
		"refs/heads/feat (7 items)",
		"… 4 more, `teuet now --unclaimed --all`",
	} {
		if !strings.Contains(nowText, want) {
			t.Fatalf("now --text missing %q:\n%s", want, nowText)
		}
	}

	// `teuet now --unclaimed --all --text` and `teuet unclaimed --text` show all 7 short SHAs without truncation.
	for _, args := range [][]string{
		{"now", "--unclaimed", "--all", "--text"},
		{"unclaimed", "--text"},
	} {
		listText := string(f.run(args...))
		if strings.Contains(listText, "… ") {
			t.Fatalf("teuet %v unexpectedly truncated:\n%s", args, listText)
		}
		for _, oid := range recentOIDs {
			short := domain.ShortGitOID(oid)
			if !strings.Contains(listText, short) {
				t.Fatalf("teuet %v missing short SHA %s:\n%s", args, short, listText)
			}
		}
	}

	// Metrics excludes the 10 baseline commits explicitly and computes bypass denominator over only the 7 in-window commits.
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
	for _, name := range []metrics.Name{metrics.LinkageRate, metrics.BackfillRate, metrics.ExpiredRate} {
		i := slices.IndexFunc(metricsReport.Measurements, func(m cliMeasurement) bool { return m.Name == name })
		if i < 0 || metricsReport.Measurements[i].Fraction != "0/7" {
			t.Fatalf("pre-claim %s = %+v, want 0/7", name, metricsReport.Measurements[i])
		}
	}

	// Atomically claim all 7 open unclaimed items on refs/heads/feat into a new dossier.
	claimed := cliJSON[work.ClaimRefResult](f, "claim", "--ref", "refs/heads/feat", "--kr", string(kr.ID), "--goal", "Claim whole feature branch")
	equal(t, "claimed item count", len(claimed.Items), 7)
	equal(t, "claimed dossier state", claimed.Dossier.State, domain.DossierDelivered)

	afterClaim := cliJSON[cliNow](f, "now")
	equal(t, "unclaimed count after ref claim", len(readValue(t, "unclaimed", afterClaim.Unclaimed)), 0)

	// Metrics backfill_rate is now 7/7 (baseline still excluded).
	afterMetrics := cliJSON[struct {
		BaselineExcluded int `json:"baseline_excluded"`
		Measurements     []cliMeasurement
	}](f, "metrics")
	equal(t, "baseline excluded after claim", afterMetrics.BaselineExcluded, 10)
	i := slices.IndexFunc(afterMetrics.Measurements, func(m cliMeasurement) bool { return m.Name == metrics.BackfillRate })
	if i < 0 || afterMetrics.Measurements[i].Fraction != "7/7" {
		t.Fatalf("post-claim backfill_rate = %+v, want 7/7", afterMetrics.Measurements[i])
	}

	// Register a second repo with --since 20d and verify custom window boundary.
	g2 := newGitRepo(t)
	g2.commitAt("Older than 20d", now.Add(-25*24*time.Hour))
	g2.commitAt("Inside 20d", now.Add(-15*24*time.Hour))
	cliJSON[domain.Repository](f, "repo", "add", "--path", g2.root, "--since", "20d")
	f.poll("custom --since 20d scan", func() bool {
		view := cliJSON[cliNow](f, "now")
		return view.Unclaimed.Value != nil && len(*view.Unclaimed.Value) == 1
	})

	// Claim that remaining item into the existing dossier by ref without passing --base-rev.
	claimExisting := string(f.run("--text", "claim", "--ref", "refs/heads/main", "--dossier", string(claimed.Dossier.ID)))
	if !strings.Contains(claimExisting, "claimed 1 item on refs/heads/main") || !strings.Contains(claimExisting, "base-rev defaulted") {
		t.Fatalf("claim --ref existing text = %q", claimExisting)
	}
	checkSQLPairs(t, db)
}

// TestCLIQuickstartOrder follows the README quickstart: the repository is
// registered before the dossier, so the dossier targets it by default, and a
// human approve still confirms the human's own observed commit.
func TestCLIQuickstartOrder(t *testing.T) {
	g := newGitRepo(t)
	g.commit("Initial commit")
	f := newCLI(t)
	f.start("200ms")
	repo := cliJSON[domain.Repository](f, "repo", "add", "--path", g.root)
	o := cliJSON[domain.Objective](f, "objective", "add", "--title", "Ship Phase 0")
	kr := cliJSON[domain.KeyResult](f, "kr", "add", "--objective", string(o.ID), "--title", "Observe and accept local work")
	d := cliJSON[domain.Dossier](f, "dossier", "add", "--kr", string(kr.ID), "--goal", "Deliver first tracked change")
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
