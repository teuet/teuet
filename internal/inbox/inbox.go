// Package inbox aggregates Asks, steer disputes,
// and operational alerts, plus safe Ask timeout sweeps and daily/P1 digests (SPEC §2.5, §7.1, §7.4, §8.2).
package inbox

import (
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// Inbox digest and Ask deadline defaults (SPEC §7.4, §8.2, Appendix A).
const (
	P1DigestInterval     = 4 * time.Hour
	DigestOverdue        = 25 * time.Hour // a day and one hour without a delivered daily digest
	AuthDeadline         = 24 * time.Hour
	IrreversibleDeadline = 24 * time.Hour
	TradeoffDeadline     = 48 * time.Hour
	AcceptanceDeadline   = 72 * time.Hour

	// DigestDaily and DigestP1Batch are the ledger kinds for daily and batched digests.
	DigestDaily   = "daily"
	DigestP1Batch = "p1_batch"
)

// Lifecycle applies safe Ask-timeout effects (park or escalate) within the caller's transaction
// without inbox importing the kernel package (SPEC §2.5 Q1, §7.4).
// Authorization and irreversible-risk Asks MUST NEVER resolve to an approval.
type Lifecycle interface {
	ParkForAskTimeout(ctx context.Context, tx store.Tx, dossierID domain.ID, askID domain.ID, now time.Time) error
	EscalateAskTimeout(ctx context.Context, tx store.Tx, ask domain.Ask, now time.Time) error
}

// TimeoutResult lists the Asks closed by a timeout sweep (SPEC §2.5, §7.4).
type TimeoutResult struct {
	TimedOut []domain.Ask
}

// NotifyFunc pushes a P0 item or digest to a secondary notification channel (SPEC §7.4, §8.2).
// When nil, L0 creates no digest and queues no push-only message.
type NotifyFunc func(ctx context.Context, tier domain.InboxTier, text string) (accepted bool, unavailableReason string, err error)

// DigestRequest asks the router to emit a daily or P1 batched digest for PeriodKey (SPEC §7.4, §8.2).
type DigestRequest struct {
	Kind      string
	Addressee domain.ID
	Recipient domain.ID
	PeriodKey string
	Now       time.Time
	Notify    NotifyFunc

	// Headline, when set, supplies the first line of a new digest.
	Headline func() string
	// Supplement, when set, supplies a last line; an empty one is left out.
	Supplement func() string
}

// DigestResult reports the durable digest row and whether a new digest was recorded (SPEC §7.4, §8.2).
type DigestResult struct {
	Created bool
	Digest  domain.Digest
}

// Router aggregates unified inbox groups, enforces safe Ask timeouts, and emits digests (SPEC §2.5, §7.4, §8.2).
type Router interface {
	Aggregate(ctx context.Context, r store.Reader, now time.Time) ([]domain.InboxGroup, error)
	Timeouts(ctx context.Context, tx store.Tx, lifecycle Lifecycle, now time.Time) (TimeoutResult, error)
	Digest(ctx context.Context, tx store.Tx, req DigestRequest) (DigestResult, error)
}

// New constructs the deterministic inbox router (SPEC §1.3 K2, §7.4).
// Time and IDs are supplied by the caller. Aggregate does not mint IDs.
func New(ids domain.IDGenerator) Router {
	return &router{ids: ids}
}

// DigestDelivered reports whether a daily digest reached somebody that at the time at was not yet overdue (SPEC §8.2).
func DigestDelivered(digests []domain.Digest, at time.Time) bool {
	return slices.ContainsFunc(digests, func(d domain.Digest) bool {
		return d.Kind == DigestDaily && d.Delivered && d.SentAt.Add(DigestOverdue).After(at)
	})
}
