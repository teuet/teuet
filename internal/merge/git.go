package merge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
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

var migrationPathPattern = regexp.MustCompile(`(/(?:[a-zA-Z0-9_-]*migrations?|migrate)/(?:[^/\s"]*/)*)(?:\d{4}|\d{12})(_[a-zA-Z0-9_-]+\.sql)($|\s|")`)

// PatchIdentity identifies the patch of base..tip apart from line positions and migration numbers.
func PatchIdentity(ctx context.Context, root, base, tip string) domain.Hash {
	if !domain.ValidOID(base) || !domain.ValidOID(tip) {
		return ""
	}
	raw, err := RunGit(ctx, root, "--no-replace-objects", "diff", "--no-renames", "--no-ext-diff",
		"--no-relative", "--ignore-submodules=none", "--unified=0", "--binary", base, tip, "--")
	if err != nil || raw == "" {
		return ""
	}
	var out strings.Builder
	inHeader := false
	for line := range strings.SplitSeq(raw, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHeader = true
			line = migrationPathPattern.ReplaceAllString(line, "${1}0000${2}${3}")
		case inHeader && strings.HasPrefix(line, "index "):
			continue
		case strings.HasPrefix(line, "@@ "):
			inHeader = false
			continue
		case inHeader && line == "GIT binary patch":
			inHeader = false
		case inHeader && (strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ")):
			line = migrationPathPattern.ReplaceAllString(line, "${1}0000${2}${3}")
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	if out.Len() == 0 {
		return ""
	}
	return domain.SHA256Hex([]byte(out.String()))
}

// ManifestPatchIdentity identifies a multi-repository delivery from its per-repository patch identities.
func ManifestPatchIdentity(patches map[domain.ID]domain.Hash) domain.Hash {
	if len(patches) == 0 {
		return ""
	}
	ids := make([]domain.ID, 0, len(patches))
	for id := range patches {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var out strings.Builder
	for _, id := range ids {
		if !domain.ValidDigest(patches[id]) {
			return ""
		}
		out.WriteString(string(id))
		out.WriteByte('=')
		out.WriteString(string(patches[id]))
		out.WriteByte('\n')
	}
	return domain.SHA256Hex([]byte(out.String()))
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
	fullArgs := gitDirectoryArgs(dir)
	if ctx.Value(noAutoMaintenanceKey{}) != nil {
		fullArgs = append(fullArgs, "-c", "maintenance.auto=false", "-c", "gc.auto=0")
	}
	cmd := exec.CommandContext(ctx, "git", append(fullArgs, args...)...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "TEUET_REF_PERMIT=") ||
			strings.HasPrefix(entry, "TEUET_HOOK_")
	})
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, CommandEnv(ctx)...)
	return cmd
}

type noAutoMaintenanceKey struct{}

// WithoutAutoMaintenance keeps Git commands from starting maintenance that can
// outlive the operation and write into a checkout being removed.
func WithoutAutoMaintenance(ctx context.Context) context.Context {
	return context.WithValue(ctx, noAutoMaintenanceKey{}, true)
}

type tempDirKey struct{}

// WithTempDir makes dir the temporary directory of the work done with ctx (SPEC §9.11).
func WithTempDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, tempDirKey{}, dir)
}

// TempDir returns the directory set by WithTempDir, or "", which means the system's own.
func TempDir(ctx context.Context) string {
	dir, _ := ctx.Value(tempDirKey{}).(string)
	return dir
}

type markKey struct{}

// WithMark gives every command started with ctx the environment entry that marks the processes of
// a run (SPEC §9.11).
func WithMark(ctx context.Context, entry string) context.Context {
	return context.WithValue(ctx, markKey{}, entry)
}

// CommandEnv is what a command of the run of ctx gets in its environment: TempDir and the mark.
// It is empty outside a run.
func CommandEnv(ctx context.Context) []string {
	var env []string
	if dir := TempDir(ctx); dir != "" {
		env = append(env, tempEnv(dir)...)
	}
	if entry, _ := ctx.Value(markKey{}).(string); entry != "" {
		env = append(env, entry)
	}
	return env
}
