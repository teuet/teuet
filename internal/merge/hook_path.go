package merge

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

const (
	referenceHook     = "reference-transaction"
	originalHooksPath = "teuet.originalHooksPath"
	forwardMarker     = "# teuet:forward-hooks"
)

// The forwarding code runs in the directory Git selected for the hook. In an
// ordinary checkout this is the worktree root, including for linked worktrees.
const forwardHook = forwardMarker + `
if [ "${TEUET_HOOK_CONFIG:-}" = inherit ]; then
    unset GIT_CONFIG_GLOBAL GIT_CONFIG_SYSTEM GIT_CONFIG_NOSYSTEM
    [ "${TEUET_HOOK_GIT_CONFIG_GLOBAL+x}" ] && export GIT_CONFIG_GLOBAL="$TEUET_HOOK_GIT_CONFIG_GLOBAL"
    [ "${TEUET_HOOK_GIT_CONFIG_SYSTEM+x}" ] && export GIT_CONFIG_SYSTEM="$TEUET_HOOK_GIT_CONFIG_SYSTEM"
    [ "${TEUET_HOOK_GIT_CONFIG_NOSYSTEM+x}" ] && export GIT_CONFIG_NOSYSTEM="$TEUET_HOOK_GIT_CONFIG_NOSYSTEM"
fi
# Keep Git's includeIf and XDG precedence, including conditions that
# depend on the current repository.
entries=$(git config --show-scope --path --get-regexp '^(core\.hookspath|teuet\.originalhookspath)$') || exit 1
tab='	'
dir="${0%/*/*}/hooks"
saved=no
while IFS= read -r entry; do
    case "$entry" in
        local"$tab"teuet.originalhookspath\ *) dir=${entry#* }; saved=yes ;;
        system"$tab"core.hookspath\ *|global"$tab"core.hookspath\ *)
            [ "$saved" = yes ] || dir=${entry#* } ;;
        local"$tab"*|worktree"$tab"*|command"$tab"*|system"$tab"*|global"$tab"*) ;;
        *) echo "teuet: cannot forward a multiline core.hooksPath" >&2; exit 1 ;;
    esac
done <<EOF
$entries
EOF
` + normalizeHookDirectory + `case "$dir" in
    ` + hookAbsolutePattern + `|'') ;;
    *) dir="./$dir" ;;
esac
hook="$dir/${0##*/}"
if [ -x "$hook" ] && [ ! -d "$hook" ]; then
    if [ "$hook" -ef "$0" ]; then
        echo "teuet: $hook points back to the forwarding hook; choose a different core.hooksPath" >&2
        exit 1
    fi
    exec "$hook" "$@"
fi
`

// Git's built-in hook names. push-to-checkout is presence-sensitive: Git uses
// its built-in checkout procedure when the hook is absent.
var forwardedHooks = strings.Fields(`
applypatch-msg pre-applypatch post-applypatch pre-commit pre-merge-commit
prepare-commit-msg commit-msg post-commit pre-rebase post-checkout post-merge
pre-push pre-receive update proc-receive post-receive post-update pre-auto-gc
post-rewrite sendemail-validate fsmonitor-watchman p4-changelist
p4-prepare-changelist p4-post-changelist p4-pre-submit post-index-change
`)

var ErrUnprotectedRepository = errors.New("repository protection could not be verified")

var hookInstallMu sync.Mutex

// RepositoryHooksInForce reports the effective hook directory and whether it
// matches a directory used by teuet. It does not inspect or exercise the hooks.
func RepositoryHooksInForce(ctx context.Context, root string) (path string, managed bool, err error) {
	out, err := runHookGit(ctx, root, "rev-parse", "--git-path", "hooks", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", false, err
	}
	path, common, ok := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	if !ok || !filepath.IsAbs(common) || strings.Contains(common, "\n") {
		return "", false, errors.New("cannot identify the effective Git hooks directory")
	}
	defaultDir := filepath.Join(common, "hooks")
	if filepath.IsAbs(path) {
		return path, samePath(path, defaultDir) || samePath(path, filepath.ToSlash(filepath.Join(common, "teuet-hooks"))), nil
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return path, false, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return path, false, err
	}
	relativeDefault, err := filepath.Rel(root, defaultDir)
	return path, samePath(path, relativeDefault), err
}

// ProtectRepository installs and verifies protection using the user's Git configuration.
func ProtectRepository(ctx context.Context, root string) error {
	_, _, err := repositoryProtection(ctx, root, true)
	return err
}

