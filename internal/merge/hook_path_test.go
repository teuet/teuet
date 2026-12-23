package merge

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func useGlobalHooks(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	writeGlobalHooks(t, path, value)
	return path
}

func writeGlobalHooks(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if value != "" {
		gitRun(t, t.TempDir(), "config", "--file", path, "core.hooksPath", value)
	}
}

func TestProtectedHookPath(t *testing.T) {
	for _, name := range []string{"default", "global relative", "global shared", "system", "repository"} {
		t.Run(name, func(t *testing.T) {
			root := initRepo(t)
			oid := commitFile(t, root, "f", "alice", "initial")
			common := filepath.Join(root, ".git")
			dir := filepath.Join(common, "teuet-hooks")
			switch name {
			case "default":
				useGlobalHooks(t, "")
				dir = filepath.Join(common, "hooks")
			case "global relative":
				useGlobalHooks(t, ".husky")
			case "global shared":
				shared := t.TempDir()
				useGlobalHooks(t, shared)
				t.Cleanup(func() {
					entries, err := os.ReadDir(shared)
					if err != nil || len(entries) != 0 {
						t.Errorf("shared hook directory modified: %v, %v", entries, err)
					}
				})
				bob := initRepo(t)
				bobOID := commitFile(t, bob, "f", "bob", "initial")
				if err := ProtectRepository(t.Context(), root); err != nil {
					t.Fatal(err)
				}
				if out, err := gitWithHooks(t, bob, "update-ref", "refs/heads/bob", bobOID); err != nil {
					t.Fatalf("unregistered repository was affected: %v, %s", err, out)
				}
			case "system":
				config := useGlobalHooks(t, "")
				writeGlobalHooks(t, config, ".system-hooks")
				t.Setenv("GIT_CONFIG_SYSTEM", config)
				t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
				t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			case "repository":
				useGlobalHooks(t, ".other")
				gitRun(t, root, "config", "--local", "core.hooksPath", ".husky")
			}
			if err := ProtectRepository(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, referenceHook)); err != nil {
				t.Fatal(err)
			}
			bob := filepath.Join(t.TempDir(), "bob checkout")
			gitRun(t, root, "worktree", "add", "--detach", bob, oid)
			for _, cwd := range []string{root, common, bob} {
				out, err := gitWithHooks(t, cwd, "update-ref", "refs/heads/probe-test", oid)
				if err == nil || !strings.Contains(out, "refs/heads/probe-test is protected") {
					t.Fatalf("protection from %s: %v, %s", cwd, err, out)
				}
			}
		})
	}
}

