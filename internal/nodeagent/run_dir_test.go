//go:build linux

package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// besideRuns gives the runs of a test a TMPDIR of their own, short enough for sockets, and makes a
// file of another program there.
func besideRuns(t *testing.T) string {
	t.Helper()
	base := os.TempDir()
	if len(base) > 25 {
		base = "/tmp"
	}
	base, err := os.MkdirTemp(base, "t")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	t.Setenv("TMPDIR", base)
	file := filepath.Join(base, "teuet-worker-other", "keep")
	if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o700), os.WriteFile(file, []byte("keep"), 0o400)); err != nil {
		t.Fatal(err)
	}
	return file
}

// writer starts a process that is no child of the run's group, works elsewhere and writes to temp
// until it is stopped. mark is its environment entry of the run.
func writer(t *testing.T, temp, mark string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", `while :; do mkdir -p "$TMPDIR/again"; echo x > "$TMPDIR/again/$$"; done`)
	cmd.Dir, cmd.Env = "/", append(os.Environ(), "TMPDIR="+temp, mark)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	for deadline := time.Now().Add(testcmd.WaitTimeout); !exists(filepath.Join(temp, "again")); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the process never wrote")
		}
	}
	return cmd
}

// markOf returns the environment entry that marks the processes of a run.
func markOf(req plugin.StartRequest) string {
	return "TEUET_PROCESS_MARK=" + req.Env["TEUET_PROCESS_MARK"]
}

// TestRunDirGoesWithTheRun: a run that fails, or is cancelled with a process still writing, leaves
// nothing, also what it made read-only, and nothing outside its directory is touched.
func TestRunDirGoesWithTheRun(t *testing.T) {
	keep := besideRuns(t)
	for name, end := range map[string]error{"fails": errors.New("exit 1"), "cancelled": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			var temp string
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
				temp = req.Env["TMPDIR"]
				if info, err := os.Stat(temp); err != nil || info.Mode().Perm() != 0o700 || req.Env["GOTMPDIR"] != temp {
					t.Errorf("temporary directory %q: %v %v", temp, info, err)
				}
				ln, err := net.Listen("unix", filepath.Join(temp, strings.Repeat("s", socketNameLen)))
				if err != nil {
					t.Error(err)
				} else {
					defer ln.Close()
				}
				readOnly := filepath.Join(temp, "mod", "pkg")
				if err := errors.Join(os.MkdirAll(readOnly, 0o700), os.WriteFile(filepath.Join(readOnly, "f"), nil, 0o400),
					os.Symlink(filepath.Dir(keep), filepath.Join(readOnly, "link")), os.Chmod(readOnly, 0o500)); err != nil {
					t.Error(err)
				}
				if name == "cancelled" {
					writer(t, temp, markOf(req))
					cancel()
				}
				return end
			}}
			a := &agent{runtimes: map[string]plugin.Runtime{"fake": rt}}
			receipt := a.executeRun(ctx, domain.Run{ID: "run-a", Role: domain.RunCoordinator, Runtime: "fake"}, kernel.PullLeaseResult{})
			if receipt.Outcome == domain.RunSucceeded || temp == "" {
				t.Fatalf("receipt = %+v, temporary directory %q", receipt, temp)
			}
			if exists(filepath.Dir(temp)) {
				t.Fatalf("%s is still there", filepath.Dir(temp))
			}
			if !exists(keep) {
				t.Fatal("a file beside the run was removed")
			}
		})
	}
}

// TestCheckSeesRunDir: a check and the git commands of a run see its directory, and the next check
// sees the same one, so that cached test results stay valid.
func TestCheckSeesRunDir(t *testing.T) {
	besideRuns(t)
	seen := filepath.Join(t.TempDir(), "seen")
	t.Setenv("SEEN", seen)
	a := &agent{verifier: plugin.NewCommandVerifier(t.TempDir())}
	run := domain.Run{ID: "run-v", Role: domain.RunVerifier, DossierID: ptr(domain.ID("d"))}
	pull := kernel.PullLeaseResult{Brief: `{"worktree":"` + testRepository(t) + `","check":{"id":"c","kind":"probe","required":true,"spec":"test -d $TMPDIR && echo $TMPDIR $GOTMPDIR >> $SEEN; false"}}`}
	for range 2 {
		if receipt := a.executeRun(t.Context(), run, pull); len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationFail {
			t.Fatalf("receipt = %+v", receipt)
		}
	}
	raw, err := os.ReadFile(seen)
	dirs := strings.Fields(string(raw))
	if err != nil || len(dirs) != 4 || dirs[0] != dirs[1] || dirs[0] != dirs[2] || filepath.Dir(filepath.Dir(dirs[0])) != os.TempDir() {
		t.Fatalf("directories = %q, %v", dirs, err)
	}
	if exists(filepath.Dir(dirs[0])) {
		t.Fatalf("%s is still there", dirs[0])
	}

	out, err := merge.RunGit(merge.WithTempDir(t.Context(), "/run-dir"), testRepository(t), "-c", "alias.seen=!echo $TMPDIR", "seen")
	if err != nil || strings.TrimSpace(out) != "/run-dir" {
		t.Fatalf("git sees %q, %v", out, err)
	}
}

