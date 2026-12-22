package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestQueueWaitsForPoolAboutToReturn(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 18, 48, 50, 0, time.UTC)

	setup := func(t *testing.T, mutate func(poolA *domain.PoolSnapshot), reqCaps []string) (*fakeTx, Scheduler, domain.Node, domain.PoolSnapshot, domain.PoolSnapshot, domain.Run) {
		t.Helper()
		tx, d, node, poolA := seedBasicFixture(now)
		d.Owner = "alice"
		d.RequiredCapabilities = reqCaps
		node.Owner = "alice"
		node.AcceptFrom = []domain.ID{"alice", "bob"}
		node.Runtimes = []string{"codex", "claude"}
		poolA.ID = "pool-alice"
		poolA.Runtime = "codex"
		poolA.Models = []string{"codex-mid"}
		poolA.ModelCapabilities = []domain.ModelCapability{{Name: "codex-mid", Tier: domain.TierMid, Cost: floatPtr(1)}}
		tx.dossiers[d.ID] = d
		tx.nodes[node.ID] = node
		tx.pools = map[domain.ID]domain.PoolSnapshot{poolA.ID: poolA}

		poolB := domain.PoolSnapshot{
			ID:                "pool-bob",
			NodeID:            node.ID,
			Runtime:           "claude",
			Models:            []string{"claude-mid"},
			ModelCapabilities: []domain.ModelCapability{{Name: "claude-mid", Tier: domain.TierMid, Cost: floatPtr(5)}},
			AllowedRepos:      []domain.ID{"repo-1"},
			Circuit:           domain.CircuitClosed,
			RemainingUnits:    intReading(10),
			LastProbeAt:       &now,
			ProbeOK:           boolPtr(true),
			UpdatedAt:         now,
		}
		tx.pools[poolB.ID] = poolB

		s := New(&seqIDs{prefix: "qw"})
		res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
		if err != nil || !res.Queued || res.Run.PoolID != poolA.ID {
			t.Fatalf("Enqueue on pool-alice: res=%+v err=%v", res, err)
		}

		closedA := poolA
		closedA.Circuit = domain.CircuitOpen
		closedA.RemainingUnits = domain.Measured(0, now)
		closedA.RemainingFraction = domain.Measured(0.0, now)
		closedA.ProbeOK = boolPtr(false)
		mutate(&closedA)
		tx.pools[closedA.ID] = closedA
		return tx, s, node, closedA, poolB, *res.Run
	}

	cases := []struct {
		name     string
		mutate   func(p *domain.PoolSnapshot)
		reqCaps  []string
		wantWait bool
	}{
		{
			name: "reset in 10 minutes waits",
			mutate: func(p *domain.PoolSnapshot) {
				reset := now.Add(10 * time.Minute)
				p.ResetsAt = &reset
				p.RetryAt = &reset
			},
			wantWait: true,
		},
		{
			name: "reset 2 minutes ago within overdue grace waits",
			mutate: func(p *domain.PoolSnapshot) {
				reset := now.Add(-2 * time.Minute)
				p.ResetsAt = &reset
				p.RetryAt = &reset
			},
			wantWait: true,
		},
		{
			name: "reset in 2 hours moves",
			mutate: func(p *domain.PoolSnapshot) {
				reset := now.Add(2 * time.Hour)
				p.ResetsAt = &reset
				p.RetryAt = &reset
			},
			wantWait: false,
		},
		{
			name: "unknown reset moves",
			mutate: func(p *domain.PoolSnapshot) {
				retry := now.Add(3 * time.Minute)
				p.ResetsAt = nil
				p.RetryAt = &retry
			},
			wantWait: false,
		},
		{
			name: "overdue past 5 minutes moves",
			mutate: func(p *domain.PoolSnapshot) {
				reset := now.Add(-QuotaWaitOverdueGrace)
				p.ResetsAt = &reset
				p.RetryAt = &reset
			},
			wantWait: false,
		},
		{
			name: "non-quota unavailability moves even with short reset",
			mutate: func(p *domain.PoolSnapshot) {
				reset := now.Add(10 * time.Minute)
				p.ResetsAt = &reset
				p.RetryAt = &reset
				p.Unavailable = domain.PoolUnavailableRuntimeNotServed
			},
			wantWait: false,
		},
		{
			name: "item naming runtime keeps waiting even with 2 hour reset",
			mutate: func(p *domain.PoolSnapshot) {
				reset := now.Add(2 * time.Hour)
				p.ResetsAt = &reset
				p.RetryAt = &reset
			},
			reqCaps:  []string{"codex"},
			wantWait: true,
		},
	}

	for _, tc := range cases {
		t.Run("sweep/"+tc.name, func(t *testing.T) {
			tx, s, _, closedA, poolB, run := setup(t, tc.mutate, tc.reqCaps)
			pools := []domain.PoolSnapshot{closedA, poolB}
			reaped, err := s.ReapUnleasableQueuedRuns(ctx, tx, pools, now)
			if err != nil {
				t.Fatalf("ReapUnleasableQueuedRuns: %v", err)
			}
			if len(reaped) != 0 {
				t.Fatalf("unexpectedly reaped runs: %+v", reaped)
			}
			got := tx.runs[run.ID]
			if tc.wantWait {
				if got.PoolID != closedA.ID {
					t.Fatalf("sweep moved run to %s, want it to stay on %s", got.PoolID, closedA.ID)
				}
			} else {
				if got.PoolID != poolB.ID {
					t.Fatalf("sweep kept run on %s, want move to %s", got.PoolID, poolB.ID)
				}
			}
		})

		t.Run("pull/"+tc.name, func(t *testing.T) {
			tx, s, node, closedA, poolB, run := setup(t, tc.mutate, tc.reqCaps)
			pools := []domain.PoolSnapshot{closedA, poolB}
			pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now})
			if err != nil {
				t.Fatalf("Pull: %v", err)
			}
			if tc.wantWait {
				if pull.Leased {
					t.Fatalf("Pull leased run onto %s, want it to wait on %s", pull.Run.PoolID, closedA.ID)
				}
				if got := tx.runs[run.ID]; got.PoolID != closedA.ID {
					t.Fatalf("run pool = %s, want %s", got.PoolID, closedA.ID)
				}
			} else {
				if !pull.Leased || pull.Run.PoolID != poolB.ID {
					t.Fatalf("Pull = %+v, want leased on %s", pull, poolB.ID)
				}
			}
		})
	}
}
