package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestSlowMergeCheckWakesSupervisorOnceForBatch(t *testing.T) {
	f := queuedFaultFixture(t)
	ctx := t.Context()
	first := f.queueItem("first-in-stack", false)
	second := f.queueItem("second-in-stack", false)
	check(t, f.svc.ReportDefect(ctx, owner, DefectReport{DossierID: f.faulty}))
	run := f.pull().Run
	if run == nil || run.Role != domain.RunMerge {
		t.Fatalf("expected a merge batch, got %+v", run)
	}
	leases := []domain.LeaseHeartbeat{}
	check(t, f.db.View(ctx, func(r store.Reader) error {
		for _, candidate := range unwrap(r.ActiveRuns(ctx))(t) {
			if candidate.LeasedAt != nil && candidate.Role == domain.RunMerge {
				leases = append(leases, domain.LeaseHeartbeat{RunID: candidate.ID, LeaseEpoch: candidate.LeaseEpoch})
			}
		}
		return nil
	}))
	equal(t, "batch leases", len(leases), 2)

	alerts := func() (rows []domain.Alert) {
		check(t, f.db.View(ctx, func(r store.Reader) error {
			all := unwrap(r.Alerts(ctx, nil))(t)
			for _, a := range all {
				switch a.Kind {
				case "merge_check_slow":
					rows = append(rows, a)
				case domain.AlertRunSilent:
					if slices.Contains(a.DossierIDs, first.ID) || slices.Contains(a.DossierIDs, second.ID) {
						t.Errorf("batch duplicated by run_silent: %s", a.Message)
					}
				}
			}
			return nil
		}))
		return rows
	}

	beat := func(after time.Duration) {
		f.clock.at = f.clock.at.Add(after)
		unwrap(f.svc.Heartbeat(ctx, f.node, HeartbeatRequest{NodeID: f.node.ID, NodeNow: f.clock.at, Leases: leases}))(t)
	}
	for range 30 {
		beat(time.Minute)
	}
	f.sweep()
	equal(t, "no slow check at exactly thirty minutes", len(alerts()), 0)
	rows := unwrap(f.svc.Outbox(ctx, 0, 10000))(t)
	cursor := rows[len(rows)-1].Cursor
	beat(time.Second)
	f.sweep()
	got := alerts()
	if len(got) != 1 {
		t.Fatalf("slow check alerts after 30m1s = %v, want one for the batch", got)
	}
	equal(t, "alert owner", got[0].Addressee, owner.ID)
	if !slices.Equal(got[0].DossierIDs, []domain.ID{first.ID, second.ID}) ||
		!strings.Contains(got[0].Message, run.LeasedAt.Format(time.RFC3339)) {
		t.Fatalf("slow check must name both items and first lease: %+v", got[0])
	}
	wake := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
	if len(wake.Alerts) != 1 || wake.Alerts[0].ID != got[0].ID {
		t.Fatalf("wake alerts = %+v, want %s", wake.Alerts, got[0].ID)
	}

	beat(time.Second)
	f.sweep()
	equal(t, "next sweep keeps the same alert", alerts()[0].ID, got[0].ID)
	f.write(func(c command) {
		for _, lease := range leases {
			run := unwrap(c.tx.Run(ctx, lease.RunID))(t)
			run.EndedAt, run.Outcome = &c.at, ptr(domain.RunSucceeded)
			check(t, c.tx.UpdateRun(ctx, run.LeaseEpoch, run, c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID)))
		}
		check(t, c.sweepDetectors())
	})
	equal(t, "ended checks settle their alert", alerts()[0].State, domain.AlertResolved)
}
