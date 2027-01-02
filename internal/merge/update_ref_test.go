package merge

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestLostPermitRequiresExclusiveMarker(t *testing.T) {
	ctx := t.Context()
	const target = "refs/heads/main"
	op := domain.SideEffectOpID("lost", 1, domain.ActionMerge, target)
	root := initRepo(t)
	base := commitFile(t, root, "f", "before", "base")
	tip := branchFrom(t, root, "main", "fleet/delivery", "f", "after", "delivery")
	lock := filepath.Join(root, ".git", OperationRef(op)+".lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ObserveLocal(ctx, root, target, op, tip, "first"); err == nil {
		t.Fatal("reported absence while Git held the marker lock")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	for _, run := range []domain.ID{"first", "second"} {
		late, err := PrepareLocalUpdate(ctx, root, op)
		if err != nil {
			t.Fatal(err)
		}
		if oid, err := ObserveLocal(ctx, root, target, op, tip, run); err != nil || oid != "" {
			t.Fatalf("lost permit %s: %q, %v", run, oid, err)
		}
		if err := UpdateBranch(late, root, target, base, tip, op); !errors.Is(err, ErrRefTransactionRejected) {
			t.Fatalf("late update %s: %v", run, err)
		}
	}
	if head := rev(t, root, target); head != base {
		t.Fatalf("late update moved the branch to %s", head)
	}
}

func TestProtectedRefRecoversInterruptedCheckout(t *testing.T) {
	root, base, tip, op := interruptCheckout(t)
	const target = "refs/heads/main"
	excludes := filepath.Join(root, ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(excludes), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(excludes, []byte("/settings\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, "settings")
	if err := os.WriteFile(local, []byte("local edits"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateBranch(t.Context(), root, target, base, tip, op); !errors.Is(err, ErrDirtyCheckout) {
		t.Fatalf("retry with ignored obstruction: %v", err)
	}
	if content, err := os.ReadFile(local); err != nil || string(content) != "local edits" {
		t.Fatalf("local file = %q, err = %v, want local edits", content, err)
	}
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	if err := UpdateBranch(t.Context(), root, target, base, tip, op); err != nil {
		t.Fatalf("retry after interruption: %v", err)
	}
	if status, err := RunGit(t.Context(), root, "status", "--porcelain"); err != nil || status != "" {
		t.Fatalf("recovered status = %q, %v", status, err)
	}
	if head := rev(t, root, "HEAD"); head != tip {
		t.Fatalf("recovered HEAD = %s, want %s", head, tip)
	}
	if file, err := os.ReadFile(filepath.Join(root, "f")); err != nil || string(file) != "after" {
		t.Fatalf("recovered file = %q, %v", file, err)
	}
	if got, err := ReadOperation(t.Context(), root, op); err != nil || got != tip {
		t.Fatalf("published operation marker = %q, %v", got, err)
	}
}

func interruptCheckout(t *testing.T) (string, string, string, domain.Hash) {
	t.Helper()
	const target = "refs/heads/main"
	op := domain.SideEffectOpID("interrupted", 1, domain.ActionMerge, target)
	if root := os.Getenv("TEUET_TEST_INTERRUPTED_ROOT"); root != "" {
		beforeCheckoutReadTree = func() { os.Exit(42) }
		err := UpdateBranch(t.Context(), root, target, rev(t, root, "main"), rev(t, root, "fleet/delivery"), op)
		t.Fatalf("crash point was not reached: %v", err)
	}
	root := initRepo(t)
	base := commitFile(t, root, "f", "before", "base")
	branchFrom(t, root, "main", "fleet/delivery", "f", "after", "delivery")
	tip := commitFile(t, root, "settings", "tracked", "add settings")
	branchFrom(t, root, "fleet/delivery", "fleet/later", "later", "next", "later")
	if _, err := RunGit(t.Context(), root, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestProtectedRefRecoversInterruptedCheckout$")
	cmd.Env = append(os.Environ(), "TEUET_TEST_INTERRUPTED_ROOT="+root)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("crash drill exited with %v: %s", err, out)
	}
	// The Git child sees EOF and releases its prepared ref lock after the watcher dies.
	for deadline := time.Now().Add(testcmd.WaitTimeout); ; {
		_, err := os.Stat(filepath.Join(root, ".git", target+".lock"))
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("prepared ref lock did not clear: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if head := rev(t, root, "HEAD"); head != tip {
		t.Fatalf("interrupted HEAD = %s, want committed %s", head, tip)
	}
	if got, err := ReadOperation(t.Context(), root, op); err != nil || got != tip {
		t.Fatalf("interrupted operation marker = %q, %v", got, err)
	}
	if file, err := os.ReadFile(filepath.Join(root, "f")); err != nil || string(file) != "before" {
		t.Fatalf("checkout updated before read-tree: %q, %v", file, err)
	}
	return root, base, tip, op
}

func TestInterruptedCheckoutWithOtherFilesStillLands(t *testing.T) {
	const target = "refs/heads/main"
	for _, name := range []string{"untracked", "f"} {
		t.Run(name, func(t *testing.T) {
			root, base, tip, _ := interruptCheckout(t)
			next := rev(t, root, "fleet/later")
			local := filepath.Join(root, name)
			if err := os.WriteFile(local, []byte("local edits"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := context.WithValue(t.Context(), publicationKey{}, publication{preserveDirtyCheckout: true})
			var notice bytes.Buffer
			ctx = WithCheckoutNotices(ctx, &notice)
			op := domain.SideEffectOpID("later", 1, domain.ActionMerge, target)
			if err := UpdateBranch(ctx, root, target, tip, next, op); err != nil {
				t.Fatal(err)
			}
			if head := rev(t, root, "HEAD"); head != next {
				t.Fatalf("HEAD = %s, want %s", head, next)
			}
			if got := rev(t, root, OperationRef(op)); got != next {
				t.Fatalf("operation marker = %s, want %s", got, next)
			}
			gitRun(t, root, "diff", "--cached", "--quiet", base)
			// Git reports the resolved path, which on Windows expands short (8.3) names.
			resolved, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(notice.String(), resolved) || !strings.Contains(notice.String(), "git read-tree -m -u "+base+" HEAD") {
				t.Fatalf("checkout notice = %q", notice.String())
			}
			if content, err := os.ReadFile(local); err != nil || string(content) != "local edits" {
				t.Fatalf("local file = %q, %v", content, err)
			}
			if _, err := os.Stat(filepath.Join(root, ".git", checkoutRecoveryName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery record still present: %v", err)
			}
		})
	}
}

func TestProtectedRefRejectsOrdinaryDirtyCheckoutAfterAbortedUpdate(t *testing.T) {
	const target = "refs/heads/main"
	root := initRepo(t)
	base := commitFile(t, root, "f", "before", "base")
	tip := branchFrom(t, root, "main", "fleet/delivery", "f", "after", "delivery")
	if _, err := RunGit(t.Context(), root, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("neither"), 0o600); err != nil {
		t.Fatal(err)
	}
	op := domain.SideEffectOpID("neither", 1, domain.ActionMerge, target)
	common, err := GitCommonDir(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCheckoutRecovery(filepath.Join(common, checkoutRecoveryName), checkoutRecovery{
		OpID: string(op), Target: target, OldOID: base, NewOID: tip, Worktree: root,
	}); err != nil {
		t.Fatal(err)
	}
	err = UpdateBranch(t.Context(), root, target, base, tip, op)
	if !errors.Is(err, ErrDirtyCheckout) {
		t.Fatalf("unmatched checkout = %v", err)
	}
	if _, err := os.Stat(filepath.Join(common, checkoutRecoveryName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery record still present: %v", err)
	}
	if head := rev(t, root, "HEAD"); head != base {
		t.Fatalf("HEAD = %s, want %s", head, base)
	}
}

func TestProtectedRefDetectsTargetMoveDuringPrepare(t *testing.T) {
	root := initRepo(t)
	base := commitFile(t, root, "f", "before", "base")
	tip := branchFrom(t, root, "main", "fleet/delivery", "f", "after", "delivery")
	other := branchFrom(t, root, "main", "fleet/other", "f", "other", "other delivery")
	const target = "refs/heads/main"
	noHooks := t.TempDir()
	var moveErr error
	beforeRefPrepare = func() {
		_, moveErr = RunGit(t.Context(), root, "-c", "core.hooksPath="+noHooks, "update-ref", target, other, base)
	}
	t.Cleanup(func() { beforeRefPrepare = nil })
	op := domain.SideEffectOpID("stale", 1, domain.ActionMerge, target)
	err := UpdateBranch(t.Context(), root, target, base, tip, op)
	if moveErr != nil {
		t.Fatalf("move target during prepare: %v", moveErr)
	}
	if !errors.Is(err, ErrStaleBase) {
		t.Fatalf("prepare after target move = %v, want stale base", err)
	}
}

func TestUpdateBranchRespectsUserHook(t *testing.T) {
	root := initRepo(t)
	base := commitFile(t, root, "f", "old", "base")
	tip := branchFrom(t, root, "main", "fleet/delivery", "f", "new", "delivery")
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte("#!/bin/sh\ncat >/dev/null\n[ \"$1\" != prepared ]\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(t.Context(), root, "config", "core.hooksPath", hooks); err != nil {
		t.Fatal(err)
	}
	op := domain.SideEffectOpID("alice", 1, domain.ActionMerge, "refs/heads/main")
	if err := UpdateBranch(t.Context(), root, "main", base, tip, op); !errors.Is(err, ErrRefTransactionRejected) {
		t.Fatalf("update error = %v, want reference transaction rejection", err)
	}
	if got := rev(t, root, "main"); got != base {
		t.Fatal("branch moved despite hook rejection")
	}
	if marker, err := ReadOperation(t.Context(), root, op); err != nil || marker != "" {
		t.Fatalf("operation marker after rejection = %q, err = %v", marker, err)
	}
}

func TestProtectedRefPreservesIgnoredLocalFiles(t *testing.T) {
	for _, tt := range []struct {
		name, local, delivered string
		reject                 bool
	}{
		{"same path", "settings", "settings", true},
		{"file in the way", "settings", "settings/default", true},
		{"directory in the way", "settings/local", "settings", true},
		{"unrelated", "settings-local", "settings", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const target = "refs/heads/main"
			ctx := t.Context()
			root := initRepo(t)
			base := commitFile(t, root, "README", "base", "base")
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, tt.delivered)), 0o700); err != nil {
				t.Fatal(err)
			}
			tip := branchFrom(t, root, "main", "fleet/delivery", tt.delivered, "tracked", "delivery")
			excludes := filepath.Join(root, ".git", "local-excludes")
			if _, err := RunGit(ctx, root, "checkout", "main"); err != nil {
				t.Fatal(err)
			}
			if _, err := RunGit(ctx, root, "config", "core.excludesFile", excludes); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(excludes, []byte("/"+tt.local+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			local := filepath.Join(root, tt.local)
			if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(local, []byte("local edits"), 0o600); err != nil {
				t.Fatal(err)
			}

			op := domain.SideEffectOpID("ignored-file", 1, domain.ActionMerge, target)
			err := UpdateBranch(ctx, root, target, base, tip, op)
			if tt.reject && !errors.Is(err, ErrPushRejected) || !tt.reject && err != nil {
				t.Errorf("publication error = %v, want rejection = %t", err, tt.reject)
			}
			wantRef, wantMarker := tip, tip
			if tt.reject {
				wantRef, wantMarker = base, ""
			}
			if got := rev(t, root, target); got != wantRef {
				t.Errorf("branch = %s, want %s", got, wantRef)
			}
			if marker, err := ReadOperation(ctx, root, op); err != nil || marker != wantMarker {
				t.Errorf("operation marker = %q, err = %v, want %q", marker, err, wantMarker)
			}
			if content, err := os.ReadFile(local); err != nil || string(content) != "local edits" {
				t.Errorf("local file = %q, err = %v, want local edits", content, err)
			}
		})
	}
}

func TestUpdateBranchWithCheckedOutBranch(t *testing.T) {
	for _, name := range []string{"clean linked", "dirty staged", "dirty unstaged"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := initRepo(t)
			base := commitFile(t, root, "f", "before", "base")
			tip := branchFrom(t, root, "main", "fleet/delivery", "f", "after", "deliver")
			worktree := root
			dirty := strings.HasPrefix(name, "dirty")
			if name == "clean linked" {
				worktree = filepath.Join(t.TempDir(), "linked checkout")
				if _, err := RunGit(ctx, root, "worktree", "add", worktree, "main"); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := RunGit(ctx, root, "checkout", "main"); err != nil {
					t.Fatal(err)
				}
				if dirty {
					if err := os.WriteFile(filepath.Join(worktree, "f"), []byte("local edit"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if name == "dirty staged" {
					if _, err := RunGit(ctx, worktree, "add", "f"); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, err := RunGit(ctx, worktree, "status", "--porcelain")
			if err != nil {
				t.Fatal(err)
			}
			const target = "refs/heads/main"
			opID := domain.SideEffectOpID("d1", 1, domain.ActionMerge, target)
			err = UpdateBranch(ctx, root, target, base, tip, opID)
			wantHead, wantFile, wantMarker := tip, "after", tip
			switch {
			case dirty:
				if !errors.Is(err, ErrPushRejected) || !strings.Contains(err.Error(), "dirty worktree") {
					t.Fatalf("dirty checkout error = %v", err)
				}
				wantHead, wantFile, wantMarker = base, "local edit", ""
			case err != nil:
				t.Fatal(err)
			}
			if head := rev(t, worktree, "HEAD"); head != wantHead {
				t.Fatalf("HEAD = %s, want %s", head, wantHead)
			}
			if file, err := os.ReadFile(filepath.Join(worktree, "f")); err != nil || string(file) != wantFile {
				t.Fatalf("worktree file = %q, err = %v, want %q", file, err, wantFile)
			}
			if status, err := RunGit(ctx, worktree, "status", "--porcelain"); err != nil || status != before {
				t.Fatalf("status = %q, err = %v, want %q", status, err, before)
			}
			if marker, err := ReadOperation(ctx, root, opID); err != nil || marker != wantMarker {
				t.Fatalf("operation marker = %q, err = %v, want %q", marker, err, wantMarker)
			}
		})
	}
}

func TestUpdateBranchRestoresLegacyHooks(t *testing.T) {
	root := initRepo(t)
	ctx := t.Context()
	base := commitFile(t, root, "f", "before", "base")
	tip := branchFrom(t, root, "main", "fleet/delivery", "f", "after", "delivery")
	t.Chdir(root)
	common, err := GitCommonDir(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}
	userHooks := filepath.Join(root, "custom-hooks")
	hooksRoot := root
	if runtime.GOOS != "windows" {
		hooksRoot = filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(root, hooksRoot); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range map[string]string{
		"core.hooksPath":          filepath.ToSlash(filepath.Join(hooksRoot, ".git", "teuet-hooks")),
		"teuet.originalHooksPath": userHooks,
	} {
		if _, err := RunGit(ctx, root, "config", "--local", key, value); err != nil {
			t.Fatal(err)
		}
	}
	hook := filepath.Join(common, "hooks", "reference-transaction")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n# teuet:reference-transaction-hook\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	original := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(hook+".teuet-original", []byte(original), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := UpdateBranch(ctx, root, "main", base, tip, ""); err != nil {
		t.Fatal(err)
	}
	if paths, err := RunGit(ctx, root, "config", "--local", "core.hooksPath"); err != nil || strings.TrimSpace(paths) != userHooks {
		t.Fatalf("restored hooks path = %q, err = %v", paths, err)
	}
	if data, err := os.ReadFile(hook); err != nil || string(data) != original {
		t.Fatalf("restored user hook = %q, err = %v", data, err)
	}
}
