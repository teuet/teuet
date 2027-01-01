package nodeagent

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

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

// UnmarshalText parses the upgrade_policy of node.json: "auto", "notify" or "pinned <version>".
func (p *UpgradePolicy) UnmarshalText(raw []byte) error {
	mode, version, _ := strings.Cut(strings.TrimSpace(string(raw)), " ")
	*p = UpgradePolicy{Mode: mode, Pinned: strings.TrimSpace(version)}
	if known := mode == UpgradeModeAuto || mode == UpgradeModeNotify || mode == UpgradeModePinned; !known ||
		(mode == UpgradeModePinned) != (p.Pinned != "") {
		return fmt.Errorf(`invalid upgrade policy %q (want "auto", "notify", or "pinned <version>")`, raw)
	}
	return nil
}

func (p UpgradePolicy) MarshalText() ([]byte, error) { return []byte(p.String()), nil }

// String renders the policy back in the form UnmarshalText accepts.
func (p UpgradePolicy) String() string {
	if p.Mode == UpgradeModePinned {
		return UpgradeModePinned + " " + p.Pinned
	}
	if p.Mode == "" {
		return UpgradeModeNotify
	}
	return p.Mode
}

// AllowsTarget reports whether the policy permits considering the advertised version.
func (p UpgradePolicy) AllowsTarget(target string) bool {
	if p.Mode == UpgradeModePinned {
		return target == p.Pinned
	}
	return true
}

type DoctorFunc func(ctx context.Context, binaryPath string, args []string) error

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

// Upgrader fetches, checks and installs a release. Args is the full doctor command.
type Upgrader struct {
	Target  UpgradeTarget
	Fetcher ReleaseFetcher
	Doctor  DoctorFunc
	Args    []string

	// Unix checks startup in a child and replaces the service in place.
	// Only the hosted supervisor passes a lease handover to Exec.
	CheckProcess func(context.Context, string) error
	Exec         func(binaryPath, handover string) error
	// Windows starts a successor and stops it if it fails to heartbeat.
	Start func(binaryPath string) (stop func(), err error)
}

var (
	errUpgradeDeferred  = errors.New("upgrade deferred")
	errUpgradeChecksum  = errors.New("release checksum verification failed")
	errUpgradeDoctor    = errors.New("doctor failed on candidate")
	errUpgradeInstall   = errors.New("install failed")
	errUpgradeRestore   = errors.New("restore failed")
	errUpgradeStart     = errors.New("new process failed to start")
	errUpgradeHeartbeat = errors.New("new process did not report a heartbeat")
)

