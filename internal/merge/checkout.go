package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

// ErrDirtyCheckout means the worktree of a protected branch holds uncommitted changes.
var ErrDirtyCheckout = errors.New("dirty worktree")

// checkedOutWorktree reports the single worktree that has target checked out.
// An empty path means there is nothing to update. A dirty checkout is rejected
// before the ref commit.
func checkedOutWorktree(ctx context.Context, root, target, oldOID, newOID string) (string, error) {
	out, err := RunGit(ctx, root, "for-each-ref", "--format=%(worktreepath)", "--count=1", target)
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(out, "\n")
	if path == "" || oldOID == newOID {
		return "", nil
	}
	worktrees, err := RunGit(ctx, root, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	if strings.Count(worktrees, "\nbranch "+target+"\n") > 1 {
		return "", fmt.Errorf("%w: %s is checked out in multiple worktrees", ErrPushRejected, target)
	}
	status, err := checkoutStatus(ctx, path)
	if err != nil {
		return "", fmt.Errorf("%w: cannot inspect the worktree for %s: %w", ErrPushRejected, target, err)
	}
	if status != "" {
		return "", fmt.Errorf("%w: %s is checked out in a %w", ErrPushRejected, target, ErrDirtyCheckout)
	}
	head, err := RunGit(ctx, path, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || strings.TrimSuffix(head, "\n") != target {
		return "", fmt.Errorf("%w: the worktree for %s changed branches", ErrPushRejected, target)
	}
	if err := checkCheckoutObstructions(ctx, path, oldOID, newOID); err != nil {
		return "", fmt.Errorf("%w: cannot update the worktree for %s: %w", ErrPushRejected, target, err)
	}
	return path, nil
}

func checkoutStatus(ctx context.Context, worktree string) (string, error) {
	return runCheckoutGit(ctx, worktree, "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
}

// A Windows checkout can use Git for Windows' system core.autocrlf setting.
// Inspect and update that checkout with the same configuration as its owner.
func runCheckoutGit(ctx context.Context, path string, args ...string) (string, error) {
	if runtime.GOOS == "windows" {
		return runHookGit(ctx, path, args...)
	}
	return RunGit(ctx, path, args...)
}

// Unlike status, ls-files without exclusion rules also lists ignored files.
// read-tree can overwrite them, including across file/directory replacements.
func checkCheckoutObstructions(ctx context.Context, worktree, oldOID, newOID string) error {
	incoming, err := runCheckoutGit(ctx, worktree, "diff-tree", "-r", "--no-commit-id", "--no-renames",
		"--ignore-submodules=none", "--diff-filter=AT", "--name-only", "-z", oldOID, newOID, "--")
	if err != nil || incoming == "" {
		return err
	}
	local, err := runCheckoutGit(ctx, worktree, "ls-files", "--others", "-z")
	if err != nil || local == "" {
		return err
	}
	ignoreCase, err := runCheckoutGit(ctx, worktree, "config", "--type=bool", "--default=false", "core.ignoreCase")
	if err != nil {
		return err
	}
	if strings.TrimSpace(ignoreCase) == "true" {
		local, incoming = strings.ToLower(local), strings.ToLower(incoming)
	}
	files, dirs := map[string]bool{}, map[string]bool{}
	for name := range strings.SplitSeq(strings.TrimSuffix(incoming, "\x00"), "\x00") {
		files[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}
	for name := range strings.SplitSeq(strings.TrimSuffix(local, "\x00"), "\x00") {
		name = strings.TrimSuffix(name, "/")
		if dirs[name] {
			return fmt.Errorf("%w: untracked path %q obstructs checkout", ErrDirtyCheckout, name)
		}
		for candidate := name; candidate != "."; candidate = path.Dir(candidate) {
			if files[candidate] {
				return fmt.Errorf("%w: untracked path %q obstructs checkout", ErrDirtyCheckout, name)
			}
		}
	}
	return nil
}

// checkoutRecovery is the record written before the ref commit. It means the
// checkout should become NewOID. read-tree runs only after that commit lands.
type checkoutRecovery struct {
	OpID     string `json:"op_id"`
	Target   string `json:"target"`
	OldOID   string `json:"old_oid"`
	NewOID   string `json:"new_oid"`
	Worktree string `json:"worktree"`
}

const checkoutRecoveryName = "teuet-checkout-recovery"

func (rec checkoutRecovery) updateWorktree(ctx context.Context) error {
	if err := checkCheckoutObstructions(ctx, rec.Worktree, rec.OldOID, rec.NewOID); err != nil {
		return err
	}
	_, err := runCheckoutGit(ctx, rec.Worktree, "read-tree", "-m", "-u", rec.OldOID, rec.NewOID)
	return err
}

func writeCheckoutRecovery(path string, rec checkoutRecovery) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".teuet-checkout-recovery-*")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return cas.RetrySharing(func() error { return os.Rename(tmp, path) })
}

func clearCheckoutRecovery(path string) error {
	err := cas.RetrySharing(func() error { return os.Remove(path) })
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type checkoutNoticesKey struct{}

// WithCheckoutNotices directs manual checkout instructions to the node's stderr.
func WithCheckoutNotices(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, checkoutNoticesKey{}, w)
}

// RecoverCheckout runs the same recovery as UpdateBranch before the first lease.
func RecoverCheckout(ctx context.Context, root string) error {
	common, err := GitCommonDir(ctx, root)
	if err != nil {
		return err
	}
	record := filepath.Join(common, checkoutRecoveryName)
	defer lockRepositoryPath(record)()
	_, err = reconcileCheckoutRecovery(ctx, root, record)
	return err
}

// Under the repository lock, return the committed update for idempotent retries.
func reconcileCheckoutRecovery(ctx context.Context, root, path string) (checkoutRecovery, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return checkoutRecovery{}, nil
	}
	if err != nil {
		return checkoutRecovery{}, err
	}
	var rec checkoutRecovery
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Worktree == "" || !strings.HasPrefix(rec.Target, "refs/heads/") ||
		!domain.ValidOID(rec.OldOID) || !domain.ValidOID(rec.NewOID) {
		return checkoutRecovery{}, fmt.Errorf("%w: checkout recovery record is unreadable", ErrPushRejected)
	}
	current, err := resolveRef(ctx, root, rec.Target)
	if err != nil {
		return checkoutRecovery{}, err
	}
	if current != rec.NewOID {
		return checkoutRecovery{}, clearCheckoutRecovery(path)
	}
	// Shared tracking updates have no operation marker.
	if rec.OpID != "" {
		marker, err := ReadOperation(ctx, root, domain.Hash(rec.OpID))
		if err != nil {
			return checkoutRecovery{}, err
		}
		if marker != rec.NewOID {
			return checkoutRecovery{}, clearCheckoutRecovery(path)
		}
	}
	if err := rec.finish(ctx, filepath.Dir(path)); err != nil {
		return checkoutRecovery{}, fmt.Errorf("%w: cannot finish interrupted checkout: %w", ErrPushRejected, err)
	}
	return rec, clearCheckoutRecovery(path)
}

func (rec checkoutRecovery) finish(ctx context.Context, expectedCommon string) error {
	common, err := GitCommonDir(ctx, rec.Worktree)
	if err != nil || filepath.Clean(common) != expectedCommon {
		return err
	}
	head, err := RunGit(ctx, rec.Worktree, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil || strings.TrimSuffix(head, "\n") != rec.Target {
		return err
	}
	// HEAD is the new commit, so a clean status means read-tree already ran.
	status, err := checkoutStatus(ctx, rec.Worktree)
	if err != nil || status == "" {
		return err
	}
	matchesOld, err := rec.matchesOld(ctx, status)
	if err != nil {
		return err
	}
	if matchesOld {
		return rec.updateWorktree(ctx)
	}
	w, _ := ctx.Value(checkoutNoticesKey{}).(io.Writer)
	if w == nil {
		w = os.Stderr
	}
	// The owner pastes this path into a shell: native separators, no Go escaping.
	fmt.Fprintf(w, "Checkout \"%s\" left as it was. To apply the landed tree after reviewing local changes, run git read-tree -m -u %s HEAD\n", filepath.FromSlash(rec.Worktree), rec.OldOID)
	return nil
}

// A failed inspection must leave the record for retry. Only Git's diff exit
// code 1 means that the index or worktree differs from the recorded tree.
func (rec checkoutRecovery) matchesOld(ctx context.Context, status string) (bool, error) {
	if strings.HasPrefix(status, "?? ") || strings.Contains(status, "\n?? ") {
		return false, nil
	}
	for _, args := range [][]string{
		{"diff", "--quiet", "--ignore-submodules=none", rec.OldOID, "--"},
		{"diff", "--cached", "--quiet", "--ignore-submodules=none", rec.OldOID, "--"},
	} {
		if _, err := runCheckoutGit(ctx, rec.Worktree, args...); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}
