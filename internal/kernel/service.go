package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

var l0 = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}

type service struct {
	db            store.Store
	clock         domain.Clock
	ids           domain.IDGenerator
	cfg           Config
	steering      steer.Processor
	intake        work.Processor
	notifications sync.Mutex
	// retentionHour is the last UTC hour whose sweep ran retention: outbox pruning
	// and CAS expiry are idempotent and day-scale, so once an hour bounds their scans.
	retentionHour atomic.Int64
	// proposerCheck is when the sweep last looked for proposer triggers (UnixNano). Collecting
	// signals reads the whole audit log inside the sweep's write transaction, and signal
	// clusters build over hours, so serve runs it at most once per cfg.ProposerCheckInterval.
	proposerCheck atomic.Int64
	// teamScanMu guards teamScan, the cached full steer/verdict/audit scan TeamView's Decisions
	// and Evidence (and its member- or window-filtered history lists) reuse across repeat reads
	// at the same ledger position (SPEC §14.1).
	teamScanMu sync.Mutex
	teamScan   *teamScanCache
	// effCache memoizes EfficiencyView by requested window (see cachedEfficiencyView in
	// queries.go): a window aggregate is recomputed on the next ledger mutation, but never
	// more than once per effRecomputeInterval even on a busy ledger (live-budget requirement
	// 5) -- a request inside that window gets the last computed result, marked Stale.
	effCache   map[effCacheKey]effCacheEntry
	effCacheMu sync.Mutex
	// headline memoizes the team headline cost for effRecomputeInterval (see teamHeadlineCost).
	headline   *headlineMemo
	headlineMu sync.Mutex
	// batchSuiteMu guards batchSuite, this node's own in-process counters for when a
	// batch-suite run on main is due (SPEC §4, requirement 3): a throttle, not ledger
	// truth, same class as retentionHour above.
	batchSuiteMu sync.Mutex
	batchSuite   batchSuiteState
	// processGone holds each node's latest answer whether the process of a leased run is gone
	// (SPEC §4.5). It is lost with L0, which then waits for the next heartbeat.
	processGoneMu sync.Mutex
	processGone   map[domain.ID]map[domain.ID]bool
	// failures holds what the evidence of each failed check says, by its hash (see explain).
	failures sync.Map
}

var (
	_ Service         = (*service)(nil)
	_ steer.Lifecycle = (*steerEffects)(nil)
	_ work.Lifecycle  = (*service)(nil)
	_ coord.Lifecycle = coordEffects{}
	_ inbox.Lifecycle = inboxEffects{}
)

type command struct {
	s       *service
	ctx     context.Context
	tx      store.Tx
	actor   domain.Principal
	at      time.Time
	planner *domain.HostedL3Lease // validated for this transaction only
	mark    *domain.ActionMark    // operator action token stamped on the command's primary event
	relay   *domain.MessageRelay  // verified person's message backing a relayed goal write
	answer  *delegatedAnswer      // set when an L3 answers an Ask under a grant
	work    *workAnswerResult     // set when answering a cross-member work request
	retired *retiredNodesCache    // shared across every copy of this command within one transaction
}

func utc(t time.Time) time.Time { return domain.UTC(t) }

func (s *service) update(ctx context.Context, actor domain.Principal, apply func(command) error) error {
	_, err := write(ctx, s, actor, func(c command) (struct{}, error) { return struct{}{}, apply(c) })
	return err
}

func (s *service) plannerUpdate(ctx context.Context, actor domain.Principal, apply func(command) error) error {
	_, err := plannerWrite(ctx, s, actor, func(c command) (struct{}, error) { return struct{}{}, apply(c) })
	return err
}

func write[T any](ctx context.Context, s *service, actor domain.Principal, apply func(command) (T, error)) (T, error) {
	return mutate(ctx, s, actor, false, apply)
}

func plannerWrite[T any](ctx context.Context, s *service, actor domain.Principal, apply func(command) (T, error)) (T, error) {
	return mutate(ctx, s, actor, true, apply)
}

// Check any supplied session before business logic or replay. Planner commands
// also require proof from managed members using a plain human credential.
func mutate[T any](ctx context.Context, s *service, actor domain.Principal, planning bool, apply func(command) (T, error)) (T, error) {
	var result, zero T
	if !authenticated(actor) {
		return zero, ErrForbidden
	}
	err := s.db.Update(ctx, func(tx store.Tx) error {
		c := command{s: s, ctx: ctx, tx: tx, actor: actor, at: utc(s.clock.Now()), retired: &retiredNodesCache{}}
		var err error
		c.planner, err = c.plannerLease(planning)
		if err != nil {
			return err
		}
		result, err = apply(c)
		return err
	})
	if err != nil {
		return zero, err
	}
	s.flushNotifications(ctx)
	return result, nil
}

func read[T any](ctx context.Context, db store.Store, load func(store.Reader) (T, error)) (T, error) {
	var result T
	err := db.View(ctx, func(r store.Reader) error {
		var err error
		result, err = load(r)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return result, nil
}

func (s *service) viewDB() store.Store {
	if s.cfg.ReadDB != nil {
		return s.cfg.ReadDB
	}
	return s.db
}

func authenticated(actor domain.Principal) bool {
	if strings.TrimSpace(string(actor.ID)) == "" || strings.HasPrefix(string(actor.ID), invitePrefix) {
		return false
	}
	if actor.ID == l0.ID || actor.Kind == domain.PrincipalKernel {
		return actor == l0
	}
	switch actor.Kind {
	case domain.PrincipalHuman, domain.PrincipalL3, domain.PrincipalRun, domain.PrincipalNode, domain.PrincipalViewer:
		return true
	default:
		return false
	}
}

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalid, reason) }

