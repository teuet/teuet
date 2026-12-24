package kernel

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// HostL3BackoffBase and HostL3BackoffCap bound the delay a node waits between consecutive
// failed resume attempts on a hosted L3 session before trying again: doubling each failure
// and capped, the same convention dispatch's sessionlessBackoff uses (SPEC §8.3, requirement 3).
const (
	HostL3BackoffBase = 5 * time.Minute
	HostL3BackoffCap  = 60 * time.Minute
	// HostL3RestartP0Threshold is how many consecutive failed restarts raise a P0 to the
	// human instead of backing off again (SPEC §8.3, requirement 3).
	HostL3RestartP0Threshold = 3
)

// HostL3Backoff is the delay before the next resume attempt after n consecutive failed
// restarts of a hosted L3 session: zero before any failure, then doubling from
// HostL3BackoffBase and capped at HostL3BackoffCap. Exported so a node's own local resume
// timer (K1: L0 never pushes a restart command to a node) uses the identical deterministic
// schedule that L0 records from its reported outcomes.
func HostL3Backoff(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	d := HostL3BackoffBase
	for i := 1; i < n; i++ {
		d *= 2
		if d >= HostL3BackoffCap {
			return HostL3BackoffCap
		}
	}
	if d > HostL3BackoffCap {
		return HostL3BackoffCap
	}
	return d
}

const (
	// HostL3SoftRotateThresholdPct is the inclusive soft threshold for context left.
	HostL3SoftRotateThresholdPct = 35.0
	// HostL3HardRotateThresholdPct is the inclusive hard threshold for context left.
	HostL3HardRotateThresholdPct = 12.0
	// HostL3CompactFallbackDelay gives a hard-threshold compact wake time to take effect.
	HostL3CompactFallbackDelay = 2 * time.Minute
)

// ShouldRotateHostedL3Hard reports whether a known context reading at an idle point
// qualifies for hard context management.
func ShouldRotateHostedL3Hard(contextLeftPct *float64, idle bool) bool {
	return idle && contextLeftPct != nil && *contextLeftPct <= HostL3HardRotateThresholdPct
}

type l3Session struct {
	epoch int64
	hash  domain.Hash
}

// WithL3Session attaches the authenticated request's session proof digest. It is
// separate from the principal, which is copied into audit rows and work records.
func WithL3Session(ctx context.Context, epoch int64, hash domain.Hash) context.Context {
	return context.WithValue(ctx, l3Session{}, l3Session{epoch, hash})
}

type browserHumanKey struct{}

// Keep the same fencing error for planner commands that give no verdict-specific guidance.
var errHostedL3OnDuty = fmt.Errorf("%w", ErrStaleEpoch)

// WithBrowserHuman marks a human authenticated by the portal session.
func WithBrowserHuman(ctx context.Context) context.Context {
	return context.WithValue(ctx, browserHumanKey{}, true)
}

func l3Lease(ctx context.Context, r store.Reader, member domain.ID) (domain.HostedL3Lease, error) {
	lease, err := r.HostedL3Lease(ctx, member)
	if errors.Is(err, store.ErrNotFound) {
		return domain.HostedL3Lease{MemberID: member}, nil
	}
	return lease, err
}

func (s *service) L3Status(ctx context.Context, actor domain.Principal) (domain.HostedL3Lease, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.HostedL3Lease{}, ErrForbidden
	}
	return read(ctx, s.db, func(r store.Reader) (domain.HostedL3Lease, error) {
		at := utc(s.clock.Now())
		member, err := resolveL3Owner(ctx, r, actor, "", at)
		if err != nil {
			return domain.HostedL3Lease{}, err
		}
		lease, err := l3Lease(ctx, r, member)
		if err != nil {
			return lease, err
		}
		lease.ProofHash, lease.Instance = "", ""
		hb, err := r.HostedL3Heartbeat(ctx, member)
		if errors.Is(err, store.ErrNotFound) {
			return lease, nil
		}
		lease.Problem = hostedL3Problem(lease, hb, at)
		return lease, err
	})
}

