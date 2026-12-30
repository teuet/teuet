package nodeagent

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// linkedWorktrees returns a worktree directory that is a link to disk, and disk itself.
func linkedWorktrees(t *testing.T, parent string) (link, disk string) {
	t.Helper()
	disk = filepath.Join(parent, "copies")
	link = filepath.Join(t.TempDir(), "worktrees")
	if err := errors.Join(os.Mkdir(disk, 0o700), os.Symlink(disk, link)); err != nil {
		t.Fatal(err)
	}
	return link, disk
}

// otherFilesystem returns a directory that cannot hold hard links to files of repo.
func otherFilesystem(t *testing.T, repo string) string {
	t.Helper()
	for _, parent := range []string{"/dev/shm", os.Getenv("XDG_RUNTIME_DIR"), "/var/tmp"} {
		dir, err := os.MkdirTemp(parent, "teuet-disk-*")
		if parent == "" || err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		if !canLink(t.Context(), repo, filepath.Join(dir, "probe")) {
			return dir
		}
	}
	t.Skip("no second filesystem to write to")
	return ""
}

func TestLinkedWorktreesOnAnotherDisk(t *testing.T) {
	repo := testRepository(t)
	parent := otherFilesystem(t, repo)
	beside := filepath.Join(parent, "beside")
	if err := os.WriteFile(beside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link, disk := linkedWorktrees(t, parent)
	m := NewGitWorktreeManager(link).(*gitWorktreeManager)
	prepare := func(dossier, run domain.ID) Worktree {
		t.Helper()
		wt, err := m.Prepare(t.Context(), repo, dossier, run, false, "main")
		if err != nil {
			t.Fatal(err)
		}
		return wt
	}
	first := prepare("done", "r1")
	oid := testGit(t, repo, "rev-parse", "HEAD")
	second := prepare("live", "r2")
	packs, err := filepath.Glob(filepath.Join(first.CommonGitDir, "objects", "pack", "*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs of the first copy = %v, %v", packs, err)
	}
	assertWorkspaceFileIdentity(t, packs[0], filepath.Join(second.CommonGitDir, "objects", "pack", filepath.Base(packs[0])), true)
	if got := testGit(t, second.Path, "config", "maintenance.auto"); got != "false" {
		t.Errorf("maintenance.auto = %q: Git would write the linked objects again", got)
	}
	if !strings.HasPrefix(second.Path, disk) {
		t.Fatalf("working copy %s is not on %s", second.Path, disk)
	}

	// A later start sees what the source got since, also when nothing names the commit.
	testGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-m", "unnamed")
	unnamed := testGit(t, repo, "rev-parse", "HEAD")
	testGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", oid)
	third, err := m.Prepare(t.Context(), repo, "live", "r3", true, unnamed)
	if err != nil || testGit(t, third.Path, "rev-parse", "HEAD") != unnamed {
		t.Fatalf("start on an unnamed commit = %+v, %v", third, err)
	}

	// The review of a later delivery can compare with it, though the clone was made without it.
	casRoot := t.TempDir()
	reviewed, err := plugin.PutCommit(casRoot, unnamed)
	if err != nil {
		t.Fatal(err)
	}
	node := &agent{cfg: Config{CASRoot: casRoot}}
	if got := node.changedSince(t.Context(), second.Path, reviewCheckout{root: repo, oid: oid, reviewed: reviewed.SHA256}); got != "git diff "+unnamed+" "+oid {
		t.Errorf("comparison with the commit reviewed before = %q", got)
	}

	resumed, ok := m.resume(t.Context(), repo, "live", "r2", "main")
	if !ok || resumed.Path != second.Path {
		t.Fatalf("resume = %+v, %t, want %s", resumed, ok, second.Path)
	}

	report := InspectRoots(link)
	if report.Bytes[link] == 0 || report.Unavailable != "" {
		t.Errorf("size of the linked directory = %+v", report)
	}

	child := exec.Command("sleep", "60")
	child.Dir = first.Path
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { _ = child.Process.Kill(); _ = child.Wait() }
	defer stop()
	client := terminalClient{&fakeKernelClient{}, map[domain.ID]bool{"done": true}}
	ag := New(Config{NodeID: "node"}, client, nil, m, nil, nil, fixedClock{baseTime}).(*agent)
	if err := ag.reclaimWorktrees(t.Context()); err != nil || !exists(first.Path) {
		t.Fatalf("clean-up took the copy a process works in: %v", err)
	}
	stop()
	if err := ag.reclaimWorktrees(t.Context()); err != nil || exists(first.Path) {
		t.Fatalf("clean-up left %s: %v", first.Path, err)
	}
	for _, path := range []string{beside, link, second.Path} {
		if !exists(path) {
			t.Errorf("%s is gone", path)
		}
	}

	// The copies need neither the source nor the repository they were linked from.
	if err := errors.Join(os.RemoveAll(repo), os.RemoveAll(filepath.Join(disk, repositoriesDir))); err != nil {
		t.Fatal(err)
	}
	testGit(t, second.Path, "fsck", "--full")
}

func TestRunsOfACustomCommandShareNoObjectFile(t *testing.T) {
	repo := testRepository(t)
	custom := workspaceContext(t.Context(), RuntimeSpec{Command: "container-wrapper"})
	for _, base := range []string{t.TempDir(), otherFilesystem(t, repo)} {
		m := NewGitWorktreeManager(base)
		if _, err := m.Prepare(t.Context(), repo, "item", "stock", false, "main"); err != nil {
			t.Fatal(err)
		}
		for _, run := range []domain.ID{"r1", "r2"} {
			wt, err := m.Prepare(custom, repo, "item", run, false, "main")
			if err != nil {
				t.Fatal(err)
			}
			files := 0
			err = filepath.WalkDir(filepath.Join(wt.CommonGitDir, "objects"), func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				files++
				// A single name means that no other clone or repository holds the file.
				if links := info.Sys().(*syscall.Stat_t).Nlink; links != 1 {
					t.Errorf("%s has %d names", path, links)
				}
				return nil
			})
			if err != nil || files == 0 {
				t.Fatalf("object files of %s = %d, %v", run, files, err)
			}
		}
	}
}

