package merge

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func installFakeGit(t *testing.T, fails, code int, stderr, only string) func() int {
	t.Helper()
	realGit := os.Getenv("TEUET_TEST_REAL_GIT")
	if realGit == "" {
		var err error
		realGit, err = exec.LookPath("git")
		if err != nil {
			t.Fatalf("LookPath(git): %v", err)
		}
	}
	binDir := t.TempDir()
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	fakeBin := filepath.Join(binDir, name)
	if err := os.Link(os.Args[0], fakeBin); err != nil {
		data, readErr := os.ReadFile(os.Args[0])
		if readErr != nil {
			t.Fatalf("read test binary: %v", readErr)
		}
		if writeErr := os.WriteFile(fakeBin, data, 0o755); writeErr != nil {
			t.Fatalf("write fake git binary: %v", writeErr)
		}
	}
	stateFile := filepath.Join(t.TempDir(), "attempts")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEUET_TEST_REAL_GIT", realGit)
	t.Setenv("TEUET_TEST_FAKE_GIT_STATE", stateFile)
	t.Setenv("TEUET_TEST_FAKE_GIT_FAILS", strconv.Itoa(fails))
	t.Setenv("TEUET_TEST_FAKE_GIT_CODE", strconv.Itoa(code))
	t.Setenv("TEUET_TEST_FAKE_GIT_STDERR", stderr)
	t.Setenv("TEUET_TEST_FAKE_GIT_ONLY", only)
	if runtime.GOOS != "windows" {
		prev := isGitDLLInitFailure
		isGitDLLInitFailure = func(got int) bool { return got == 0xc0000142&0xff }
		t.Cleanup(func() { isGitDLLInitFailure = prev })
	}
	return func() int {
		data, _ := os.ReadFile(stateFile)
		return len(data)
	}
}

func TestIsWindowsDLLInitFailure(t *testing.T) {
	status := uint32(0xc0000142)
	dllInitFailed := int(status)
	for _, tc := range []struct {
		goos string
		code int
		want bool
	}{
		{"windows", dllInitFailed, true},
		{"windows", 1, false},
		{"windows", 0, false},
		{"linux", dllInitFailed, false},
		{"darwin", dllInitFailed, false},
	} {
		if got := IsWindowsDLLInitFailure(tc.goos, tc.code); got != tc.want {
			t.Errorf("IsWindowsDLLInitFailure(%q, %#x) = %v, want %v", tc.goos, tc.code, got, tc.want)
		}
	}
}

