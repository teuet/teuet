package merge

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestProtectedRefRecoversInterruptedCheckout(t *testing.T) {
	const target = "refs/heads/main"
	op := domain.SideEffectOpID("interrupted", 1, domain.ActionMerge, target)
	if root := os.Getenv("TEUET_TEST_INTERRUPTED_ROOT"); root != "" {
		beforeCheckoutReadTree = func() { os.Exit(42) }
		err := UpdateProtectedRef(t.Context(), root, target, rev(t, root, "main"), rev(t, root, "fleet/delivery"), op, nil, func() error {
			return nil
		})
		t.Fatalf("crash point was not reached: %v", err)
	}
	root := initRepo(t)
	base := commitFile(t, root, "f", "before", "base")
	branchFrom(t, root, "main", "fleet/delivery", "f", "after", "delivery")
	tip := commitFile(t, root, "settings", "tracked", "add settings")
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
	for deadline := time.Now().Add(time.Second); ; {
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
	if err := UpdateProtectedRef(t.Context(), root, target, base, tip, op, nil, func() error { return nil }); !errors.Is(err, ErrDirtyCheckout) {
		t.Fatalf("retry with ignored obstruction: %v", err)
	}
	if content, err := os.ReadFile(local); err != nil || string(content) != "local edits" {
		t.Fatalf("local file = %q, err = %v, want local edits", content, err)
	}
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	if err := UpdateProtectedRef(t.Context(), root, target, base, tip, op, nil, func() error { return nil }); err != nil {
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

func TestProtectedRefRefusesCheckoutMatchingNeitherCommit(t *testing.T) {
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
	common, err := gitCommonDir(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCheckoutRecovery(filepath.Join(common, checkoutRecoveryName), checkoutRecovery{
		OpID: string(op), Target: target, OldOID: base, NewOID: tip, Worktree: root,
	}); err != nil {
		t.Fatal(err)
	}
	err = UpdateProtectedRef(t.Context(), root, target, base, tip, op, nil, func() error { return nil })
	if !errors.Is(err, ErrPushRejected) || !strings.Contains(err.Error(), "does not match the recorded update") {
		t.Fatalf("unmatched checkout = %v", err)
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
	err := UpdateProtectedRef(t.Context(), root, target, base, tip, op, nil, func() error { return nil })
	if moveErr != nil {
		t.Fatalf("move target during prepare: %v", moveErr)
	}
	if !errors.Is(err, ErrStaleBase) {
		t.Fatalf("prepare after target move = %v, want stale base", err)
	}
}

func TestProtectRepositoryPreservesForeignPermitHook(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, layout := range []string{"installed", "chained", "absolute hooks path"} {
		t.Run(layout, func(t *testing.T) {
			root := initRepo(t)
			base := commitFile(t, root, "f", "before", "base")
			tip := branchFrom(t, root, "main", "fleet/delivery", "f", "after", "delivery")
			dir := filepath.Join(root, ".git", "hooks")
			if layout == "absolute hooks path" {
				dir = t.TempDir()
				gitRun(t, root, "config", "--local", "core.hooksPath", dir)
			}
			hook := filepath.Join(dir, referenceHook)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			foreign := "#!/bin/sh\n# audit TEUET_REF_PERMIT and # teuet:reference-transaction-hook\ncat >/dev/null\n[ \"$1\" != prepared ]\n"
			if layout == "chained" {
				if err := os.WriteFile(hook, []byte(strings.Replace(referenceTransaction, "is protected", "was protected", 1)), 0o755); err != nil {
					t.Fatal(err)
				}
				hook += ".teuet-original"
			}
			if err := os.WriteFile(hook, []byte(foreign), 0o755); err != nil {
				t.Fatal(err)
			}
			const target = "refs/heads/main"
			op := domain.SideEffectOpID("foreign", 1, domain.ActionMerge, target)
			if err := UpdateProtectedRef(t.Context(), root, target, base, tip, op, nil, func() error { return nil }); !errors.Is(err, ErrPushRejected) {
				t.Fatalf("foreign policy was bypassed: %v", err)
			}
		})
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
			err := UpdateProtectedRef(ctx, root, target, base, tip, op, nil, func() error { return nil })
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

func TestUpdateProtectedRefWithCheckedOutBranch(t *testing.T) {
	for _, name := range []string{"clean linked", "dirty staged", "dirty unstaged", "aborted publication"} {
		t.Run(name, func(t *testing.T) {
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
			lostFence := errors.New("lease expired")
			checks := 0
			err = UpdateProtectedRef(ctx, root, target, base, tip, opID, nil, func() error {
				checks++
				if name == "aborted publication" && checks == 1 {
					return lostFence
				}
				return nil
			})
			wantHead, wantFile, wantMarker := tip, "after", tip
			switch {
			case dirty:
				if !errors.Is(err, ErrPushRejected) || !strings.Contains(err.Error(), "dirty worktree") {
					t.Fatalf("dirty checkout error = %v", err)
				}
				wantHead, wantFile, wantMarker = base, "local edit", ""
			case name == "aborted publication":
				if !errors.Is(err, lostFence) {
					t.Fatalf("aborted publication error = %v", err)
				}
				wantHead, wantFile, wantMarker = base, "before", ""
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

// N4: the reference-transaction hook must explain itself instead of only letting Git print
// its generic "ref updates aborted by hook", and it must name the real override (bypassing
// hooks for one command), since a human cannot mint a TEUET_REF_PERMIT for themselves.
func TestProtectedRefHookExplainsRejection(t *testing.T) {
	root := initRepo(t)
	base := commitFile(t, root, "f", "v1", "init")
	head2 := branchFrom(t, root, "main", "fleet/d1/r1", "f", "v2", "second")
	if err := ProtectRepository(t.Context(), root); err != nil {
		t.Fatalf("ProtectRepository: %v", err)
	}

	// A real move (distinct old and new values), not gc's harmless no-op re-announce.
	cmd := exec.CommandContext(t.Context(), "git", "-C", root, "update-ref", "refs/heads/main", head2, base)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("protected ref update unexpectedly succeeded: %s", out)
	}
	msg := string(out)
	if !strings.Contains(msg, "teuet:") || !strings.Contains(msg, "refs/heads/main is protected") {
		t.Fatalf("hook rejection missing explanation: %q", msg)
	}
	if !strings.Contains(msg, "core.hooksPath") {
		t.Fatalf("hook rejection missing the real override instructions: %q", msg)
	}
}

// M8: upgrading teuet's own hook must overwrite it in place, never chain to it. An older
// build of this same template would apply the identical $PPID check, but as a pipeline
// child of the new hook's shell rather than of git, so it could never match the permit:
// chaining to it would abort every protected-ref update even with full authorization.
func TestProtectedRefHookUpgradeOverwritesOwnTemplate(t *testing.T) {
	marked := strings.Replace(referenceTransaction, "is protected", "is protected (old build)", 1)
	// The pre-marker hook used the Unix parent check, even if the checkout is now on Windows.
	legacy := strings.Replace(marked, hookMarker+"\n", "", 1)
	legacy = strings.Replace(legacy, verifyHookParent, `        [ "$pid" = "$PPID" ] || reject "$ref"`, 1)
	for name, old := range map[string]string{"marked": marked, "legacy": legacy} {
		t.Run(name, func(t *testing.T) {
			if old == referenceTransaction || !ownHook([]byte(old)) {
				t.Fatal("fixture must differ from the template yet be recognisable as teuet's own")
			}
			root := initRepo(t)
			head := commitFile(t, root, "f", "v1", "init")
			hookPath, err := RunGit(t.Context(), root, "rev-parse", "--path-format=absolute", "--git-path", "hooks/reference-transaction")
			if err != nil {
				t.Fatal(err)
			}
			hook := strings.TrimSpace(hookPath)
			if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			// An earlier buggy upgrade may have left a chained backup of our own hook.
			for _, p := range []string{hook, hook + ".teuet-original"} {
				if err := os.WriteFile(p, []byte(old), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			if err := ProtectRepository(t.Context(), root); err != nil {
				t.Fatalf("ProtectRepository (upgrade): %v", err)
			}
			if _, err := os.Stat(hook + ".teuet-original"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("upgrading teuet's own hook must not chain to it, found backup: %v", err)
			}

			head2 := branchFrom(t, root, "main", "fleet/d1/r1", "f", "v2", "second")
			opID := domain.SideEffectOpID("d1", 1, domain.ActionMerge, "refs/heads/main")
			if err := UpdateProtectedRef(t.Context(), root, "refs/heads/main", head, head2, opID, nil, func() error { return nil }); err != nil {
				t.Fatalf("authorized update after hook upgrade: %v", err)
			}
			if got := rev(t, root, "refs/heads/main"); got != head2 {
				t.Fatalf("main = %s, want %s", got, head2)
			}
			cmd := exec.CommandContext(t.Context(), "git", "-C", root, "update-ref", "refs/heads/main", head, head2)
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("unauthorized protected ref update unexpectedly succeeded: %s", out)
			}
		})
	}
}
