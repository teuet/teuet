package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// HostL3BackoffBase and HostL3BackoffCap bound the delay a node waits between consecutive
// failed resume attempts on a hosted L3 session before trying again: doubling each failure
// and capped, the same convention dispatch's sessionlessBackoff uses (SPEC §7.8, requirement 3).
const (
	HostL3BackoffBase = 5 * time.Minute
	HostL3BackoffCap  = 60 * time.Minute
	// HostL3RestartP0Threshold is how many consecutive failed restarts raise a P0 to the
	// human instead of backing off again (SPEC §7.8, requirement 3).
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

// HostL3CompactFallbackDelay gives a hard-threshold compact wake time to take effect.
const HostL3CompactFallbackDelay = 2 * time.Minute

// HostL3NearlyFullPct is the inclusive share of context left at which a session is nearly full:
// 20 % or 50,000 tokens, whichever comes first, but never before half the window is used.
// Runtimes compact by themselves at about 85 %, or a fixed reserve (Claude: about 33,000 tokens)
// below the window, which is a larger share of a small one. An unknown window (0) uses 20 %.
func HostL3NearlyFullPct(window int) float64 {
	if window <= 0 {
		return 20
	}
	return min(50, max(20, 100*50_000/float64(window)))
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

var errHostedL3OnDuty = fmt.Errorf("%w: your hosted supervisor is on duty and plans for you, so send your request with teuet say --to <member>", ErrStaleEpoch)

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
		lease, err := l3Lease(ctx, r, actor.ID)
		if err != nil {
			return lease, err
		}
		lease.ProofHash, lease.Instance = "", ""
		if block := hostBlock(lease, lease.Runtime, at); block != "" {
			seen, err := hostSeen(ctx, r, actor.ID, at)
			if seen {
				lease.Problem = "the hosted supervisor waits: " + block
			}
			return lease, err
		}
		hb, err := r.HostedL3Heartbeat(ctx, actor.ID)
		if errors.Is(err, store.ErrNotFound) {
			return lease, nil
		}
		lease.Problem, lease.Waiting = hostedL3Problem(lease, hb, at), hostedL3Waiting(lease, hb, at)
		return lease, err
	})
}

// A refused registration can explain an unheld selection without a live session.
func hostedL3Problem(lease domain.HostedL3Lease, hb domain.HostedL3Heartbeat, at time.Time) string {
	waiting := hb.StartedAt.IsZero() && at.Sub(hb.LastSeenAt) < endlessNoticeFor
	if lease.Mode != domain.L3Hosted || lease.Epoch != hb.Epoch || !at.Before(lease.ExpiresAt) && !waiting {
		return ""
	}
	return hb.Problem
}

// hostedL3Waiting says since when the live session waits for a person, which holds its news back.
func hostedL3Waiting(lease domain.HostedL3Lease, hb domain.HostedL3Heartbeat, at time.Time) string {
	if hb.AttentionKind == "" || lease.Mode != domain.L3Hosted || lease.Epoch != hb.Epoch || !at.Before(lease.ExpiresAt) {
		return ""
	}
	what := "approval"
	if hb.AttentionKind == domain.L3AttentionAwaitingInput {
		what = "input"
	}
	return fmt.Sprintf("waiting for %s since %s, news paused", what, hb.AttentionSince.UTC().Format(time.RFC3339))
}

