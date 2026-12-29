package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func TestCorrectionReplacesTheSettledApproach(t *testing.T) {
	tip, settled := strings.Repeat("c", 40), "Reviewer requested changes:\nrename alice to bob"
	for name, reason := range map[string]string{
		"conflict": merge.ReasonRebaseConflict,
	} {
		t.Run(name, func(t *testing.T) {
			f := newL2Fixture(t)
			f.steer(owner, domain.SteerApproach, domain.SteerPayload{Approach: &settled})
			f.write(t, func(c command) error {
				d, err := c.tx.Dossier(c.ctx, f.d.ID)
				if err != nil {
					return err
				}
				_, err = c.sendBack(d, domain.SideEffect{ResultRef: tip, Reason: reason}, nil, "")
				return err
			})
			check(t, f.svc.Sweep(f.ctx))
			pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
			equal(t, "tip named by one correction", strings.Count(pull.Brief, "The previous delivery commit")+strings.Count(pull.Brief, "Rebase-only rework"), 1)
			if strings.Contains(pull.Brief, "rename alice") {
				t.Errorf("the brief repeats the settled approach:\n%s", pull.Brief)
			}
			if approach := f.item().Approach; !strings.Contains(approach, tip) {
				t.Errorf("the item still shows the approach %q", approach)
			}
		})
	}
}
