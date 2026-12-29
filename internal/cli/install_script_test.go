package cli

// Shell test coverage for scripts/install.sh, run from Go so it participates
// in the normal test gate. Lives here (not in scripts/) because the repo's
// test suite runs go test ./internal/... ./plugins/... ./integration/...;
// install.sh itself still lives in scripts/.

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func installScriptPath(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	if err != nil {
		t.Fatalf("resolve install.sh: %v", err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("install.sh not found: %v", err)
	}
	return abs
}

func runInstallScript(t *testing.T, env []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{filepath.ToSlash(installScriptPath(t))}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// TestInstallScriptMapsPlatforms checks the uname(1) output of every
// platform `make release` builds for (linux/amd64, linux/arm64,
// darwin/amd64, darwin/arm64) maps to the matching release asset platform
// string, and that an unsupported uname fails instead of guessing.
func TestInstallScriptMapsPlatforms(t *testing.T) {
	skipOnWindows(t, "install.sh is the Unix installer")
	cases := []struct {
		unameS, unameM string
		want           string
	}{
		{"Linux", "x86_64", "linux/amd64"},
		{"Linux", "aarch64", "linux/arm64"},
		{"Darwin", "x86_64", "darwin/amd64"},
		{"Darwin", "arm64", "darwin/arm64"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.unameS+"_"+c.unameM, func(t *testing.T) {
			stdout, stderr, err := runInstallScript(t, []string{
				"TEUET_INSTALL_UNAME_S=" + c.unameS,
				"TEUET_INSTALL_UNAME_M=" + c.unameM,
			}, "--print-platform")
			if err != nil {
				t.Fatalf("install.sh --print-platform failed: %v\nstderr: %s", err, stderr)
			}
			got := strings.TrimSpace(stdout)
			if got != c.want {
				t.Fatalf("uname -s=%q -m=%q: got platform %q, want %q", c.unameS, c.unameM, got, c.want)
			}
		})
	}

	t.Run("unsupported", func(t *testing.T) {
		_, stderr, err := runInstallScript(t, []string{
			"TEUET_INSTALL_UNAME_S=Plan9",
			"TEUET_INSTALL_UNAME_M=x86_64",
		}, "--print-platform")
		if err == nil {
			t.Fatalf("expected failure for unsupported OS, got none (stderr: %s)", stderr)
		}
	})
}

// TestInstallScriptRejectsBadChecksum drives install.sh against a fake
// "download dir" (TEUET_INSTALL_SOURCE_DIR) standing in for the GitHub
// release download, so the test needs no network. It first proves the
// control path (a correct SHA256SUMS entry installs the binaries), then
// corrupts the checksum and asserts install.sh refuses to install anything.
func TestInstallScriptRejectsBadChecksum(t *testing.T) {
	skipOnWindows(t, "install.sh is the Unix installer")
	const version = "v0.0.0-test"
	asset := "teuet-" + version + "-linux-amd64.tar.gz"

	src := t.TempDir()
	prefix := t.TempDir()

	// Build a minimal tarball containing a "teuet" binary stand-in.
	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "teuet"), []byte(`#!/bin/sh
[ "$#" -eq 2 ] && [ "$1" = join ] && [ "$2" = "$EXPECTED_INVITATION" ] || exit 27
[ "$(command -v teuet)" = "$0" ] || exit 28
echo trial-failed
exit 19
`), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	tarPath := filepath.Join(src, asset)
	tarCmd := exec.Command("tar", "-czf", tarPath, "-C", stage, "teuet")
	if out, err := tarCmd.CombinedOutput(); err != nil {
		t.Fatalf("tar fake asset: %v\n%s", err, out)
	}

	archive, err := os.ReadFile(tarPath)
	if err != nil {
		t.Fatalf("read fake asset: %v", err)
	}
	sumLine := fmt.Sprintf("%x  %s\n", sha256.Sum256(archive), asset)
	sumsPath := filepath.Join(src, "SHA256SUMS")
	if err := os.WriteFile(sumsPath, []byte(sumLine), 0o644); err != nil {
		t.Fatalf("write SHA256SUMS: %v", err)
	}

	env := []string{
		"TEUET_INSTALL_UNAME_S=Linux",
		"TEUET_INSTALL_UNAME_M=x86_64",
		"TEUET_INSTALL_SOURCE_DIR=" + filepath.ToSlash(src),
	}

	// Control path: a correct checksum installs the binary.
	if _, stderr, err := runInstallScript(t, env, "--version", version, "--prefix", filepath.ToSlash(prefix)); err != nil {
		t.Fatalf("install.sh with a correct checksum failed: %v\nstderr: %s", err, stderr)
	}
	if _, err := os.Stat(filepath.Join(prefix, "teuet")); err != nil {
		t.Fatalf("expected teuet installed into prefix: %v", err)
	}

	const link = "https://team.example.invalid/join#member=alice&token=fixture-invitation"
	stdout, stderr, err := runInstallScript(t, append(env, "EXPECTED_INVITATION="+link), "--version", version, "--prefix", filepath.ToSlash(prefix), "--join", link)
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 19 || !strings.HasSuffix(stdout, "trial-failed\n") ||
		!strings.Contains(stdout, "add "+filepath.ToSlash(prefix)+" to your PATH") || strings.Contains(stdout+stderr, link) {
		t.Fatalf("installer did not forward the join result (err=%v)", err)
	}

	// Corrupt the recorded checksum and reinstall into a clean prefix.
	if err := os.WriteFile(sumsPath, []byte(strings.Repeat("0", 64)+"  "+asset+"\n"), 0o644); err != nil {
		t.Fatalf("corrupt SHA256SUMS: %v", err)
	}
	badPrefix := t.TempDir()
	_, stderr, err = runInstallScript(t, env, "--version", version, "--prefix", filepath.ToSlash(badPrefix))
	if err == nil {
		t.Fatalf("expected install.sh to fail on a bad checksum, it succeeded")
	}
	if !strings.Contains(stderr, "checksum mismatch") {
		t.Fatalf("expected a checksum mismatch message, got stderr: %s", stderr)
	}
	if _, statErr := os.Stat(filepath.Join(badPrefix, "teuet")); statErr == nil {
		t.Fatalf("install.sh installed teuet despite a bad checksum")
	}
}
