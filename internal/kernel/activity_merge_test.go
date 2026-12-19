package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A landing caused by a human approval is one "approved and landed" line, not an approval line plus a landing line.
func TestActivityMergesApprovalWithLanding(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	for range 3 {
		d := f.deliver(f.create())
		unwrap(f.svc.RecordVerdict(ctx, owner, verdict(d, "approve-"+string(d.ID), domain.DecisionApprove)))(t)
		f.clock.at = f.clock.at.Add(time.Minute)
	}
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	equal(t, "one line", len(team.Decisions.Items), 1)
	d := team.Decisions.Items[0]
	equal(t, "kind", d.Kind, "approve_landed")
	equal(t, "actor", d.Actor, owner.ID)
	equal(t, "total", d.Total, 3)
}