func TestIsolatedCheckSeesShortTempDir(t *testing.T) {
	besideRuns(t)
	run := domain.Run{ID: "run-v", Role: domain.RunVerifier}
	dir, err := makeRunDir(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeEndedRunDir(dir, run.ID) })
	runTemp := filepath.Join(shortRunDir(dir), runTempName)
	ctx := merge.WithTempDir(t.Context(), runTemp)
	var checkTemp string
	a := &agent{verifier: verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
		checkTemp = merge.TempDir(ctx)
		if len(checkTemp) > len(runTemp) || filepath.Dir(checkTemp) != filepath.Dir(runTemp) || checkTemp == runTemp {
			t.Errorf("check TMPDIR %q must be a private sibling no longer than %q", checkTemp, runTemp)
		}
		if filepath.Dir(req.Worktree) != checkTemp {
			t.Errorf("check checkout %q is outside %q", req.Worktree, checkTemp)
		}
		return plugin.VerifyResult{}, nil
	})}
	prepare := func(_ context.Context, dir string) (string, error) {
		checkout := filepath.Join(dir, "checkout")
		return checkout, os.Mkdir(checkout, 0o700)
	}
	if _, err := a.verifyInCheckWorkspace(ctx, run, plugin.VerifyRequest{}, prepare); err != nil {
		t.Fatal(err)
	}
	if exists(checkTemp) || !exists(runTemp) {
		t.Fatalf("check directory %q should be gone and run directory %q should remain", checkTemp, runTemp)
	}
}

