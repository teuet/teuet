package nodeagent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Node self-upgrade (KR O6.KR5): L0 only ever advertises a target version (fetched by
// whatever calls Upgrader.Upgrade, on its own clock); this file never pushes anything. It
// downloads the release artifacts install.sh uses, verifies their checksum, runs `node
// doctor` against the candidate binary, installs it and its runtime adapters beside the
// running binary, starts the installed path alongside the running instance so leasing never
// stops (overlap, requirement 1, 2), and only then drains the old instance. A failed doctor
// check touches nothing on disk; a candidate that fails to start or never reports healthy
// has the binary and adapters it replaced restored, and reports why (requirement 3), without
// ever leaving a process running from the temporary extraction (requirement 1, 2).

// UpgradeModeAuto, UpgradeModeNotify, and UpgradeModePinned name the three postures a node's
// upgrade policy can take (requirement 2): auto fetches and swaps on its own; notify (the
// default) only surfaces an attention item and never swaps; pinned never upgrades past its
// pinned version, whether triggered automatically or manually.
const (
	UpgradeModeAuto   = "auto"
	UpgradeModeNotify = "notify"
	UpgradeModePinned = "pinned"
)

// UpgradePolicy is a node's configured upgrade posture (requirement 2).
type UpgradePolicy struct {
	Mode   string
	Pinned string // set only when Mode == UpgradeModePinned
}

// ParseUpgradePolicy parses a node config knob's raw value: "auto", "notify", "" (defaults
// to notify), or "pinned <version>".
func ParseUpgradePolicy(raw string) (UpgradePolicy, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "" || raw == UpgradeModeNotify:
		return UpgradePolicy{Mode: UpgradeModeNotify}, nil
	case raw == UpgradeModeAuto:
		return UpgradePolicy{Mode: UpgradeModeAuto}, nil
	case strings.HasPrefix(raw, UpgradeModePinned+" "):
		ver := strings.TrimSpace(strings.TrimPrefix(raw, UpgradeModePinned+" "))
		if ver == "" {
			return UpgradePolicy{}, errors.New("pinned upgrade policy requires a version")
		}
		return UpgradePolicy{Mode: UpgradeModePinned, Pinned: ver}, nil
	default:
		return UpgradePolicy{}, fmt.Errorf(`invalid upgrade policy %q (want "auto", "notify", or "pinned <version>")`, raw)
	}
}

// String renders the policy back in the same form ParseUpgradePolicy accepts.
func (p UpgradePolicy) String() string {
	if p.Mode == UpgradeModePinned {
		return UpgradeModePinned + " " + p.Pinned
	}
	if p.Mode == "" {
		return UpgradeModeNotify
	}
	return p.Mode
}

// AllowsTarget reports whether this policy ever permits reaching target, by any trigger
// (automatic or the manual `node upgrade` command). A pinned node never upgrades past its
// pinned version (requirement 2): the operator changes the pin first.
func (p UpgradePolicy) AllowsTarget(target string) bool {
	if p.Mode == UpgradeModePinned {
		return target == p.Pinned
	}
	return true
}

// Instance is a node process the Upgrader started or is draining (requirement 2 overlap,
// requirement 3 rollback).
type Instance interface {
	// Healthy blocks until this instance reports itself alive (its first heartbeat) or grace
	// elapses, returning false on timeout. It must return promptly once healthy, not wait out
	// the full grace period.
	Healthy(ctx context.Context, grace time.Duration) bool
	// Stop asks the instance to exit. graceful=true drains it (in-flight runs finish, no new
	// lease is pulled) the way the old instance exits after a successful swap; graceful=false
	// kills it immediately, the way a candidate that failed to come up is torn down.
	Stop(ctx context.Context, graceful bool) error
}

// DoctorFunc runs `node doctor` against a candidate binary before it is ever started
// alongside the running node (requirement 3). The default shells out to "<binaryPath> node
// doctor" with the same arguments the running node was started with.
type DoctorFunc func(ctx context.Context, binaryPath string, args []string) error

// LaunchFunc starts binaryPath (always the installed path, never the extraction) as an
// independent process with args, returning a handle used
// to detect its health and later stop it (requirement 2 overlap, requirement 3 rollback).
type LaunchFunc func(ctx context.Context, binaryPath string, args []string) (Instance, error)

// ReleaseFetcher fetches a release's checksums and one asset's bytes from the same URL shape
// install.sh downloads from (requirement 2): a tarball named
// "teuet-<version>-<os>-<arch>.tar.gz" plus a "SHA256SUMS" file, both under
// "<ReleaseURL>/<version>/".
type ReleaseFetcher struct {
	ReleaseURL string
	HTTPClient *http.Client
}

