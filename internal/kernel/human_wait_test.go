package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// A required human check is acceptance evidence the owner still owes: after delivery the record says
// waiting on human, nothing confirms without the decision, and the decision settles the wait.
func TestUndecidedRequiredHumanCheckWaitsOnHumanAndHoldsConfirmation(t *testing.T) {
	f := newFixture(t)
	f.online()
	draft := f.draft()
	draft.Intent.Acceptance = []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "Approve the change", Required: true}}
	d := f.settle(f.deliver(unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t)))
	equal(t, "delivered", d.State, domain.DossierDelivered)
	equal(t, "owner still owes the decision", d.WaitingOn, domain.WaitHuman)

	unwrap(f.svc.RecordVerdict(t.Context(), owner, verdict(d, "approve", domain.DecisionApprove)))(t)
	d = f.dossier(d.ID)
	equal(t, "confirmed once decided", d.State, domain.DossierConfirmed)
	equal(t, "nothing owed", d.WaitingOn, domain.WaitNone)
}

func TestIdleWaitDistinguishesPendingApproval(t *testing.T) {
	f := newFixture(t)
	f.online()
	ctx := t.Context()
	svc := f.svc.(*service)
	svc.cfg.Audit = audit.New(f.ids)
	for _, tc := range []struct {
		name, taskType string
		checks         []domain.Check
		wantAlert      bool
	}{
		{name: "no required check"},
		{name: "human check", checks: []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "Approve the change", Required: true}}},
		{name: "missing command check", taskType: "deploy", wantAlert: true},
		{name: "open item without an Ask", wantAlert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft := f.draft()
			draft.TaskType = tc.taskType
			draft.Intent.Acceptance = tc.checks
			d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)
			if tc.name == "open item without an Ask" {
				d = unwrap(write(ctx, svc, owner, func(c command) (domain.Dossier, error) {
					return c.setWaiting(d, domain.WaitHuman, "decision_required")
				}))(t)
			} else {
				d = f.settle(f.deliver(d))
			}
			equal(t, "waiting on human", d.WaitingOn, domain.WaitHuman)
			check(t, svc.update(ctx, l0, func(c command) error { return c.sweepDetectors() }))
			check(t, f.backingStore().View(ctx, func(r store.Reader) error {
				alerts, err := r.Alerts(ctx, new(domain.AlertOpen))
				if err != nil {
					return err
				}
				found := false
				for _, alert := range alerts {
					if alert.RootCauseKey == "idle_wait:human:"+string(d.ID) {
						found = true
						equal(t, "alert tier", alert.Tier, domain.InboxP1)
					}
				}
				equal(t, "idle wait alert", found, tc.wantAlert)
				return nil
			}))
		})
	}
}
