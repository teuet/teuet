package merge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/teuet/teuet/internal/domain"
)

// SharedTarget identifies a shared Git branch ("git=<URL>#<branch>").
type SharedTarget struct {
	URL    string
	Branch string
}

type sharedTargetKey struct{}
type pendingOIDKey struct{}

// WithSharedTarget attaches a shared Git remote target to ctx for merge operations.
func WithSharedTarget(ctx context.Context, target SharedTarget) context.Context {
	return context.WithValue(ctx, sharedTargetKey{}, target)
}

// SharedTargetFrom returns the shared Git target on ctx, if any.
func SharedTargetFrom(ctx context.Context) (SharedTarget, bool) {
	t, ok := ctx.Value(sharedTargetKey{}).(SharedTarget)
	return t, ok && t.URL != "" && t.Branch != ""
}

// WithPendingOID attaches the commit OID L0 recorded for an in-flight push so QueryOpID
// can ask whether the shared branch contains it.
func WithPendingOID(ctx context.Context, oid string) context.Context {
	if !domain.ValidOID(oid) {
		return ctx
	}
	return context.WithValue(ctx, pendingOIDKey{}, oid)
}

// PendingOIDFrom returns the pending commit OID attached to ctx, if any.
func PendingOIDFrom(ctx context.Context) string {
	oid, _ := ctx.Value(pendingOIDKey{}).(string)
	return oid
}

// sshOptions keep SSH from asking, and from staying behind as the shared connection of other
// runs: the processes of a run are stopped when it ends.
const sshOptions = " -o BatchMode=yes -o ControlMaster=no"

func sshBatchCommand(ctx context.Context, root string) string {
	if cmd := strings.TrimSpace(os.Getenv("GIT_SSH_COMMAND")); cmd != "" {
		return insertSSHBatchMode(cmd)
	}
	if out, err := runHookGit(ctx, root, "config", "--get", "core.sshCommand"); err == nil {
		if cmd := strings.TrimSpace(out); cmd != "" {
			return insertSSHBatchMode(cmd)
		}
	}
	if sshBin := strings.TrimSpace(os.Getenv("GIT_SSH")); sshBin != "" {
		return hookQuote(sshBin) + sshOptions
	}
	return "ssh" + sshOptions
}

// insertSSHBatchMode places "-o BatchMode=yes" directly after the SSH program word,
// before any user options, so BatchMode=yes wins over any later BatchMode option.
func insertSSHBatchMode(cmd string) string {
	i := 0
	for {
		for i < len(cmd) && (cmd[i] == ' ' || cmd[i] == '\t') {
			i++
		}
		start := i
		inSingle, inDouble, escaped := false, false, false
		for i < len(cmd) {
			c := cmd[i]
			switch {
			case escaped:
				escaped = false
			case inSingle:
				if c == '\'' {
					inSingle = false
				}
			case inDouble:
				if c == '\\' {
					escaped = true
				} else if c == '"' {
					inDouble = false
				}
			case c == '\\':
				escaped = true
			case c == '\'':
				inSingle = true
			case c == '"':
				inDouble = true
			case c == ' ' || c == '\t':
				goto wordEnd
			}
			i++
		}
	wordEnd:
		if i < len(cmd) && isShellEnvAssignment(cmd[start:i]) {
			continue
		}
		if i >= len(cmd) {
			return cmd + sshOptions
		}
		return cmd[:i] + sshOptions + cmd[i:]
	}
}

func isShellEnvAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	if !ok || name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

type urlRewriteRule struct {
	base   string
	prefix string
}

func rewriteURL(rawURL string, rules []urlRewriteRule) (string, bool) {
	bestLen := -1
	var best urlRewriteRule
	for _, r := range rules {
		if strings.HasPrefix(rawURL, r.prefix) && len(r.prefix) > bestLen {
			bestLen = len(r.prefix)
			best = r
		}
	}
	if bestLen < 0 {
		return rawURL, false
	}
	return best.base + rawURL[bestLen:], true
}

