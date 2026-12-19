package kernel

import (
	"context"
	"errors"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// RunLeaderLoop runs maintenance while the elected database session holds the lease.
func RunLeaderLoop(ctx context.Context, svc Service, cfg LeaderConfig) error {
	if cfg.Elector == nil {
		return invalid("leader loop requires an elector")
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = 2 * time.Second
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = 30 * time.Second
	}
	for ctx.Err() == nil {
		lease, acquired, err := cfg.Elector.TryAcquire(ctx)
		switch {
		case err != nil:
			leaderError(ctx, cfg, err)
		case acquired && lease != nil:
			runLeadership(ctx, svc, cfg, lease)
		case acquired:
			return invalid("elector acquired leadership without a lease")
		}
		timer := time.NewTimer(cfg.RetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}

func runLeadership(ctx context.Context, svc Service, cfg LeaderConfig, lease store.LeaderLease) {
	term, cancel := context.WithCancel(ctx)
	lost := lease.Lost()
	go func() {
		select {
		case <-lost:
			cancel()
		case <-term.Done():
		}
	}()
	defer func() {
		cancel()
		if cfg.OnLeaderChange != nil {
			cfg.OnLeaderChange(false)
		}
		release, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		leaderError(release, cfg, lease.Release(release))
	}()
	if cfg.OnLeaderChange != nil {
		cfg.OnLeaderChange(true)
	}
	ticker := time.NewTicker(cfg.SweepInterval)
	defer ticker.Stop()
	var maintainPartitions func()
	if s, ok := svc.(*service); ok {
		if db, ok := s.db.(store.TeamDatabase); ok {
			maintainPartitions = partitionMaintenance(term, cfg, db, s.clock)
		}
	}
	for {
		select {
		case <-term.Done():
			return
		case <-lost:
			return
		default:
		}
		if maintainPartitions != nil {
			maintainPartitions()
		}
		leaderError(term, cfg, svc.Sweep(term))
		select {
		case <-term.Done():
			return
		case <-ticker.C:
		}
	}
}

func partitionMaintenance(ctx context.Context, cfg LeaderConfig, db store.Database, clock domain.Clock) func() {
	var lastMonth string
	return func() {
		at := utc(clock.Now())
		month := at.Format("2006-01")
		if month == lastMonth {
			return
		}
		err := store.EnsureAuditPartitions(ctx, db, at, at.AddDate(0, 1, 0))
		leaderError(ctx, cfg, err)
		if err == nil {
			lastMonth = month
		}
	}
}

func leaderError(ctx context.Context, cfg LeaderConfig, err error) {
	if err != nil && cfg.OnSweepError != nil && !(ctx.Err() != nil && errors.Is(err, ctx.Err())) {
		cfg.OnSweepError(err)
	}
}
