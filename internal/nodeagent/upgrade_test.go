package nodeagent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// fakeReleaseServer serves a release whose tarball holds a single "teuet" file with the given
// content (see fakeReleaseServerFiles).
func fakeReleaseServer(t *testing.T, version, asset string, binaryContent []byte) (*httptest.Server, string) {
	t.Helper()
	return fakeReleaseServerFiles(t, version, asset, map[string][]byte{releaseBinaryName: binaryContent})
}

// fakeReleaseServerFiles builds a release tarball ("teuet-<ver>-<os>-<arch>.tar.gz") holding
// the given files, plus the SHA256SUMS line referencing it, and serves both from an httptest
// server with the same path shape install.sh downloads from ("<url>/<version>/<asset>" and
// "<url>/<version>/SHA256SUMS").
func fakeReleaseServerFiles(t *testing.T, version, asset string, files map[string][]byte) (*httptest.Server, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	tarball := buf.Bytes()
	sum := sha256.Sum256(tarball)
	checksum := hex.EncodeToString(sum[:])
	sums := fmt.Sprintf("%s  %s\n", checksum, asset)

	mux := http.NewServeMux()
	mux.HandleFunc("/"+version+"/"+asset, func(w http.ResponseWriter, r *http.Request) {
		w.Write(tarball)
	})
	mux.HandleFunc("/"+version+"/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(sums))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, checksum
}

func newTestUpgrader(t *testing.T, releaseURL string) (*Upgrader, string) {
	t.Helper()
	dir := t.TempDir()
	binPath := filepath.Join(dir, releaseBinaryName)
	if err := os.WriteFile(binPath, []byte("old binary"), 0o755); err != nil {
		t.Fatalf("seed current binary: %v", err)
	}
	u := &Upgrader{
		Target:  UpgradeTarget{BinaryPath: binPath, OS: "linux", Arch: "amd64"},
		Fetcher: ReleaseFetcher{ReleaseURL: releaseURL},
	}
	return u, binPath
}

func TestRollbackRestoresPreviousBinary(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, releaseBinaryName)
	if err := os.WriteFile(binPath, []byte("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	seedPreviousUpgrade(t, binPath)
	if err := Rollback(UpgradeTarget{BinaryPath: binPath}); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	content, err := os.ReadFile(binPath)
	if err != nil || string(content) != "previous" {
		t.Fatalf("Rollback did not restore the previous binary, got %q, err %v", content, err)
	}
}

const upgradeVersion = "v0.2.0"
const upgradeAsset = "teuet-v0.2.0-linux-amd64.tar.gz"

func TestUpgradeKeepsRollbackWhenTargetInstalled(t *testing.T) {
	srv, _ := fakeReleaseServerFiles(t, upgradeVersion, upgradeAsset, map[string][]byte{
		releaseBinaryName: []byte("candidate"), "teuet-runtime-alice": []byte("alice"), "teuet-runtime-bob": []byte("bob"),
	})
	u, bin := newTestUpgrader(t, srv.URL)
	u.Target.AdapterDir = filepath.Dir(bin)
	u.Doctor = func(context.Context, string, []string) error { return nil }
	if _, err := u.Upgrade(t.Context(), "v0.1.0", upgradeVersion); err != nil {
		t.Fatal(err)
	}

	// The old process still sees v0.1.0 after the manual install. One adapter
	// needs refreshing, while the binary and the other adapter are current.
	alice := filepath.Join(u.Target.AdapterDir, "teuet-runtime-alice")
	bob := filepath.Join(u.Target.AdapterDir, "teuet-runtime-bob")
	if err := os.WriteFile(bob, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	unchanged := make(map[string]os.FileInfo)
	for _, path := range []string{bin, alice} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		unchanged[path] = info
	}
	if _, err := u.Upgrade(t.Context(), "v0.1.0", upgradeVersion); err != nil {
		t.Fatal(err)
	}
	for path, before := range unchanged {
		after, err := os.Stat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Errorf("%s was replaced: %v", filepath.Base(path), err)
		}
	}
	if got, err := os.ReadFile(bob); err != nil || string(got) != "bob" {
		t.Fatalf("changed adapter = %q, %v, want bob", got, err)
	}
	if err := Rollback(u.Target); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(bin); err != nil || string(got) != "old binary" {
		t.Fatalf("rollback restored %q, %v, want old binary", got, err)
	}
}

func TestAutoUpgradeSkipsOlderAndNonReleaseTargets(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	u, bin := newTestUpgrader(t, srv.URL)
	a := New(Config{NodeID: "bob", Version: "v0.10.0", UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto},
		Upgrader: u}, &fakeKernelClient{}, nil, nil, nil, nil, nil).(*agent)
	for _, target := range []string{"v0.9.0", "v0.9.0", "v0.10.1-rc.1", "v0.10.1+build", "v0.11", "v0.11.0.1", "v0.11.-1", "0.11.0"} {
		a.targetVersion = target
		if a.checkUpgrade(t.Context()) || requests.Load() != 0 || a.upgradeFailure != nil {
			t.Fatalf("auto tried %q: requests=%d, failure=%v", target, requests.Load(), a.upgradeFailure)
		}
	}
	a.cfg.Version, a.targetVersion = "v0.9.0-dev", "v0.10.0"
	if a.checkUpgrade(t.Context()) || requests.Load() != 0 || a.upgradeFailure != nil {
		t.Fatal("auto tried to replace a development build")
	}
	if got, err := os.ReadFile(bin); err != nil || string(got) != "old binary" {
		t.Fatalf("installed binary = %q, %v", got, err)
	}
}

