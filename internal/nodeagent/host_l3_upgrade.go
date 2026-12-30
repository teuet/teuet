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
	"github.com/teuet/teuet/internal/domain"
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

// resumeLease continues the lease of a live session whose host is gone or about
// to be replaced. The session file proves the lease and L0 names its instance.
// Without such a session or lease it changes nothing.
func (h *hostL3Supervisor) resumeLease(ctx context.Context) error {
	session, err := h.findSession(ctx)
	if err != nil || session.path == "" {
		return err
	}
	epoch, proof, err := readAuthority(session.path)
	if errors.Is(err, errNoAuthority) || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	req := h.leaseRequest(epoch)
	req.Instance, req.ProofHash = "", domain.SHA256Hex([]byte(proof))
	lease, err := h.client.RequestHostL3(ctx, req)
	if errors.Is(err, kernel.ErrStaleEpoch) || errors.Is(err, kernel.ErrHostL3LeaseHeld) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("continue hosting lease: %w", err)
	}
	return h.continueLease(lease.Holder + " " + session.path)
}

// CheckHostSuccession renews the lease of the hosted session that lives in this
// home, as a new host does at its start. An error means that a new host could not
// continue it, so the running one has to stay.
func CheckHostSuccession(ctx context.Context, cfg Config, client KernelClient) error {
	h := newHostL3Supervisor(cfg, *cfg.HostL3, client, nil, nil, nil, nil)
	if err := h.resumeLease(ctx); err != nil {
		return err
	}
	if h.leaseEpoch == 0 {
		return errors.New("no live session holds a lease that a new host could continue")
	}
	return nil
}

var errNoAuthority = errors.New("the session file holds no epoch and proof")

func readAuthority(path string) (int64, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, "", err
	}
	number, proof, _ := strings.Cut(string(data), ".")
	epoch, err := strconv.ParseInt(number, 10, 64)
	if err != nil || epoch <= 0 || proof == "" {
		return 0, "", errNoAuthority
	}
	return epoch, proof, nil
}

// continueLease takes over the lease of the process that this one replaced.
// The handover names its instance and session file, which holds epoch and proof.
func (h *hostL3Supervisor) continueLease(handover string) error {
	instance, path, _ := strings.Cut(handover, " ")
	epoch, proof, err := readAuthority(path)
	if err != nil {
		return fmt.Errorf("continue hosting lease: %w", err)
	}
	if instance == "" {
		return errors.New("continue hosting lease: the instance is missing")
	}
	h.instance, h.leaseEpoch, h.proof = instance, epoch, proof
	return nil
}
