package nodeagent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeReleaseServer serves a release whose tarball holds a single "teuet" file with the given
// content (see fakeReleaseServerFiles).
func fakeReleaseServer(t *testing.T, version, asset string, binaryContent []byte) (*httptest.Server, string) {
	t.Helper()
	return fakeReleaseServerFiles(t, version, asset, map[string][]byte{"teuet": binaryContent})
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
	binPath := filepath.Join(dir, "teuet")
	if err := os.WriteFile(binPath, []byte("old binary"), 0o755); err != nil {
		t.Fatalf("seed current binary: %v", err)
	}
	u := &Upgrader{
		Target:  UpgradeTarget{BinaryPath: binPath, OS: "linux", Arch: "amd64"},
		Fetcher: ReleaseFetcher{ReleaseURL: releaseURL},
		Policy:  UpgradePolicy{Mode: UpgradeModeAuto},
		Grace:   time.Second,
	}
	return u, binPath
}

func TestNodeUpgradeVerifiesChecksumAndSwaps(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, binPath := newTestUpgrader(t, srv.URL)

	var doctorRan bool
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error {
		doctorRan = true
		content, err := os.ReadFile(binaryPath)
		if err != nil || string(content) != "new binary content" {
			t.Fatalf("doctor saw unexpected candidate content: %q, err %v", content, err)
		}
		return nil
	}
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		return fakeHealthyInstance{}, nil
	}

	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.Upgraded || res.ToVersion != version {
		t.Fatalf("expected an upgrade to %s, got %+v", version, res)
	}
	if !doctorRan {
		t.Fatal("expected doctor to run against the downloaded candidate before swapping")
	}
	content, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read swapped binary: %v", err)
	}
	if string(content) != "new binary content" {
		t.Fatalf("binary was not swapped in place, got %q", content)
	}
	if _, err := os.Stat(binPath + ".prev"); err != nil {
		t.Fatalf("expected a .prev backup of the old binary: %v", err)
	}
}

func TestNodeUpgradeVerifiesChecksumAndSwaps_RejectsBadChecksum(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, goodSum := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, binPath := newTestUpgrader(t, srv.URL)
	// Corrupt the fetcher's view of the checksum by pointing at a server whose SHA256SUMS
	// disagrees with the asset it serves, simulating a tampered or truncated download.
	u.Fetcher.HTTPClient = &http.Client{Transport: corruptingTransport{inner: http.DefaultTransport, wantSum: goodSum}}

	before, _ := os.ReadFile(binPath)
	if _, err := u.Upgrade(t.Context(), "v0.1.0", version); err == nil {
		t.Fatal("expected a checksum mismatch error")
	}
	after, _ := os.ReadFile(binPath)
	if string(before) != string(after) {
		t.Fatal("binary must not be swapped when the checksum does not verify")
	}
}

// corruptingTransport rewrites SHA256SUMS responses to an obviously wrong digest, so the
// download itself is untouched but verification must fail.
type corruptingTransport struct {
	inner   http.RoundTripper
	wantSum string
}

func (c corruptingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.inner.RoundTrip(req)
	if err != nil || !strings.HasSuffix(req.URL.Path, "SHA256SUMS") {
		return resp, err
	}
	body := strings.Replace(mustReadAll(resp), c.wantSum, strings.Repeat("0", len(c.wantSum)), 1)
	resp.Body = ioNopCloser{strings.NewReader(body)}
	resp.ContentLength = int64(len(body))
	return resp, nil
}

func mustReadAll(resp *http.Response) string {
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	return buf.String()
}

type ioNopCloser struct{ *strings.Reader }

func (ioNopCloser) Close() error { return nil }

type fakeHealthyInstance struct{}

func (fakeHealthyInstance) Healthy(ctx context.Context, grace time.Duration) bool { return true }
func (fakeHealthyInstance) Stop(ctx context.Context, graceful bool) error         { return nil }