func TestAutoUpgradeReplacesOwnProcess(t *testing.T) {
	const target = "v0.10.0"
	srv, _ := fakeReleaseServerFiles(t, target, "teuet-v0.10.0-linux-amd64.tar.gz", map[string][]byte{
		releaseBinaryName: []byte("candidate"), "teuet-runtime-alice": []byte("adapter"),
	})
	u, bin := newTestUpgrader(t, srv.URL)
	u.Target.AdapterDir = filepath.Dir(bin)
	u.Doctor = func(context.Context, string, []string) error { return nil }
	client := &fakeKernelClient{heartbeatResult: kernel.HeartbeatResult{TargetVersion: target}}
	var started string
	u.Start = func(binaryPath string) (func(), error) {
		started = binaryPath
		client.mu.Lock()
		client.heartbeatResult.Instance = "inst-new"
		client.mu.Unlock()
		return func() {}, nil
	}
	a := New(Config{
		NodeID: "bob", Version: "v0.9.0", UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto},
		Upgrader: u, PollInterval: time.Millisecond,
	}, client, nil, nil, nil, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	if err := a.Run(ctx, ctx); !errors.Is(err, ErrUpgraded) {
		t.Fatalf("expected a completed upgrade drain, got %v", err)
	}
	if started != bin {
		t.Fatalf("started binary = %q, want %q", started, bin)
	}
	for path, want := range map[string]string{bin: "candidate", previousUpgradeBinary(bin): "old binary", filepath.Join(filepath.Dir(bin), "teuet-runtime-alice"): "adapter"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v, want %q", filepath.Base(path), got, err, want)
		}
	}
}

type advancingUpgradeClient struct {
	fakeKernelClient
	clockMu sync.Mutex
	clock   *stepClock
	step    time.Duration
}

func (c *advancingUpgradeClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := c.fakeKernelClient.Heartbeat(ctx, req)
	if err == nil {
		if res.Instance == "" {
			res.Instance = req.Instance
		}
		if req.Draining && c.clock != nil {
			c.clockMu.Lock()
			c.clock.at = c.clock.at.Add(c.step)
			c.clockMu.Unlock()
		}
	}
	return res, err
}