// hostedL3Problem is what the host reports as long as it holds the lease.
func hostedL3Problem(lease domain.HostedL3Lease, hb domain.HostedL3Heartbeat, at time.Time) string {
	if lease.Mode != domain.L3Hosted || lease.Epoch != hb.Epoch || !at.Before(lease.ExpiresAt) {
		return ""
	}
	return hb.Problem
}

// supervisorWarnings names each hosted supervisor that is not up or came up without its brief.
func supervisorWarnings(ctx context.Context, r store.Reader, at time.Time) ([]string, error) {
	leases, err := r.HostedL3Leases(ctx)
	if err != nil {
		return nil, err
	}
	heartbeats, err := r.HostedL3Heartbeats(ctx)
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, lease := range leases {
		for _, hb := range heartbeats {
			if hb.MemberID != lease.MemberID {
				continue
			}
			if problem := hostedL3Problem(lease, hb, at); problem != "" {
				warnings = append(warnings, fmt.Sprintf("supervisor of %s on node %s: %s", lease.MemberID, lease.NodeID, problem))
			}
		}
	}
	return warnings, nil
}

func (s *service) SwitchL3(ctx context.Context, actor domain.Principal, req L3SwitchRequest) (domain.HostedL3Lease, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.HostedL3Lease{}, ErrForbidden
	}
	if req.ExpectedEpoch == nil || *req.ExpectedEpoch < 0 {
		return domain.HostedL3Lease{}, invalid("expected_epoch is required")
	}
	return write(ctx, s, actor, func(c command) (domain.HostedL3Lease, error) {
		// Only a human acting outside a planner session can select a writer.
		if c.planner != nil {
			return domain.HostedL3Lease{}, ErrForbidden
		}
		prior, err := l3Lease(ctx, c.tx, actor.ID)
		if err != nil {
			return domain.HostedL3Lease{}, err
		}
		if prior.Epoch != *req.ExpectedEpoch {
			return domain.HostedL3Lease{}, ErrStaleEpoch
		}
		next := domain.HostedL3Lease{MemberID: actor.ID, Mode: req.Mode, Runtime: req.Runtime, Epoch: prior.Epoch + 1, ProofHash: req.ProofHash}
		switch {
		case req.Mode == domain.L3Paused && req.Runtime == "" && req.ProofHash == "":
			next.Runtime = prior.Runtime
		case req.Mode == domain.L3Hosted && hasText(req.Runtime) && req.ProofHash == "",
			req.Mode == domain.L3Manual && hasText(req.Runtime) && validHash(req.ProofHash) && req.ProofHash != prior.ProofHash:
		default:
			return domain.HostedL3Lease{}, invalid("invalid L3 selection or session digest")
		}
		return c.saveL3(prior, next)
	})
}

func (c command) saveL3(prior, next domain.HostedL3Lease) (domain.HostedL3Lease, error) {
	next.UpdatedAt, next.ExpiresAt = c.at, c.at
	if next.ProofHash != "" {
		next.ExpiresAt = c.at.Add(dispatch.LeaseTTL)
	}
	var err error
	if prior.Epoch == next.Epoch && next.Mode == domain.L3Hosted {
		err = c.tx.RenewHostedL3Lease(c.ctx, next)
	} else {
		ev := c.event(domain.EventHostL3Leased, domain.EntityHostL3Lease, next.MemberID, nil)
		if prior.Epoch != next.Epoch {
			if ev.Detail.Changes, err = fieldChange(nil, "lease", prior, next); err != nil {
				return domain.HostedL3Lease{}, err
			}
		}
		err = c.tx.UpsertHostedL3Lease(c.ctx, prior.Epoch, next, ev)
	}
	next.ProofHash, next.Instance = "", ""
	return next, err
}

func (s *service) RenewL3(ctx context.Context, actor domain.Principal) (domain.HostedL3Lease, error) {
	if !canPlan(actor) {
		return domain.HostedL3Lease{}, ErrForbidden
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.HostedL3Lease, error) {
		if c.planner.Mode != domain.L3Manual {
			return domain.HostedL3Lease{}, ErrStaleEpoch
		}
		return c.saveL3(*c.planner, *c.planner)
	})
}

