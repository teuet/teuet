package merge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// RunGit runs a local Git command with caller Git configuration isolated.
// It returns stdout verbatim so porcelain status columns are preserved.
func RunGit(ctx context.Context, dir string, args ...string) (string, error) {
	return RunGitInput(ctx, dir, nil, args...)
}

// RunGitInput uses the same isolated Git environment with an optional standard input.
func RunGitInput(ctx context.Context, dir string, input io.Reader, args ...string) (string, error) {
	cmd := gitCommand(ctx, dir, nil, args...)
	cmd.Stdin = input
	return runGitCommand(cmd, args)
}

// RunGitEnv runs a local Git command with extra environment variables (e.g.
// GIT_INDEX_FILE, to build a tree off a scratch index without touching the worktree)
// added on top of the same isolated Git environment as RunGit.
func RunGitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return runGitCommand(gitCommand(ctx, dir, env, args...), args)
}

func runGitCommand(cmd *exec.Cmd, args []string) (string, error) {
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if msg := strings.TrimSpace(string(exit.Stderr)); msg != "" {
			return "", fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), msg, err)
		}
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// PatchIdentity identifies the complete tree delta by path, mode, and full object IDs.
func PatchIdentity(ctx context.Context, root, base, tip string) domain.Hash {
	if !domain.ValidOID(base) || !domain.ValidOID(tip) {
		return ""
	}
	raw, err := RunGit(ctx, root, "--no-replace-objects", "diff", "--raw", "-z", "--no-abbrev", "--no-renames",
		"--no-ext-diff", "--no-relative", "--ignore-submodules=none", base, tip, "--")
	if err != nil || raw == "" {
		return ""
	}
	return domain.SHA256Hex([]byte(raw))
}

func gitCommonDir(ctx context.Context, root string) (string, error) {
	common, err := RunGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return strings.TrimSpace(common), err
}

func resolveRef(ctx context.Context, root, ref string) (string, error) {
	oid, err := RunGit(ctx, root, "rev-parse", "--verify", "--end-of-options", ref)
	return strings.TrimSpace(oid), err
}

func gitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := localGitCommand(ctx, dir, args...)
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

func localGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	fullArgs := append([]string{"--no-pager", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "TEUET_REF_PERMIT=") ||
			strings.HasPrefix(entry, "TEUET_HOOK_")
	})
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	return cmd
}
