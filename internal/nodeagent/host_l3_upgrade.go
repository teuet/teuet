package nodeagent

import (
	"context"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
)

func (h *hostL3Supervisor) idleForUpgrade(ctx context.Context) bool {
	if ctx.Err() != nil || h.stopErr != nil || h.leaseEpoch == 0 || !h.useTmux ||
		!h.nextRestartAt.IsZero() || h.now().Before(h.quietUntil.Add(l3UnknownIdleDelay)) ||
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
		h.handingOff = true
		if h.cancelWait != nil {
			h.cancelWait()
		}
		releaseCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		// If L0 cannot confirm the release, the adopter waits for the grant to expire.
		h.logError(h.releaseLease(releaseCtx))
		return nil
	}
	swapped, err := u.upgrade(ctx, a.cfg.Version, target, beforeInstall, confirm)
	a.hostInstalledUpgrade = swapped
	return h.handingOff, err
}
