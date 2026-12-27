package merge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

// An upgrade replaces our hook. Chaining it would break its parent PID check.
const hookMarker = "# teuet:reference-transaction-hook"

// The target grants a permit only while L0 holds its writer transaction. Ordinary
// Git invocations can update fleet branches but cannot move a protected branch
// or write its operation marker. The worker has no write access to this Git dir.
var referenceTransaction = "#!/bin/sh\n" + hookMarker + `
updates=$(cat && printf .) || exit 1
updates=${updates%.}
reject() {
    echo "teuet: $1 is protected; only teuet's own merge runner may move it directly (SPEC §9.1)." >&2
    echo "teuet: to update it yourself anyway, bypass hooks for this one command: git -c core.hooksPath=/dev/null ..." >&2
    exit 1
}
if [ "$1" = prepared ]; then
    while read -r old new ref; do
        case "$ref" in
            refs/heads/fleet/*) continue ;;
            refs/heads/*|refs/teuet-ops/*) ;;
            *) continue ;;
        esac
        common=$(git rev-parse --path-format=absolute --git-common-dir) || exit 1
        # No real move: the ref already resolves to $new (gc's harmless re-announce).
        current=$(git rev-parse -q --verify "$ref" 2>/dev/null)
        [ "$current" = "$new" ] && continue
        case "$new" in
            *[!0]*) ;;
            *)
                # Deletion of a loose ref that pack-refs just packed at the same value:
                # the ref's effective value is unchanged, only its storage moved.
                if [ -f "$common/packed-refs" ] && grep -Fxq -- "$old $ref" "$common/packed-refs"; then
                    continue
                fi
                ;;
        esac
        case "${TEUET_REF_PERMIT:-}" in
            permit-*/*|''|*[!a-zA-Z0-9-]*) reject "$ref" ;;
            permit-*) ;;
            *) reject "$ref" ;;
        esac
        permit="$common/teuet-permits/$TEUET_REF_PERMIT"
        read -r pid <"$permit" || reject "$ref"
` + verifyHookParent + `
        grep -Fxq -- "$old $new $ref" "$permit" || reject "$ref"
    done <<EOF
$updates
EOF
fi
`

const originalReferenceHook = `if [ -x "$0.teuet-original" ]; then
    printf '%s' "$updates" | "$0.teuet-original" "$@"
fi
`

// ownHook reports whether a hook is a build of teuet's own template. The marker must be
// its own line: a foreign hook that merely mentions the marker or TEUET_REF_PERMIT, for
// example to audit sanctioned updates, is not ours and must keep running. An unmarked
// legacy build is recognized by the permit-file path and the parent-pid check the
// shipped template has always used, not by the permit variable name alone.
func ownHook(content []byte) bool {
	for line := range strings.SplitSeq(string(content), "\n") {
		if strings.TrimSpace(line) == hookMarker {
			return true
		}
	}
	text := string(content)
	return strings.Contains(text, "teuet-permits/") && strings.Contains(text, `"$pid" = "$PPID"`)
}

