package kernel

import (
	"context"
	"errors"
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
	// HostL3SoftRotateThresholdPct is the context-left percentage (0-100), inclusive, at or
	// below which an idle hosted L3 session is woken to prepare a journal before it rotates
	// (SPEC §8.3, context rotation, requirement 3): the node waits for
	// `teuet l3 journal set --ready` before actually ending the session, so a rotation it can
	// still plan for never catches it mid-thought.
	HostL3SoftRotateThresholdPct = 35.0
	// HostL3HardRotateThresholdPct is the context-left percentage at or below which an idle
	// hosted L3 session rotates unconditionally at its next idle point, using the latest
	// stored journal even if it was never marked ready (SPEC §8.3, context
	// rotation, requirement 3): running out of context outweighs an imperfect journal.
	HostL3HardRotateThresholdPct = 12.0
	// HostL3SoftRotateMinInterval is how long a soft rotation waits after the session's last
	// rotation (soft or hard) before offering to rotate again (SPEC §8.3, context
	// rotation, requirement 3): a session just started fresh is never immediately
	// nudged to hand off again.
	HostL3SoftRotateMinInterval = 2 * time.Hour
)

// ShouldRotateHostedL3Soft reports whether a node should offer to end an idle hosted L3
// session and start a fresh one in its place, from facts the node observes locally: the
// adapter's reported context-left percentage (nil when the model's context window is
// unknown, so the session is never rotated on a guess, K7), whether the session is currently
// idle in `teuet l3 wait` (never mid-turn), and how long it has been since the session's last
// rotation. This only reports the soft condition for preparing a journal; the caller still
// requires `teuet l3 journal set --ready` before actually ending the session (SPEC §8.3, requirement 3). Exported so the node's own local check — the decision itself is
// the node's, made on its own clock; L0 never pushes it (K1) — uses the identical
// deterministic rule (K2) a reviewer can read in one place, the same convention as
// HostL3Backoff above.
func ShouldRotateHostedL3Soft(contextLeftPct *float64, idle bool, sinceLastRotation time.Duration) bool {
	return idle && contextLeftPct != nil && *contextLeftPct <= HostL3SoftRotateThresholdPct &&
		sinceLastRotation >= HostL3SoftRotateMinInterval
}

// ShouldRotateHostedL3Hard reports whether a node should end an idle hosted L3 session and
// start a fresh one immediately, regardless of journal readiness or how recently it last
// rotated (SPEC §8.3, context rotation, requirement 3): context-left at or
// below the hard threshold and idle in `teuet l3 wait` (never mid-turn), with a known context
// window (K7).
func ShouldRotateHostedL3Hard(contextLeftPct *float64, idle bool) bool {
	return idle && contextLeftPct != nil && *contextLeftPct <= HostL3HardRotateThresholdPct
}

// RequestHostL3 grants or refuses one node's exclusive, epoch-fenced lease to host a
// member's L3 (SPEC §8.3, requirement 2; K1, K6): a second node's request
// while a different node's lease on the same member has not yet expired is refused; the
// current holder renews the same lease in place.
func (s *service) RequestHostL3(ctx context.Context, actor domain.Principal, req HostL3Request) (domain.HostedL3Lease, error) {
	if actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID {
		return domain.HostedL3Lease{}, ErrForbidden
	}
	if !hasText(string(req.MemberID)) {
		return domain.HostedL3Lease{}, invalid("host L3 requires a member ID")
	}
	return write(ctx, s, actor, func(c command) (domain.HostedL3Lease, error) {
		return c.requestHostL3(req)
	})
}

func (c command) requestHostL3(req HostL3Request) (domain.HostedL3Lease, error) {
	prior, err := c.tx.HostedL3Lease(c.ctx, req.MemberID)
	hadPrior := true
	switch {
	case errors.Is(err, store.ErrNotFound):
		hadPrior = false
	case err != nil:
		return domain.HostedL3Lease{}, err
	}
	var expectedEpoch, epoch int64 = 0, 1
	if hadPrior {
		if prior.NodeID != req.NodeID && c.at.Before(prior.ExpiresAt) {
			return domain.HostedL3Lease{}, ErrHostL3LeaseHeld
		}
		expectedEpoch, epoch = prior.Epoch, prior.Epoch
		if prior.NodeID != req.NodeID {
			epoch = prior.Epoch + 1
		}
	}
	lease := domain.HostedL3Lease{
		MemberID: req.MemberID, NodeID: req.NodeID, Epoch: epoch,
		ExpiresAt: c.at.Add(dispatch.LeaseTTL), UpdatedAt: c.at,
	}
	ev := c.event(domain.EventHostL3Leased, domain.EntityHostL3Lease, req.MemberID, nil)
	if err := c.tx.UpsertHostedL3Lease(c.ctx, expectedEpoch, lease, ev); err != nil {
		return domain.HostedL3Lease{}, err
	}
	return lease, nil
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
