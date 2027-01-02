package merge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// OperationRef is the durable marker written with a branch update.
func OperationRef(opID domain.Hash) string {
	return "refs/teuet-ops/" + string(opID)
}

// ReadOperation returns only a landing. A blob in the same ref closes a lost
// permit and can be replaced by a subsequent run.
func ReadOperation(ctx context.Context, root string, opID domain.Hash) (string, error) {
	commit, _, err := readOperation(ctx, root, opID)
	return commit, err
}

func readOperation(ctx context.Context, root string, opID domain.Hash) (commit, closed string, err error) {
	if len(opID) != 64 || !domain.ValidOID(string(opID)) {
		return "", "", errors.New("invalid merge operation ID")
	}
	ref := OperationRef(opID)
	refs, err := RunGit(ctx, root, "for-each-ref", "--format=%(refname) %(objectname) %(objecttype)", "--", ref)
	if err != nil {
		return "", "", err
	}
	for line := range strings.SplitSeq(refs, "\n") {
		name, rest, _ := strings.Cut(line, " ")
		if name != ref {
			continue
		}
		oid, kind, _ := strings.Cut(rest, " ")
		if domain.ValidOID(oid) {
			switch kind {
			case "commit":
				return oid, "", nil
			case "blob":
				return "", oid, nil
			}
		}
		return "", "", errors.New("invalid merge operation marker")
	}
	return "", "", nil
}

// PrepareLocalUpdate pins the expected marker before the final permit. A late
// publisher must never adopt a closure written after it received permission.
func PrepareLocalUpdate(ctx context.Context, root string, opID domain.Hash) (context.Context, error) {
	commit, closed, err := readOperation(ctx, root, opID)
	if err != nil {
		return ctx, err
	}
	if commit != "" {
		return ctx, ErrPushRejected
	}
	p, _ := ctx.Value(publicationKey{}).(publication)
	p.closedMarker = closed
	return context.WithValue(ctx, publicationKey{}, p), nil
}

// ObserveLocal checks the branch for the marked commit or the permitted candidate.
// Only recovery of an ended run may close its permit and report a definite absence.
func ObserveLocal(ctx context.Context, root, target string, opID domain.Hash, candidate string, endedRun domain.ID) (string, error) {
	commit, closed, err := readOperation(ctx, root, opID)
	if err != nil {
		return "", err
	}
	if commit == "" && endedRun != "" {
		if !domain.ValidOID(candidate) {
			return "", ErrOutcomeUnknown
		}
		if err := closePermit(ctx, root, opID, endedRun, closed); err != nil {
			return "", err
		}
	}
	tip, err := resolveRef(ctx, root, target)
	if err != nil {
		return "", err
	}
	if !domain.ValidOID(tip) {
		return "", ErrOutcomeUnknown
	}
	oid := commit
	if oid == "" {
		oid = candidate
	}
	if oid == "" {
		return "", nil
	}
	contains, known, err := commitContainedIn(ctx, root, oid, tip)
	if err != nil {
		return "", err
	}
	if contains {
		return oid, nil
	}
	if !known || commit != "" {
		return "", ErrOutcomeUnknown
	}
	return "", nil
}

// Compete with the publisher for the same ref. A different blob per run
// prevents an old compare-and-swap from ever becoming valid again.
func closePermit(ctx context.Context, root string, opID domain.Hash, runID domain.ID, old string) error {
	raw, err := RunGitInput(ctx, root, strings.NewReader("closed merge "+string(runID)), "hash-object", "-w", "--stdin")
	if err != nil {
		return err
	}
	guard := strings.TrimSpace(raw)
	if !domain.ValidOID(guard) {
		return ErrOutcomeUnknown
	}
	if guard == old {
		return nil
	}
	if old == "" {
		old = strings.Repeat("0", len(guard))
	}
	_, err = RunGit(ctx, root, "update-ref", "--no-deref", OperationRef(opID), guard, old)
	return err
}

