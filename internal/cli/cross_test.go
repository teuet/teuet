package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCrossBuildsTeuetAndEveryRuntimeAdapter runs the `cross` Makefile target
// for a single platform (the one running the test, to avoid cross-compiling)
// into a throwaway DIST directory and checks that it produced `teuet-<os>-
// <arch>` and a `teuet-runtime-<name>-<os>-<arch>` for every adapter under
// plugins/runtime (release goal: a downloaded release is runnable without a
// Go toolchain), and that SHA256SUMS covers every one of those files and no
// others.
func TestCrossBuildsTeuetAndEveryRuntimeAdapter(t *testing.T) {
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make not found on PATH")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found on PATH")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "Makefile")); err != nil {
		t.Fatalf("repo root %s has no Makefile: %v", repoRoot, err)
	}

	dist := t.TempDir()
	if runtime.GOOS == "windows" {
		// Make passes these paths to a POSIX shell.
		goBin = "'" + filepath.ToSlash(goBin) + "'"
	}
	plat := runtime.GOOS + "/" + runtime.GOARCH
	cmd := exec.CommandContext(t.Context(), makeBin, "cross",
		"PLATFORMS="+plat,
		"DIST="+filepath.ToSlash(dist),
		"GO="+goBin,
	)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make cross failed: %v\n%s", err, out)
	}

	suffix := runtime.GOOS + "-" + runtime.GOARCH
	runtimes := []string{"claude", "codex", "agy", "grok"}
	want := []string{"teuet-" + suffix}
	for _, rt := range runtimes {
		want = append(want, fmt.Sprintf("teuet-runtime-%s-%s", rt, suffix))
	}

	for _, name := range want {
		info, err := os.Stat(filepath.Join(dist, name))
		if err != nil {
			t.Fatalf("expected artifact %s: %v", name, err)
		}
		if info.Size() == 0 {
			t.Fatalf("artifact %s is empty", name)
		}
	}

	sums, err := os.ReadFile(filepath.Join(dist, "SHA256SUMS"))
	if err != nil {
		t.Fatalf("reading SHA256SUMS: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(sums)), "\n")
	if len(lines) != len(want) {
		t.Fatalf("SHA256SUMS has %d entries, want %d:\n%s", len(lines), len(want), sums)
	}
	for _, name := range want {
		if !strings.Contains(string(sums), name) {
			t.Fatalf("SHA256SUMS missing %s:\n%s", name, sums)
		}
	}
}
