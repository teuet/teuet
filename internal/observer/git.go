package observer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

const branchPrefix = "refs/heads/"

type gitObserver struct {
	casRoot string
}

func (*gitObserver) Discover(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", errors.New("empty Git checkout path")
	}
	top, err := gitPath(ctx, path, "--show-toplevel")
	if err != nil {
		return "", err
	}
	common, err := gitPath(ctx, top, "--git-common-dir")
	if err != nil {
		return "", err
	}
	local, err := gitPath(ctx, top, "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	if local == common {
		return top, nil
	}

	// A linked checkout shares refs with the primary checkout but has its own HEAD.
	primary := filepath.Dir(common)
	primaryTop, err := gitPath(ctx, primary, "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("locate primary Git checkout: %w", err)
	}
	if primaryTop != primary {
		return "", errors.New("cannot locate the primary Git checkout")
	}
	primaryGitDir, err := gitPath(ctx, primary, "--absolute-git-dir")
	if err != nil {
		return "", fmt.Errorf("locate primary Git directory: %w", err)
	}
	if primaryGitDir != common {
		return "", errors.New("cannot locate the primary Git checkout")
	}
	return primary, nil
}

func (g *gitObserver) registeredRoot(ctx context.Context, root string) (string, error) {
	primary, err := g.Discover(ctx, root)
	if err != nil {
		return "", err
	}
	abs, err := canonicalPath(root)
	if err != nil {
		return "", err
	}
	if primary != abs {
		return "", errors.New("registered path is no longer the primary Git checkout")
	}
	return primary, nil
}

func (g *gitObserver) ResolveRef(ctx context.Context, root, ref string) (string, error) {
	root, err := g.registeredRoot(ctx, root)
	if err != nil {
		return "", err
	}
	if ref != "HEAD" {
		if !strings.HasPrefix(ref, branchPrefix) {
			return "", errors.New("expected HEAD or a full local branch ref")
		}
		if _, err := runGit(ctx, root, "", "check-ref-format", ref); err != nil {
			return "", err
		}
	}
	tips, err := branchTips(ctx, root)
	if err != nil {
		return "", err
	}
	if ref == "HEAD" {
		oid, _, err := primaryHead(ctx, root, tips)
		return oid, err
	}
	return tips[ref], nil
}

func branchTips(ctx context.Context, root string) (map[string]string, error) {
	out, err := runGit(ctx, root, "", "for-each-ref", "--format=%(objectname) %(objecttype) %(refname)", branchPrefix)
	if err != nil {
		return nil, err
	}
	tips := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		oid, rest, _ := strings.Cut(line, " ")
		kind, ref, _ := strings.Cut(rest, " ")
		if !domain.ValidOID(oid) || kind != "commit" || !strings.HasPrefix(ref, branchPrefix) {
			return nil, errors.New("local Git branch does not name a commit")
		}
		tips[ref] = oid
	}
	return tips, nil
}

func primaryHead(ctx context.Context, root string, branches map[string]string) (oid string, detached bool, err error) {
	out, err := runGit(ctx, root, "", "symbolic-ref", "--quiet", "HEAD")
	if err == nil {
		ref := strings.TrimSuffix(out, "\n")
		if !strings.HasPrefix(ref, branchPrefix) {
			return "", false, errors.New("primary HEAD does not name a local branch")
		}
		return branches[ref], false, nil
	}
	if !gitExited(err, 1) {
		return "", false, err
	}
	oid, err = resolveCommit(ctx, root, "HEAD")
	return oid, true, err
}

func resolveCommit(ctx context.Context, root, ref string) (string, error) {
	out, err := runGit(ctx, root, "", "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSuffix(out, "\n")
	if !domain.ValidOID(oid) {
		return "", errors.New("Git returned an invalid commit ID")
	}
	return oid, nil
}

func CommonDir(ctx context.Context, root string) (string, error) {
	return gitPath(ctx, root, "--git-common-dir")
}

func Origin(ctx context.Context, root string) string {
	raw, _ := runGit(ctx, root, "", "config", "--get", "remote.origin.url")
	return strings.TrimSuffix(raw, "\n")
}

func OriginKey(raw string) string {
	if !strings.Contains(raw, "://") {
		host, path, ok := strings.Cut(raw, ":")
		if !ok || strings.ContainsAny(host, "/\\") || len(host) <= 1 {
			return ""
		}
		raw = "ssh://" + host + "/" + path
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Scheme == "file" {
		return ""
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if port != "" && port != map[string]string{"https": "443", "http": "80", "ssh": "22", "git": "9418"}[u.Scheme] {
		host = net.JoinHostPort(host, port)
	}
	path := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
	if path == "" || path == "/" {
		return ""
	}
	return host + path
}

func gitPath(ctx context.Context, dir, option string) (string, error) {
	out, err := runGit(ctx, dir, "", "rev-parse", "--path-format=absolute", option)
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(out, "\n")
	if !filepath.IsAbs(path) {
		return "", errors.New("Git returned a non-absolute checkout path")
	}
	return canonicalPath(path)
}

func canonicalPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func runGit(ctx context.Context, root, input string, args ...string) (string, error) {
	options := []string{"--no-pager", "-c", "advice.graftFileDeprecated=false", "-C", root}
	cmd := exec.CommandContext(ctx, "git", append(options, args...)...)
	// Caller Git variables can redirect the repository or alter the visible history.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "GIT_") })
	cmd.Env = append(cmd.Env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_GRAFT_FILE="+os.DevNull,
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_ALLOW_PROTOCOL=",
		"GIT_TERMINAL_PROMPT=0",
	)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stderr = io.Discard
	var refDiagnostics strings.Builder
	if args[0] == "for-each-ref" {
		cmd.Stderr = &refDiagnostics
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	if refDiagnostics.Len() > 0 {
		// for-each-ref can warn and omit unreadable refs while exiting successfully.
		return "", errors.New("Git reported an incomplete local ref listing")
	}
	return string(out), nil
}

func gitExited(err error, code int) bool {
	var status *exec.ExitError
	return errors.As(err, &status) && status.ExitCode() == code
}