func checkRemoteURLConsistency(ctx context.Context, root, rawURL string) error {
	out, err := runHookGit(ctx, root, "config", "--null", "--get-regexp", `^url\..*\.(push)?insteadof$`)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
			return nil
		}
		return fmt.Errorf("%w: read Git URL rewrite configuration: %w", ErrEnvironment, err)
	}
	var fetchRules, pushRules []urlRewriteRule
	for entry := range strings.SplitSeq(out, "\x00") {
		if entry == "" {
			continue
		}
		key, prefix, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		if rest, ok := strings.CutPrefix(key, "url."); ok {
			if base, ok := strings.CutSuffix(rest, ".pushinsteadof"); ok {
				pushRules = append(pushRules, urlRewriteRule{base: base, prefix: prefix})
			} else if base, ok := strings.CutSuffix(rest, ".insteadof"); ok {
				fetchRules = append(fetchRules, urlRewriteRule{base: base, prefix: prefix})
			}
		}
	}
	fetchURL, _ := rewriteURL(rawURL, fetchRules)
	pushURL, matchedPush := rewriteURL(rawURL, pushRules)
	if !matchedPush {
		pushURL = fetchURL
	}
	if fetchURL != pushURL {
		redactedURL, _ := domain.RedactText(rawURL)
		redactedFetch, _ := domain.RedactText(fetchURL)
		redactedPush, _ := domain.RedactText(pushURL)
		return fmt.Errorf("%w: Git configuration rewrites fetch (%s) and push (%s) for %s to different destinations (pushInsteadOf)", ErrEnvironment, redactedFetch, redactedPush, redactedURL)
	}
	return nil
}

func remoteGitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	fullArgs := append([]string{"-c", "core.askPass="}, args...)
	cmd := hookGitCommand(ctx, root, fullArgs...)
	cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "GIT_ASKPASS" || key == "SSH_ASKPASS" || key == "SSH_ASKPASS_REQUIRE"
	})
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_SSL_CAINFO", "GIT_SSL_CAPATH":
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+sshBatchCommand(ctx, root), "GCM_INTERACTIVE=never")
	cmd.Stdin = nil
	return cmd
}

