package kernel

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil"
)

// wire serializes a view exactly as the API does (json.Marshal of the L0 view) and decodes it
// generically: this is what the web UI receives and reads.
func wire(t *testing.T, view any) any {
	t.Helper()
	data, err := json.Marshal(view)
	check(t, err)
	var out any
	check(t, json.Unmarshal(data, &out))
	return out
}

// at walks a dotted path ("a.0.b") through decoded JSON.
func at(t *testing.T, doc any, path string) any {
	t.Helper()
	for _, key := range strings.Split(path, ".") {
		switch node := doc.(type) {
		case map[string]any:
			doc = node[key]
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i >= len(node) {
				t.Fatalf("path %q: bad index %q", path, key)
			}
			doc = node[i]
		default:
			t.Fatalf("path %q: cannot descend into %T at %q", path, doc, key)
		}
	}
	return doc
}

// sameOnWire asserts the L0 value is what the serialized view carries at path (K4: no surface recomputes).
func sameOnWire(t *testing.T, doc any, path string, want any) {
	t.Helper()
	if got := fmt.Sprint(at(t, doc, path)); got != fmt.Sprint(want) {
		t.Errorf("%s on the wire = %s, L0 view = %v", path, got, want)
	}
}

// sameReading asserts a Reading is on the wire as its L0 value, or as its unavailable reason (K7).
func sameReading(t *testing.T, doc any, path string, r domain.Reading[float64]) {
	t.Helper()
	if r.Value != nil {
		sameOnWire(t, doc, path+".value", *r.Value)
	} else {
		sameOnWire(t, doc, path+".unavailable", r.Unavailable)
	}
}