func TestBrokenKeptRepositoryIsMadeAgain(t *testing.T) {
	repo := testRepository(t)
	disk := otherFilesystem(t, repo)
	m := NewGitWorktreeManager(disk)
	if _, err := m.Prepare(t.Context(), repo, "item", "r1", false, "main"); err != nil {
		t.Fatal(err)
	}
	heads, err := filepath.Glob(filepath.Join(disk, repositoriesDir, "*", "HEAD"))
	if err != nil || len(heads) != 1 {
		t.Fatalf("kept repositories = %v, %v", heads, err)
	}
	if err := os.Remove(heads[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(t.Context(), repo, "item", "r2", false, "main"); err != nil {
		t.Fatal(err)
	}
}

// TestNodeWaitsForTheDiskOfItsWorktrees: without the disk the node takes no lease and makes nothing
// in its place. With an empty disk there, the next round starts anew from the last delivery.
func TestNodeWaitsForTheDiskOfItsWorktrees(t *testing.T) {
	repo, casRoot, dossier := testRepository(t), t.TempDir(), domain.ID("item")
	parent := t.TempDir()
	link, disk := linkedWorktrees(t, parent)
	m := NewGitWorktreeManager(link).(*gitWorktreeManager)
	first, err := m.Prepare(t.Context(), repo, dossier, "r1", false, "main")
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshotFile(t, first.Path, "alice.txt", "delivered\n")
	testGit(t, first.Path, "add", "alice.txt")
	testGit(t, first.Path, "commit", "-m", "add alice")
	delivered, err := plugin.PutCommit(casRoot, testGit(t, first.Path, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(m.publishWorker(t.Context(), repo, first), os.RemoveAll(disk)); err != nil {
		t.Fatal(err)
	}

	var found string
	command := "teuet-runtime-codex"
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			raw, err := os.ReadFile(filepath.Join(req.CWD, "alice.txt"))
			found = string(raw)
			return errors.Join(err, emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}}))
		},
	}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Brief: "go on", PathClaims: []domain.PathClaim{{RepoID: "repo"}},
		BaseRefs: map[domain.ID]string{"repo": "refs/heads/main"}, ReviewArtifact: delivered.SHA256,
		Run: &domain.Run{ID: "r2", DossierID: &dossier, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: 1,
			SessionID: "session", ResumeNodeID: "node", ResumeRunID: "r1"},
	}}}
	var log bytes.Buffer
	ag := New(Config{
		NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo}, Stderr: &log,
		Runtimes: []RuntimeSpec{{Name: "fake", Command: command, PoolID: "pool"}},
	}, client, &fakeHost{
		runtimes:   map[string]*fakeRuntime{command: rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{command: {Passed: true}},
	}, m, nil, nil, fixedClock{baseTime}).(*agent)
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	refused := func(why string) {
		t.Helper()
		log.Reset()
		for range 2 {
			if worked, err := ag.RunOnce(t.Context()); worked || err == nil || !strings.Contains(err.Error(), disk) {
				t.Fatalf("%s: RunOnce = %t, %v", why, worked, err)
			}
		}
		if got := log.String(); strings.Count(got, "takes no work") != 1 || !strings.Contains(got, disk) {
			t.Errorf("%s: log = %q, want one sentence with %s", why, got, disk)
		}
		if err := ag.sendHeartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := client.heartbeats[len(client.heartbeats)-1].ConfigError; !strings.Contains(got, disk) {
			t.Errorf("%s: heartbeat reports %q", why, got)
		}
		if len(client.pulls) != 1 {
			t.Fatalf("%s: the node asked for a lease", why)
		}
	}
	refused("missing")
	if _, err := m.Prepare(t.Context(), repo, dossier, "r3", false, "main"); err == nil || exists(disk) {
		t.Fatalf("start without the disk = %v, made %s: %t", err, disk, exists(disk))
	}
	if os.Getuid() != 0 {
		if err := os.Mkdir(disk, 0o500); err != nil {
			t.Fatal(err)
		}
		ag.worktreeError = ""
		refused("read-only")
		if err := os.Remove(disk); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Mkdir(disk, 0o700); err != nil {
		t.Fatal(err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
		t.Fatalf("RunOnce with the disk back = %t, %v", worked, err)
	}
	if found != "delivered\n" || len(rt.resumeReqs) != 0 {
		t.Errorf("the round found %q and continued %d sessions, want the delivery in a new session", found, len(rt.resumeReqs))
	}
	if ag.worktreeError != "" {
		t.Errorf("still reported: %s", ag.worktreeError)
	}
}