func (f ReleaseFetcher) client() *http.Client {
	if f.HTTPClient != nil {
		return f.HTTPClient
	}
	return http.DefaultClient
}

func (f ReleaseFetcher) get(ctx context.Context, path string) ([]byte, error) {
	url := strings.TrimRight(f.ReleaseURL, "/") + "/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: status %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// Checksums fetches and parses the SHA256SUMS file for version, in `sha256sum` output
// format: "<hex digest>  <filename>" per line.
func (f ReleaseFetcher) Checksums(ctx context.Context, version string) (map[string]string, error) {
	body, err := f.get(ctx, version+"/SHA256SUMS")
	if err != nil {
		return nil, err
	}
	sums := make(map[string]string)
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sums[fields[len(fields)-1]] = fields[0]
	}
	return sums, nil
}

// FetchAsset downloads version's named release asset to destPath.
func (f ReleaseFetcher) FetchAsset(ctx context.Context, version, asset, destPath string) error {
	body, err := f.get(ctx, version+"/"+asset)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, body, 0o644)
}

// UpgradeTarget names the files an Upgrade swaps in place (requirement 1, 2).
type UpgradeTarget struct {
	// BinaryPath is the running node's own executable, replaced in place on a successful
	// swap. A ".prev" copy is kept alongside it for `node upgrade --rollback`.
	BinaryPath string
	// AdapterDir holds the runtime adapters (install.sh's "teuet-runtime-*" files)
	// refreshed from the same release tarball as the binary. Optional.
	AdapterDir string
	OS, Arch   string // default to runtime.GOOS/GOARCH when empty
}

