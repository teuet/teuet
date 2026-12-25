package integration

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

func TestFakeRuntimeDefaultAndConfiguredModels(t *testing.T) {
	t.Parallel()
	fakeBin := fakeBinary(t)
	host := plugin.NewHost()

	t.Run("unconfigured routes by difficulty", func(t *testing.T) {
		small := domain.ComplexityS
		medium := domain.ComplexityM
		strong := domain.TierStrong
		cases := []struct {
			name       string
			complexity *domain.ComplexityTier
			minTier    *domain.ModelTier
			wantModel  string
			wantEffort string
			wantTier   domain.ModelTier
		}{
			{name: "small item takes low", complexity: &small, wantModel: "fake-low", wantEffort: "low", wantTier: domain.TierLow},
			{name: "ordinary item takes mid", complexity: &medium, wantModel: "fake-mid", wantEffort: "medium", wantTier: domain.TierMid},
			{name: "min-model-tier strong takes strong", minTier: &strong, wantModel: "fake-strong", wantEffort: "high", wantTier: domain.TierStrong},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFleet(t)
				f.setCap(1000)
				node := f.registerNode("node-default", nil)
				ag := nodeagent.New(nodeagent.Config{
					NodeID:   node.ID,
					Runtimes: []nodeagent.RuntimeSpec{{Name: m1Runtime, Command: fakeBin, PoolID: "pool-default"}},
				}, kernelClient{f: f, node: nodePrincipal(node.ID)}, host, nil, nil, nil, f.clock)
				check(t, ag.Qualify(f.ctx()))
				_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(node.ID), kernel.HeartbeatRequest{NodeID: node.ID})
				check(t, err)

				d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
					KRID:           f.kr(),
					Owner:          owner.ID,
					Intent:         domain.IntentDraft{Goal: "Route " + tc.name},
					ComplexityTier: tc.complexity,
					MinModelTier:   tc.minTier,
				})
				check(t, err)
				f.sweep()
				leased, err := f.l0.PullLease(f.ctx(), nodePrincipal(node.ID), kernel.PullLeaseRequest{NodeID: node.ID})
				check(t, err)
				if leased.Run == nil {
					t.Fatalf("expected a leased worker run; dossier state=%s waiting=%s pools=%+v", d.State, d.WaitingOn, f.pools())
				}
				run := leased.Run
				if run.Model == nil || *run.Model != tc.wantModel || run.Effort != tc.wantEffort || run.ModelTier == nil || *run.ModelTier != string(tc.wantTier) {
					t.Fatalf("leased run = model:%v effort:%q tier:%v, want model:%q effort:%q tier:%q",
						run.Model, run.Effort, run.ModelTier, tc.wantModel, tc.wantEffort, tc.wantTier)
				}
			})
		}
	})

	t.Run("configured models ignore defaults", func(t *testing.T) {
		f := newFleet(t)
		f.setCap(1000)
		node := f.registerNode("node-configured", nil)
		ag := nodeagent.New(nodeagent.Config{
			NodeID: node.ID,
			Runtimes: []nodeagent.RuntimeSpec{{
				Name:    m1Runtime,
				Command: fakeBin,
				PoolID:  "pool-configured",
				Models:  []string{"custom-only"},
			}},
		}, kernelClient{f: f, node: nodePrincipal(node.ID)}, host, nil, nil, nil, f.clock)
		check(t, ag.Qualify(f.ctx()))
		_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(node.ID), kernel.HeartbeatRequest{NodeID: node.ID})
		check(t, err)

		var pools []domain.PoolSnapshot
		f.view(func(r store.Reader) error {
			var err error
			pools, err = r.Pools(f.ctx(), nil)
			return err
		})
		if len(pools) != 1 || !slices.Equal(pools[0].Models, []string{"custom-only"}) {
			t.Fatalf("configured pool models = %+v, want only [custom-only]", pools)
		}

		small := domain.ComplexityS
		_, err = f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID:           f.kr(),
			Owner:          owner.ID,
			Intent:         domain.IntentDraft{Goal: "Route configured model"},
			ComplexityTier: &small,
		})
		check(t, err)
		f.sweep()
		leased, err := f.l0.PullLease(f.ctx(), nodePrincipal(node.ID), kernel.PullLeaseRequest{NodeID: node.ID})
		check(t, err)
		if leased.Run == nil || leased.Run.Model == nil || *leased.Run.Model != "custom-only" {
			t.Fatalf("leased run = %+v, want model custom-only", leased.Run)
		}
	})
}