// Node and run work use their own leases. A human acting outside a session
// can still make human decisions such as answering an Ask.
func (c command) plannerLease(planning bool) (*domain.HostedL3Lease, error) {
	proof, supplied := c.ctx.Value(l3Session{}).(l3Session)
	if !canPlan(c.actor) || !planning && !supplied {
		return nil, nil
	}
	if !supplied && c.actor.Kind == domain.PrincipalHuman && c.ctx.Value(browserHumanKey{}) == true {
		// Keep the member for journal ownership without granting a lease to renew.
		return &domain.HostedL3Lease{MemberID: c.actor.ID}, nil
	}
	member, err := resolveL3Owner(c.ctx, c.tx, c.actor, "", c.at)
	if err != nil {
		return nil, err
	}
	lease, err := l3Lease(c.ctx, c.tx, member)
	if err != nil {
		return nil, err
	}
	if lease.Epoch == 0 && !supplied {
		return &lease, nil
	}
	if !supplied && c.actor.Kind == domain.PrincipalHuman && lease.Mode == domain.L3Hosted {
		return nil, errHostedL3OnDuty
	}
	if lease.Mode == domain.L3Paused || proof.epoch != lease.Epoch || proof.hash == "" ||
		proof.hash != lease.ProofHash || !c.at.Before(lease.ExpiresAt) {
		return nil, ErrStaleEpoch
	}
	if lease.Mode == domain.L3Hosted {
		if err := c.liveHost(lease.NodeID, member, lease.Instance); err != nil {
			return nil, err
		}
	}
	return &lease, nil
}

