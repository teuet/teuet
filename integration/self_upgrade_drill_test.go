package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

const candidateVersion = "v0.2.0"

var buildCandidate = sync.OnceValues(func() (string, error) {
	return buildBinary("candidate", "./cmd/teuet", "-ldflags", "-X github.com/teuet/teuet/internal/cli.Version="+candidateVersion)
})

// Hold the first receipt at L0 until the old worker reports its drain.
type upgradeDrain struct {
	kernel.Service
	receipt  chan struct{}
	once     sync.Once
	draining atomic.Bool
	finish   chan struct{}
}

func (d *upgradeDrain) RecordReceipt(ctx context.Context, actor domain.Principal, req kernel.RunReceipt) (domain.Run, error) {
	d.once.Do(func() { close(d.receipt) })
	select {
	case <-d.finish:
	case <-ctx.Done():
		return domain.Run{}, ctx.Err()
	}
	return d.Service.RecordReceipt(ctx, actor, req)
}

func (d *upgradeDrain) Heartbeat(ctx context.Context, actor domain.Principal, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := d.Service.Heartbeat(ctx, actor, req)
	if err == nil && req.Draining && len(req.Leases) > 0 {
		d.draining.Store(true)
	}
	return res, err
}

func TestNodeUpgradeWithRealBinaries(t *testing.T) {
	t.Parallel()
	t.Run("upgrade", func(t *testing.T) { testNodeUpgrade(t, false) })
	t.Run("stop during drain", func(t *testing.T) { testNodeUpgrade(t, true) })
}