func writeTestHook(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedHookForwarding(t *testing.T) {
	config := useGlobalHooks(t, ".husky")
	root := initRepo(t)
	base := commitFile(t, root, "f", "alice", "initial")
	tip := branchFrom(t, root, "main", "fleet/bob", "f", "bob", "delivery")
	logPath := filepath.Join(t.TempDir(), "hook-log")
	t.Setenv("TEUET_TEST_HOOK_LOG", logPath)
	first := filepath.Join(root, ".husky")
	writeTestHook(t, first, "pre-commit", `printf 'pre-commit %s\n' "$#" >>"$TEUET_TEST_HOOK_LOG"`)
	writeTestHook(t, first, referenceHook, `
[ "$1" = prepared ] || exit 0
printf 'reference %s\n' "$1" >>"$TEUET_TEST_HOOK_LOG"
cat >>"$TEUET_TEST_HOOK_LOG"`)
	if err := ProtectRepository(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	out, err := gitWithHooks(t, root, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "--allow-empty", "-m", "bob")
	if err != nil {
		t.Fatalf("commit: %v: %s", err, out)
	}
	head := rev(t, root, "HEAD")
	log, err := os.ReadFile(logPath)
	if err != nil || !bytes.Contains(log, []byte("pre-commit 0\n")) || !bytes.Contains(log, []byte(tip+" "+head+" refs/heads/fleet/bob\n")) {
		t.Fatalf("forwarded hook log = %q, %v", log, err)
	}

	// A global change is visible to the installed forwarding scripts immediately.
	second := filepath.Join(root, "bob-hooks")
	writeTestHook(t, second, "pre-commit", `echo 'bob refuses commit' >&2; exit 19`)
	writeTestHook(t, second, referenceHook, `cat >/dev/null; [ "$1" != prepared ]`)
	writeGlobalHooks(t, config, "bob-hooks")
	out, err = gitWithHooks(t, root, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "--allow-empty", "-m", "refused")
	if err == nil || !strings.Contains(out, "bob refuses commit") {
		t.Fatalf("pre-commit refusal = %v, %s", err, out)
	}
	const target = "refs/heads/main"
	op := domain.SideEffectOpID("alice", 1, domain.ActionMerge, target)
	err = UpdateProtectedRef(t.Context(), root, target, base, tip, op, nil, func() error { return nil })
	if !errors.Is(err, ErrRefTransactionRejected) || rev(t, root, target) != base {
		t.Fatalf("foreign reference hook did not refuse protected merge: %v", err)
	}
}

func TestProtectedHookResets(t *testing.T) {
	useGlobalHooks(t, "")
	root := initRepo(t)
	base := commitFile(t, root, "f", "alice", "initial")
	tip := branchFrom(t, root, "main", "fleet/bob", "f", "bob", "delivery")
	gitRun(t, root, "config", "--local", "core.hooksPath", ".husky")
	if err := ProtectRepository(t.Context(), root); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	for _, path := range []string{".husky", ".bob-hooks", ".bob-hooks", ".bob-hooks"} {
		gitRun(t, root, "config", "--local", "core.hooksPath", path)
		if err := ProtectRepository(t.Context(), root); err != nil {
			t.Fatal(err)
		}
		got := gitOutMust(t, root, "config", "--local", "--get", originalHooksPath)
		if got != path {
			t.Fatalf("saved path %q, want %q", got, path)
		}
	}
	if strings.Count(logs.String(), "preserving core.hooksPath") != 1 {
		t.Fatalf("reset log = %s", &logs)
	}
	gitRun(t, root, "config", "--local", "core.hooksPath", ".bob-hooks")
	const target = "refs/heads/main"
	if err := UpdateProtectedRef(t.Context(), root, target, base, tip, domain.SideEffectOpID("alice", 1, domain.ActionMerge, target), nil, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := CheckRepositoryProtection(t.Context(), root); err != nil {
		t.Fatal(err)
	}
}

func gitOutMust(t *testing.T, root string, args ...string) string {
	t.Helper()
	out, err := gitOut(t.Context(), root, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestProtectedHookRestoresLegacySharedHook(t *testing.T) {
	shared := t.TempDir()
	useGlobalHooks(t, shared)
	alice, bob := initRepo(t), initRepo(t)
	commitFile(t, alice, "f", "alice", "initial")
	bobOID := commitFile(t, bob, "f", "bob", "initial")
	const foreign = "cat >/dev/null"
	writeTestHook(t, shared, referenceHook, strings.TrimPrefix(referenceTransaction, "#!/bin/sh\n"))
	writeTestHook(t, shared, referenceHook+".teuet-original", foreign)
	if err := ProtectRepository(t.Context(), alice); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(shared, referenceHook))
	if err != nil || string(data) != "#!/bin/sh\n"+foreign+"\n" {
		t.Fatalf("restored hook %q: %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(shared, referenceHook+".teuet-original")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup remains: %v", err)
	}
	if out, err := gitWithHooks(t, bob, "update-ref", "refs/heads/bob", bobOID); err != nil {
		t.Fatalf("unregistered checkout is still blocked: %v, %s", err, out)
	}
	writeTestHook(t, shared, referenceHook+".teuet-original", "exit 7")
	if err := ProtectRepository(t.Context(), alice); err == nil || !strings.Contains(err.Error(), shared) {
		t.Fatalf("ambiguous legacy hook: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(shared, referenceHook))
	if err != nil || !bytes.Equal(data, after) {
		t.Fatalf("uncertain hook was modified: %q, %v", after, err)
	}
}

func TestProtectionProbeUsesInheritedConfigAndCleansUp(t *testing.T) {
	useGlobalHooks(t, "")
	root := initRepo(t)
	commitFile(t, root, "f", "alice", "initial")
	if err := ProtectRepository(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	useGlobalHooks(t, ".husky")
	err := CheckRepositoryProtection(t.Context(), root)
	if !errors.Is(err, ErrUnprotectedRepository) || !strings.Contains(err.Error(), "accepted the protection probe") {
		t.Fatalf("probe under a changed global hook path = %v", err)
	}
	if got := refsUnder(t, root, "refs/heads/teuet-probe-"); got != "" {
		t.Fatalf("probe refs remain: %s", got)
	}
	writeTestHook(t, filepath.Join(root, ".husky"), referenceHook, `cat >/dev/null; [ "$1" = prepared ] || exit 0; echo "bob rejected the update" >&2; exit 17`)
	err = CheckRepositoryProtection(t.Context(), root)
	if !errors.Is(err, ErrUnprotectedRepository) || !strings.Contains(err.Error(), "did not report a rejection by teuet") ||
		strings.Contains(err.Error(), "bob rejected") {
		t.Fatalf("probe with an unrelated Git rejection = %v", err)
	}
	if err := ProtectRepository(t.Context(), root); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkRepositoryProtection(b *testing.B) {
	root := b.TempDir()
	ctx := b.Context()
	for _, args := range [][]string{{"init", "--quiet"}, {"-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "--allow-empty", "-m", "initial"}} {
		if _, err := RunGit(ctx, root, args...); err != nil {
			b.Fatal(err)
		}
	}
	if err := ProtectRepository(ctx, root); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if err := ProtectRepository(ctx, root); err != nil {
			b.Fatal(err)
		}
	}
}