// CheckRepositoryProtection verifies the hooks in use without installing them.
func CheckRepositoryProtection(ctx context.Context, root string) error {
	_, _, err := repositoryProtection(ctx, root, false)
	return err
}

func repositoryProtection(ctx context.Context, root string, install bool) (common, dir string, err error) {
	defer func() {
		if err != nil && ctx.Err() == nil {
			err = fmt.Errorf("%w: %w; repair with `teuet repo add --path %s`", ErrUnprotectedRepository, err, hookQuote(root))
		}
	}()
	layout, err := RunGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	common, root, _ = strings.Cut(strings.TrimSuffix(layout, "\n"), "\n")
	if !filepath.IsAbs(common) || !filepath.IsAbs(root) || strings.Contains(root, "\n") {
		return "", "", errors.New("cannot identify the checkout and common Git directory")
	}
	if install {
		hookInstallMu.Lock()
		dir, err = configureRepositoryHooks(ctx, root, common, true)
		hookInstallMu.Unlock()
		if err != nil {
			return "", "", err
		}
	} else {
		_, err = configureRepositoryHooks(ctx, root, common, false)
	}
	return common, dir, errors.Join(err, probeProtection(ctx, root, common))
}

// The only inherited Git variables here concern configuration. Repository,
// object database and index redirections, and an inherited permit, stay out.
func hookGitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := localGitCommand(ctx, root, args...)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT":
			cmd.Env = append(cmd.Env, entry)
		default:
			if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
	}
	return cmd
}

func runHookGit(ctx context.Context, root string, args ...string) (string, error) {
	return runGitCommand(ctx, func() *exec.Cmd {
		return hookGitCommand(ctx, root, args...)
	}, args)
}

func forwardHookEnv(permit string) []string {
	env := []string{permit, "TEUET_HOOK_CONFIG=inherit"}
	for _, key := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, "TEUET_HOOK_"+key+"="+value)
		}
	}
	return env
}

type hookConfig struct {
	scope, origin, key, value string
}

