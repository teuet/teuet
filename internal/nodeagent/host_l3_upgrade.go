package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/kernel"
)

func (h *hostL3Supervisor) idleForUpgrade(ctx context.Context) bool {
	if ctx.Err() != nil || h.stopErr != nil || h.leaseEpoch == 0 || !h.useTmux ||
		!h.nextRestartAt.IsZero() || h.pendingCompact != nil ||
		h.now().Before(h.quietUntil.Add(l3UnknownIdleDelay)) ||
		h.attentionKind != "" {
		return false
	}
	live, err := h.alive(ctx)
	if err != nil || !live {
		return false
	}
	var status string
	if h.sessionStatus != nil {
		status = h.sessionStatus(ctx)
	}
	if status == sessionIdle {
		return true
	}
	return status == "" && !h.startedAt.IsZero() && h.now().Sub(h.startedAt) >= l3UnknownIdleDelay
}

// adoptInstalled replaces a host that cannot read the server with the program now at its own
// path. One that failed is tried again once its file changed or after the restart back-off.
func (a *agent) adoptInstalled(ctx context.Context) bool {
	h, u := a.hostL3, a.cfg.Upgrader
	if u == nil || !a.hostOnly() {
		return false
	}
	file, err := os.Stat(u.Target.BinaryPath)
	if err != nil {
		return false // a deployment may be replacing it
	}
	failed := h.failedProgram
	same := failed != nil && os.SameFile(file, failed) && file.Size() == failed.Size() && file.ModTime().Equal(failed.ModTime())
	if same && h.now().Before(h.retryProgramAt) {
		return false
	}
	upgraded, err := a.upgradeHost(ctx, "")
	if err == nil || errors.Is(err, errUpgradeDeferred) || ctx.Err() != nil {
		return upgraded
	}
	if !same {
		h.programTries = 0
	}
	h.programTries++
	h.failedProgram, h.retryProgramAt = file, h.now().Add(kernel.HostL3Backoff(h.programTries))
	fmt.Fprintf(a.stderr(), "teuet node run: the program at %s cannot replace this host: %s\n", u.Target.BinaryPath, problemText(err))
	return false
}

// upgradeHost hands the session over to the target release, or for "" to the program
// that is already installed.
func (a *agent) upgradeHost(ctx context.Context, target string) (bool, error) {
	h, u := a.hostL3, a.cfg.Upgrader
	if u.CheckHostProcess == nil || u.ExecHost == nil {
		return false, nil
	}
	h.heartbeatMu.Lock()
	idle := h.idleForUpgrade(ctx)
	h.heartbeatMu.Unlock()
	if !idle {
		return false, nil
	}

	// Keep renewing and tending the session during the download and doctor.
	// Fence wakes and configuration reloads only for the final swap and startup.
	locked := false
	defer func() {
		if locked {
			h.heartbeatMu.Unlock()
		}
	}()
	beforeInstall := func() error {
		h.heartbeatMu.Lock()
		locked = true
		a.mu.Lock()
		wanted := a.upgradeTargetLocked() == target && a.cfg.UpgradePolicy.Mode == UpgradeModeAuto
		if target == "" {
			wanted = h.outdated != "" && a.cfg.UpgradePolicy.Mode != UpgradeModePinned
		}
		a.mu.Unlock()
		if !wanted || !h.idleForUpgrade(ctx) {
			return errUpgradeDeferred
		}
		return nil
	}
	confirm := func() error {
		probeCtx, cancel := context.WithTimeout(ctx, dispatch.LeaseTTL/4)
		defer cancel()
		if err := u.CheckHostProcess(probeCtx, u.Target.BinaryPath); err != nil {
			return fmt.Errorf("%w: %w", errUpgradeStart, err)
		}
		if !h.idleForUpgrade(probeCtx) {
			return errUpgradeDeferred
		}
		// Persist even the initial cursor before the adopter refreshes the brief.
		// A wait answer arriving during the restart is read again from this cursor.
		if h.news == nil && h.waitNews != nil {
			if err := h.loadNews(); err != nil {
				return err
			}
		}
		if h.news != nil {
			if err := h.saveNews(*h.news); err != nil {
				return err
			}
		}
		if h.cancelWait != nil {
			h.cancelWait()
		}
		waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		if err := h.drainWait(waitCtx); err != nil {
			h.logError(err)
			return errUpgradeDeferred
		}
		return h.confirmLease(ctx)
	}
	swapped, err := u.upgrade(ctx, a.cfg.Version, target, beforeInstall, confirm)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return false, err
	}
	if err := u.ExecHost(u.Target.BinaryPath, h.instance+" "+h.sessionPath); err != nil {
		var restoreErr error
		if swapped {
			restoreErr = Rollback(u.Target)
		}
		return false, withRestoreError(fmt.Errorf("%w: %w", errUpgradeStart, err), restoreErr)
	}
	h.handingOff = true
	return true, nil
}

// confirmLease renews the lease that the replacement continues. Renewal is
// idempotent, so asking again settles a lost reply.
func (h *hostL3Supervisor) confirmLease(ctx context.Context) error {
	var err error
	for range 2 {
		renewCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		err = h.acquireLease(renewCtx)
		stop()
		if err == nil {
			return nil
		}
	}
	h.logError(fmt.Errorf("upgrade deferred, hosting lease not confirmed: %w", err))
	return errUpgradeDeferred
}

// continueLease takes over the lease of the process that this one replaced.
// The handover names its instance and session file, which holds epoch and proof.
func (h *hostL3Supervisor) continueLease(handover string) error {
	instance, path, _ := strings.Cut(handover, " ")
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("continue hosting lease: %w", err)
	}
	number, proof, _ := strings.Cut(string(data), ".")
	epoch, err := strconv.ParseInt(number, 10, 64)
	if err != nil || epoch <= 0 || proof == "" || instance == "" {
		return errors.New("continue hosting lease: invalid handover")
	}
	h.instance, h.leaseEpoch, h.proof = instance, epoch, proof
	return nil
}