// TestUpgradeKeepsOldProcessWhenNewOneFails covers SPEC §8.3: under auto policy, if the
// newly started process does not report a heartbeat within one lease TTL, the old process
// stops it, restores the previous installation, clears draining, and keeps taking work.
func TestUpgradeKeepsOldProcessWhenNewOneFails(t *testing.T) {
	const changed, added = "teuet-runtime-alice", "teuet-runtime-bob"
	srv, _ := fakeReleaseServerFiles(t, upgradeVersion, upgradeAsset, map[string][]byte{
		releaseBinaryName: []byte("candidate"), changed: []byte("new adapter"), added: []byte("added adapter"),
	})
	u, bin := newTestUpgrader(t, srv.URL)
	u.Target.AdapterDir = filepath.Dir(bin)
	adapter := filepath.Join(u.Target.AdapterDir, changed)
	if err := os.WriteFile(adapter, []byte("old adapter"), 0o755); err != nil {
		t.Fatal(err)
	}
	u.Doctor = func(context.Context, string, []string) error { return nil }

	var started, stopped atomic.Bool
	u.Start = func(string) (func(), error) {
		started.Store(true)
		return func() { stopped.Store(true) }, nil
	}

	clock := &stepClock{at: baseTime}
	client := &advancingUpgradeClient{
		fakeKernelClient: fakeKernelClient{
			heartbeatResult: kernel.HeartbeatResult{TargetVersion: upgradeVersion},
		},
		clock: clock,
		step:  dispatch.LeaseTTL / 4,
	}
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	a := New(Config{
		NodeID:        "alice",
		Version:       "v0.1.0",
		UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto},
		Upgrader:      u,
		PollInterval:  time.Millisecond,
		Runtimes:      []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-alice"}},
	}, client, host, nil, nil, nil, clock).(*agent)
	if err := a.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.targetVersion = upgradeVersion

	if a.checkUpgrade(t.Context()) {
		t.Fatal("checkUpgrade succeeded even though the new process never reported a heartbeat")
	}
	if !started.Load() {
		t.Fatal("expected auto-upgrade to start the new process")
	}
	if !stopped.Load() {
		t.Fatal("expected auto-upgrade to stop the failed new process after one lease TTL")
	}
	if a.Draining() || a.upgradePending.Load() {
		t.Fatal("old process remained draining after new process failed to heartbeat")
	}
	if got, err := os.ReadFile(bin); err != nil || string(got) != "old binary" {
		t.Fatalf("binary after failed start = %q, %v, want old binary restored", got, err)
	}
	if got, err := os.ReadFile(adapter); err != nil || string(got) != "old adapter" {
		t.Errorf("adapter after failed start = %q, %v, want old adapter restored", got, err)
	}
	if _, err := os.Stat(filepath.Join(u.Target.AdapterDir, added)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("candidate-only adapter still present: %v", err)
	}

	hbs := client.heartbeatSnapshot()
	if len(hbs) == 0 {
		t.Fatal("expected heartbeats while waiting for new process")
	}
	last := hbs[len(hbs)-1]
	if last.Draining {
		t.Fatal("final heartbeat after failed upgrade still reported draining")
	}
	if last.Upgrade == nil || last.Upgrade.RollbackReason == "" {
		t.Fatalf("final heartbeat upgrade = %+v, want rollback reason", last.Upgrade)
	}

	// The old process keeps running and can still claim and finish work.
	client.mu.Lock()
	client.pulls = []kernel.PullLeaseResult{{
		Leased:  true,
		Run:     &domain.Run{ID: "run-after-fail", Role: domain.RunWorker, Runtime: "fake", WorktreePath: t.TempDir(), LeaseEpoch: 1},
		RepoIDs: []domain.ID{"repo"},
	}}
	client.mu.Unlock()
	worked, err := a.RunOnce(t.Context())
	if err != nil || !worked {
		t.Fatalf("old process RunOnce after failed upgrade = (%v, %v), want (true, nil)", worked, err)
	}
}

type upgradeHeartbeatClient struct {
	fakeKernelClient
	inFlight func()
}

func TestAutoUpgradeReportsUnwritableInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX directory permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged user")
	}
	srv, _ := fakeReleaseServer(t, upgradeVersion, upgradeAsset, []byte("candidate"))
	u, bin := newTestUpgrader(t, srv.URL)
	u.Doctor = func(context.Context, string, []string) error { return nil }
	dir := filepath.Dir(bin)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	client := &upgradeHeartbeatClient{}
	client.heartbeatResult.TargetVersion = upgradeVersion
	var logs bytes.Buffer
	a := New(Config{NodeID: "alice", Version: "v0.1.0", Upgrader: u, Stderr: &logs,
		UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto}}, client, nil, nil, nil, nil, nil).(*agent)
	a.targetVersion = upgradeVersion
	if a.checkUpgrade(t.Context()) || !strings.Contains(logs.String(), "permission denied") {
		t.Fatalf("expected install permission failure, log = %q", logs.String())
	}
	if err := a.sendHeartbeat(t.Context()); err != nil {
		t.Fatal(err)
	}
	status := client.heartbeats[0].Upgrade
	if status == nil || status.RollbackReason != "install directory is not writable" {
		t.Fatalf("heartbeat upgrade = %+v, want an install permission failure", status)
	}
}

func (c *upgradeHeartbeatClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	if c.inFlight != nil {
		c.inFlight()
		c.inFlight = nil
	}
	return c.fakeKernelClient.Heartbeat(ctx, req)
}

func TestFailedUpgradeKeepsRunningNode(t *testing.T) {
	missing := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(missing.Close)
	srv, _ := fakeReleaseServer(t, upgradeVersion, upgradeAsset, []byte("candidate"))
	badChecksum := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS") {
			fmt.Fprintf(w, "%064x  %s\n", 0, upgradeAsset)
			return
		}
		http.Redirect(w, r, srv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(badChecksum.Close)

	for _, tt := range []struct {
		name, url, reason string
	}{
		{"unavailable", missing.URL, "release checksum verification failed"},
		{"checksum", badChecksum.URL, "release checksum verification failed"},
		{"doctor", srv.URL, "doctor failed on candidate"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			u, bin := newTestUpgrader(t, tt.url)
			u.Doctor = func(context.Context, string, []string) error {
				if tt.name != "doctor" {
					t.Fatal("ran doctor without a verified release")
				}
				return errors.New("private doctor diagnostics")
			}
			client := &upgradeHeartbeatClient{}
			client.heartbeatResult.TargetVersion = upgradeVersion
			a := New(Config{NodeID: "bob", Version: "v0.1.0", UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto}, Upgrader: u}, client, nil, nil, nil, nil, nil).(*agent)
			a.targetVersion = upgradeVersion
			a.checkUpgrade(t.Context())
			client.inFlight = func() { a.checkUpgrade(t.Context()) }
			for range 3 {
				if err := a.sendHeartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			for i, want := range []string{tt.reason, tt.reason, ""} {
				hb := client.heartbeats[i]
				if hb.Draining || hb.Upgrade.Version != "v0.1.0" || hb.Upgrade.RollbackReason != want {
					t.Fatalf("heartbeat %d reported %+v, draining=%v, want failure %q", i, hb.Upgrade, hb.Draining, want)
				}
			}
			if got, err := os.ReadFile(bin); err != nil || string(got) != "old binary" {
				t.Fatalf("installed binary = %q, %v", got, err)
			}
			if _, err := os.Stat(bin + ".prev"); !os.IsNotExist(err) {
				t.Fatalf("upgrade touched previous binary: %v", err)
			}
		})
	}
}

func TestUpgradeNotifyAndPinnedReportWithoutInstalling(t *testing.T) {
	for _, test := range []struct {
		policy, want string
	}{
		{"notify", upgradeVersion},
		{"pinned " + upgradeVersion, upgradeVersion},
		{"pinned v0.1.0", ""},
	} {
		t.Run(test.policy, func(t *testing.T) {
			var policy UpgradePolicy
			if err := policy.UnmarshalText([]byte(test.policy)); err != nil {
				t.Fatal(err)
			}
			a := &agent{targetVersion: upgradeVersion}
			a.cfg.Version = "v0.1.0"
			a.cfg.UpgradePolicy = policy
			a.cfg.Upgrader = &Upgrader{Fetcher: ReleaseFetcher{ReleaseURL: "http://127.0.0.1:1"}}
			if a.checkUpgrade(t.Context()) || a.upgradeAvailable != test.want {
				t.Fatalf("upgrade available = %q, want %q", a.upgradeAvailable, test.want)
			}
		})
	}
}