// TestSurfacesRenderTheSameL0Values pins K4: each derived value is computed once in L0, and the
// serialized views (API JSON, read verbatim by the web UI) carry it unchanged, also across views.
func TestSurfacesRenderTheSameL0Values(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	// d1 is delivered at a recorded cost, then waits on a human ask; d2 waits on d1.
	d1 := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	check(t, ff.svc.Sweep(ctx))
	pulled := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	shipped, files := testutil.Bundle(t, "work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: shipped, BundleFiles: files, DeliverySHA256: &shipped[0].SHA256,
		Cost: ptr(1.25), CostBasis: ptr(domain.BasisMeasured),
	}))(t)
	ask := unwrap(ff.svc.OpenAsk(ctx, owner, askRequest(d1)))(t)
	d2 := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft(d1.ID)))(t)
	// More objectives than the L3 brief shows, so the brief must report a true total.
	for i := range briefLimit + 2 {
		unwrap(ff.svc.CreateObjective(ctx, owner, fmt.Sprintf("Extra %d", i), 1))(t)
	}

	ff.clock.at = ff.clock.at.Add(time.Minute) // keep the settled run inside the default metrics window
	now := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	dv := unwrap(ff.svc.DossierView(ctx, d1.ID))(t)
	goals := unwrap(ff.svc.GoalsView(ctx))(t)
	eff := unwrap(ff.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
	brief := unwrap(ff.svc.L3Brief(ctx, owner, owner.ID))(t)

	// Dossier state and waiting detail: the Now row, the drill-down and the dossier itself agree.
	wait := func(id domain.ID) (int, domain.DossierWait) {
		for i, w := range *now.Waiting.Value {
			if w.DossierID == id {
				return i, w
			}
		}
		t.Fatalf("no waiting row for %s", id)
		return 0, domain.DossierWait{}
	}
	nowWire, dvWire := wire(t, now), wire(t, dv)
	i1, w1 := wait(d1.ID)
	if w1.Detail == nil || w1.Detail.Ref != ask.ID || dv.Wait == nil || !reflect.DeepEqual(dv.Wait.Detail, w1.Detail) {
		t.Fatalf("wait detail differs: now=%+v dossier=%+v ask=%s", w1.Detail, dv.Wait, ask.ID)
	}
	p := fmt.Sprintf("waiting.value.%d", i1)
	sameOnWire(t, nowWire, p+".state", w1.State)
	sameOnWire(t, nowWire, p+".waiting_on", w1.WaitingOn)
	sameOnWire(t, nowWire, p+".detail.ref", w1.Detail.Ref)
	sameOnWire(t, dvWire, "wait.detail.ref", dv.Wait.Detail.Ref)
	sameOnWire(t, dvWire, "wait.detail.token", dv.Wait.Detail.Token)
	i2, w2 := wait(d2.ID)
	sameOnWire(t, nowWire, fmt.Sprintf("waiting.value.%d.detail.ref", i2), w2.Detail.Ref)
	equal(t, "dossier state across views", w1.State, ff.dossier(d1.ID).State)
	equal(t, "dependency detail names d1", w2.Detail.Ref, d1.ID)

	// Per-KR progress, next milestone and remaining count come from the Goals view alone.
	var kp domain.KRProgress
	var kpPath string
	for oi, o := range goals.Objectives {
		for ki, k := range o.KeyResults {
			if k.KeyResult.ID == ff.kr.ID {
				kp, kpPath = k, fmt.Sprintf("objectives.%d.key_results.%d", oi, ki)
			}
		}
	}
	goalsWire := wire(t, goals)
	if kp.Next == nil {
		t.Fatal("fixture KR has remaining work but no next milestone")
	}
	sameOnWire(t, goalsWire, kpPath+".total_dossiers", kp.TotalDossiers)
	sameOnWire(t, goalsWire, kpPath+".remaining", kp.Remaining)
	sameOnWire(t, goalsWire, kpPath+".next.dossier_id", kp.Next.DossierID)
	sameOnWire(t, goalsWire, kpPath+".next.why", kp.Next.Why)
	equal(t, "remaining counts d1 and d2", kp.Remaining, 2)

	// Capped lists report the same true total and has_more on the brief and on the wire.
	briefWire := wire(t, brief)
	equal(t, "objectives total", brief.Totals.Objectives.Total, len(goals.Objectives))
	equal(t, "objectives capped", len(brief.Objectives), l3BriefTopLimit)
	sameOnWire(t, briefWire, "totals.objectives.total", brief.Totals.Objectives.Total)
	sameOnWire(t, briefWire, "totals.objectives.has_more", brief.Totals.Objectives.HasMore)
	equal(t, "has_more is true", brief.Totals.Objectives.HasMore, true)
	sameOnWire(t, briefWire, "totals.waiting.total", brief.Totals.Waiting.Total)

	// Coverage aggregate: Now's own readings explain every gap, and the wire carries them verbatim.
	nowGaps := coverageGaps(now)
	if len(now.Coverage) == 0 || !reflect.DeepEqual(now.Coverage, nowGaps) {
		t.Fatalf("coverage = %+v, recomputed from the readings = %+v", now.Coverage, nowGaps)
	}
	sameOnWire(t, nowWire, "coverage.0.area", now.Coverage[0].Area)
	sameOnWire(t, nowWire, "coverage.0.item", now.Coverage[0].Item)
	sameOnWire(t, nowWire, "coverage.0.reason", now.Coverage[0].Reason)

	// Both cost views omit the reviewer's reservation until there is a run amount.
	hasReservation := false
	for _, run := range dv.Runs {
		if run.Role == domain.RunReviewer && run.EndedAt == nil && run.ReservedCost > 0 {
			hasReservation = true
		}
	}
	if !hasReservation {
		t.Fatal("fixture needs an unsettled reviewer reservation")
	}
	sameReading(t, dvWire, "cost", dv.Cost)
	sameReading(t, nowWire, "budget_remaining_usd", now.Budget)
	equal(t, "drill-down cost", *dv.Cost.Value, 1.25)
	equal(t, "drill-down cost basis", *dv.Cost.Basis, domain.BasisMeasured)
	sameOnWire(t, dvWire, "cost.basis", domain.BasisMeasured)
	for i, row := range eff.DossierCosts {
		if row.DossierID == d1.ID {
			if !sameOptional(row.CostUSD.Value, dv.Cost.Value) || !sameOptional(row.CostUSD.Basis, dv.Cost.Basis) {
				t.Fatalf("efficiency cost = %+v, drill-down cost = %+v", row.CostUSD, dv.Cost)
			}
			path := fmt.Sprintf("dossier_costs.%d.cost_usd", i)
			effWire := wire(t, eff)
			sameReading(t, effWire, path, row.CostUSD)
			sameOnWire(t, effWire, path+".basis", domain.BasisMeasured)
			return
		}
	}
	t.Fatalf("no efficiency cost row for d1: %+v", eff.DossierCosts)
}