func readHookConfig(ctx context.Context, root string) ([]hookConfig, error) {
	args := []string{"config", "--null", "--show-scope", "--show-origin", "--get-regexp",
		"^(core\\.hookspath|teuet\\.originalhookspath|extensions\\.worktreeconfig|receive\\.denycurrentbranch)$"}
	out, err := runHookGit(ctx, root, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var config []hookConfig
	for i := 0; i+2 < len(fields); i += 3 {
		key, value, _ := strings.Cut(fields[i+2], "\n")
		config = append(config, hookConfig{fields[i], fields[i+1], key, value})
	}
	return config, nil
}

func configureRepositoryHooks(ctx context.Context, root, common string, install bool) (string, error) {
	config, err := readHookConfig(ctx, root)
	if err != nil {
		return "", err
	}
	defaultDir := filepath.Join(common, "hooks")
	managed := filepath.ToSlash(filepath.Join(common, "teuet-hooks"))
	var local, inherited, saved *hookConfig
	var worktreeConfig, updateInstead bool
	for _, cfg := range config {
		switch cfg.key {
		case "receive.denycurrentbranch":
			updateInstead = strings.EqualFold(cfg.value, "updateInstead")
		case "extensions.worktreeconfig":
			worktreeConfig = !strings.EqualFold(cfg.value, "false") && cfg.value != "0"
		case "teuet.originalhookspath":
			if cfg.scope == "local" {
				if saved != nil || !inCommonConfig(cfg.origin, root, common) {
					return "", fmt.Errorf("inspect %s: teuet.originalHooksPath must have one value in the common Git config; run `git config --file %s --edit`", cfg.origin, hookQuote(strings.TrimPrefix(cfg.origin, "file:")))
				}
				saved = &cfg
			}
		case "core.hookspath":
			switch cfg.scope {
			case "global", "system":
				inherited = &cfg
			case "local":
				if local != nil || !inCommonConfig(cfg.origin, root, common) {
					return "", fmt.Errorf("core.hooksPath %q comes from multiple entries or an included file (%s); consolidate it into one entry in %s with `git config --file %s --edit`", cfg.value, cfg.origin, filepath.Join(common, "config"), hookQuote(strings.TrimPrefix(cfg.origin, "file:")))
				}
				local = &cfg
			case "worktree":
				return "", worktreeHookError(cfg)
			default:
				return "", fmt.Errorf("core.hooksPath %q is set by %s; remove that override (for environment overrides, run `unset GIT_CONFIG_COUNT GIT_CONFIG_PARAMETERS`) or move its value into repository configuration with `git config --local core.hooksPath %s`", cfg.value, cfg.origin, hookQuote(cfg.value))
			}
		}
	}

	original := inherited
	if local != nil {
		if !samePath(local.value, managed) {
			original = local
		} else if saved != nil {
			original = saved
		}
	}
	custom := original != nil || local != nil
	roots := []string{root, common}
	if worktreeConfig || original != nil && original.value != "" && !filepath.IsAbs(original.value) {
		list, err := RunGit(ctx, root, "worktree", "list", "--porcelain")
		if err != nil {
			return "", err
		}
		for record := range strings.SplitSeq(list, "\n") {
			path, ok := strings.CutPrefix(record, "worktree ")
			if ok && strings.HasPrefix(path, `"`) {
				path, err = strconv.Unquote(path)
				if err != nil {
					return "", err
				}
			}
			if !ok || samePath(path, root) || samePath(path, common) {
				continue
			}
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				continue // stale worktree registration
			}
			if worktreeConfig {
				settings, err := readHookConfig(ctx, path)
				if err != nil {
					return "", err
				}
				for _, cfg := range settings {
					if cfg.scope == "worktree" && cfg.key == "core.hookspath" {
						return "", worktreeHookError(cfg)
					}
				}
			}
			roots = append(roots, path)
		}
	}
	if !custom {
		if !install {
			return defaultDir, nil
		}
		return defaultDir, installDefaultHook(filepath.Join(defaultDir, referenceHook))
	}
	if updateInstead {
		return "", errors.New("receive.denyCurrentBranch=updateInstead depends on the presence of push-to-checkout; use `git config --local receive.denyCurrentBranch refuse` and push to a separate checkout")
	}

	dirs := map[string]bool{defaultDir: true}
	if original != nil {
		value := original.value
		if strings.Contains(value, "\n") || strings.Contains(managed, "\n") {
			return "", errors.New("cannot forward a multiline core.hooksPath; choose a single-line path with `git config --local core.hooksPath <directory>`")
		}
		if strings.HasPrefix(value, "~") || strings.HasPrefix(value, "%(prefix)") {
			path, err := runHookGit(ctx, root, "-c", "teuet.expandHookPath="+value, "config", "--path", "--null", "--get", "teuet.expandHookPath")
			if err != nil {
				return "", err
			}
			value = strings.TrimSuffix(path, "\x00")
		}
		if value == "" {
			value = "/" // Git appends /<hook> to the configured value.
		}
		for _, checkout := range roots {
			path := value
			if !filepath.IsAbs(path) {
				path = checkout + "/" + path
			}
			resolved, _ := filepath.EvalSymlinks(path)
			if samePath(path, managed) || resolved != "" && samePath(resolved, managed) {
				return "", fmt.Errorf("user core.hooksPath %q points back to %s; select a different path with `git config --local core.hooksPath <directory>`", original.value, managed)
			}
			dirs[path] = true
		}
	}
	if !install {
		return managed, nil
	}
	if err := installForwarders(managed); err != nil {
		return "", err
	}
	for path := range dirs {
		if err := restoreLegacyHook(path + "/" + referenceHook); err != nil {
			return "", err
		}
	}
	if local != nil && samePath(local.value, managed) {
		return managed, nil
	}
	if local != nil && (saved == nil || local.value != saved.value) {
		if _, err := RunGit(ctx, root, "config", "--local", originalHooksPath, local.value); err != nil {
			return "", err
		}
		msg, _ := domain.RedactText(fmt.Sprintf("teuet: preserving core.hooksPath %q in %s", local.value, root))
		slog.Info(msg)
	}
	_, err = RunGit(ctx, root, "config", "--local", "core.hooksPath", managed)
	return managed, err
}

func inCommonConfig(origin, root, common string) bool {
	path := strings.TrimPrefix(origin, "file:")
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	return samePath(path, filepath.Join(common, "config"))
}

func worktreeHookError(cfg hookConfig) error {
	return fmt.Errorf("worktree core.hooksPath %q in %s overrides repository protection; remove it with `git config --file %s --unset-all core.hooksPath` or move it to the shared config with `git config --local core.hooksPath %s` before removing it",
		cfg.value, cfg.origin, hookQuote(strings.TrimPrefix(cfg.origin, "file:")), hookQuote(cfg.value))
}