// beforeCheckoutReadTree, when set, runs after the ref commit and before read-tree.
// The interrupted-checkout drill exits the process here. Production leaves it nil.
var beforeCheckoutReadTree func()

// beforeRefPrepare lets tests move the target after Git starts and before it locks the refs.
var beforeRefPrepare func()

// UpdateBranch advances a branch by compare-and-swap and optionally writes a
// landing marker. Shared-tracking updates omit the marker.
func UpdateBranch(ctx context.Context, root, target, oldOID, newOID string, opID domain.Hash) error {
	if !strings.HasPrefix(target, "refs/") {
		target = "refs/heads/" + target
	}
	if !strings.HasPrefix(target, "refs/heads/") || IsFleetBranch(target) ||
		!domain.ValidOID(oldOID) || !domain.ValidOID(newOID) ||
		opID != "" && (len(opID) != 64 || !domain.ValidOID(string(opID))) {
		return ErrPushRejected
	}
	if _, err := RunGit(ctx, root, "check-ref-format", target); err != nil {
		return ErrPushRejected
	}
	common, err := GitCommonDir(ctx, root)
	if err != nil {
		return err
	}
	record := filepath.Join(common, checkoutRecoveryName)
	defer lockRepositoryPath(record)()
	if err := removeLegacyProtection(ctx, root, common); err != nil {
		return err
	}
	// Reconcile before checking for dirt from an interrupted checkout.
	rec, err := reconcileCheckoutRecovery(ctx, root, record)
	if err != nil {
		return err
	}
	if rec.OpID == string(opID) && rec.Target == target && rec.NewOID == newOID {
		return nil
	}
	if _, err := RunGit(ctx, root, "merge-base", "--is-ancestor", oldOID, newOID); err != nil {
		return ErrPushRejected
	}
	// Distinguish an advanced branch from other Git rejections so it can be rebuilt.
	if current, err := resolveRef(ctx, root, target); err == nil && current != oldOID {
		return ErrStaleBase
	}
	updates := fmt.Sprintf("update %s %s %s\n", target, newOID, oldOID)
	if opID != "" {
		p, _ := ctx.Value(publicationKey{}).(publication)
		if p.closedMarker == "" {
			updates += fmt.Sprintf("create %s %s\n", OperationRef(opID), newOID)
		} else {
			updates += fmt.Sprintf("update %s %s %s\n", OperationRef(opID), newOID, p.closedMarker)
		}
	}
	var checkout checkoutRecovery
	err = commitRefTransaction(ctx, root, updates, func() error {
		path, err := checkedOutWorktree(ctx, root, target, oldOID, newOID)
		publication, _ := ctx.Value(publicationKey{}).(publication)
		if publication.preserveDirtyCheckout && errors.Is(err, ErrDirtyCheckout) {
			return nil
		}
		if err != nil || path == "" {
			return err
		}
		checkout = checkoutRecovery{OpID: string(opID), Target: target, OldOID: oldOID, NewOID: newOID, Worktree: path}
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

func commitRefTransaction(ctx context.Context, root, updates string, beforeCommit func() error) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err, retry := commitRefTransactionAttempt(ctx, root, updates, beforeCommit)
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

func commitRefTransactionAttempt(ctx context.Context, root, updates string, beforeCommit func() error) (error, bool) {
	cmd := hookGitCommand(ctx, root, "update-ref", "--no-deref", "--stdin")
	// Keep hook stderr local. Callers persist ReasonRefTransactionRejected (K5).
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
	err = send("start\n", "start: ok")
	started := err == nil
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
		err = beforeCommit()
		if err != nil {
			err = errors.Join(err, send("abort\n", "abort: ok"))
		}
	}
	if err == nil {
		err = send("commit\n", "commit: ok")
	}
	_ = input.Close()
	waitErr := cmd.Wait()
	ObserveProcess(ctx, cmd.ProcessState, ctx.Err() != nil)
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
