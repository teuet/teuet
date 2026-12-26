package nodeagent

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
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
		&fakeKernelClient{}, &fakeHost{}, nil, nil, nil, fixedClock{baseTime}).(*agent)
	heartbeat := func() {
		t.Helper()
		_ = a.checkHeartbeatConfig(t.Context())
		if err := a.sendHeartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.waitHookChecks()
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

type cancelOnHeartbeatClient struct {
	*fakeKernelClient
	cancel context.CancelFunc
}

func (c cancelOnHeartbeatClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	c.cancel()
	return c.fakeKernelClient.Heartbeat(ctx, req)
}

func TestRunWaitsForRepositoryHookChecks(t *testing.T) {
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[core]\n\thooksPath = .husky\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := testRepository(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := New(Config{
		NodeID:    "node-alice",
		RepoRoots: map[domain.ID]string{"repo-alice": repo},
		Stderr:    &syncBuffer{},
	}, cancelOnHeartbeatClient{fakeKernelClient: &fakeKernelClient{}, cancel: cancel}, &fakeHost{}, nil, nil, nil, fixedClock{baseTime}).(*agent)

	if err := a.Run(ctx, ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	a.mu.Lock()
	remaining := len(a.hookChecks)
	a.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("Run returned with %d repository hook check(s) still running", remaining)
	}
}
