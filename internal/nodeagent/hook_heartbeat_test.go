package nodeagent

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func TestHeartbeatRestoresRepositoryHooks(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	alice := testRepository(t)
	bob := filepath.Join(t.TempDir(), "bob")
	testGit(t, alice, "worktree", "add", "-b", "fleet/bob", bob)
	for _, root := range []string{alice, bob} {
		dir := filepath.Join(root, ".husky", "_")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte("#!/bin/sh\necho ran > pre-commit-ran\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testGit(t, alice, "config", "core.hooksPath", ".husky/_")
	if err := merge.ProtectRepository(t.Context(), alice); err != nil {
		t.Fatal(err)
	}
	managed := testGit(t, alice, "config", "core.hooksPath")

	var log bytes.Buffer
	const id = "repo-alice"
	a := New(Config{NodeID: "node-alice", RepoRoots: map[domain.ID]string{id: alice}, Stderr: &log},
		&fakeKernelClient{}, &fakeHost{}, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime}).(*agent)
	heartbeat := func() {
		t.Helper()
		if err := a.sendHeartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.mu.Lock()
		done := a.hookChecks[id]
		a.mu.Unlock()
		if done != nil {
			<-done
		}
	}
	testGit(t, bob, "config", "core.hooksPath", ".husky/_")
	testGit(t, alice, "update-ref", "refs/heads/before-repair", "HEAD")
	heartbeat()
	for _, root := range []string{alice, bob} {
		if got := testGit(t, root, "config", "core.hooksPath"); got != managed {
			t.Fatalf("core.hooksPath in %s = %q, want %q", root, got, managed)
		}
		cmd := exec.CommandContext(t.Context(), "git", "-C", root, "update-ref", "refs/heads/after-repair", "HEAD")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "refs/heads/after-repair is protected") {
			t.Fatalf("update-ref in %s: %v\n%s", root, err, out)
		}
	}
	testGit(t, bob, "commit", "--allow-empty", "-m", "check pre-commit")
	if _, err := os.Stat(filepath.Join(bob, "pre-commit-ran")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		heartbeat()
	}
	if lines := strings.Split(strings.TrimSpace(log.String()), "\n"); len(lines) != 1 ||
		!strings.Contains(lines[0], id) || !strings.Contains(lines[0], `".husky/_"`) {
		t.Fatalf("expected one repair log with repository ID and hook path, got %q", log.String())
	}
}