func TestRunGitRetriesWindowsDLLInitFailure(t *testing.T) {
	status := uint32(0xc0000142)
	dllInitFailed := int(status)

	root := initRepo(t)
	wantOID := commitFile(t, root, "a.txt", "v1", "init")

	t.Run("recovers after two silent DLL init failures", func(t *testing.T) {
		attempts := installFakeGit(t, 2, dllInitFailed, "", "")
		out, err := RunGit(t.Context(), root, "rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("RunGit failed after retries: %v", err)
		}
		if got := strings.TrimSpace(out); got != wantOID {
			t.Fatalf("RunGit rev-parse = %q, want %q", got, wantOID)
		}
		if got := attempts(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("test helper recovers after two silent DLL init failures", func(t *testing.T) {
		attempts := installFakeGit(t, 2, dllInitFailed, "", "")
		got, err := gitOut(t.Context(), root, "rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("gitOut failed after retries: %v", err)
		}
		if got != wantOID {
			t.Fatalf("gitOut rev-parse = %q, want %q", got, wantOID)
		}
		if got := attempts(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("does not retry non-matching exit code", func(t *testing.T) {
		attempts := installFakeGit(t, 2, 1, "", "")
		if _, err := RunGit(t.Context(), root, "rev-parse", "HEAD"); err == nil {
			t.Fatal("RunGit succeeded unexpectedly")
		}
		if got := attempts(); got != 1 {
			t.Fatalf("attempts = %d, want 1 (command ran and failed)", got)
		}
	})

	t.Run("does not retry when stderr was written", func(t *testing.T) {
		attempts := installFakeGit(t, 2, dllInitFailed, "fatal: ran\n", "")
		if _, err := RunGit(t.Context(), root, "rev-parse", "HEAD"); err == nil {
			t.Fatal("RunGit succeeded unexpectedly")
		}
		if got := attempts(); got != 1 {
			t.Fatalf("attempts = %d, want 1 (command produced output)", got)
		}
	})

	t.Run("exhausted retries returns ErrEnvironment", func(t *testing.T) {
		attempts := installFakeGit(t, 10, dllInitFailed, "", "")
		_, err := RunGit(t.Context(), root, "rev-parse", "HEAD")
		if !errors.Is(err, ErrEnvironment) {
			t.Fatalf("RunGit err = %v, want ErrEnvironment", err)
		}
		if got := attempts(); got != windowsDLLInitMaxRetries+1 {
			t.Fatalf("attempts = %d, want %d", got, windowsDLLInitMaxRetries+1)
		}
	})
}

func TestPublishGitNeverStartedIsNotOutcomeUnknown(t *testing.T) {
	status := uint32(0xc0000142)
	dllInitFailed := int(status)

	setupShared := func(t *testing.T) (checkout, bare, oldOID, newOID string) {
		t.Helper()
		dir := t.TempDir()
		bare = filepath.Join(dir, "remote.git")
		checkout = filepath.Join(dir, "alice")
		runTestGit(t, dir, "init", "--bare", "-b", "main", bare)
		runTestGit(t, dir, "clone", bare, checkout)
		runTestGit(t, checkout, "checkout", "-B", "main")
		writeFile(t, filepath.Join(checkout, "a.txt"), "base\n")
		runTestGit(t, checkout, "add", "a.txt")
		runTestGit(t, checkout, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "base")
		runTestGit(t, checkout, "push", "-u", "origin", "main")
		oldOID = strings.TrimSpace(runTestGit(t, checkout, "rev-parse", "HEAD"))
		writeFile(t, filepath.Join(checkout, "b.txt"), "next\n")
		runTestGit(t, checkout, "add", "b.txt")
		runTestGit(t, checkout, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "next")
		newOID = strings.TrimSpace(runTestGit(t, checkout, "rev-parse", "HEAD"))
		return checkout, bare, oldOID, newOID
	}

	t.Run("shared push recovers after two DLL init failures", func(t *testing.T) {
		checkout, bare, oldOID, newOID := setupShared(t)
		attempts := installFakeGit(t, 2, dllInitFailed, "", "push")
		if err := PushSharedBranch(t.Context(), checkout, bare, "main", oldOID, newOID, "refs/heads/main"); err != nil {
			t.Fatalf("PushSharedBranch failed after retries: %v", err)
		}
		if got := attempts(); got != 3 {
			t.Fatalf("push attempts = %d, want 3", got)
		}
		if got := strings.TrimSpace(runTestGit(t, bare, "rev-parse", "refs/heads/main")); got != newOID {
			t.Fatalf("remote main = %q, want %q", got, newOID)
		}
	})

	t.Run("shared push never started is ErrEnvironment not ErrOutcomeUnknown", func(t *testing.T) {
		checkout, bare, oldOID, newOID := setupShared(t)
		attempts := installFakeGit(t, 10, dllInitFailed, "", "push")
		err := PushSharedBranch(t.Context(), checkout, bare, "main", oldOID, newOID, "refs/heads/main")
		if errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("PushSharedBranch returned ErrOutcomeUnknown when git never started: %v", err)
		}
		if !errors.Is(err, ErrEnvironment) {
			t.Fatalf("PushSharedBranch err = %v, want ErrEnvironment", err)
		}
		if got := attempts(); got != windowsDLLInitMaxRetries+1 {
			t.Fatalf("push attempts = %d, want %d", got, windowsDLLInitMaxRetries+1)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("protected ref transaction recovers and reports ErrEnvironment when exhausted", func(t *testing.T) {
			root := initRepo(t)
			base := commitFile(t, root, "f", "v1", "init")
			head2 := branchFrom(t, root, "main", "fleet/d1/r1", "f", "v2", "second")
			if err := ProtectRepository(t.Context(), root); err != nil {
				t.Fatalf("ProtectRepository: %v", err)
			}
			opID := domain.SideEffectOpID("d1", 1, domain.ActionMerge, "refs/heads/main")

			attempts := installFakeGit(t, 2, dllInitFailed, "", "--stdin")
			if err := UpdateProtectedRef(t.Context(), root, "refs/heads/main", base, head2, opID, nil, func() error { return nil }); err != nil {
				t.Fatalf("UpdateProtectedRef failed after retries: %v", err)
			}
			if got := attempts(); got != 3 {
				t.Fatalf("update-ref attempts = %d, want 3", got)
			}

			head3 := branchFrom(t, root, "main", "fleet/d1/r2", "f", "v3", "third")
			opID2 := domain.SideEffectOpID("d1", 2, domain.ActionMerge, "refs/heads/main")
			attempts = installFakeGit(t, 10, dllInitFailed, "", "--stdin")
			err := UpdateProtectedRef(t.Context(), root, "refs/heads/main", head2, head3, opID2, nil, func() error { return nil })
			if errors.Is(err, ErrOutcomeUnknown) {
				t.Fatalf("UpdateProtectedRef returned ErrOutcomeUnknown when git never started: %v", err)
			}
			if !errors.Is(err, ErrEnvironment) {
				t.Fatalf("UpdateProtectedRef err = %v, want ErrEnvironment", err)
			}
			if got := attempts(); got != windowsDLLInitMaxRetries+1 {
				t.Fatalf("update-ref attempts = %d, want %d", got, windowsDLLInitMaxRetries+1)
			}
		})
	}
}
