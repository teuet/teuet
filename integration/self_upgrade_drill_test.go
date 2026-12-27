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
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

func TestNodeUpgradeWithRealBinaries(t *testing.T) {
	t.Parallel()
	const oldVersion, newVersion = "v0.1.0", "v0.2.0"
	dir := t.TempDir()
	build := func(name, version string) string {
		path := filepath.Join(dir, name)
		cmd := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-overlay", machineOverlay, "-ldflags",
			"-X github.com/teuet/teuet/internal/cli.Version="+version, "-o", path, "./cmd/teuet")
		cmd.Dir = ".."
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", version, err, out)
		}
		return path
	}
	installed, candidate := build("teuet", oldVersion), build("candidate", newVersion)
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
	home := filepath.Join(testutil.SocketDir(t), "home")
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