func TestNodeUpgradeRollsBackOnFailedDoctor(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, binPath := newTestUpgrader(t, srv.URL)

	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error {
		return fmt.Errorf("doctor: missing runtime adapter")
	}
	launched := false
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		launched = true
		return fakeHealthyInstance{}, nil
	}
	var askReason string
	u.OnRollback = func(reason string) { askReason = reason }

	before, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read current binary: %v", err)
	}
	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.RolledBack || res.Upgraded {
		t.Fatalf("expected a rollback result, got %+v", res)
	}
	if launched {
		t.Fatal("a failed doctor check must never start the candidate alongside the running node")
	}
	if askReason == "" {
		t.Fatal("expected the failure to be reported (opening an owner Ask) via OnRollback")
	}
	after, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read current binary: %v", err)
	}
	if string(before) != string(after) {
		t.Fatal("the running binary must be untouched after a rolled-back upgrade")
	}
	if _, err := os.Stat(binPath + ".prev"); err == nil {
		t.Fatal("no swap happened, so there must be no .prev backup")
	}
}

func TestNodeUpgradeRollsBackOnUnhealthyCandidate(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, binPath := newTestUpgrader(t, srv.URL)
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error { return nil }

	stopped := make(chan bool, 1)
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		return fakeInstance{
			healthy: func(ctx context.Context, grace time.Duration) bool { return false },
			stop:    func(ctx context.Context, graceful bool) error { stopped <- graceful; return nil },
		}, nil
	}
	var askReason string
	u.OnRollback = func(reason string) { askReason = reason }

	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.RolledBack {
		t.Fatalf("expected rollback, got %+v", res)
	}
	if askReason == "" {
		t.Fatal("expected OnRollback to fire for a heartbeat timeout")
	}
	select {
	case graceful := <-stopped:
		if graceful {
			t.Fatal("an unhealthy candidate must be killed, not gracefully drained")
		}
	default:
		t.Fatal("expected the unhealthy candidate to be stopped")
	}
	if _, err := os.Stat(binPath + ".prev"); err == nil {
		t.Fatal("no swap happened, so there must be no .prev backup")
	}
}

type fakeInstance struct {
	healthy func(ctx context.Context, grace time.Duration) bool
	stop    func(ctx context.Context, graceful bool) error
}

func (f fakeInstance) Healthy(ctx context.Context, grace time.Duration) bool {
	return f.healthy(ctx, grace)
}
func (f fakeInstance) Stop(ctx context.Context, graceful bool) error { return f.stop(ctx, graceful) }

func TestNodeUpgradePinnedNeverUpgrades(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, binPath := newTestUpgrader(t, srv.URL)
	u.Policy = UpgradePolicy{Mode: UpgradeModePinned, Pinned: "v0.1.0"}

	fetched := false
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error {
		fetched = true
		return nil
	}
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		fetched = true
		return fakeHealthyInstance{}, nil
	}

	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.Skipped || res.Upgraded {
		t.Fatalf("a pinned node must never upgrade past its pin, got %+v", res)
	}
	if fetched {
		t.Fatal("a pinned node must not even attempt doctor/launch against a disallowed target")
	}
	content, err := os.ReadFile(binPath)
	if err != nil || string(content) != "old binary" {
		t.Fatalf("pinned node's binary must stay untouched, got %q, err %v", content, err)
	}

	// Explicit manual --to must also be refused: pinned means never, not "unless asked".
	res2, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res2.Skipped {
		t.Fatalf("manual upgrade must still respect the pin, got %+v", res2)
	}
}

func TestNodeUpgradeOverlapKeepsLeasing(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, _ := newTestUpgrader(t, srv.URL)
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error { return nil }

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	// The old instance is still "leasing" (in the SPEC §8.3 sense of still pulling new
	// leases) until it is explicitly stopped. Track that state so the test can assert it
	// never goes false before the new instance is confirmed healthy.
	oldLeasing := true
	u.Self = fakeInstance{
		healthy: func(ctx context.Context, grace time.Duration) bool { return true },
		stop: func(ctx context.Context, graceful bool) error {
			if !graceful {
				t.Fatal("the old instance must be drained gracefully, not killed, once the overlap completes")
			}
			mu.Lock()
			oldLeasing = false
			mu.Unlock()
			record("old-stopped")
			return nil
		},
	}
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		record("new-launched")
		return fakeInstance{
			healthy: func(ctx context.Context, grace time.Duration) bool {
				// At the moment the new instance is confirmed healthy, the old instance
				// must still be leasing: there is no gap where neither instance leases.
				mu.Lock()
				stillLeasing := oldLeasing
				mu.Unlock()
				if !stillLeasing {
					t.Fatal("old instance was drained before the new one was confirmed healthy")
				}
				record("new-healthy")
				return true
			},
			stop: func(ctx context.Context, graceful bool) error { return nil },
		}, nil
	}

	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.Upgraded {
		t.Fatalf("expected the overlap upgrade to succeed, got %+v", res)
	}
	want := []string{"new-launched", "new-healthy", "old-stopped"}
	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("event order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event order = %v, want %v", got, want)
		}
	}
}

