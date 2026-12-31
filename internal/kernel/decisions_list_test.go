package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// decisions lists what the alert or goal with this ref asks the owner or their supervisor to decide.
func decisions(t *testing.T, f *fixture, ref domain.ID) []domain.StatusLine {
	t.Helper()
	view := unwrap(f.svc.AttentionView(t.Context(), owner, ""))(t)
	return slices.DeleteFunc(append(view.Owner, view.L3...), func(l domain.StatusLine) bool { return l.Ref != ref })
}

// The decisions list holds only what somebody can choose now (SPEC §14.1): a quota failover and
// a goal before its due date are none, nor is a notice (TestCombinedFailureTellsEachOwnerOnce).
func TestOnlyDecisionsReachTheDecisionsList(t *testing.T) {
	t.Run("quota failover", func(t *testing.T) {
		f := newNodeFixture(t)
		node := f.registerNode("node-quota")
		report := func() {
			f.clock.at = f.clock.at.Add(time.Minute)
			unwrap(f.svc.ReportProbe(t.Context(), domain.Principal{ID: node.ID, Kind: domain.PrincipalNode},
				ReportProbeRequest{PoolID: "pool-quota", NodeID: node.ID, Runtime: "fake", ErrorClass: "quota"}))(t)
		}
		report()
		alert, ok := f.openAlert(domain.AlertFailover, "quota_exhausted:pool-quota")
		equal(t, "failover told", ok, true)
		equal(t, "decisions", len(decisions(t, f, alert.ID)), 0)
		for range 2 { // a later reading of the closed pool starts no new failover
			check(t, f.svc.Sweep(t.Context()))
			_, ok = f.openAlert(domain.AlertFailover, "quota_exhausted:pool-quota")
			equal(t, "open once failed over", ok, false)
			report()
		}
		now := unwrap(f.svc.Now(t.Context(), owner.ID))(t)
		equal(t, "the pool stays with the quota", slices.ContainsFunc(now.Status, func(l domain.StatusLine) bool {
			return l.Group == domain.StatusQuota && l.Ref == "pool-quota"
		}), true)
	})

	t.Run("landed goal before its date", func(t *testing.T) {
		f := newStatusFixture(t)
		f.item("landed", domain.DossierConfirmed, domain.WaitNone)
		due := f.clock.at.AddDate(0, 0, 2).Format(time.DateOnly)
		check(t, f.svc.EditKeyResult(t.Context(), owner, f.kr.ID, f.kr.Title, domain.GoalFields{DueOn: &due}))
		equal(t, "lines before the date", lineOf(unwrap(f.svc.Now(t.Context(), owner.ID))(t).Status, f.kr.ID), nil)
		f.clock.at = f.clock.at.AddDate(0, 0, 3)
		lines := decisions(t, f.fixture, f.kr.ID)
		if len(lines) != 1 || lines[0].Next != "close" {
			t.Fatalf("decisions from the date = %+v, want to close the goal", lines)
		}
	})
}