func installDefaultHook(hook string) error {
	template := referenceTransaction + originalReferenceHook
	info, err := os.Stat(hook)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("reference transaction hook is not a regular file: %s", hook)
		}
		existing, err := os.ReadFile(hook)
		if err != nil {
			return err
		}
		if string(existing) == template && hookExecutable(info) {
			return nil
		}
		backup := hook + ".teuet-original"
		if previous, err := os.ReadFile(backup); err == nil && ownHook(previous) {
			if err := os.Remove(backup); err != nil {
				return err
			}
		}
		if !ownHook(existing) {
			if err := os.Link(hook, backup); err != nil {
				if !errors.Is(err, os.ErrExist) {
					return err
				}
				previous, err := os.ReadFile(backup)
				if err != nil || !bytes.Equal(previous, existing) {
					return fmt.Errorf("reference transaction hook backup conflicts: %s", backup)
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeHook(hook, template)
}

func writeHook(hook, contents string) error {
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(hook), ".teuet-hook-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(contents)
	err = errors.Join(writeErr, file.Chmod(0o755), file.Close())
	if err != nil {
		return err
	}
	return cas.RetrySharing(func() error { return os.Rename(file.Name(), hook) })
}

// OperationRef is the durable marker written with a protected ref update.
func OperationRef(opID domain.Hash) string {
	return "refs/teuet-ops/" + string(opID)
}

// ReadOperation finds a published operation without interpreting the current branch tip.
func ReadOperation(ctx context.Context, root string, opID domain.Hash) (string, error) {
	if len(opID) != 64 || !domain.ValidOID(string(opID)) {
		return "", errors.New("invalid merge operation ID")
	}
	ref := OperationRef(opID)
	refs, err := RunGit(ctx, root, "for-each-ref", "--format=%(refname) %(objectname)", "--", ref)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(refs, "\n") {
		if name, oid, _ := strings.Cut(line, " "); name == ref {
			if !domain.ValidOID(oid) {
				return "", errors.New("invalid object ID in merge operation marker")
			}
			return oid, nil
		}
	}
	return "", nil
}

// beforeCheckoutReadTree, when set, runs after the ref commit and before read-tree.
// The interrupted-checkout drill exits the process here. Production leaves it nil.
var beforeCheckoutReadTree func()

// beforeRefPrepare lets tests move the target after Git starts and before it locks the refs.
var beforeRefPrepare func()

// UpdateProtectedRef applies a branch CAS and creates its operation marker in
// one Git transaction. The caller holds the kernel writer fence until Git exits.
func UpdateProtectedRef(ctx context.Context, root, target, oldOID, newOID string, opID domain.Hash, writerLock *os.File, beforeCommit func() error) error {
	return UpdateProtectedBatch(ctx, root, target, oldOID, newOID, []domain.Hash{opID}, writerLock, beforeCommit)
}

// UpdateProtectedBatch advances the branch and writes every landing marker in one Git transaction.
func UpdateProtectedBatch(ctx context.Context, root, target, oldOID, newOID string, opIDs []domain.Hash, writerLock *os.File, beforeCommit func() error) error {
	if !strings.HasPrefix(target, "refs/") {
		target = "refs/heads/" + target
	}
	if !strings.HasPrefix(target, "refs/heads/") || IsFleetBranch(target) ||
		!domain.ValidOID(oldOID) || !domain.ValidOID(newOID) ||
		len(opIDs) == 0 {
		return ErrPushRejected
	}
	seen := make(map[domain.Hash]bool, len(opIDs))
	for _, opID := range opIDs {
		if len(opID) != 64 || !domain.ValidOID(string(opID)) || seen[opID] {
			return ErrPushRejected
		}
		seen[opID] = true
	}
	if _, err := RunGit(ctx, root, "check-ref-format", target); err != nil {
		return ErrPushRejected
	}
	common, hookDir, err := repositoryProtection(ctx, root, true)
	if err != nil {
		return err
	}
	// Ordinary merges can run while a held batch is checked. Serialize their
	// short local publication transactions around the shared recovery record.
	defer lockRepositoryPath(common)()
	// Reconcile before checking for dirt from an interrupted checkout.
	record := filepath.Join(common, checkoutRecoveryName)
	applied, rec, err := reconcileCheckoutRecovery(ctx, root, record)
	if err != nil {
		return err
	}
	if applied && rec.OpID == string(opIDs[0]) && rec.Target == target && rec.NewOID == newOID {
		return nil
	}
	if _, err := RunGit(ctx, root, "merge-base", "--is-ancestor", oldOID, newOID); err != nil {
		return ErrPushRejected
	}
	// Distinguish an advanced branch from other Git rejections so it can be rebuilt.
	if current, err := resolveRef(ctx, root, target); err == nil && current != oldOID {
		return ErrStaleBase
	}
	dir := filepath.Join(common, "teuet-permits")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	var permission, updates strings.Builder
	fmt.Fprintf(&permission, "%s %s %s\n", oldOID, newOID, target)
	fmt.Fprintf(&updates, "update %s %s %s\n", target, newOID, oldOID)
	zero := strings.Repeat("0", len(newOID))
	for _, opID := range opIDs {
		marker := OperationRef(opID)
		fmt.Fprintf(&permission, "%s %s %s\n", zero, newOID, marker)
		fmt.Fprintf(&updates, "create %s %s\n", marker, newOID)
	}
	buildCmd := func(permitName string) *exec.Cmd {
		cmd := gitCommand(ctx, root, forwardHookEnv("TEUET_REF_PERMIT="+permitName),
			"-c", "core.hooksPath="+hookDir, "update-ref", "--no-deref", "--stdin")
		if writerLock != nil {
			cmd.ExtraFiles = []*os.File{writerLock}
		}
		return cmd
	}
	var checkout checkoutRecovery
	err = commitRefTransaction(ctx, dir, buildCmd, updates.String(), permission.String(), func() error {
		if err := beforeCommit(); err != nil {
			return err
		}
		path, err := checkedOutWorktree(ctx, root, target, oldOID, newOID)
		publication, _ := ctx.Value(publicationKey{}).(publication)
		if publication.preserveDirtyCheckout && errors.Is(err, ErrDirtyCheckout) {
			return nil
		}
		if err != nil || path == "" {
			return err
		}
		checkout = checkoutRecovery{OpID: string(opIDs[0]), Target: target, OldOID: oldOID, NewOID: newOID, Worktree: path}
		// Persist the recovery record before committing the ref and marker.
		if err := writeCheckoutRecovery(record, checkout); err != nil {
			return fmt.Errorf("%w: cannot record checkout recovery: %w", ErrPushRejected, err)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrRefTransactionRejected) {
			recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if current, readErr := resolveRef(recovery, root, target); readErr == nil && current != oldOID {
				return ErrStaleBase
			}
		}
		return err
	}
	if checkout.Worktree == "" {
		return nil
	}
	if beforeCheckoutReadTree != nil {
		beforeCheckoutReadTree()
	}
	if err := checkout.updateWorktree(ctx); err != nil {
		return fmt.Errorf("%w: cannot update the worktree for %s: %w", ErrPushRejected, target, err)
	}
	_ = clearCheckoutRecovery(record)
	return nil
}

// fastForwardProtectedRef advances a local protected branch from oldOID to newOID under
// the repository's reference-transaction permit without writing an operation marker.
func fastForwardProtectedRef(ctx context.Context, root, target, oldOID, newOID string) error {
	if !strings.HasPrefix(target, "refs/heads/") || IsFleetBranch(target) ||
		!domain.ValidOID(oldOID) || !domain.ValidOID(newOID) {
		return ErrPushRejected
	}
	common, hookDir, err := repositoryProtection(ctx, root, true)
	if err != nil {
		return err
	}
	dir := filepath.Join(common, "teuet-permits")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	permission := fmt.Sprintf("%s %s %s\n", oldOID, newOID, target)
	updates := fmt.Sprintf("update %s %s %s\n", target, newOID, oldOID)
	buildCmd := func(permitName string) *exec.Cmd {
		return gitCommand(ctx, root, forwardHookEnv("TEUET_REF_PERMIT="+permitName),
			"-c", "core.hooksPath="+hookDir, "update-ref", "--no-deref", "--stdin")
	}
	var checkout checkoutRecovery
	err = commitRefTransaction(ctx, dir, buildCmd, updates, permission, func() error {
		path, err := checkedOutWorktree(ctx, root, target, oldOID, newOID)
		if err != nil || path == "" {
			return err
		}
		checkout = checkoutRecovery{Target: target, OldOID: oldOID, NewOID: newOID, Worktree: path}
		return nil
	})
	if err != nil {
		return err
	}
	if checkout.Worktree != "" {
		return checkout.updateWorktree(ctx)
	}
	return nil
}

func commitRefTransaction(ctx context.Context, permitDir string, buildCmd func(permitName string) *exec.Cmd, updates, permission string, beforeCommit func() error) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err, retry := commitRefTransactionAttempt(ctx, permitDir, buildCmd, updates, permission, beforeCommit)
		if !retry {
			return err
		}
		if attempt == windowsDLLInitMaxRetries {
			return fmt.Errorf("%w: Windows could not start git (0xC0000142): %w", ErrEnvironment, err)
		}
		if pauseErr := WindowsDLLInitRetryPause(ctx, attempt); pauseErr != nil {
			return pauseErr
		}
	}
}

func commitRefTransactionAttempt(ctx context.Context, permitDir string, buildCmd func(permitName string) *exec.Cmd, updates, permission string, beforeCommit func() error) (error, bool) {
	permit, err := os.CreateTemp(permitDir, "permit-*")
	if err != nil {
		return err, false
	}
	defer os.Remove(permit.Name())
	defer permit.Close()
	if err := cas.RestrictAccess(permit.Name()); err != nil {
		return err, false
	}

	cmd := buildCmd(filepath.Base(permit.Name()))
	// A hook can write a path or credential to stderr. That text stays in this
	// process; callers persist ReasonRefTransactionRejected instead (K5).
	if err := usePermitGit(ctx, cmd); err != nil {
		return err, false
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		return err, false
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err, false
	}
	if err := cmd.Start(); err != nil {
		return err, false
	}
	lines := bufio.NewScanner(output)
	send := func(command, expected string) error {
		if _, err := input.Write([]byte(command)); err != nil {
			return err
		}
		if !lines.Scan() || lines.Text() != expected {
			return fmt.Errorf("expected git update-ref response %q", expected)
		}
		return nil
	}
	started := false
	_, err = fmt.Fprintf(permit, "%d\n%s", cmd.Process.Pid, permission)
	if err = errors.Join(err, permit.Close()); err == nil {
		err = send("start\n", "start: ok")
		started = err == nil
	}
	if err == nil {
		if beforeRefPrepare != nil {
			beforeRefPrepare()
		}
		// A failed "prepare" means Git refused the transaction before anything moved
		// (CAS mismatch or the reference-transaction hook rejecting it): nothing was
		// applied, so this is a clean, known rejection (SPEC §4.10), not a lost receipt.
		if prepErr := send(updates+"prepare\n", "prepare: ok"); prepErr != nil {
			err = ErrRefTransactionRejected
		}
	}
	if err == nil {
		if err = cas.RetrySharing(func() error { return os.Remove(permit.Name()) }); err == nil {
			err = beforeCommit()
		}
		if err != nil {
			err = errors.Join(err, send("abort\n", "abort: ok"))
		}
	}
	if err == nil {
		err = send("commit\n", "commit: ok")
	}
	_ = input.Close()
	waitErr := cmd.Wait()
	if !started && stderr.Len() == 0 && lines.Text() == "" && ctx.Err() == nil && isGitDLLInitExit(waitErr) {
		return waitErr, true
	}
	if err != nil {
		return err, false
	}
	if waitErr != nil {
		return fmt.Errorf("%w: git update-ref failed", ErrPushRejected), false
	}
	return nil, false
}
