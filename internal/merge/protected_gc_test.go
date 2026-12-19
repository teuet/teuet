package merge

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitWithHooks runs git directly, without the test helpers' core.hooksPath override,
// so the repository's installed reference-transaction hook actually runs.
func gitWithHooks(t *testing.T, root string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_DATE=2025-01-02T03:04:05Z",
		"GIT_COMMITTER_DATE=2025-01-02T03:04:05Z",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// N: gc's own ref maintenance (pack-refs's delete-after-pack of a loose ref whose
// packed value is unchanged) must not be mistaken for a real ref move.
func TestProtectedRepositoryAllowsGitGC(t *testing.T) {
	root := initRepo(t)
	commitFile(t, root, "f", "v1", "init")
	if err := ProtectRepository(t.Context(), root); err != nil {
		t.Fatalf("ProtectRepository: %v", err)
	}
	loose := filepath.Join(root, ".git", "refs", "heads", "main")
	if _, err := os.Stat(loose); err != nil {
		t.Fatalf("loose ref missing before gc: %v", err)
	}
	before := rev(t, root, "refs/heads/main")

	if out, err := gitWithHooks(t, root, "gc"); err != nil {
		t.Fatalf("git gc rejected by protection hook: %v: %s", err, out)
	}

	packed, err := os.ReadFile(filepath.Join(root, ".git", "packed-refs"))
	if err != nil {
		t.Fatalf("packed-refs missing after gc: %v", err)
	}
	if !strings.Contains(string(packed), before+" refs/heads/main") {
		t.Fatalf("packed-refs missing main at %s: %q", before, packed)
	}
	if _, err := os.Stat(loose); !os.IsNotExist(err) {
		t.Fatalf("loose ref still present after gc: %v", err)
	}
	if after := rev(t, root, "refs/heads/main"); after != before {
		t.Fatalf("main moved during gc: %s, want %s", after, before)
	}
}

// N: the hook's gc allowance must still reject a real move of a protected ref made
// outside teuet's own merge runner.
func TestProtectedRepositoryStillBlocksRealRefMoves(t *testing.T) {
	root := initRepo(t)
	commitFile(t, root, "f", "v1", "init")
	other := branchFrom(t, root, "main", "fleet/d1/r1", "f", "v2", "second")
	if err := ProtectRepository(t.Context(), root); err != nil {
		t.Fatalf("ProtectRepository: %v", err)
	}

	out, err := gitWithHooks(t, root, "update-ref", "refs/heads/land-batch", other)
	if err == nil {
		t.Fatalf("direct protected ref move unexpectedly succeeded: %s", out)
	}
	if !strings.Contains(out, "refs/heads/land-batch is protected") {
		t.Fatalf("rejection missing explanation: %q", out)
	}
	if _, err := RunGit(t.Context(), root, "rev-parse", "--verify", "--quiet", "refs/heads/land-batch"); err == nil {
		t.Fatal("refs/heads/land-batch was created despite rejection")
	}
}
