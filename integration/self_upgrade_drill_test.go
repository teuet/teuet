package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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

func TestNodeUpgradeWithRealBinaries(t *testing.T) {
	t.Parallel()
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

	// Use a joined, idle node regardless of which vendor CLIs are on the host.
	toolDir := t.TempDir()
	for _, name := range []string{"sh", "git"} {
		path, err := exec.LookPath(name)
		check(t, err)
		check(t, os.Symlink(path, filepath.Join(toolDir, name)))
	}
	fleet := openFleet(t, t.TempDir())
	fleet.configure(kernel.Config{TargetVersion: newVersion})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	const invite = "fixture-invite"
	issueTeamToken(t, fleet.l0, alice, alice.ID, invite, domain.TokenScope{InviteOnly: true})
	team := teamServer(t, api.Config{Service: fleet.l0, Clock: fleet.clock})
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
	run("join", team.URL, "--no-service", "--token-file", writeJoinInput(t, invite), "--member", "alice", "--node", "bob")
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

	poll := &cliFixture{t: t, bin: installed, home: home}
	poll.writeNodeConfig(`{"upgrade_policy":"auto"}`)
	startAuto := func() (*exec.Cmd, func()) {
		t.Helper()
		c := cmd("node", "run", "--release-url", release.URL, "--heartbeat-interval", "50ms")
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

	corrupt.Store(true)
	_, stop := startAuto()
	poll.poll("the checksum failure attention item", func() bool {
		found := false
		fleet.view(func(r store.Reader) error {
			alerts, err := r.Alerts(t.Context(), nil)
			for _, a := range alerts {
				if a.RootCauseKey == "upgrade_rollback:bob" {
					equal(t, "attention owner", a.Addressee, alice.ID)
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
	node, _ := startAuto()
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
		var newPID int
		entries, err := os.ReadDir("/proc")
		check(t, err)
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == node.Process.Pid {
				continue
			}
			if img, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid)); err == nil && os.SameFile(img, installedImage) {
				newPID = pid
				break
			}
		}
		if newPID == 0 {
			t.Fatal("no new process is running the installed binary")
		}
		t.Cleanup(func() {
			if proc, err := os.FindProcess(newPID); err == nil {
				_ = proc.Kill()
			}
		})
	}
	check(t, node.Wait())
}

// TestHostUpgradeKeepsTheSupervisorWriting replaces a real host while its
// session keeps writing with the authority in its session file. A host from
// before v0.11.0 does nothing itself, so the command has to replace it.
func TestHostUpgradeKeepsTheSupervisorWriting(t *testing.T) {
	t.Parallel()
	for _, byCommand := range []bool{false, true} {
		t.Run(fmt.Sprintf("by command=%t", byCommand), func(t *testing.T) { testHostUpgrade(t, byCommand) })
	}
}

func testHostUpgrade(t *testing.T, byCommand bool) {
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
	service := host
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
	if byCommand {
		// As a service manager does, start the host again when it is killed.
		script := filepath.Join(filepath.Dir(installed), "service")
		check(t, os.WriteFile(script, fmt.Appendf(nil, "#!/bin/sh\n%[1]q \"$@\" &\necho $! >%[1]q.pid\nwait\nexec %[1]q \"$@\"\n", installed), 0o700))
		service = &cliFixture{t: t, bin: script, home: host.home}
		t.Cleanup(func() { _ = exec.Command("sh", "-c", `kill -9 "$(cat "$0")"`, installed+".pid").Run() })
	}
	start := func(name string) testProcess {
		p := service.startProcess(name, env, "node", "run", "--host-l3", "--heartbeat-interval", "100ms", "--release-url", release.URL)
		host.watcherLog = p.logPath
		return p
	}

	configure("notify")
	first := start("first")
	host.poll("the hosted session", func() bool { _, err := os.Stat(launched); return err == nil })
	out, err := tmuxRun("list-panes", "-a", "-F", "#{pane_pid}")
	check(t, err)
	pane := strings.TrimSpace(string(out))
	files, err := filepath.Glob(filepath.Join(host.home, "node-state", "l3-session-*"))
	check(t, err)
	if len(files) != 1 {
		t.Fatalf("session files: %v", files)
	}
	before, err := os.ReadFile(files[0])
	check(t, err)
	running, authority := first, before
	if byCommand {
		host.run("node", "upgrade", "--to", candidateVersion, "--release-url", release.URL)
		replace := func(env ...string) *exec.Cmd {
			cmd := exec.Command(installed, "--home", host.home, "node", "upgrade", "--host-l3")
			cmd.Env = append(append(os.Environ(), "TMUX="), env...)
			return cmd
		}
		pid, err := os.ReadFile(installed + ".pid")
		check(t, err)
		// Without a session to continue, the old host goes on.
		out, err := replace("TMUX_TMPDIR=" + t.TempDir()).CombinedOutput()
		if err == nil || !bytes.Contains(out, []byte("the running host stays")) {
			t.Fatalf("replacing without a session: %v\n%s", err, out)
		}
		check(t, exec.Command("kill", "-0", strings.TrimSpace(string(pid))).Run())
		cmd := replace(env...)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		check(t, cmd.Start())
		defer func() {
			if err := cmd.Wait(); err != nil {
				t.Errorf("replace the host: %v\n%s", err, output.Bytes())
			}
		}()
	} else {
		// The upgrade check follows the first heartbeat, so the session must be
		// registered as idle before the host starts that will upgrade.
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

		configure("auto")
		running = start("second")
		host.poll("the second host to adopt the session", func() bool {
			authority, err = os.ReadFile(files[0])
			return err == nil && !bytes.Equal(authority, before)
		})
	}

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
	case <-running.done:
		t.Fatal("the host process ended instead of being replaced")
	default:
	}
	log, err := os.ReadFile(running.logPath)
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
