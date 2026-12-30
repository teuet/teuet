package store

import (
	"fmt"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func TestSideEffectMergeProbes(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		ctx := t.Context()
		db := open()
		d, other, _, node := seedFleetBase(t, db, testTime)
		run := domain.Run{ID: "run-1", Role: domain.RunMerge, Runtime: "merge", NodeID: node.ID, LeaseEpoch: 1, QueuedAt: testTime}
		const (
			local    = "repo-1:refs/heads/main"
			external = "example.invalid/project:main"
			ref      = "change-1"
		)
		cases := []struct {
			state  domain.SideEffectState
			target string
			ref    string
			reason string
		}{
			{domain.SideEffectRequested, local, ref, ""},
			{domain.SideEffectSubmitted, local, ref, ""},
			{domain.SideEffectSubmitted, external, "", ""},
			{domain.SideEffectOutcomeUnknown, local, "", ""},
			{domain.SideEffectOutcomeUnknown, local, ref, ""},
			{domain.SideEffectOutcomeUnknown, external, "", ""},
			{domain.SideEffectFenceRejected, local, ref, ""},
			{domain.SideEffectFenceRejected, external, "", ""},
			{domain.SideEffectFenceRejected, external, ref, ""},
			{domain.SideEffectFenceRejected, external, ref, merge.ReasonExternalClosed},
			{domain.SideEffectFenceRejected, external, ref, merge.ReasonExternalWithdrawn + ": explanation"},
			{domain.SideEffectFenceRejected, external, ref, merge.ReasonContentMismatch + ": explanation"},
			{domain.SideEffectFenceRejected, external, ref, merge.ReasonExternalClosed + "_later"},
			{domain.SideEffectCommitted, local, "", ""},
			{domain.SideEffectCommitted, local, ref, ""},
			{domain.SideEffectCommitted, external, "", ""},
		}
		must(t, db.Update(ctx, func(tx Tx) error {
			must(t, tx.InsertRun(ctx, run, event("ev-run", domain.EventRunQueued, domain.EntityRun, run.ID)))
			for i, tc := range cases {
				for _, action := range []domain.SideEffectAction{domain.ActionMerge, domain.ActionPush} {
					for _, item := range []domain.ID{d.ID, other.ID} {
						effect := domain.SideEffect{DossierID: item, RunID: run.ID, LeaseEpoch: 1,
							IntentRev: domain.Revision(i + 1), Action: action, Target: tc.target,
							State: tc.state, ResultRef: tc.ref, Reason: tc.reason, RequestedAt: testTime, UpdatedAt: testTime}
						effect.OpID = domain.SideEffectOpID(item, effect.IntentRev, action, tc.target)
						must(t, tx.InsertSideEffect(ctx, effect, event(domain.ID(fmt.Sprintf("ev-%s", effect.OpID)),
							domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(effect.OpID))))
					}
				}
			}
			return nil
		}))
		// A legacy empty string and a SQL NULL must both decode as a missing result.
		execute(t, db, `UPDATE side_effects SET result_ref = '', reason = ''
			WHERE dossier_id = 'd-1' AND action = 'merge' AND state = 'committed' AND result_ref IS NULL`)
		must(t, db.View(ctx, func(r Reader) error {
			all, err := r.SideEffects(ctx, SideEffectFilter{})
			must(t, err)
			for _, filter := range []SideEffectFilter{
				{Scope: SideEffectsMergeProbes},
				{DossierID: &d.ID, Scope: SideEffectsMergeProbes},
				{DossierID: &d.ID, Scope: SideEffectsMergeProbesOrRequested},
			} {
				want := slices.DeleteFunc(slices.Clone(all), func(se domain.SideEffect) bool {
					if filter.DossierID != nil && se.DossierID != *filter.DossierID {
						return true
					}
					unrecorded := se.Action == domain.ActionMerge && !merge.IsExternal(se) &&
						(se.State == domain.SideEffectOutcomeUnknown || se.State == domain.SideEffectCommitted && se.ResultRef == "")
					requested := filter.Scope == SideEffectsMergeProbesOrRequested && se.State == domain.SideEffectRequested
					return !merge.ExternalOpen(se) && !unrecorded && !requested
				})
				got, err := r.SideEffects(ctx, filter)
				must(t, err)
				equal(t, got, want)
			}
			return nil
		}))
	})
}