func TestVerifierUsesDiskWhenCheckoutRunsOutOfSpace(t *testing.T) {
	// Git reports a full filesystem in different words in each command.
	for name, test := range map[string]struct{ fault, message string }{
		"fetch":    {"fetch", "fatal: write error: No space left on device"},
		"delivery": {"checkout --detach", "fatal: sha1 file '.git/index.lock' write error. Out of diskspace"},
		"base":     {"worktree add --detach", "error: unable to write file fixed.txt\nfatal: Could not reset index file to revision 'HEAD'."},
	} {
		t.Run(name, func(t *testing.T) {
			besideRuns(t)
			repo, worktrees, signals, casRoot := testRepository(t), t.TempDir(), t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(repo, "fixed.txt"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			testGit(t, repo, "checkout", "-b", "delivery")
			testGit(t, repo, "add", "fixed.txt")
			testGit(t, repo, "commit", "-m", "deliver fix")
			commit, err := plugin.PutCommit(casRoot, testGit(t, repo, "rev-parse", "HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("TEUET_TEST_GIT", git)
			t.Setenv("TEUET_TEST_SIGNALS", signals)
			t.Setenv("TEUET_TEST_FAULT", test.fault)
			t.Setenv("TEUET_TEST_MESSAGE", test.message)
			bin := t.TempDir()
			script := `#!/bin/sh
case "$*" in
	*" $TEUET_TEST_FAULT "*)
		if mkdir "$TEUET_TEST_SIGNALS/first" 2>/dev/null; then
			"$TEUET_TEST_GIT" "$@" || exit
			printf '%s\n' "$TMPDIR" > "$TEUET_TEST_SIGNALS/temp"
			printf '%s\n' "$TEUET_TEST_MESSAGE" >&2
			exit 128
		fi
esac
exec "$TEUET_TEST_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			brief, err := json.Marshal(verifyBriefPayload{
				RepoID: "repo", BaseRef: "refs/heads/main", CommitSHA256: commit.SHA256, DeliverySHA256: commit.SHA256,
				Checks: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Required: true, FailOnBase: true,
					Spec: `test -f fixed.txt || { pwd -P > "$TEUET_TEST_SIGNALS/base"; exit 1; }`}},
			})
			if err != nil {
				t.Fatal(err)
			}
			run := domain.Run{ID: "disk", Role: domain.RunVerifier, DossierID: ptr(domain.ID("item"))}
			node := New(Config{CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo}}, nil, nil,
				NewGitWorktreeManager(worktrees), nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime}).(*agent)
			receipt := node.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(brief)})
			if receipt.Outcome != domain.RunSucceeded || len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass {
				t.Fatalf("verifier receipt = %+v", receipt)
			}
			raw, err := os.ReadFile(filepath.Join(signals, "base"))
			if err != nil {
				t.Fatal(err)
			}
			base := strings.TrimSpace(string(raw))
			if !pathWithinDir(base, worktrees) {
				t.Errorf("comparison checkout %q is outside %q", base, worktrees)
			}
			raw, err = os.ReadFile(filepath.Join(signals, "temp"))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{node.verifierDiskDir(run.ID), base, filepath.Dir(strings.TrimSpace(string(raw)))} {
				if exists(path) {
					t.Errorf("finished run left %q", path)
				}
			}
		})
	}
}

// TestNodeStartRemovesRunDirs: the next start of a killed node removes the directories of its runs
// and stops what still writes there. The run of a live node, a directory that names another owner
// and a link stay.
func TestNodeStartRemovesRunDirs(t *testing.T) {
	keep, state, worktrees := besideRuns(t), t.TempDir(), t.TempDir()
	reg := newActiveRunRegistry(state)
	start, _ := processStartTime(os.Getpid())
	marks := make(map[domain.ID]string)
	add := func(id domain.ID, nodeStart uint64) string {
		dir, err := makeRunDir(domain.Run{ID: id, Role: domain.RunVerifier})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		entry, mark := plugin.NewMark(os.Environ())
		marks[id] = entry
		if err := reg.record(ActiveRun{RunID: id, Role: string(domain.RunVerifier), NodePID: os.Getpid(), NodeStartTime: nodeStart, TempDir: dir, Mark: mark}); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	dead, live, taken := add("run-dead", start+1), add("run-live", start), add("run-taken", start+1)
	if err := os.WriteFile(filepath.Join(taken, runOwnerName), []byte("run-of-another-node"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(live, link); err != nil {
		t.Fatal(err)
	}
	if err := reg.record(ActiveRun{RunID: "run-live-link", NodePID: os.Getpid(), NodeStartTime: start + 1, TempDir: link}); err != nil {
		t.Fatal(err)
	}
	// The dead node was running an isolated check when it stopped.
	left := writer(t, filepath.Join(dead, "0"), marks["run-dead"])
	kept := writer(t, filepath.Join(live, runTempName), marks["run-live"])

	a := New(Config{NodeID: "node", StateDir: state}, &fakeKernelClient{}, nil, NewGitWorktreeManager(worktrees), nil, nil, fixedClock{baseTime}).(*agent)
	disk := a.verifierDiskDir("run-dead")
	if err := makeVerifierDiskDir(disk, "run-dead"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := processStartTime(left.Process.Pid); ok {
		t.Error("a process of the dead node's run still runs")
	}
	if _, ok := processStartTime(kept.Process.Pid); !ok {
		t.Error("a process of the live node's run was ended")
	}
	if exists(dead) || exists(disk) {
		t.Error("the directory of the dead node's run or its disk fallback is still there")
	}
	for _, path := range []string{keep, live, taken, link} {
		if !exists(path) {
			t.Errorf("%s was removed", path)
		}
	}
	if rows, err := reg.load(); err != nil || len(rows) != 1 || rows[0].RunID != "run-live" {
		t.Errorf("rows = %+v, %v", rows, err)
	}
}

const (
	runDirBrief    = `{"Triggered":[{"Dossier":{"ID":"d-1","Rev":8}}]}`
	runDirDecision = `[{"dossier_id":"d-1","base_rev":8,"decision":"stop"}]`
)

func TestLongRunDirStaysUnderConfiguredBase(t *testing.T) {
	base := filepath.Join(t.TempDir(), strings.Repeat("a", 80))
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", base)
	var temp, real string
	rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		temp = req.Env["TMPDIR"]
		var err error
		real, err = filepath.EvalSymlinks(temp)
		if err != nil {
			return err
		}
		ln, err := net.Listen("unix", filepath.Join(temp, strings.Repeat("s", socketNameLen)))
		if err != nil {
			return err
		}
		defer ln.Close()
		return emit(plugin.Event{Output: runDirDecision})
	}}
	a := &agent{client: &fakeKernelClient{}, runtimes: map[string]plugin.Runtime{"fake": rt}}
	run := domain.Run{ID: "run-long", Role: domain.RunCoordinator, Runtime: "fake"}
	if receipt := a.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: runDirBrief}); receipt.Outcome != domain.RunSucceeded {
		t.Fatalf("receipt = %+v", receipt)
	}
	configured, err := filepath.EvalSymlinks(base)
	if err != nil || filepath.Dir(filepath.Dir(real)) != configured {
		t.Fatalf("TMPDIR %q resolves to %q, want a directory under %q (%v)", temp, real, configured, err)
	}
	if exists(filepath.Dir(temp)) || exists(filepath.Dir(real)) {
		t.Fatalf("run left its temporary paths %q and %q", temp, real)
	}
}

func TestRunAdapterStartsWithRunTempDir(t *testing.T) {
	besideRuns(t)
	seen := filepath.Join(t.TempDir(), "adapter-env")
	const adapter = `
		printf '{"kind":"runtime","contract_version":"%s","capabilities":[]}\n' "$1"
		if [ -n "$2" ]; then
			sh -c ': > "$TMPDIR/adapter-start" && printf "%s %s\n" "$TMPDIR" "$GOTMPDIR" > "$1"' sh "$2"
		fi
		while IFS= read -r line; do
			printf '{"type":"event","event":{"output":%s}}\n' '"[{\"dossier_id\":\"d-1\",\"base_rev\":8,\"decision\":\"stop\"}]"'
			printf '{"type":"done"}\n'
		done
	`
	host := plugin.NewHost()
	qualified, err := host.StartRuntime(t.Context(), "sh", "-c", adapter, "adapter", plugin.ContractVersion)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = qualified.Close() })
	spec := RuntimeSpec{Command: "sh", Args: []string{"-c", adapter, "adapter", plugin.ContractVersion, seen}}
	a := &agent{client: &fakeKernelClient{}, host: host, runtimes: map[string]plugin.Runtime{"fake": qualified}, specs: map[string]RuntimeSpec{"fake": spec}}
	run := domain.Run{ID: "run-adapter", Role: domain.RunCoordinator, Runtime: "fake"}
	if receipt := a.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: runDirBrief}); receipt.Outcome != domain.RunSucceeded {
		t.Fatalf("receipt = %+v", receipt)
	}
	raw, err := os.ReadFile(seen)
	paths := strings.Fields(string(raw))
	if err != nil || len(paths) != 2 || paths[0] != paths[1] || filepath.Dir(filepath.Dir(paths[0])) != os.TempDir() {
		t.Fatalf("adapter helper saw %q, want TMPDIR and GOTMPDIR of the run (%v)", raw, err)
	}
	if exists(filepath.Dir(paths[0])) {
		t.Fatalf("adapter temporary path still exists: %s", paths[0])
	}
}

// TestSessionGoesOnInNewRunDir: the round after goes on in the session with a directory that exists,
// although the one of the round before is gone.
func TestSessionGoesOnInNewRunDir(t *testing.T) {
	rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		if err := os.Mkdir(filepath.Join(req.Env["TMPDIR"], "mine"), 0o700); err != nil {
			t.Errorf("session %q: %v", req.SessionID, err)
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	a := &agent{
		cfg:      Config{NodeID: "node", NodeConfig: NodeConfig{RepoRoots: map[domain.ID]string{"repo": testRepository(t)}}},
		runtimes: map[string]plugin.Runtime{"fake": rt}, worktrees: NewGitWorktreeManager(t.TempDir()),
	}
	pull := kernel.PullLeaseResult{PathClaims: []domain.PathClaim{{RepoID: "repo"}}}
	run := domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d")), Role: domain.RunWorker, Runtime: "fake"}
	first := a.executeRun(t.Context(), run, pull)
	run.ID, run.ResumeRunID, run.ResumeNodeID, run.SessionID, run.WorktreePath = "run-2", "run-1", "node", "session", first.WorktreePath
	a.executeRun(t.Context(), run, pull)
	if len(rt.startReqs) != 1 || len(rt.resumeReqs) != 1 {
		t.Fatalf("starts = %d, resumes = %d", len(rt.startReqs), len(rt.resumeReqs))
	}
}