func (c command) event(kind domain.EventKind, entity domain.EntityKind, id domain.ID, dossier *domain.ID) domain.AuditRow {
	ev := domain.AuditRow{
		EventID: c.s.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id,
		DossierID: dossier, Actor: c.actor, At: c.at,
	}
	// Only a proven session leaves a proof digest on the planner lease.
	ev.Detail.BySupervisor = c.actor.Kind == domain.PrincipalHuman && c.planner != nil && c.planner.ProofHash != ""
	if c.relay != nil && (entity == domain.EntityObjective || entity == domain.EntityKeyResult) {
		relay := *c.relay
		ev.Detail.Relay = &relay
	}
	return ev
}

func (c command) touch(d domain.Dossier) error {
	if !c.at.After(d.LastEventAt) {
		return nil
	}
	return c.tx.TouchDossier(c.ctx, d.ID, c.event(domain.EventDossierTouched, domain.EntityDossier, d.ID, &d.ID))
}

func fieldChange[T any](changes []domain.FieldChange, name string, before, after T) ([]domain.FieldChange, error) {
	oldJSON, err := json.Marshal(before)
	if err != nil {
		return nil, err
	}
	newJSON, err := json.Marshal(after)
	if err != nil {
		return nil, err
	}
	if string(oldJSON) == string(newJSON) {
		return changes, nil
	}
	return append(changes, domain.FieldChange{Field: name, Before: oldJSON, After: newJSON}), nil
}

func (s *service) RegisterRepository(ctx context.Context, actor domain.Principal, root string) (domain.Repository, error) {
	return s.RegisterRepositoryWithOptions(ctx, actor, work.RegisterRequest{Root: root})
}

func (s *service) RegisterRepositoryWithOptions(ctx context.Context, actor domain.Principal, req work.RegisterRequest) (domain.Repository, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Repository{}, ErrForbidden
	}
	return write(ctx, s, actor, func(c command) (domain.Repository, error) {
		if s.intake == nil {
			return domain.Repository{}, invalid("repository intake is unavailable")
		}
		repo, err := s.intake.RegisterWithOptions(ctx, c.tx, actor, req, c.at)
		if err != nil || req.Targets == nil || slices.Equal(req.Targets, repo.Targets) {
			return repo, err
		}
		return c.setTargets(repo, req.Targets)
	})
}

func (s *service) BindRef(ctx context.Context, actor domain.Principal, req work.BindRequest) (domain.Repository, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Repository{}, ErrForbidden
	}
	return write(ctx, s, actor, func(c command) (domain.Repository, error) {
		if s.intake == nil {
			return domain.Repository{}, invalid("repository intake is unavailable")
		}
		before, err := c.tx.Repository(ctx, req.RepoID)
		if err != nil {
			return domain.Repository{}, err
		}
		after, err := s.intake.Bind(ctx, c.tx, actor, req, c.at)
		if err != nil {
			return domain.Repository{}, err
		}
		return after, c.checkBind(before, after, req.Ref, req.DossierID)
	})
}

func (s *service) Ingest(ctx context.Context, scan observer.Scan) error {
	return s.update(ctx, l0, func(c command) error {
		if s.intake == nil {
			return invalid("repository intake is unavailable")
		}
		return s.intake.Ingest(ctx, c.tx, s, scan, c.at)
	})
}

func (s *service) Claim(ctx context.Context, actor domain.Principal, req work.ClaimRequest) (work.ClaimResult, error) {
	if actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3 {
		return work.ClaimResult{}, ErrForbidden
	}
	return plannerWrite(ctx, s, actor, func(c command) (work.ClaimResult, error) {
		if s.intake == nil {
			return work.ClaimResult{}, invalid("repository intake is unavailable")
		}
		if req.DossierID != nil {
			d, err := c.tx.Dossier(ctx, *req.DossierID)
			if err != nil {
				return work.ClaimResult{}, err
			}
			if err := c.requireMayChangeItem(d.Owner); err != nil {
				return work.ClaimResult{}, err
			}
		}
		return s.intake.Claim(ctx, c.tx, s, actor, req, c.at)
	})
}

func (s *service) ClaimRef(ctx context.Context, actor domain.Principal, req work.ClaimRefRequest) (work.ClaimRefResult, error) {
	if actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3 {
		return work.ClaimRefResult{}, ErrForbidden
	}
	return plannerWrite(ctx, s, actor, func(c command) (work.ClaimRefResult, error) {
		if s.intake == nil {
			return work.ClaimRefResult{}, invalid("repository intake is unavailable")
		}
		if req.DossierID != nil {
			d, err := c.tx.Dossier(ctx, *req.DossierID)
			if err != nil {
				return work.ClaimRefResult{}, err
			}
			if err := c.requireMayChangeItem(d.Owner); err != nil {
				return work.ClaimRefResult{}, err
			}
		}
		return s.intake.ClaimRef(ctx, c.tx, s, actor, req, c.at)
	})
}
