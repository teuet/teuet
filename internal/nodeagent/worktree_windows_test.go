package nodeagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/merge"
	"golang.org/x/sys/windows"
)

func TestWindowsWorktreePreservesLFModeAndLongPaths(t *testing.T) {
	ctx := t.Context()
	repo, _ := initTestRepo(t)
	testGit(t, repo, "config", "core.autocrlf", "true")
	rel := strings.Repeat("a", 100) + "/" + strings.Repeat("b", 100) + "/script.sh"
	source := filepath.Join(repo, rel)
	if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("# Base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, repo, "add", "--", rel); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, repo, "update-index", "--chmod=+x", rel); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, repo, "commit", "-m", "Make file executable"); err != nil {
		t.Fatal(err)
	}
	before := testGit(t, repo, "config", "--local", "--list")
	base := t.TempDir()
	m := NewGitWorktreeManager(base).(*gitWorktreeManager)
	wt, err := m.Prepare(ctx, repo, "item", "run", false, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(wt.Path, rel)) <= 260 || strings.Contains(wt.Path+wt.CommonGitDir, "\\") {
		t.Fatalf("worktree paths = %+v", wt)
	}
	file := filepath.Join(wt.Path, rel)
	if data, err := os.ReadFile(file); err != nil || string(data) != "# Base\n" {
		t.Fatalf("checkout = %q, %v", data, err)
	}
	if err := os.WriteFile(file, []byte("# Delivery\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := merge.RunGit(ctx, wt.Path, "add", "--", rel); err != nil {
		t.Fatal(err)
	}
	if got, err := merge.RunGit(ctx, wt.Path, "ls-files", "--stage", "--", rel); err != nil || !strings.HasPrefix(got, "100755 ") {
		t.Fatalf("executable bit lost: %s, %v", got, err)
	}
	blob, err := merge.RunGit(ctx, wt.Path, "show", ":"+rel)
	if err != nil || blob != "# Delivery\n" {
		t.Fatalf("staged bytes = %q, %v", blob, err)
	}
	if after := testGit(t, repo, "config", "--local", "--list"); after != before {
		t.Fatalf("source checkout config changed: %q -> %q", before, after)
	}
	if !pathWithinDir(strings.ToUpper(wt.Path), base) ||
		worktreeDir(base, repo, "item", "run") != worktreeDir(base, strings.ToUpper(repo), "item", "run") {
		t.Fatal("Windows worktree identity depends on case")
	}
}

func TestWindowsWorktreeRootNeedsWriteAccess(t *testing.T) {
	dir := t.TempDir()
	if _, err := WorktreeRoot(dir); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	icacls := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("icacls", append([]string{dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("icacls %v: %v\n%s", args, err, out)
		}
	}
	icacls("/inheritance:r", "/grant:r", "*"+user.User.Sid.String()+":(OI)(CI)RX")
	defer icacls("/reset")
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("the directory must stay readable and empty: %v, %v", entries, err)
	}
	// An elevated account can write in spite of the access list, so a real write is the measure.
	file := filepath.Join(dir, "file")
	writeErr := os.WriteFile(file, nil, 0o600)
	if writeErr == nil {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := WorktreeRoot(dir); (err == nil) != (writeErr == nil) {
		t.Fatalf("WorktreeRoot = %v, but a write = %v", err, writeErr)
	}
}
