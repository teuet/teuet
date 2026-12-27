package kernel

import (
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// useScheduler replaces the fixture's fake dispatch by the real scheduler, so a repetition goes
// through its enqueue and pull checks (open Asks included).
func (ff *fleetFixture) useScheduler() {
	ff.t.Helper()
	ctx := ff.t.Context()
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(ff.t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, AllowedRepos: []domain.ID{"repo-1"}, OK: true,
	}))(ff.t)
}
