package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	status, err := runCheckoutGit(ctx, path, "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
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

// reconcileCheckoutRecovery finishes an interrupted checked-out update using only
// the recorded op, the ref, and the index and worktree. applied is true when the
// recorded publication is fully on the ref and the checkout. A tree that matches
// neither recorded commit is refused.
func reconcileCheckoutRecovery(ctx context.Context, root, path string) (bool, checkoutRecovery, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, checkoutRecovery{}, nil
	}
	if err != nil {
		return false, checkoutRecovery{}, err
	}
	var rec checkoutRecovery
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Target == "" || !domain.ValidOID(rec.OldOID) || !domain.ValidOID(rec.NewOID) {
		return false, checkoutRecovery{}, fmt.Errorf("%w: checkout recovery record is unreadable", ErrPushRejected)
	}
	current, err := resolveRef(ctx, root, rec.Target)
	if err != nil {
		return false, checkoutRecovery{}, err
	}
	marker, err := ReadOperation(ctx, root, domain.Hash(rec.OpID))
	if err != nil {
		return false, checkoutRecovery{}, err
	}
	matchesOld := checkoutMatches(ctx, rec.Worktree, rec.OldOID)
	matchesNew := checkoutMatches(ctx, rec.Worktree, rec.NewOID)
	landed := current == rec.NewOID && marker == rec.NewOID
	switch {
	case current == rec.OldOID && matchesOld:
		// The transaction never reached the checkout.
		landed = false
	case landed && matchesOld:
		if err := rec.updateWorktree(ctx); err != nil {
			return false, rec, fmt.Errorf("%w: cannot finish interrupted checkout: %w", ErrPushRejected, err)
		}
	case matchesNew:
		// The checkout already matches the record.
	default:
		return false, checkoutRecovery{}, fmt.Errorf("%w: interrupted checkout does not match the recorded update", ErrPushRejected)
	}
	return landed, rec, clearCheckoutRecovery(path)
}

// checkoutMatches reports whether the index and worktree are exactly oid, with no
// untracked files. A git error means the tree is not known to match.
func checkoutMatches(ctx context.Context, worktree, oid string) bool {
	if worktree == "" || !domain.ValidOID(oid) {
		return false
	}
	if _, err := runCheckoutGit(ctx, worktree, "diff", "--quiet", oid); err != nil {
		return false
	}
	if _, err := runCheckoutGit(ctx, worktree, "diff", "--cached", "--quiet", oid); err != nil {
		return false
	}
	status, err := runCheckoutGit(ctx, worktree, "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil || strings.Contains(status, "??") {
		return false
	}
	return true
}