func defaultDoctor(ctx context.Context, binaryPath string, args []string) error {
	// A concurrent fork can inherit the extraction writer until it execs.
	// ETXTBSY means the candidate has yet to start.
	deadline := time.Now().Add(time.Second)
	for {
		out, err := exec.CommandContext(ctx, binaryPath, args...).CombinedOutput()
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.ETXTBSY) || time.Now().After(deadline) {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (u *Upgrader) Upgrade(ctx context.Context, currentVersion, targetVersion string) (bool, error) {
	return u.upgrade(ctx, currentVersion, targetVersion, nil, nil)
}

// upgrade keeps the install backups until the new process is confirmed. Without a target
// version, a host adopts the installed program.
func (u *Upgrader) upgrade(ctx context.Context, currentVersion, targetVersion string, beforeInstall, confirm func() error) (bool, error) {
	installed := targetVersion == "" && beforeInstall != nil
	if !installed && (targetVersion == "" || targetVersion == currentVersion) {
		return false, nil
	}

	unlock, lockErr := lockUpgradeAttempt(u.Target.BinaryPath)
	if lockErr == nil {
		defer unlock()
	} else if beforeInstall == nil || errors.Is(lockErr, errUpgradeDeferred) {
		return false, lockErr
	}

	// A worker or a manual upgrade can already have installed the advertised
	// release. A host only needs to hand over its session in this case.
	if beforeInstall != nil && !installed {
		versionCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, versionErr := exec.CommandContext(versionCtx, u.Target.BinaryPath, "version").Output()
		cancel()
		installed = versionErr == nil && strings.TrimSpace(string(out)) == targetVersion
	}
	if installed {
		if err := beforeInstall(); err != nil {
			return false, err
		}
		return false, confirm()
	}
	if lockErr != nil {
		return false, lockErr
	}

	tmp, err := os.MkdirTemp("", "teuet-upgrade-*")
	if err != nil {
		return false, err
	}
	defer removeTree(tmp)

	asset := u.Target.assetName(targetVersion)
	sums, err := u.Fetcher.Checksums(ctx, targetVersion)
	if err != nil {
		return false, fmt.Errorf("%w: fetch checksums for %s: %w", errUpgradeChecksum, targetVersion, err)
	}
	expected, ok := sums[asset]
	if !ok {
		return false, fmt.Errorf("%w: no checksum entry for %s", errUpgradeChecksum, asset)
	}
	archivePath := filepath.Join(tmp, asset)
	if err := u.Fetcher.FetchAsset(ctx, targetVersion, asset, archivePath); err != nil {
		return false, fmt.Errorf("download %s: %w", asset, err)
	}
	actual, err := domain.SHA256File(archivePath)
	if err != nil {
		return false, err
	}
	if actual != expected {
		return false, fmt.Errorf("%w: checksum mismatch for %s: want %s, got %s", errUpgradeChecksum, asset, expected, actual)
	}

	extractDir := filepath.Join(tmp, "extracted")
	if err := extractTarGz(archivePath, extractDir); err != nil {
		return false, fmt.Errorf("extract %s: %w", asset, err)
	}
	newBinary := filepath.Join(extractDir, releaseBinaryName)
	if err := os.Chmod(newBinary, 0o755); err != nil {
		return false, fmt.Errorf("prepare candidate binary: %w", err)
	}

	doctor := u.Doctor
	if doctor == nil {
		doctor = defaultDoctor
	}
	if err := doctor(ctx, newBinary, u.Args); err != nil {
		return false, fmt.Errorf("%w %s: %w", errUpgradeDoctor, targetVersion, err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	if beforeInstall != nil {
		if err := beforeInstall(); err != nil {
			return false, err
		}
	}
	if err := installUpgrade(u.Target, newBinary, extractDir, tmp, confirm); err != nil {
		return false, err
	}
	return true, nil
}

func withRestoreError(err, restoreErr error) error {
	if restoreErr == nil {
		return err
	}
	return errors.Join(err, fmt.Errorf("%w: %w", errUpgradeRestore, restoreErr))
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyExecutable(in, dst)
}

func copyExecutable(in io.Reader, dst string) error {
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Chmod(0o755); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return replaceExecutable(out.Name(), dst)
}

func backupIfChanged(candidate, installed, backup string) (bool, error) {
	want, err := domain.SHA256File(candidate)
	if err != nil {
		return false, fmt.Errorf("read candidate: %w", err)
	}
	in, err := os.Open(installed)
	if err != nil {
		return false, err
	}
	defer in.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, in); err != nil {
		return false, err
	}
	if fmt.Sprintf("%x", digest.Sum(nil)) == want {
		return false, nil
	}
	// Back up the same file we compared, even if another upgrade replaced its path.
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return true, copyExecutable(in, backup)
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

// backupChangedAdapters returns only the adapters that need installing.
func backupChangedAdapters(t UpgradeTarget, names []string, extractDir, backupDir string) ([]string, error) {
	if t.AdapterDir == "" || len(names) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return nil, err
	}
	changed := names[:0]
	for _, name := range names {
		needsInstall, err := backupIfChanged(filepath.Join(extractDir, name), filepath.Join(t.AdapterDir, name), filepath.Join(backupDir, name))
		if errors.Is(err, os.ErrNotExist) {
			needsInstall = true
		} else if err != nil {
			return nil, err
		}
		if needsInstall {
			changed = append(changed, name)
		}
	}
	return changed, nil
}

func installAdapters(t UpgradeTarget, names []string, extractDir string) error {
	if len(names) == 0 {
		return nil
	}
	if err := os.MkdirAll(t.AdapterDir, 0o755); err != nil {
		return err
	}
	for _, name := range names {
		if err := copyFile(filepath.Join(extractDir, name), filepath.Join(t.AdapterDir, name)); err != nil {
			return err
		}
	}
	return nil
}

// restoreInstalled restores changed adapters and removes adapters added by the failed install.
func restoreInstalled(t UpgradeTarget, names []string, backupDir string) error {
	var restoreErr error
	for _, name := range names {
		dst := filepath.Join(t.AdapterDir, name)
		src := filepath.Join(backupDir, name)
		_, err := os.Stat(src)
		switch {
		case err == nil:
			err = copyFile(src, dst)
		case errors.Is(err, os.ErrNotExist):
			err = os.Remove(dst)
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		}
		if err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore %s: %w", name, err))
		}
	}
	return restoreErr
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

// defaultUpgradeCheckInterval is how often a node checks the target version its last
// heartbeat advertised against its own self-upgrade policy (SPEC requirement 2), jittered
// (see jitter in idle_poll.go) so a whole fleet restarted together does not then all check,
// or all download an auto policy's release tarball, in lockstep.
const defaultUpgradeCheckInterval = 10 * time.Minute

func (a *agent) setUpgradeFailure(reason string) {
	a.mu.Lock()
	a.upgradeFailure = &reason
	a.mu.Unlock()
}

func (a *agent) waitForNewProcessHeartbeat(ctx context.Context) bool {
	deadline := a.now().Add(dispatch.LeaseTTL)
	poll := a.cfg.PollInterval
	if poll <= 0 {
		poll = time.Second
	}
	for {
		if err := a.sendHeartbeat(ctx); err == nil {
			a.mu.Lock()
			inst := a.observedInstance
			a.mu.Unlock()
			if inst != "" && inst != a.instance {
				return true
			}
		}
		if !a.now().Before(deadline) {
			return false
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// checkUpgrade returns true when the replacement is ready and Run should drain.
func (a *agent) checkUpgrade(ctx context.Context) bool {
	if a.cfg.Version == "" || ctx.Err() != nil {
		return false
	}
	a.mu.Lock()
	policy := a.cfg.UpgradePolicy
	target := a.upgradeTargetLocked()
	if policy.Mode != UpgradeModeAuto {
		a.upgradeAvailable = target
	}
	a.mu.Unlock()
	if target == "" || policy.Mode != UpgradeModeAuto || a.cfg.Upgrader == nil {
		return false
	}
	u := a.cfg.Upgrader
	var upgraded bool
	var err error
	if a.hostOnly() {
		upgraded, err = a.upgradeHost(ctx, target)
	} else {
		upgraded, err = u.upgrade(ctx, a.cfg.Version, target, nil, func() error {
			if u.CheckProcess != nil {
				probeCtx, cancel := context.WithTimeout(ctx, dispatch.LeaseTTL)
				defer cancel()
				return u.checkProcess(probeCtx)
			}
			return a.confirmWindowsUpgrade(ctx, u)
		})
	}
	if errors.Is(err, errUpgradeDeferred) {
		return false
	}
	if err == nil {
		return upgraded
	}
	a.upgradePending.Store(false)
	if ctx.Err() != nil && !errors.Is(err, errUpgradeRestore) {
		return false
	}
	if a.cfg.Stderr != nil {
		fmt.Fprintf(a.cfg.Stderr, "node upgrade to %s failed: %v\n", target, err)
	}
	// The owner notice must not carry raw diagnostics, which can contain secrets.
	reason := "upgrade failed. See the node log for details."
	switch {
	case errors.Is(err, errUpgradeChecksum):
		reason = errUpgradeChecksum.Error()
	case errors.Is(err, errUpgradeDoctor):
		reason = errUpgradeDoctor.Error()
	case errors.Is(err, errUpgradeStart):
		reason = errUpgradeStart.Error()
	case errors.Is(err, errUpgradeHeartbeat):
		reason = errUpgradeHeartbeat.Error()
	case errors.Is(err, errUpgradeInstall) && errors.Is(err, os.ErrPermission):
		reason = "install directory is not writable"
	}
	if errors.Is(err, errUpgradeRestore) {
		reason = strings.TrimSuffix(reason, ".") + ". The previous installation could not be restored."
	}
	a.setUpgradeFailure(reason)
	if errors.Is(err, errUpgradeHeartbeat) {
		_ = a.sendHeartbeat(ctx)
	}
	return false
}

var plainRelease = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// Compare decimal components by length first so even large versions fit.
func newerRelease(running, target string) bool {
	current, next := plainRelease.FindStringSubmatch(running), plainRelease.FindStringSubmatch(target)
	if current == nil || next == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		if order := cmp.Or(cmp.Compare(len(next[i]), len(current[i])), cmp.Compare(next[i], current[i])); order != 0 {
			return order > 0
		}
	}
	return false
}

// upgradeTargetLocked requires a.mu.
func (a *agent) upgradeTargetLocked() string {
	target := domain.NodeUpgradeTarget(a.cfg.Version, a.targetVersion)
	if !a.cfg.UpgradePolicy.AllowsTarget(target) {
		return ""
	}
	if a.cfg.UpgradePolicy.Mode == UpgradeModeAuto && !newerRelease(a.cfg.Version, target) {
		return ""
	}
	return target
}

func (u *Upgrader) checkProcess(ctx context.Context) error {
	if err := u.CheckProcess(ctx, u.Target.BinaryPath); err != nil {
		return fmt.Errorf("%w: %w", errUpgradeStart, err)
	}
	return nil
}

func (u *Upgrader) replaceProcess(handover string, swapped bool) error {
	if err := u.Exec(u.Target.BinaryPath, handover); err != nil {
		var restoreErr error
		if swapped {
			restoreErr = Rollback(u.Target)
		}
		return withRestoreError(fmt.Errorf("%w: %w", errUpgradeStart, err), restoreErr)
	}
	return nil
}

func (a *agent) confirmWindowsUpgrade(ctx context.Context, u *Upgrader) error {
	if u.Start == nil {
		return errUpgradeStart
	}
	stopNew, err := u.Start(u.Target.BinaryPath)
	if err != nil {
		return fmt.Errorf("%w: %w", errUpgradeStart, err)
	}
	a.upgradePending.Store(true)
	if a.waitForNewProcessHeartbeat(ctx) {
		return nil
	}
	if stopNew != nil {
		stopNew()
	}
	return errUpgradeHeartbeat
}

// upgradeCheckLoop runs checkUpgrade on its own jittered clock (SPEC requirement 2),
// independent of the heartbeat loop that merely learns the target version: checking a
// locally-held value is free, but an auto policy's check can download a release tarball, so
// a whole fleet restarted together must not do that in lockstep. Between checks, each heartbeat
// of a host that cannot read the server asks to adopt the installed program, without a download.
func (a *agent) upgradeCheckLoop(ctx context.Context) bool {
	upgraded := a.checkUpgrade(ctx)
	timer := time.NewTimer(jitter(a.cfg.UpgradeCheckInterval))
	defer timer.Stop()
	for !upgraded {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			upgraded = a.checkUpgrade(ctx)
			timer.Reset(jitter(a.cfg.UpgradeCheckInterval))
		case <-a.hostOutdated:
			upgraded = a.adoptInstalled(ctx)
		}
	}
	return true
}
