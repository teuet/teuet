package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const windowsDLLInitMaxRetries = 3

// IsWindowsDLLInitFailure reports whether code is Windows STATUS_DLL_INIT_FAILED (0xC0000142).
func IsWindowsDLLInitFailure(goos string, code int) bool {
	status := uint32(0xc0000142)
	return goos == "windows" && code == int(status)
}

// WindowsDLLInitRetryPause waits with a short growing pause before retrying a
// Windows DLL initialization failure, returning ctx.Err() if cancelled.
func WindowsDLLInitRetryPause(ctx context.Context, attempt int) error {
	timer := time.NewTimer(50 * time.Millisecond << attempt)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var isGitDLLInitFailure = func(code int) bool {
	return IsWindowsDLLInitFailure(runtime.GOOS, code)
}

func isGitDLLInitExit(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && isGitDLLInitFailure(exit.ExitCode())
}

// RunGitCombined runs the Git command returned by build and returns its combined
// stdout and stderr, retrying silent Windows DLL initialization failures (0xC0000142).
func RunGitCombined(ctx context.Context, build func() *exec.Cmd) ([]byte, error) {
	out, _, err := runCommand(ctx, build, true)
	return out, err
}

// RunGitOutput runs the Git command returned by build and returns its stdout,
// retrying silent Windows DLL initialization failures (0xC0000142).
func RunGitOutput(ctx context.Context, build func() *exec.Cmd) ([]byte, error) {
	out, _, err := runCommand(ctx, build, false)
	return out, err
}

func runCommand(ctx context.Context, build func() *exec.Cmd, combined bool) (stdout, stderr []byte, err error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		cmd := build()
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		if combined {
			cmd.Stderr = &outBuf
		} else {
			cmd.Stderr = &errBuf
		}
		err = cmd.Run()
		ObserveProcess(ctx, cmd.ProcessState, ctx.Err() != nil)
		stdout, stderr = outBuf.Bytes(), errBuf.Bytes()
		var exit *exec.ExitError
		if !combined && errors.As(err, &exit) {
			exit.Stderr = stderr
		}
		if err == nil || len(stdout) > 0 || len(stderr) > 0 || ctx.Err() != nil || !isGitDLLInitExit(err) {
			return stdout, stderr, err
		}
		if attempt == windowsDLLInitMaxRetries {
			return nil, nil, fmt.Errorf("%w: Windows could not start git (0xC0000142): %w", ErrEnvironment, err)
		}
		if pauseErr := WindowsDLLInitRetryPause(ctx, attempt); pauseErr != nil {
			return nil, nil, pauseErr
		}
	}
}

// RunGit runs a local Git command with caller Git configuration isolated.
// It returns stdout verbatim so porcelain status columns are preserved.
func RunGit(ctx context.Context, dir string, args ...string) (string, error) {
	return RunGitInput(ctx, dir, nil, args...)
}

// ConfiguredGitIdent reads a Git author or committer ident without guessing missing values.
func ConfiguredGitIdent(ctx context.Context, dir, ident string) (string, error) {
	return runHookGit(ctx, dir, "-c", "user.useConfigOnly=true", "var", ident)
}

// RunGitInput uses the same isolated Git environment with an optional standard input.
func RunGitInput(ctx context.Context, dir string, input io.Reader, args ...string) (string, error) {
	var stdinBytes []byte
	if input != nil {
		var err error
		stdinBytes, err = io.ReadAll(input)
		if err != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
	}
	return runGitCommand(ctx, func() *exec.Cmd {
		cmd := gitCommand(ctx, dir, nil, args...)
		if input != nil {
			cmd.Stdin = bytes.NewReader(stdinBytes)
		}
		return cmd
	}, args)
}

// RunGitEnv runs a local Git command with extra environment variables (e.g.
// GIT_INDEX_FILE, to build a tree off a scratch index without touching the worktree)
// added on top of the same isolated Git environment as RunGit.
func RunGitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return runGitCommand(ctx, func() *exec.Cmd {
		return gitCommand(ctx, dir, env, args...)
	}, args)
}

func runGitCommand(ctx context.Context, build func() *exec.Cmd, args []string) (string, error) {
	out, _, err := runCommand(ctx, build, false)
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

// GitCommonDir resolves the common Git directory relative to the given worktree.
func GitCommonDir(ctx context.Context, root string) (string, error) {
	raw, err := RunGit(ctx, root, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir := strings.TrimSpace(raw)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(root, commonDir)
	}
	return commonDir, nil
}

func resolveRef(ctx context.Context, root, ref string) (string, error) {
	oid, err := RunGit(ctx, root, "rev-parse", "--verify", "--end-of-options", ref)
	return strings.TrimSpace(oid), err
}

func gitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := localGitCommand(ctx, dir, args...)
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	if ctx.Value(checkoutFallbackKey{}) != nil {
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}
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

type commandEnvKey struct{}

// WithCommandEnv gives commands started with ctx additional environment entries.
func WithCommandEnv(ctx context.Context, entries ...string) context.Context {
	return context.WithValue(ctx, commandEnvKey{}, entries)
}

// CommandEnv returns a run command’s temporary directory and environment entries.
// It is empty outside a run.
func CommandEnv(ctx context.Context) []string {
	var env []string
	if dir := TempDir(ctx); dir != "" {
		env = append(env, tempEnv(dir)...)
	}
	entries, _ := ctx.Value(commandEnvKey{}).([]string)
	return append(env, entries...)
}