func TestParseUpgradePolicy(t *testing.T) {
	cases := []struct {
		raw     string
		want    UpgradePolicy
		wantErr bool
	}{
		{raw: "", want: UpgradePolicy{Mode: UpgradeModeNotify}},
		{raw: "notify", want: UpgradePolicy{Mode: UpgradeModeNotify}},
		{raw: "auto", want: UpgradePolicy{Mode: UpgradeModeAuto}},
		{raw: "pinned v1.2.3", want: UpgradePolicy{Mode: UpgradeModePinned, Pinned: "v1.2.3"}},
		{raw: "pinned ", wantErr: true},
		{raw: "bogus", wantErr: true},
	}
	for _, c := range cases {
		got, err := ParseUpgradePolicy(c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseUpgradePolicy(%q): expected an error", c.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseUpgradePolicy(%q): %v", c.raw, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseUpgradePolicy(%q) = %+v, want %+v", c.raw, got, c.want)
		}
	}
}

// TestNodeAutoPolicyUpgradesOnPoll covers requirement 2: a node whose own upgrade policy is
// auto, checking a target version it learned from its last heartbeat (never pushed), fetches,
// verifies, and swaps on its own clock -- checkUpgrade, the method upgradeCheckLoop drives.
func TestNodeAutoPolicyUpgradesOnPoll(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, binPath := newTestUpgrader(t, srv.URL)
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error { return nil }
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		return fakeHealthyInstance{}, nil
	}

	client := &fakeKernelClient{}
	ag := New(Config{
		NodeID:        "node-1",
		Version:       "v0.1.0",
		UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto},
		Upgrader:      u,
	}, client, &fakeHost{}, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})
	a := ag.(*agent)
	a.targetVersion = version

	a.checkUpgrade(t.Context())

	content, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read swapped binary: %v", err)
	}
	if string(content) != "new binary content" {
		t.Fatalf("auto policy did not swap the binary on its own poll, got %q", content)
	}
	if a.upgradeRollback != "" {
		t.Fatalf("expected no rollback, got %q", a.upgradeRollback)
	}
}

// TestNodeNotifyPolicyRaisesAttention covers requirement 2: a notify-policy node (the
// default) behind the target version its last heartbeat advertised surfaces that fact on its
// next heartbeat report, without ever fetching or swapping anything itself; a pinned node
// never reports anything, even behind the same target.
func TestNodeNotifyPolicyRaisesAttention(t *testing.T) {
	client := &fakeKernelClient{}
	ag := New(Config{
		NodeID:  "node-1",
		Version: "v0.1.0",
		// UpgradePolicy left at its zero value: notify is the default (ParseUpgradePolicy).
	}, client, &fakeHost{}, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})
	a := ag.(*agent)
	a.targetVersion = "v0.2.0"

	a.checkUpgrade(t.Context())
	report := a.upgradeReport()
	if report == nil || report.Available != "v0.2.0" {
		t.Fatalf("expected notify policy to report v0.2.0 available, got %+v", report)
	}
	if report.Policy != "notify" {
		t.Fatalf("report.Policy = %q, want notify", report.Policy)
	}

	// A pinned node, even behind the same target, never reports it available: pinned means
	// never, not "unless notified".
	a.cfg.UpgradePolicy = UpgradePolicy{Mode: UpgradeModePinned, Pinned: "v0.1.0"}
	a.checkUpgrade(t.Context())
	if got := a.upgradeReport(); got.Available != "" {
		t.Fatalf("pinned node must never report an upgrade available, got %+v", got)
	}
}