func testNodeUpgrade(t *testing.T, stopDuringDrain bool) {
	t.Helper()
	const oldVersion, newVersion = fixtureVersion, candidateVersion
	dir := t.TempDir()
	shared, err := buildTeuet()
	check(t, err)
	raw, err := os.ReadFile(shared)
	check(t, err)
	installed := filepath.Join(dir, "teuet")
	check(t, os.WriteFile(installed, raw, 0o700))
	candidate, err := buildCandidate()
	check(t, err)
	release, corrupt := upgradeRelease(t, candidate, newVersion)

	// Keep the joined node independent of vendor CLIs installed on the host.
	toolDir := t.TempDir()
	for _, name := range []string{"sh", "git"} {
		path, err := exec.LookPath(name)
		check(t, err)
		check(t, os.Symlink(path, filepath.Join(toolDir, name)))
	}
	team := newArtifactServer(t)
	fleet := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{TargetVersion: newVersion, CAS: team.objects})
	const invite = "fixture-invite"
	issueTeamToken(t, fleet.l0, owner, owner.ID, invite, domain.TokenScope{InviteOnly: true})
	drain := &upgradeDrain{Service: fleet.l0, receipt: make(chan struct{}), finish: make(chan struct{})}
	team.serve(t, drain, fleet.clock)
	finish := sync.OnceFunc(func() { close(drain.finish) })
	t.Cleanup(finish)
	home := filepath.Join(cliTempDir(t), "home")
	cmd := func(args ...string) *exec.Cmd {
		c := exec.CommandContext(t.Context(), installed, args...)
		c.Env = append(os.Environ(), "PATH="+toolDir, "TEUET_HOME="+home)
		return c
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := cmd(args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	version := func(want string) { t.Helper(); equal(t, "installed version", run("version"), want) }
	run("join", team.URL, "--no-service", "--token-file", writeJoinInput(t, invite), "--member", string(owner.ID), "--node", "bob")
	poll := &cliFixture{t: t, bin: installed, home: home}
	poll.writeNodeConfig(`{"upgrade_policy":"auto"}`)
	startAuto := func(url string) (*exec.Cmd, func()) {
		t.Helper()
		c := cmd("node", "run", "--release-url", url, "--heartbeat-interval", "50ms", "--poll-interval", "50ms")
		logFile, err := os.CreateTemp(dir, "node-*.log")
		check(t, err)
		c.Stdout, c.Stderr = logFile, logFile
		check(t, c.Start())
		check(t, logFile.Close())
		poll.watcherLog = logFile.Name()
		stopped := false
		stop := func() {
			if !stopped {
				stopped = true
				_ = c.Process.Kill()
				_ = c.Wait()
			}
		}
		t.Cleanup(stop)
		return c, stop
	}

	if !stopDuringDrain {
		upgrade := []string{"node", "upgrade", "--to", newVersion, "--release-url", release.URL}
		if out := run(append([]string{"--home", home}, upgrade...)...); !strings.Contains(out, oldVersion+" to "+newVersion) {
			t.Fatalf("manual upgrade: %s", out)
		}
		version(newVersion)
		run("node", "upgrade", "--rollback")
		version(oldVersion)

		fail := func(args []string, reason string) {
			t.Helper()
			out, err := cmd(args...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), reason) {
				t.Fatalf("expected %q, got %v\n%s", reason, err, out)
			}
			version(oldVersion)
		}
		corrupt.Store(true)
		fail(upgrade, "checksum mismatch")
		corrupt.Store(false)
		fail(append([]string{"--token-file", filepath.Join(home, "missing.token")}, upgrade...), "doctor failed on candidate")
		run(upgrade...) // Resolve the joined profile through TEUET_HOME.
		version(newVersion)
		run("node", "upgrade", "--rollback")
		version(oldVersion)

		corrupt.Store(true)
		_, stop := startAuto(release.URL)
		poll.poll("the checksum failure attention item", func() bool {
			found := false
			fleet.view(func(r store.Reader) error {
				alerts, err := r.Alerts(t.Context(), nil)
				for _, a := range alerts {
					if a.RootCauseKey == "upgrade_rollback:bob" {
						equal(t, "attention owner", a.Addressee, owner.ID)
						found = strings.Contains(a.Message, "release checksum verification failed")
					}
				}
				return err
			})
			return found
		})
		version(oldVersion)
		stop()
		corrupt.Store(false)
	}
	g := newGitRepo(t)
	g.commit("Starting point")
	repo := fleet.registerRepo(g)
	spec := fakeRuntimeJSON(t, m1Runtime, "bob-pool", fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh))
	poll.writeNodeConfig(fmt.Sprintf(`{"upgrade_policy":"auto","runtimes":[%s],"repo_roots":{%q:%q}}`, spec, repo.ID, g.root))
	// The old worker must have a live run before the release can arrive.
	gated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS") {
			select {
			case <-drain.receipt:
			case <-r.Context().Done():
				return
			}
		}
		release.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(gated.Close)
	create := func(goal string) domain.ID {
		return fleet.openDossier(goal, []domain.Check{{ID: "done", Kind: domain.CheckHuman, Spec: "done", Required: true}}, []domain.RepoTarget{{RepoID: repo.ID}}, nil).ID
	}
	finished := func(id domain.ID) bool {
		fleet.sweep()
		for _, run := range fleet.runs(id) {
			if run.Role == domain.RunWorker && run.Outcome != nil {
				equal(t, "worker receipt", *run.Outcome, domain.RunSucceeded)
				return true
			}
		}
		return false
	}
	first := create("Finish the live run")
	node, _ := startAuto(gated.URL)
	defer func() {
		if t.Failed() {
			t.Logf("first item: %s, runs: %+v, pools: %+v", fleet.dossier(first).State, fleet.runs(first), fleet.pools())
		}
	}()
	poll.poll("the old worker to drain with a live lease", func() bool {
		fleet.sweep()
		return drain.draining.Load()
	})
	if stopDuringDrain {
		check(t, node.Process.Signal(syscall.SIGTERM))
		finish()
		check(t, node.Wait())
		if !finished(first) {
			t.Fatal("stopped before the live receipt was delivered")
		}
		view, err := fleet.l0.Now(t.Context(), "")
		check(t, err)
		equal(t, "last heartbeat after stop", (*view.Nodes.Value)[0].Version, oldVersion)
		return
	}
	finish()
	poll.poll("bob to report the upgraded version", func() bool {
		view, err := fleet.l0.Now(t.Context(), "")
		check(t, err)
		return view.Nodes.Value != nil && len(*view.Nodes.Value) == 1 &&
			(*view.Nodes.Value)[0].ID == "bob" && (*view.Nodes.Value)[0].Version == newVersion
	})
	version(newVersion)
	if runtime.GOOS == "linux" {
		installedImage, err := os.Stat(installed)
		check(t, err)
		image, err := os.Stat(fmt.Sprintf("/proc/%d/exe", node.Process.Pid))
		if err != nil || !os.SameFile(image, installedImage) {
			t.Fatalf("original worker PID %d is not running the upgraded binary: %v", node.Process.Pid, err)
		}
	}
	if !finished(first) {
		t.Fatal("upgraded before the live receipt was delivered")
	}
	next := create("Take the next run")
	poll.poll("the upgraded worker to finish the next run", func() bool { return finished(next) })
	check(t, node.Process.Signal(syscall.SIGTERM))
	check(t, node.Wait())
}

