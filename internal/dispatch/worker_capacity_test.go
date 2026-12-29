package dispatch

import (
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkerCapacityAdmitsFirstWorkersWhenNoReworkWaits(t *testing.T) {
	for _, scope := range []string{"pool", "runtime", "node limit", "reported total", "single pool", "single total"} {
		t.Run(scope, func(t *testing.T) {
			f := newChoiceFleet(t)
			f.online("bob", false)
			wantStarts := 3
			switch scope {
			case "pool":
				f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.RemainingUnits = intReading(3) })
			case "runtime":
				f.tx.limits = []domain.RunLimit{{Scope: "codex", Max: 3}}
			case "node limit":
				f.tx.limits = []domain.RunLimit{{Scope: "node/alice", Max: 3}}
			case "reported total":
				f.tx.beats = []domain.NodeHeartbeat{{NodeID: "alice", LastSeenAt: f.now, Capacity: &domain.NodeCapacity{More: 3}}}
			case "single pool":
				f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.RemainingUnits = intReading(1) })
				wantStarts = 1
			case "single total":
				f.tx.beats = []domain.NodeHeartbeat{{NodeID: "alice", LastSeenAt: f.now, Capacity: &domain.NodeCapacity{More: 1}}}
				wantStarts = 1
			}
			for _, id := range []domain.ID{"a", "b", "c"} {
				f.queue(id)
			}
			for i := range wantStarts {
				f.leases("alice", domain.ID("abc"[i:i+1]), 0)
			}
			f.waits("alice", 0)
		})
	}
}

func TestWorkerCapacityGivesReworkPlaceBeforeLastFirstRound(t *testing.T) {
	f := newChoiceFleet(t)
	f.online("bob", false)
	f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.RemainingUnits = intReading(3) })
	for _, id := range []domain.ID{"a", "b"} {
		f.queue(id)
		f.leases("alice", id, 0)
	}
	f.queue("c", func(d *domain.Dossier, _ *domain.Run) { d.Priority = new(10) })
	f.queue("rework", func(d *domain.Dossier, _ *domain.Run) { d.Priority = new(20) })
	f.ended("previous", "item-rework", "alice", "codex")
	f.leases("alice", "rework", 0)
	f.waits("alice", 0)
}

func TestContinuedWorkerTakesEligiblePoolBeforeFirstRound(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*domain.Dossier, *domain.Run)
		want domain.ID
	}{
		{name: "lower priority", want: "rework"},
		{name: "no model", edit: func(d *domain.Dossier, _ *domain.Run) { d.MinModelTier = new(domain.TierStrong) }, want: "first"},
		{name: "dependency", edit: func(d *domain.Dossier, _ *domain.Run) { d.DependsOn = []domain.ID{"item-first"} }, want: "first"},
		{name: "quota on required pool", edit: func(d *domain.Dossier, _ *domain.Run) { d.RequiredCapabilities = []string{"claude"} }, want: "first"},
		{name: "human first", want: "first"},
		{name: "supervisor first", want: "first"},
		{name: "review", want: "review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChoiceFleet(t)
			f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.RemainingUnits = intReading(0) })
			f.queue("first", func(d *domain.Dossier, _ *domain.Run) {
				d.Priority = new(10)
				by := map[string]domain.PrincipalKind{"human first": domain.PrincipalHuman, "supervisor first": domain.PrincipalL3}[tc.name]
				if by != "" {
					d.First = &domain.Setting{By: domain.Principal{Kind: by}, At: f.now}
				}
			})
			f.queue("rework", func(d *domain.Dossier, r *domain.Run) {
				d.Priority = new(20)
				r.Cause = domain.RunCauseConflict
				if tc.edit != nil {
					tc.edit(d, r)
				}
			})
			f.ended("previous", "item-rework", "alice", "codex")
			if tc.name == "review" {
				f.review("review")
				d := f.tx.dossiers["item-review"]
				d.Priority = new(15)
				f.tx.dossiers[d.ID] = d
			}
			f.leases("alice", tc.want, 0)
		})
	}
}

func TestContinuedWorkerKeepsAlternativePoolAheadOfFirstRound(t *testing.T) {
	f := newChoiceFleet(t)
	f.queue("first", func(d *domain.Dossier, _ *domain.Run) {
		d.Priority = new(10)
		d.RequiredCapabilities = []string{"claude"}
	})
	f.queue("rework")
	f.ended("previous", "item-rework", "alice", "codex")
	f.waits("bob", 0)
	f.leases("alice", "rework", 0)
	f.leases("bob", "first", 0)
}

func TestContinuedWorkerLeavesUnmatchedPoolOpen(t *testing.T) {
	f := newChoiceFleet(t)
	f.queue("first", func(d *domain.Dossier, _ *domain.Run) {
		d.Priority = new(10)
		d.RequiredCapabilities = []string{"claude"}
	})
	f.queue("rework", func(d *domain.Dossier, _ *domain.Run) {
		d.RequiredCapabilities = []string{"codex"}
	})
	f.ended("previous", "item-rework", "alice", "codex")
	f.leases("bob", "first", 0)
	f.leases("alice", "rework", 0)
}

func TestContinuedWorkerTakesLastPlaceSharedByPools(t *testing.T) {
	for _, tc := range []struct {
		scope string
		free  int
		want  domain.ID
	}{{"machine total", 1, "rework"}, {"runtime limit", 1, "rework"}, {"machine total", 2, "first"}} {
		t.Run(fmt.Sprintf("%s with %d free", tc.scope, tc.free), func(t *testing.T) {
			f := newChoiceFleet(t)
			f.online("bob", false)
			second := "claude"
			if tc.scope == "runtime limit" {
				second = "codex"
				f.tx.limits = []domain.RunLimit{{Scope: "codex", Max: 3 + tc.free}}
			} else {
				f.tx.limits = []domain.RunLimit{{Scope: "node/alice", Max: 3 + tc.free}}
			}
			node := f.tx.nodes["alice"]
			node.Runtimes = []string{"codex", "claude"}
			f.tx.nodes["alice"] = node
			// Only the second pool offers the strong model that the rework needs.
			f.pool("pool-bob", func(p *domain.PoolSnapshot) {
				p.NodeID, p.Runtime, p.Models = "alice", second, []string{"strong-model"}
				p.ModelCapabilities = []domain.ModelCapability{{Name: "strong-model", Tier: domain.TierStrong, Cost: new(5.0)}}
			})
			for _, id := range []domain.ID{"x", "y", "z"} {
				f.queue(id, func(_ *domain.Dossier, r *domain.Run) {
					r.LeaseEpoch, r.NodeID, r.PoolID, r.Runtime = 1, "alice", "pool-alice", "codex"
					r.LeasedAt, r.LeaseExpiresAt = &f.now, new(f.now.Add(time.Hour))
				})
			}
			f.ended("previous-x", "item-x", "alice", "codex")
			f.queue("first", func(d *domain.Dossier, _ *domain.Run) { d.Priority = new(10) })
			f.queue("rework", func(d *domain.Dossier, _ *domain.Run) {
				d.Priority, d.MinModelTier = new(20), new(domain.TierStrong)
			})
			f.ended("previous", "item-rework", "alice", "codex")
			if run := f.pull("alice", 0); run == nil || run.ID != tc.want {
				t.Fatalf("got %+v, want %s", run, tc.want)
			}
		})
	}
}
