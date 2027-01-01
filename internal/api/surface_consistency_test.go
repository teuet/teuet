package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// derivedKernel returns views carrying every L0-derived value the surfaces render.
type derivedKernel struct{ *testKernel }

var derivedNow = domain.NowView{
	ContractVersion: domain.ReadContractVersion, AsOf: testTime,
	Waiting: domain.Measured([]domain.DossierWait{{
		DossierID: "d1", State: domain.DossierOpen, WaitingOn: domain.WaitHuman,
		Detail: &domain.WaitDetail{Ref: "ask-1", Token: "field_acceptance"},
	}}, testTime),
	Budget:   domain.Unavailable[float64]("no spend cap", testTime),
	Coverage: []domain.CoverageGap{{Area: "cost", Item: "budget_remaining_usd", Reason: "no spend cap"}},
}

var derivedGoals = domain.GoalsView{Objectives: []domain.ObjectiveProgress{{KeyResults: []domain.KRProgress{{
	TotalDossiers: 3, Remaining: 2, Next: &domain.KRNext{DossierID: "d1", Why: "running"},
}}}}}

var derivedDossier = domain.DossierView{
	Wait: &domain.DossierWait{DossierID: "d1", WaitingOn: domain.WaitHuman, Detail: (*derivedNow.Waiting.Value)[0].Detail},
	Cost: domain.Measured(2.25, testTime),
}

var derivedBrief = domain.L3Brief{Totals: domain.BriefTotals{Objectives: domain.ListCount{Total: 25, HasMore: true}}}

func (k derivedKernel) Now(context.Context, domain.ID) (domain.NowView, error) {
	return derivedNow, nil
}
func (k derivedKernel) GoalsView(context.Context) (domain.GoalsView, error) {
	return derivedGoals, nil
}
func (k derivedKernel) ItemView(context.Context, domain.Principal, domain.ID) (kernel.ItemView, error) {
	return kernel.ItemView{DossierView: derivedDossier, AllowedActions: []string{"info"}}, nil
}
func (k derivedKernel) L3Brief(context.Context, domain.Principal, domain.ID) (domain.L3Brief, error) {
	return derivedBrief, nil
}

// TestViewsAreServedVerbatim pins K4 at the API boundary: the response body is the L0 view and
// nothing else, so the API recomputes, drops and renames no derived value the web UI reads.
func TestViewsAreServedVerbatim(t *testing.T) {
	handler := newTestServer(t, Config{Service: derivedKernel{newTestKernel()}}).Handler(TransportHTTP)
	for path, view := range map[string]any{
		"/api/v1/views/now":         derivedNow,
		"/api/v1/views/goals":       derivedGoals,
		"/api/v1/views/dossiers/d1": kernel.ItemView{DossierView: derivedDossier, AllowedActions: []string{"info"}},
		"/api/v1/l3/brief":          derivedBrief,
	} {
		res := hit(handler, "GET", path, "human-secret", "")
		want, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		if res.Code != 200 || res.Body.String() != string(want)+"\n" {
			t.Errorf("%s = %d %s\nwant the L0 view %s", path, res.Code, res.Body, want)
		}
	}
}