func (t UpgradeTarget) assetName(version string) string {
	osName, arch := t.OS, t.Arch
	if osName == "" {
		osName = runtime.GOOS
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	return fmt.Sprintf("teuet-%s-%s-%s.tar.gz", version, osName, arch)
}

// UpgradeResult reports what an Upgrade call did.
type UpgradeResult struct {
	Skipped        bool
	SkipReason     string
	Upgraded       bool
	FromVersion    string
	ToVersion      string
	RolledBack     bool
	RollbackReason string
}

// Upgrader drives one node's self-upgrade (SPEC requirement 1-3). Every field but Target and
// Fetcher has a working default; tests override Doctor, Launch, and Self to avoid touching a
// real process.
type Upgrader struct {
	Target  UpgradeTarget
	Fetcher ReleaseFetcher
	Policy  UpgradePolicy

	Doctor DoctorFunc
	Launch LaunchFunc
	// Self is the currently-running instance, drained (not killed) once the new instance is
	// confirmed healthy (requirement 2). Nil (e.g. a one-shot `node upgrade --to` outside a
	// running `node run`) skips draining — there is no second instance to overlap with.
	Self Instance
	// Grace bounds how long a new instance has to report itself healthy before rollback
	// (requirement 3). Defaults to 2 minutes.
	Grace time.Duration
	// OnRollback is called with a human-readable reason whenever doctor fails or the new
	// instance never reports healthy (requirement 3): the caller opens the owner-facing Ask.
	// Nil is a no-op.
	OnRollback func(reason string)
	// Args are passed to the candidate binary for both the doctor check and the overlap
	// launch; defaults to this process's own os.Args[1:].
	Args []string
}

func (u *Upgrader) grace() time.Duration {
	if u.Grace > 0 {
		return u.Grace
	}
	return 2 * time.Minute
}

func (u *Upgrader) args() []string {
	if u.Args != nil {
		return u.Args
	}
	return os.Args[1:]
}

func (u *Upgrader) doctor() DoctorFunc {
	if u.Doctor != nil {
		return u.Doctor
	}
	return defaultDoctor
}

func (u *Upgrader) launch() LaunchFunc {
	if u.Launch != nil {
		return u.Launch
	}
	return defaultLaunch
}

// defaultDoctor runs "<binaryPath> node doctor" with the running node's own arguments, so it
// checks exactly the environment the candidate would run in.
func defaultDoctor(ctx context.Context, binaryPath string, args []string) error {
	doctorArgs := append([]string{"node", "doctor"}, args...)
	cmd := exec.CommandContext(ctx, binaryPath, doctorArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("node doctor: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// defaultLaunch starts binaryPath as a child process with args, inheriting this process's
// environment and forwarding its output. Healthy has no independent signal to watch in this
// default (there is no shared heartbeat channel at this layer), so it reports healthy as
// soon as the process is still alive after a short settle delay; a caller that can observe
// the node's own heartbeat (e.g. `node run`'s steady-state loop) should supply its own
// LaunchFunc instead.
func defaultLaunch(ctx context.Context, binaryPath string, args []string) (Instance, error) {
	cmd := exec.Command(binaryPath, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &processInstance{cmd: cmd}, nil
}

type processInstance struct {
	cmd *exec.Cmd
}

func (p *processInstance) Healthy(ctx context.Context, grace time.Duration) bool {
	settle := time.NewTimer(500 * time.Millisecond)
	defer settle.Stop()
	select {
	case <-settle.C:
	case <-ctx.Done():
		return false
	}
	return p.cmd.Process != nil && p.cmd.ProcessState == nil
}

func (p *processInstance) Stop(ctx context.Context, graceful bool) error {
	if p.cmd.Process == nil {
		return nil
	}
	if graceful {
		return p.cmd.Process.Signal(os.Interrupt)
	}
	return p.cmd.Process.Kill()
}

// Upgrade fetches, verifies, and installs target version in place if currentVersion differs
// and policy allows it (requirement 1, 2, 3). The candidate is doctor-checked from the
// extraction directory, then installed at the installed paths (binary and adapters beside it)
// and started from there, overlapping the running instance so leasing never stops. Only a
// healthy candidate drains the old instance. A failed doctor check touches nothing on disk; a
// candidate that fails to start or never reports healthy has the binary and adapters it
// replaced restored before the rollback is reported.
func (u *Upgrader) Upgrade(ctx context.Context, currentVersion, targetVersion string) (UpgradeResult, error) {
	if targetVersion == "" || targetVersion == currentVersion {
		return UpgradeResult{Skipped: true, SkipReason: "already at target version"}, nil
	}
	if !u.Policy.AllowsTarget(targetVersion) {
		return UpgradeResult{Skipped: true, SkipReason: "pinned to " + u.Policy.Pinned}, nil
	}

	// tmp holds the download, the extraction, and copies of what the swap replaces. It is
	// removed on return, which is after the new instance is healthy and runs from the
	// installed path (requirement 2).
	tmp, err := os.MkdirTemp("", "teuet-upgrade-*")
	if err != nil {
		return UpgradeResult{}, err
	}
	defer os.RemoveAll(tmp)

	asset := u.Target.assetName(targetVersion)
	sums, err := u.Fetcher.Checksums(ctx, targetVersion)
	if err != nil {
		return UpgradeResult{}, fmt.Errorf("fetch checksums for %s: %w", targetVersion, err)
	}
	expected, ok := sums[asset]
	if !ok {
		return UpgradeResult{}, fmt.Errorf("no checksum entry for %s in release %s", asset, targetVersion)
	}
	archivePath := filepath.Join(tmp, asset)
	if err := u.Fetcher.FetchAsset(ctx, targetVersion, asset, archivePath); err != nil {
		return UpgradeResult{}, fmt.Errorf("download %s: %w", asset, err)
	}
	actual, err := sha256File(archivePath)
	if err != nil {
		return UpgradeResult{}, err
	}
	if actual != expected {
		return UpgradeResult{}, fmt.Errorf("checksum mismatch for %s: want %s, got %s", asset, expected, actual)
	}

	extractDir := filepath.Join(tmp, "extracted")
	if err := extractTarGz(archivePath, extractDir); err != nil {
		return UpgradeResult{}, fmt.Errorf("extract %s: %w", asset, err)
	}
	newBinary := filepath.Join(extractDir, "teuet")
	if err := os.Chmod(newBinary, 0o755); err != nil {
		return UpgradeResult{}, fmt.Errorf("prepare candidate binary: %w", err)
	}

	if err := u.doctor()(ctx, newBinary, u.args()); err != nil {
		reason := fmt.Sprintf("doctor failed on candidate %s: %v", targetVersion, err)
		u.rollback(reason)
		return UpgradeResult{RolledBack: true, RollbackReason: reason}, nil
	}

	names, err := adapterNames(extractDir)
	if err != nil {
		return UpgradeResult{}, err
	}
	prev := filepath.Join(tmp, "prev")
	if err := backupInstalled(u.Target, names, prev); err != nil {
		return UpgradeResult{}, fmt.Errorf("back up installed files: %w", err)
	}
	if err := installCandidate(u.Target, names, newBinary, extractDir); err != nil {
		if rerr := restoreInstalled(u.Target, names, prev); rerr != nil {
			return UpgradeResult{}, fmt.Errorf("install candidate: %v; restore: %w", err, rerr)
		}
		return UpgradeResult{}, fmt.Errorf("install candidate: %w", err)
	}

	// The candidate runs from the installed path, beside its adapters (requirement 1, 3).
	inst, err := u.launch()(ctx, u.Target.BinaryPath, u.args())
	var reason string
	switch {
	case err != nil:
		reason = fmt.Sprintf("candidate %s failed to start: %v", targetVersion, err)
	case !inst.Healthy(ctx, u.grace()):
		_ = inst.Stop(ctx, false)
		reason = fmt.Sprintf("candidate %s did not become healthy within %s", targetVersion, u.grace())
	}
	if reason != "" {
		if rerr := restoreInstalled(u.Target, names, prev); rerr != nil {
			return UpgradeResult{}, fmt.Errorf("%s; restore: %w", reason, rerr)
		}
		u.rollback(reason)
		return UpgradeResult{RolledBack: true, RollbackReason: reason}, nil
	}

	// The candidate is healthy and already leasing (overlap): only now drain the old
	// instance, so there is no window where neither instance is leasing (requirement 2).
	if err := copyFile(filepath.Join(prev, "teuet"), u.Target.BinaryPath+".prev", 0o755); err != nil {
		return UpgradeResult{}, fmt.Errorf("keep previous binary: %w", err)
	}
	if u.Self != nil {
		if err := u.Self.Stop(ctx, true); err != nil {
			return UpgradeResult{}, fmt.Errorf("drain previous instance: %w", err)
		}
	}

	return UpgradeResult{Upgraded: true, FromVersion: currentVersion, ToVersion: targetVersion}, nil
}

func (u *Upgrader) rollback(reason string) {
	if u.OnRollback != nil {
		u.OnRollback(reason)
	}
}

// Rollback restores target.BinaryPath from the ".prev" backup Upgrade kept at its last
// successful upgrade (the manual `node upgrade --rollback` path, requirement 3).
func Rollback(target UpgradeTarget) error {
	backup := target.BinaryPath + ".prev"
	if _, err := os.Stat(backup); err != nil {
		return fmt.Errorf("no previous binary to roll back to at %s: %w", backup, err)
	}
	return copyFile(backup, target.BinaryPath, 0o755)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// adapterNames lists the runtime adapters ("teuet-runtime-*", install.sh's layout) a release
// tree ships.
func adapterNames(extractDir string) ([]string, error) {
	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "teuet-runtime-") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// backupInstalled copies the installed binary, and each adapter the candidate ships that is
// already installed, into backupDir, so restoreInstalled can put them back.
func backupInstalled(t UpgradeTarget, names []string, backupDir string) error {
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return err
	}
	if err := copyFile(t.BinaryPath, filepath.Join(backupDir, "teuet"), 0o755); err != nil {
		return err
	}
	if t.AdapterDir == "" {
		return nil
	}
	for _, name := range names {
		src := filepath.Join(t.AdapterDir, name)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := copyFile(src, filepath.Join(backupDir, name), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// installCandidate writes the candidate binary and its adapters to the installed paths, the
// same directory the new instance is started from.
func installCandidate(t UpgradeTarget, names []string, newBinary, extractDir string) error {
	if err := copyFile(newBinary, t.BinaryPath, 0o755); err != nil {
		return err
	}
	if t.AdapterDir == "" {
		return nil
	}
	if err := os.MkdirAll(t.AdapterDir, 0o755); err != nil {
		return err
	}
	for _, name := range names {
		if err := copyFile(filepath.Join(extractDir, name), filepath.Join(t.AdapterDir, name), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// restoreInstalled puts back what backupInstalled saved. An adapter the candidate added that
// had no installed copy is removed again.
func restoreInstalled(t UpgradeTarget, names []string, backupDir string) error {
	if err := copyFile(filepath.Join(backupDir, "teuet"), t.BinaryPath, 0o755); err != nil {
		return err
	}
	if t.AdapterDir == "" {
		return nil
	}
	for _, name := range names {
		dst := filepath.Join(t.AdapterDir, name)
		src := filepath.Join(backupDir, name)
		if _, err := os.Stat(src); err == nil {
			if err := copyFile(src, dst, 0o755); err != nil {
				return err
			}
		} else if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractTarGz extracts a .tar.gz archive (the release tarball install.sh unpacks) into dir,
// which must not already exist.
func extractTarGz(archivePath, dir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.Clean(hdr.Name))
		if !strings.HasPrefix(target, filepath.Clean(dir)+string(os.PathSeparator)) && target != filepath.Clean(dir) {
			return fmt.Errorf("tar entry %q escapes extraction directory", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
}