// runRemoteGit is the single entry point for every remote Git command (fetch, ls-remote, push).
// Before running, it checks that Git resolves fetch and push for url to the same destination
// (stopping as ErrEnvironment on pushInsteadOf divergence), and runs non-interactively with
// closed stdin, no terminal prompt, and SSH BatchMode=yes.
func runRemoteGit(ctx context.Context, root, url string, args ...string) (string, string, error) {
	if err := checkRemoteURLConsistency(ctx, root, url); err != nil {
		return "", "", err
	}
	cmd := remoteGitCommand(ctx, root, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

var (
	repositoryPathMu    sync.Mutex
	repositoryPathLocks = map[string]*sync.Mutex{}
)

func lockRepositoryPath(repoRoot string) func() {
	key, err := filepath.Abs(repoRoot)
	if err != nil {
		key = repoRoot
	}
	repositoryPathMu.Lock()
	mu := repositoryPathLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		repositoryPathLocks[key] = mu
	}
	repositoryPathMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func normalizeBranchRef(branch string) string {
	if strings.HasPrefix(branch, "refs/") {
		return branch
	}
	return "refs/heads/" + branch
}

// sharedBranchHead reads the remote tip without updating tracking or local refs.
func sharedBranchHead(ctx context.Context, root string, target SharedTarget) (string, error) {
	ref := normalizeBranchRef(target.Branch)
	out, _, err := runRemoteGit(ctx, root, target.URL, "ls-remote", "--exit-code", "--refs", "--", target.URL, ref)
	if err != nil {
		return "", fmt.Errorf("%w: read shared branch %s: %w", ErrEnvironment, ref, err)
	}
	oid, gotRef, ok := strings.Cut(strings.TrimSpace(out), "\t")
	if !ok || gotRef != ref || !domain.ValidOID(oid) {
		return "", fmt.Errorf("%w: invalid tip for shared branch %s", ErrEnvironment, ref)
	}
	return oid, nil
}

// FetchSharedBranch fetches remoteBranch from url into a private tracking ref, brings
// localRef forward when that is a fast-forward (otherwise leaving it alone with one log
// line), and returns the fetched commit OID and tracking ref.
func FetchSharedBranch(ctx context.Context, repoRoot, url, remoteBranch, localRef string) (oid, trackingRef string, err error) {
	unlock := lockRepositoryPath(repoRoot)
	defer unlock()

	remoteRef := normalizeBranchRef(remoteBranch)
	name := strings.TrimPrefix(cmp.Or(localRef, remoteRef), "refs/heads/")
	trackingRef = "refs/teuet-remote/" + name
	if _, stderr, err := runRemoteGit(ctx, repoRoot, url, "fetch", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--", url, "+"+remoteRef+":"+trackingRef); err != nil {
		if errors.Is(err, ErrEnvironment) {
			return "", "", err
		}
		detail := strings.TrimSpace(stderr)
		if detail != "" {
			return "", "", fmt.Errorf("%w: fetch %s#%s: %w: %s", ErrEnvironment, url, remoteBranch, err, detail)
		}
		return "", "", fmt.Errorf("%w: fetch %s#%s: %w", ErrEnvironment, url, remoteBranch, err)
	}
	oid, err = resolveRef(ctx, repoRoot, trackingRef+"^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("%w: resolve fetched %s#%s: %w", ErrEnvironment, url, remoteBranch, err)
	}
	FastForwardLocalRef(ctx, repoRoot, localRef, oid)
	return oid, trackingRef, nil
}

// FetchSharedInto fetches remoteBranch (or commit OID) from url directly into dstDir
// without modifying any other repository. When targetRef is non-empty, it force-updates
// targetRef in dstDir; otherwise it fetches objects only.
func FetchSharedInto(ctx context.Context, dstDir, url, remoteBranch, targetRef string) error {
	remoteRef := remoteBranch
	if !domain.ValidOID(remoteRef) {
		remoteRef = normalizeBranchRef(remoteRef)
	}
	refspec := remoteRef
	if targetRef != "" {
		refspec = "+" + remoteRef + ":" + targetRef
	}
	if _, stderr, err := runRemoteGit(ctx, dstDir, url, "fetch", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--", url, refspec); err != nil {
		if errors.Is(err, ErrEnvironment) {
			return err
		}
		detail := strings.TrimSpace(stderr)
		if detail != "" {
			return fmt.Errorf("%w: fetch %s#%s: %w: %s", ErrEnvironment, url, remoteBranch, err, detail)
		}
		return fmt.Errorf("%w: fetch %s#%s: %w", ErrEnvironment, url, remoteBranch, err)
	}
	return nil
}

// FastForwardLocalRef brings localRef forward to oid when that is a clean fast-forward;
// otherwise it leaves localRef alone and logs one line.
func FastForwardLocalRef(ctx context.Context, repoRoot, localRef, oid string) {
	if !strings.HasPrefix(localRef, "refs/heads/") || IsFleetBranch(localRef) || !domain.ValidOID(oid) {
		return
	}
	current, err := resolveRef(ctx, repoRoot, localRef+"^{commit}")
	if err != nil || current == oid {
		return
	}
	if _, err := RunGit(ctx, repoRoot, "merge-base", "--is-ancestor", current, oid); err != nil {
		slog.Info("local branch left alone: not a fast-forward", "branch", localRef, "local", current, "shared", oid)
		return
	}
	if err := fastForwardProtectedRef(ctx, repoRoot, localRef, current, oid); err != nil {
		slog.Info("local branch left alone: cannot fast-forward", "branch", localRef, "local", current, "shared", oid, "err", err)
	}
}

// PushSharedBranch pushes newOID fast-forward only (never --force) to url#remoteBranch.
// Explicit flags override user push settings that could widen the push (followTags,
// recurseSubmodules, pushOption) while keeping user credentials and insteadOf.
// On push error, it fetches the shared tip: if newOID is already contained in it, the
// push landed; if the tip moved from oldOID, it returns ErrStaleBase; otherwise an
// unmoved-tip rejection returns ErrRemoteRefused with the redacted remote text, and any
// other failure returns ErrOutcomeUnknown so the caller queries before acting again.
func PushSharedBranch(ctx context.Context, repoRoot, url, remoteBranch, oldOID, newOID, localRef string) error {
	remoteRef := normalizeBranchRef(remoteBranch)
	args := []string{"-c", "push.pushOption=", "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no"}
	if oldOID != "" {
		if !domain.ValidOID(oldOID) || !domain.ValidOID(newOID) {
			return ErrPushRejected
		}
		if _, err := RunGit(ctx, repoRoot, "merge-base", "--is-ancestor", oldOID, newOID); err != nil {
			return ErrPushRejected
		}
		args = append(args, "--force-with-lease="+remoteRef+":"+oldOID)
	}
	stdout, stderr, err := runRemoteGit(ctx, repoRoot, url, append(args, "--", url, newOID+":"+remoteRef)...)
	if err != nil {
		if errors.Is(err, ErrEnvironment) {
			return err
		}
		tipOID, _, fetchErr := FetchSharedBranch(ctx, repoRoot, url, remoteBranch, localRef)
		if fetchErr == nil {
			if contains, known, _ := commitContainedIn(ctx, repoRoot, newOID, tipOID); known && contains {
				return nil
			}
			if oldOID != "" && tipOID != oldOID {
				return ErrStaleBase
			}
			return classifyPushError(stdout, stderr, err, true)
		}
		return classifyPushError(stdout, stderr, err, false)
	}
	FastForwardLocalRef(ctx, repoRoot, localRef, newOID)
	return nil
}

func classifyPushError(stdout, stderr string, err error, tipUnmoved bool) error {
	lowerOut := strings.ToLower(stdout)
	lowerErr := strings.ToLower(stderr)

	for line := range strings.SplitSeq(stdout, "\n") {
		if !strings.HasPrefix(line, "!\t") {
			continue
		}
		low := strings.ToLower(line)
		if strings.Contains(low, "[rejected]") && (strings.Contains(low, "non-fast-forward") || strings.Contains(low, "fetch first") || strings.Contains(low, "stale info")) {
			return ErrStaleBase
		}
		if strings.Contains(low, "[remote rejected]") {
			if !tipUnmoved && (strings.Contains(low, "cannot lock ref") || strings.Contains(low, "failed to update ref") || strings.Contains(lowerErr, "cannot lock ref")) {
				break
			}
			return remoteRefusedError(stdout, stderr, line)
		}
	}
	if strings.Contains(lowerErr, "non-fast-forward") || strings.Contains(lowerErr, "fetch first") ||
		strings.Contains(lowerOut, "non-fast-forward") || strings.Contains(lowerOut, "fetch first") {
		return ErrStaleBase
	}
	if !tipUnmoved && (strings.Contains(lowerErr, "cannot lock ref") || strings.Contains(lowerOut, "cannot lock ref")) {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		msg, _ = domain.RedactText(msg)
		return fmt.Errorf("%w: %s", ErrOutcomeUnknown, msg)
	}
	for _, marker := range []string{
		"remote rejected", "hook declined", "protected branch", "permission denied",
		"permission to ", "authentication failed", "access denied", "not allowed to push",
		"prohibited", "returned error: 403", "returned error: 401", "http 403", "http 401",
	} {
		if strings.Contains(lowerErr, marker) || strings.Contains(lowerOut, marker) {
			return remoteRefusedError(stdout, stderr, "")
		}
	}
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		msg = err.Error()
	}
	msg, _ = domain.RedactText(msg)
	return fmt.Errorf("%w: %s", ErrOutcomeUnknown, msg)
}

func remoteRefusedError(stdout, stderr, porcelainLine string) error {
	var remoteLines []string
	for line := range strings.SplitSeq(stderr, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "remote:"); ok {
			if text := strings.TrimSpace(rest); text != "" {
				remoteLines = append(remoteLines, text)
			}
		}
	}
	msg := strings.Join(remoteLines, "; ")
	if msg == "" {
		msg = strings.TrimSpace(stderr)
	}
	if msg == "" {
		msg = strings.TrimSpace(porcelainLine)
	}
	if msg == "" {
		msg = strings.TrimSpace(stdout)
	}
	msg, _ = domain.RedactText(msg)
	if runes := []rune(msg); len(runes) > 500 {
		msg = string(runes[:500])
	}
	return fmt.Errorf("%w: %s", ErrRemoteRefused, msg)
}

// SharedBranchContains fetches url#remoteBranch (without modifying local branches) and
// reports whether it contains commitOID. known is false when the remote cannot be reached
// or Git fails unexpectedly.
func SharedBranchContains(ctx context.Context, repoRoot, url, remoteBranch, localRef, commitOID string) (contains, known bool, tipOID string, err error) {
	if !domain.ValidOID(commitOID) {
		return false, true, "", nil
	}
	tipOID, _, err = FetchSharedBranch(ctx, repoRoot, url, remoteBranch, "")
	if err != nil {
		return false, false, "", err
	}
	contains, known, err = commitContainedIn(ctx, repoRoot, commitOID, tipOID)
	return contains, known, tipOID, err
}

func commitContainedIn(ctx context.Context, repoRoot, commitOID, tipOID string) (contains, known bool, err error) {
	if tipOID == commitOID {
		return true, true, nil
	}
	if _, err := RunGit(ctx, repoRoot, "cat-file", "-e", commitOID+"^{commit}"); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return false, true, nil
		}
		return false, false, err
	}
	if _, err := RunGit(ctx, repoRoot, "merge-base", "--is-ancestor", commitOID, tipOID); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return false, true, nil
		}
		return false, false, err
	}
	return true, true, nil
}