// supervisorWarnings names each hosted supervisor that is not up, came up without its brief or waits for a person.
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
			for _, text := range []string{hostedL3Problem(lease, hb, at), hostedL3Waiting(lease, hb, at)} {
				if text != "" {
					warnings = append(warnings, fmt.Sprintf("supervisor of %s on node %s: %s", lease.MemberID, lease.NodeID, text))
				}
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
		case req.Mode == domain.L3Hosted && (req.Runtime == "" || hasText(req.Runtime)) && req.ProofHash == "",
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

// A reserved decision belongs to the person even while their supervisor plans.
// For mixed commands write has already checked any supplied session.
func (c *command) authorizePlan(personOnly bool) error {
	if personOnly {
		if c.actor.Kind != domain.PrincipalHuman || c.bySupervisor() {
			return ErrForbidden
		}
		return nil
	}
	if c.planner != nil {
		return nil
	}
	var err error
	c.planner, err = c.plannerLease(c.tx, true)
	return err
}

// Node and run work use their own leases. A human acting outside a session
// can still make human decisions such as answering an Ask.
func (c command) plannerLease(r store.Reader, planning bool) (*domain.HostedL3Lease, error) {
	proof, supplied := c.ctx.Value(l3Session{}).(l3Session)
	if !canPlan(c.actor) || !planning && !supplied {
		return nil, nil
	}
	if !supplied && c.actor.Kind == domain.PrincipalHuman && c.ctx.Value(browserHumanKey{}) == true {
		// Keep the member for journal ownership without granting a lease to renew.
		return &domain.HostedL3Lease{MemberID: c.actor.ID}, nil
	}
	lease, err := l3Lease(c.ctx, r, c.actor.ID)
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
		if err := c.liveHost(r, lease.NodeID, lease.MemberID, lease.Instance); err != nil {
			return nil, err
		}
	}
	return &lease, nil
}