// TestHostUpgradeKeepsTheSupervisorWriting replaces a real host while its
// session keeps writing with the authority in its session file.
func TestHostUpgradeKeepsTheSupervisorWriting(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("reads the replaced process from /proc")
	}
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not on PATH")
	}
	shared, err := buildTeuet()
	check(t, err)
	raw, err := os.ReadFile(shared)
	check(t, err)
	installed := filepath.Join(t.TempDir(), "teuet")
	check(t, os.WriteFile(installed, raw, 0o700))
	candidate, err := buildCandidate()
	check(t, err)
	release, _ := upgradeRelease(t, candidate, candidateVersion)
	fleet := openFleet(t, t.TempDir())
	fleet.configure(kernel.Config{TargetVersion: candidateVersion})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	issueTeamToken(t, fleet.l0, alice, alice.ID, "fixture-invite", domain.TokenScope{InviteOnly: true})
	server := teamServer(t, api.Config{Service: fleet.l0, Clock: fleet.clock, Outbox: fleet.db})
	t.Cleanup(server.CloseClientConnections)
	host := &cliFixture{t: t, bin: installed, home: filepath.Join(testutil.SocketDir(t), "home")}
	host.run("join", server.URL, "--no-service", "--token-file", writeJoinInput(t, "fixture-invite"), "--member", "alice", "--node", "bob",
		"--runtime", fakeRuntimeJSON(t, m1Runtime, "bob-pool", fixtureModels(domain.TierLow)))

	self, err := os.Executable()
	check(t, err)
	userHome := t.TempDir()
	launched := filepath.Join(userHome, "launched")
	configure := func(policy string) {
		host.writeNodeConfig(fmt.Sprintf(`{"upgrade_policy":%q,"host_l3":{"member":"alice","runtime":%q,"context_policy":"off","extra_args":["-test.run=^TestHostedNewsRuntime$","--",%q]}}`,
			policy, self, launched))
	}
	env := []string{"HOME=" + userHome, "TMUX=", "TMUX_TMPDIR=" + testutil.SocketDir(t)}
	tmuxRun := func(args ...string) ([]byte, error) {
		cmd := exec.Command(tmux, args...)
		cmd.Env = append(os.Environ(), env...)
		return cmd.Output()
	}
	t.Cleanup(func() { _, _ = tmuxRun("kill-server") })
	start := func(name string) testProcess {
		p := host.startProcess(name, env, "node", "run", "--host-l3", "--heartbeat-interval", "100ms", "--release-url", release.URL)
		host.watcherLog = p.logPath
		return p
	}

	// The upgrade check follows the first heartbeat, so the session must be
	// registered as idle before the host starts that will upgrade.
	configure("notify")
	first := start("first")
	host.poll("the hosted session", func() bool { _, err := os.Stat(launched); return err == nil })
	out, err := tmuxRun("list-panes", "-a", "-F", "#{pane_pid}")
	check(t, err)
	pane := strings.TrimSpace(string(out))
	stat, err := os.ReadFile("/proc/" + pane + "/stat")
	check(t, err)
	started := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))[19]
	sessions := filepath.Join(userHome, ".claude", "sessions")
	check(t, os.MkdirAll(sessions, 0o700))
	check(t, os.WriteFile(filepath.Join(sessions, pane+".json"),
		fmt.Appendf(nil, `{"sessionId":"alice","procStart":%q,"status":"idle"}`, started), 0o600))
	first.stop()
	lease, err := fleet.l0.L3Status(t.Context(), alice)
	check(t, err)
	_, err = fleet.l0.SwitchL3(t.Context(), alice, kernel.L3SwitchRequest{Mode: domain.L3Hosted, Runtime: self, ExpectedEpoch: &lease.Epoch})
	check(t, err)

	files, err := filepath.Glob(filepath.Join(host.home, "node-state", "l3-session-*"))
	check(t, err)
	if len(files) != 1 {
		t.Fatalf("session files: %v", files)
	}
	before, err := os.ReadFile(files[0])
	check(t, err)
	configure("auto")
	second := start("second")
	authority := before
	host.poll("the second host to adopt the session", func() bool {
		authority, err = os.ReadFile(files[0])
		return err == nil && !bytes.Equal(authority, before)
	})

	version, refused := 0, 0
	last := time.Now()
	var longest time.Duration
	host.poll("a write after the new version reported", func() bool {
		data, err := os.ReadFile(files[0])
		check(t, err)
		number, proof, _ := strings.Cut(string(data), ".")
		epoch, err := strconv.ParseInt(number, 10, 64)
		check(t, err)
		ctx := kernel.WithL3Session(t.Context(), epoch, domain.SHA256Hex([]byte(proof)))
		if _, err := fleet.l0.L3JournalSet(ctx, alice, kernel.L3JournalRequest{Content: "Release", ExpectedVersion: &version}); err != nil {
			refused++
			return false
		}
		version++
		longest = max(longest, time.Since(last))
		last = time.Now()
		view, err := fleet.l0.Now(t.Context(), "")
		check(t, err)
		return view.Nodes.Value != nil && len(*view.Nodes.Value) == 1 && (*view.Nodes.Value)[0].Version == candidateVersion
	})
	t.Logf("%d writes accepted, %d refused, longest time between accepted writes %s", version, refused, longest)
	after, err := os.ReadFile(files[0])
	check(t, err)
	if refused != 0 || !bytes.Equal(after, authority) {
		t.Fatalf("writes refused during the upgrade: %d, same lease: %t", refused, bytes.Equal(after, authority))
	}
	out, err = tmuxRun("list-panes", "-a", "-F", "#{pane_pid}")
	check(t, err)
	equal(t, "session process", strings.TrimSpace(string(out)), pane)
	select {
	case <-second.done:
		t.Fatal("the host process ended instead of being replaced in place")
	default:
	}
	log, err := os.ReadFile(second.logPath)
	check(t, err)
	_, proof, _ := strings.Cut(string(authority), ".")
	if bytes.Contains(log, []byte(proof)) {
		t.Fatal("the host log contains the proof")
	}
}

func upgradeRelease(t *testing.T, binary, version string) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	payload, err := os.ReadFile(binary)
	check(t, err)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	check(t, tw.WriteHeader(&tar.Header{Name: "teuet", Mode: 0o755, Size: int64(len(payload))}))
	_, err = tw.Write(payload)
	check(t, err)
	check(t, tw.Close())
	check(t, gz.Close())

	asset := fmt.Sprintf("teuet-%s-%s-%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(archive.Bytes())
	var corrupt atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/"+version+"/"+asset, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive.Bytes())
	})
	mux.HandleFunc("/"+version+"/SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) {
		checksum := sum
		if corrupt.Load() {
			checksum[0] ^= 1
		}
		fmt.Fprintf(w, "%x  %s\n", checksum, asset)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, &corrupt
}
