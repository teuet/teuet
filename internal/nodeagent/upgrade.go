package nodeagent

import (
	"archive/tar"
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
	"runtime"
	"strings"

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
// Start launches the upgraded binary so it can begin taking work before the old process drains;
// its returned stop function terminates that child if it fails to heartbeat in time.
type Upgrader struct {
	Target  UpgradeTarget
	Fetcher ReleaseFetcher
	Doctor  DoctorFunc
	Start   func(binaryPath string) (stop func(), err error)
	Args    []string
}

var (
	errUpgradeChecksum = errors.New("release checksum verification failed")
	errUpgradeDoctor   = errors.New("doctor failed on candidate")
)

func defaultDoctor(ctx context.Context, binaryPath string, args []string) error {
	out, err := exec.CommandContext(ctx, binaryPath, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (u *Upgrader) Upgrade(ctx context.Context, currentVersion, targetVersion string) (bool, error) {
	if targetVersion == "" || targetVersion == currentVersion {
		return false, nil
	}

	tmp, err := os.MkdirTemp("", "teuet-upgrade-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)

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
	newBinary := filepath.Join(extractDir, "teuet")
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

	names, err := adapterNames(extractDir)
	if err != nil {
		return false, err
	}
	prev := filepath.Join(tmp, "prev")
	names, err = backupChangedAdapters(u.Target, names, extractDir, prev)
	if err != nil {
		return false, fmt.Errorf("back up installed adapters: %w", err)
	}
	binaryChanged, err := backupIfChanged(newBinary, u.Target.BinaryPath, u.Target.BinaryPath+".prev")
	if err != nil {
		return false, fmt.Errorf("keep previous binary: %w", err)
	}
	err = installAdapters(u.Target, names, extractDir)
	if err == nil && binaryChanged {
		err = copyFile(newBinary, u.Target.BinaryPath)
	}
	if err != nil {
		if rerr := restoreInstalled(u.Target, names, prev); rerr != nil {
			return false, fmt.Errorf("install candidate: %v; restore: %w", err, rerr)
		}
		return false, fmt.Errorf("install candidate: %w", err)
	}

	return true, nil
}

// Rollback restores target.BinaryPath from the ".prev" backup Upgrade kept at its last
// successful upgrade (the manual `node upgrade --rollback` path, requirement 3).
func Rollback(target UpgradeTarget) error {
	backup := target.BinaryPath + ".prev"
	if _, err := os.Stat(backup); err != nil {
		return fmt.Errorf("no previous binary to roll back to at %s: %w", backup, err)
	}
	return copyFile(backup, target.BinaryPath)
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
	return os.Rename(out.Name(), dst)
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

// restoreInstalled restores adapters after an incomplete install. The binary is swapped last.
func restoreInstalled(t UpgradeTarget, names []string, backupDir string) error {
	if t.AdapterDir == "" {
		return nil
	}
	for _, name := range names {
		dst := filepath.Join(t.AdapterDir, name)
		src := filepath.Join(backupDir, name)
		if _, err := os.Stat(src); err == nil {
			if err := copyFile(src, dst); err != nil {
				return err
			}
		} else if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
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
