package audit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestNameDenylistGuard always runs two subtests, so the parent itself never skips (a
// skipped subtest leaves the parent PASS): "synthetic" proves the scan works, end to end,
// against a throwaway git repository it builds itself; "repo" is the only place that
// skips, and only when TEUET_NAME_DENYLIST_FILE is unset, since it is the actual guard
// over this repository's own tracked files.
func TestNameDenylistGuard(t *testing.T) {
	t.Run("synthetic", func(t *testing.T) {
		const name = "BobbyXample"
		dirty := newDenylistTestRepo(t, "notes.txt", "Contact "+name+" for details.\n")
		hits, err := ScanTrackedFilesForNames(dirty, []string{name})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0] != "notes.txt" {
			t.Fatalf("hits = %v, want [notes.txt]", hits)
		}

		clean := newDenylistTestRepo(t, "notes.txt", "Contact someone else for details.\n")
		hits, err = ScanTrackedFilesForNames(clean, []string{name})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Fatalf("hits = %v, want none", hits)
		}
	})

	t.Run("repo", func(t *testing.T) {
		path := os.Getenv("TEUET_NAME_DENYLIST_FILE")
		if path == "" {
			t.Skip("TEUET_NAME_DENYLIST_FILE is unset")
		}
		entries, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			t.Fatal(err)
		}
		hits, err := ScanTrackedFilesForNames(strings.TrimSpace(string(root)), strings.Split(string(entries), "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) > 0 {
			t.Errorf("denylisted name found in: %v", hits)
		}
	})
}

// newDenylistTestRepo creates a throwaway git repository with one tracked file and
// returns its path.
func newDenylistTestRepo(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	run("config", "user.email", "alice@example.invalid")
	run("config", "user.name", "alice")
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", name)
	run("commit", "-q", "-m", "test fixture")
	return dir
}