func (c command) liveHost(r store.Reader, id, member domain.ID, instance string) error {
	node, err := r.Node(c.ctx, id)
	if err != nil {
		return err
	}
	if node.Owner != member {
		return ErrForbidden
	}
	if err := c.requireActiveNodeFrom(r, id); err != nil {
		return err
	}
	hb, err := r.NodeHeartbeat(c.ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if !c.hostLive(hb, instance) {
		return ErrStaleEpoch
	}
	return nil
}

func (c command) hostLive(hb domain.NodeHeartbeat, instance string) bool {
	return hasText(instance) && hb.HostInstance == instance && dispatch.HostHeartbeatFresh(hb, c.at)
}

// selectsHost reports whether the selection leaves the runtime of a host open or names it. The
// runtime of a manual or paused selection says nothing about the host.
func selectsHost(lease domain.HostedL3Lease, runtime string) bool {
	return lease.Mode != domain.L3Hosted || lease.Runtime == "" || lease.Runtime == runtime
}

// hostCommand is what the person runs to hand planning to a host. Without a runtime the
// selection takes the host's own.
func hostCommand(lease domain.HostedL3Lease, runtime string) string {
	if runtime != "" {
		runtime = " --runtime " + domain.ShellQuote(runtime)
	}
	return fmt.Sprintf("`teuet l3 switch --mode hosted%s --expected-epoch %d`", runtime, lease.Epoch)
}

// hostBlock says why the selection keeps a host with this runtime from the lease and how to
// change that, "" when it does not.
func hostBlock(lease domain.HostedL3Lease, runtime string, at time.Time) string {
	switch {
	case lease.Mode == domain.L3Paused:
		return fmt.Sprintf("planning is paused since %s; %s starts the host",
			lease.UpdatedAt.UTC().Format(time.RFC3339), hostCommand(lease, ""))
	case lease.Mode == domain.L3Manual && at.Before(lease.ExpiresAt):
		return fmt.Sprintf("a manual session plans until %s unless it renews its lease, then the host starts; %s starts it now",
			lease.ExpiresAt.UTC().Format(time.RFC3339), hostCommand(lease, ""))
	case !selectsHost(lease, runtime):
		return fmt.Sprintf("the selected runtime is %s and this host runs %s; %s selects this host",
			lease.Runtime, runtime, hostCommand(lease, runtime))
	}
	return ""
}

// hostSeen reports whether a host of the member registered lately, so that they have a hosted supervisor.
func hostSeen(ctx context.Context, r store.Reader, member domain.ID, at time.Time) (bool, error) {
	nodes, err := dispatch.RegisteredNodes(ctx, r, nil)
	if err != nil {
		return false, err
	}
	heartbeats, err := r.NodeHeartbeats(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(heartbeats, func(hb domain.NodeHeartbeat) bool {
		return !hb.HostSeenAt.IsZero() && at.Sub(hb.HostSeenAt) < endlessNoticeFor &&
			slices.ContainsFunc(nodes, func(n domain.Node) bool { return n.ID == hb.NodeID && n.Owner == member })
	}), nil
}

func (s *service) RequestHostL3(ctx context.Context, actor domain.Principal, req HostL3Request) (domain.HostedL3Lease, error) {
	if actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID {
		return domain.HostedL3Lease{}, ErrForbidden
	}
	if !hasText(req.Runtime) || !validHash(req.ProofHash) || !memberID(req.MemberID) {
		return domain.HostedL3Lease{}, invalid("host L3 requires a member, runtime and session digest")
	}
	if req.Acquire && req.Release {
		return domain.HostedL3Lease{}, invalid("cannot acquire and release a hosted L3 lease together")
	}
	return write(ctx, s, actor, func(c command) (domain.HostedL3Lease, error) {
		prior, err := l3Lease(ctx, c.tx, req.MemberID)
		if err != nil {
			return domain.HostedL3Lease{}, err
		}
		holder := prior.Mode == domain.L3Hosted && prior.Epoch == req.Epoch && prior.NodeID == req.NodeID &&
			prior.Instance == req.Instance && prior.ProofHash == req.ProofHash
		if req.Release {
			if !holder {
				return domain.HostedL3Lease{}, ErrStaleEpoch
			}
			return c.saveL3(prior, domain.HostedL3Lease{
				MemberID: prior.MemberID, Mode: prior.Mode, Runtime: prior.Runtime, Epoch: prior.Epoch + 1,
			})
		}
		// An unchanged grant can be renewed even after L0 has been away past expiry.
		if !req.Acquire && holder {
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
		err = c.liveHost(c.tx, req.NodeID, req.MemberID, req.Instance)
		// A host that the selection does not fit is not registered: name the cause.
		if block := hostBlock(prior, req.Runtime, c.at); block != "" && (err == nil || errors.Is(err, ErrStaleEpoch)) {
			err = fmt.Errorf("%w: %s", ErrHostL3LeaseHeld, block)
		}
		if err != nil {
			return domain.HostedL3Lease{}, err
		}
		if req.Epoch != prior.Epoch {
			return domain.HostedL3Lease{}, ErrStaleEpoch
		}
		if !req.Acquire {
			if !holder {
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

// applyHostedL3Report folds one node heartbeat's hosted-L3 facts into the member's stored
// HostedL3Heartbeat and reports whether its restarts failed too often (SPEC §7.8; K2: now, nodeID,
// prior, and report are the only inputs). A report confirming the session alive (no exit, no failed restart) clears
// the restart streak; a failed restart attempt advances the counter and computes the next
// backoff deadline via HostL3Backoff; reaching HostL3RestartP0Threshold consecutive
// failures is the P0 condition. SessionID is set once and never cleared by a later report
// carrying none, so a resume always has the last-known session id. A deaf host does not advance
// LastSeenAt, so its supervisor counts as absent after the usual limit.
func applyHostedL3Report(prior domain.HostedL3Heartbeat, nodeID domain.ID, report domain.HostedL3Report, now time.Time) (domain.HostedL3Heartbeat, bool) {
	hb := prior
	hb.MemberID, hb.NodeID, hb.Epoch = report.MemberID, nodeID, report.Epoch
	if !report.Deaf() || hb.LastSeenAt.IsZero() {
		hb.LastSeenAt = now
	}
	hb.ContextLeftPct, hb.ContextUnavailableReason = report.ContextLeftPct, report.ContextUnavailableReason
	hb.Problem = report.Problem
	if report.SessionID != "" {
		hb.SessionID = report.SessionID
	}
	if hb.StartedAt.IsZero() {
		hb.StartedAt = now
	}
	failed := false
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
		failed = hb.RestartCount >= HostL3RestartP0Threshold
	case report.Exited:
		hb.Unavailable = "exited"
	default:
		hb.RestartCount, hb.NextRestartAt, hb.Unavailable = 0, time.Time{}, ""
	}
	hb.AttentionKind = report.AttentionKind
	if hb.AttentionKind == "" {
		hb.AttentionSince = time.Time{}
	} else if hb.AttentionSince.IsZero() {
		hb.AttentionSince = now
	}
	return hb, failed
}