func (c command) liveHost(id, member domain.ID, instance string) error {
	node, err := c.tx.Node(c.ctx, id)
	if err != nil {
		return err
	}
	if node.Owner != member {
		return ErrForbidden
	}
	if err := c.requireActiveNode(id); err != nil {
		return err
	}
	hb, err := c.tx.NodeHeartbeat(c.ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if !c.hostLive(hb, instance) {
		return ErrStaleEpoch
	}
	return nil
}

func (c command) hostLive(hb domain.NodeHeartbeat, instance string) bool {
	return hasText(instance) && hb.HostInstance == instance && c.at.Before(hb.HostSeenAt.Add(dispatch.LeaseTTL))
}

func allowsHostRuntime(lease domain.HostedL3Lease, runtime string) bool {
	return lease.Epoch == 0 || lease.Mode == domain.L3Hosted && (lease.Runtime == "" || lease.Runtime == runtime)
}

func (s *service) RequestHostL3(ctx context.Context, actor domain.Principal, req HostL3Request) (domain.HostedL3Lease, error) {
	if actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID {
		return domain.HostedL3Lease{}, ErrForbidden
	}
	if !hasText(req.Runtime) || !validHash(req.ProofHash) || !memberID(req.MemberID) {
		return domain.HostedL3Lease{}, invalid("host L3 requires a member, runtime and session digest")
	}
	return write(ctx, s, actor, func(c command) (domain.HostedL3Lease, error) {
		prior, err := l3Lease(ctx, c.tx, req.MemberID)
		if err != nil {
			return domain.HostedL3Lease{}, err
		}
		// L0 can be away for longer than the lease, during an upgrade for example. An unchanged
		// epoch and instance show that nobody took over meanwhile, so the session goes on.
		renews := !req.Acquire && prior.Mode == domain.L3Hosted && prior.Epoch == req.Epoch && prior.NodeID == req.NodeID &&
			prior.Instance == req.Instance && prior.ProofHash == req.ProofHash
		if renews {
			hb, err := c.tx.NodeHeartbeat(ctx, req.NodeID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return domain.HostedL3Lease{}, err
			}
			if hb.HostInstance == req.Instance && !c.hostLive(hb, req.Instance) {
				hb.HostSeenAt = c.at
				if err := c.tx.RecordHostInstance(ctx, hb); err != nil {
					return domain.HostedL3Lease{}, err
				}
			}
		}
		if err := c.liveHost(req.NodeID, req.MemberID, req.Instance); err != nil {
			return domain.HostedL3Lease{}, err
		}
		if !allowsHostRuntime(prior, req.Runtime) {
			return domain.HostedL3Lease{}, ErrHostL3LeaseHeld
		}
		if req.Epoch != prior.Epoch {
			return domain.HostedL3Lease{}, ErrStaleEpoch
		}
		if !req.Acquire {
			if !renews {
				return domain.HostedL3Lease{}, ErrStaleEpoch
			}
			return c.saveL3(prior, prior)
		}
		if c.at.Before(prior.ExpiresAt) || prior.ProofHash == req.ProofHash {
			return domain.HostedL3Lease{}, ErrHostL3LeaseHeld
		}
		return c.saveL3(prior, domain.HostedL3Lease{MemberID: req.MemberID, Mode: domain.L3Hosted, Runtime: req.Runtime,
			Epoch: prior.Epoch + 1, NodeID: req.NodeID, Instance: req.Instance, ProofHash: req.ProofHash})
	})
}

// hostedL3ReportOutcome carries the deterministic L0 side effects derived from one
// hosted-L3 heartbeat report (K2): raising the repeated-failure P0 alert, opening a P1
// attention Ask after 5 min waiting, or closing an open attention Ask on renewed activity.
type hostedL3ReportOutcome struct {
	raiseP0           bool
	openAttentionAsk  bool
	closeAttentionAsk bool
}

// applyHostedL3Report folds one node heartbeat's hosted-L3 facts into the member's stored
// HostedL3Heartbeat and reports any alert/Ask transitions it triggers (SPEC §8.3, requirement 3 & attention signal; K2: now, nodeID, prior, and report are the
// only inputs). A report confirming the session alive (no exit, no failed restart) clears
// the restart streak; a failed restart attempt advances the counter and computes the next
// backoff deadline via HostL3Backoff; reaching HostL3RestartP0Threshold consecutive
// failures is the P0 condition. SessionID is set once and never cleared by a later report
// carrying none, so a resume always has the last-known session id.
func applyHostedL3Report(prior domain.HostedL3Heartbeat, nodeID domain.ID, report domain.HostedL3Report, now time.Time) (domain.HostedL3Heartbeat, hostedL3ReportOutcome) {
	hb := prior
	hb.MemberID, hb.NodeID, hb.Epoch = report.MemberID, nodeID, report.Epoch
	hb.LastSeenAt = now
	hb.ContextLeftPct, hb.ContextUnavailableReason = report.ContextLeftPct, report.ContextUnavailableReason
	hb.Problem = report.Problem
	if report.SessionID != "" {
		hb.SessionID = report.SessionID
	}
	if hb.StartedAt.IsZero() {
		hb.StartedAt = now
	}
	var out hostedL3ReportOutcome
	switch {
	case report.Rotated:
		// An orderly hosting-lease rotation under the same epoch, not a crash (requirement
		// 1): it clears the restart streak like a clean session and is never counted toward
		// the repeated-failure P0 threshold. LastRotatedAt is recorded here only for Fleet
		// visibility; the node's own soft-rotation interval gate tracks it locally (requirement 3).
		hb.RestartCount, hb.NextRestartAt, hb.Unavailable = 0, time.Time{}, ""
		hb.LastRotatedAt = now
	case report.RestartAttempted && report.RestartOK:
		hb.RestartCount, hb.NextRestartAt, hb.Unavailable = 0, time.Time{}, ""
	case report.RestartAttempted:
		hb.RestartCount++
		hb.NextRestartAt = now.Add(HostL3Backoff(hb.RestartCount))
		hb.Unavailable = "restart_failed"
		out.raiseP0 = hb.RestartCount >= HostL3RestartP0Threshold
	case report.Exited:
		hb.Unavailable = "exited"
	default:
		hb.RestartCount, hb.NextRestartAt, hb.Unavailable = 0, time.Time{}, ""
	}
	hb, out.openAttentionAsk, out.closeAttentionAsk = applyHostedL3Attention(hb, prior, report, now)
	return hb, out
}