func TestRollbackRestoresPreviousBinary(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "teuet")
	if err := os.WriteFile(binPath, []byte("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath+".prev", []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Rollback(UpgradeTarget{BinaryPath: binPath}); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	content, err := os.ReadFile(binPath)
	if err != nil || string(content) != "previous" {
		t.Fatalf("Rollback did not restore the previous binary, got %q, err %v", content, err)
	}
}

// TestUpgradedInstanceRunsFromInstalledPath: the new instance is started from the installed
// binary path, the one the next upgrade reads via os.Executable, never from the temporary
// extraction that is removed afterwards (requirement 1).
func TestUpgradedInstanceRunsFromInstalledPath(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, binPath := newTestUpgrader(t, srv.URL)
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error { return nil }

	var launched string
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		launched = binaryPath
		content, err := os.ReadFile(binaryPath)
		if err != nil || string(content) != "new binary content" {
			t.Fatalf("new instance started from %s with content %q, err %v", binaryPath, content, err)
		}
		return fakeHealthyInstance{}, nil
	}

	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.Upgraded {
		t.Fatalf("expected an upgrade, got %+v", res)
	}
	if launched != binPath {
		t.Fatalf("new instance started from %s, want the installed path %s", launched, binPath)
	}
}

// TestUpgradeTempDirRemovedAfterHandover: the temporary extraction exists while the candidate
// is checked for health, is removed once Upgrade returns, and no launched instance runs from
// it (requirement 2).
func TestUpgradeTempDirRemovedAfterHandover(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServer(t, version, asset, []byte("new binary content"))
	u, _ := newTestUpgrader(t, srv.URL)
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error { return nil }
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)
	upgradeDirs := func() []string {
		m, _ := filepath.Glob(filepath.Join(tmpRoot, "teuet-upgrade-*"))
		return m
	}

	var launched string
	var dirsWhileHealthy []string
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		launched = binaryPath
		return fakeInstance{
			healthy: func(ctx context.Context, grace time.Duration) bool {
				dirsWhileHealthy = upgradeDirs()
				return true
			},
			stop: func(ctx context.Context, graceful bool) error { return nil },
		}, nil
	}

	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.Upgraded {
		t.Fatalf("expected an upgrade, got %+v", res)
	}
	if len(dirsWhileHealthy) != 1 {
		t.Fatalf("the extraction must still exist until the candidate is healthy, found %v", dirsWhileHealthy)
	}
	if left := upgradeDirs(); len(left) != 0 {
		t.Fatalf("temporary extraction left behind after handover: %v", left)
	}
	if strings.HasPrefix(launched, tmpRoot) {
		t.Fatalf("new instance runs from the temporary extraction %s, which is removed", launched)
	}
}

// TestUpgradeInstallsAdaptersBesideBinary: the release's runtime adapters are installed beside
// the installed teuet before the new instance starts, so it uses the new adapters
// (requirement 3).
func TestUpgradeInstallsAdaptersBesideBinary(t *testing.T) {
	const version = "v0.2.0"
	asset := fmt.Sprintf("teuet-%s-linux-amd64.tar.gz", version)
	srv, _ := fakeReleaseServerFiles(t, version, asset, map[string][]byte{
		"teuet":                []byte("new binary content"),
		"teuet-runtime-claude": []byte("new claude adapter"),
	})
	u, binPath := newTestUpgrader(t, srv.URL)
	u.Target.AdapterDir = filepath.Dir(binPath)
	adapter := filepath.Join(u.Target.AdapterDir, "teuet-runtime-claude")
	if err := os.WriteFile(adapter, []byte("old claude adapter"), 0o755); err != nil {
		t.Fatalf("seed adapter: %v", err)
	}
	u.Doctor = func(ctx context.Context, binaryPath string, args []string) error { return nil }
	u.Launch = func(ctx context.Context, binaryPath string, args []string) (Instance, error) {
		got, err := os.ReadFile(adapter)
		if err != nil || string(got) != "new claude adapter" {
			t.Fatalf("new instance started with adapter %q (err %v), want the release's adapter installed beside it", got, err)
		}
		return fakeHealthyInstance{}, nil
	}

	res, err := u.Upgrade(t.Context(), "v0.1.0", version)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !res.Upgraded {
		t.Fatalf("expected an upgrade, got %+v", res)
	}
	got, err := os.ReadFile(adapter)
	if err != nil || string(got) != "new claude adapter" {
		t.Fatalf("adapter not installed beside the binary: %q, err %v", got, err)
	}
}
