package kernel

import (
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestHeldOutsideEffectIsRefusedUpFront(t *testing.T) {
	for _, action := range []domain.SideEffectAction{
		domain.ActionDeploy, domain.ActionPublish, domain.ActionDelete, domain.ActionMessage, domain.ActionMerge,
	} {
		asked := action == domain.ActionMerge || action == domain.ActionDeploy
		t.Run(string(action), func(t *testing.T) {
			ff := newFleetFixture(t)
			d, req := setupGreenMerge(t, ff, "")
			ctx := t.Context()
			if action != domain.ActionMerge {
				req.Action, req.Target = action, "example.invalid/alice"
				req.OpID = domain.SideEffectOpID(d.ID, req.IntentRev, req.Action, req.Target)
			}
			for range 2 {
				res, err := ff.svc.CheckSideEffect(ctx, ff.nodeAct, req)
				if asked {
					check(t, err)
					equal(t, "held", res.Reason, authorizationRequired)
				} else if want := string(action) + " effects are not available yet: a held one cannot be put to a person, see docs/ROADMAP.md"; !errors.Is(err, ErrInvalid) || !strings.HasSuffix(err.Error(), want) {
					t.Fatalf("held %s = %+v, %v; want invalid %q", action, res, err, want)
				}
				req.Uncertainties = nil // the declaration is recorded, so a retry without it stays held
			}
			want := 0
			if asked {
				want = 1
			}
			equal(t, "side effect rows", len(unwrap(ff.db.tx.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID}))(t)), want)
			equal(t, "authorization questions", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), want)
		})
	}
}