func installForwarders(dir string) error {
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return fmt.Errorf("inspect %s: teuet's hooks directory must be a real directory", dir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	bodies := make(map[string]string, len(forwardedHooks)+1)
	for _, name := range forwardedHooks {
		bodies[name] = "#!/bin/sh\n" + forwardHook
	}
	bodies[referenceHook] = referenceTransaction + "printf '%s' \"$updates\" | (\n" + forwardHook + ")\n"
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".teuet-hook-") {
			continue // an interrupted atomic write
		}
		path := filepath.Join(dir, name)
		body, expected := bodies[name]
		if !expected || !entry.Type().IsRegular() {
			return fmt.Errorf("inspect %s: it is not a teuet forwarding hook", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(data), "\n"+forwardMarker+"\n") {
			return fmt.Errorf("inspect %s: it is not a teuet forwarding hook", path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if string(data) == body && hookExecutable(info) {
			delete(bodies, name)
		}
	}
	for name, body := range bodies {
		if err := writeHook(filepath.Join(dir, name), body); err != nil {
			return err
		}
	}
	return nil
}

func restoreLegacyHook(path string) error {
	backup := path + ".teuet-original"
	backupInfo, backupErr := os.Lstat(backup)
	hookInfo, err := os.Lstat(path)
	if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, os.ErrNotExist) && errors.Is(backupErr, os.ErrNotExist) {
		return nil
	}
	uncertain := fmt.Errorf("inspect %s and %s before retrying; teuet cannot identify the installed hook and its backup safely", path, backup)
	if err != nil || backupErr != nil && !errors.Is(backupErr, os.ErrNotExist) {
		return uncertain
	}
	if !hookInfo.Mode().IsRegular() {
		if hookInfo.Mode()&os.ModeSymlink != 0 && backupInfo == nil {
			target, err := os.Stat(path)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err == nil && target.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				if err == nil && !ownHook(data) {
					return nil
				}
			}
		}
		return uncertain
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.Contains(string(data), "\n"+forwardMarker+"\n") {
		return uncertain
	}
	if !ownHook(data) {
		if backupInfo != nil {
			return uncertain
		}
		return nil
	}
	if backupInfo != nil {
		if !backupInfo.Mode().IsRegular() {
			return uncertain
		}
		data, err := os.ReadFile(backup)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "\n"+forwardMarker+"\n") {
			return uncertain
		}
		if !ownHook(data) {
			return cas.RetrySharing(func() error { return os.Rename(backup, path) })
		}
		if err := os.Remove(backup); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func probeProtection(ctx context.Context, root, common string) error {
	oid, err := resolveRef(ctx, root, "HEAD^{commit}")
	if err != nil {
		// An unborn checkout still needs a valid branch target to exercise the
		// hook. Repeated checks reuse the same unreferenced empty commit.
		tree, err := RunGitInput(ctx, root, strings.NewReader(""), "hash-object", "-w", "-t", "tree", "--stdin")
		if err != nil {
			return err
		}
		commit := "tree " + tree + "author teuet <teuet@example.invalid> 1 +0000\ncommitter teuet <teuet@example.invalid> 1 +0000\n\nCheck branch protection\n"
		hash, err := RunGitInput(ctx, root, strings.NewReader(commit), "hash-object", "-w", "-t", "commit", "--stdin")
		if err != nil {
			return err
		}
		oid = strings.TrimSpace(hash)
	}
	for _, cwd := range []string{root, common} {
		ref := "refs/heads/teuet-probe-" + rand.Text()
		_, _, err := runCommand(ctx, func() *exec.Cmd {
			return hookGitCommand(ctx, cwd, "update-ref", "--no-deref", ref, oid, strings.Repeat("0", len(oid)))
		}, false)
		var rejected *exec.ExitError
		if errors.As(err, &rejected) && strings.Contains(string(rejected.Stderr), "teuet: "+ref+" is protected;") {
			continue
		}
		// Hook output stays local, just as it does for a real protected transaction.
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("Git in %q did not report a rejection by teuet's hook: %w", cwd, err)
		}
		if err == nil || ctx.Err() != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_, deleteErr := RunGit(cleanup, common, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", "-d", ref, oid)
			if err == nil {
				path, _ := runHookGit(cleanup, cwd, "rev-parse", "--path-format=absolute", "--git-path", "hooks/"+referenceHook)
				err = fmt.Errorf("Git accepted the protection probe with hook path %q", strings.TrimSuffix(path, "\n"))
			}
			cancel()
			err = errors.Join(err, deleteErr)
		}
		return fmt.Errorf("protection probe in %q: %w", cwd, err)
	}
	return nil
}

func hookQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
