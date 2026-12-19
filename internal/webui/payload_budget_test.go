package webui_test

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/webui"
)

// budgetBytes is the gzip budget for one first-screen view's response body (dossier
// id-665DMCQE7XAZLFXPJ5QQRFQPVI requirement 3).
const budgetBytes = 150 * 1024

// liveObjectives and liveItems match TestInsightsCostRollupTopTenAndPageBudget's own
// live-size fixture (views_insights_budget_test.go): enough objectives and dossiers that
// a naive per-item payload would already be well over budget.
const (
	liveObjectives = 5
	liveItems      = 150
)

// TestFirstScreenPayloadBudget seeds a live-size ledger once and checks that every view
// webui.FirstScreenViews names — what Work, Activity, Fleet, and Insights actually
// request on their first screen — gzips to at most budgetBytes.
func TestFirstScreenPayloadBudget(t *testing.T) {
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	now := eff.AsOf
	measured := domain.BasisMeasured
	reading := func(v float64) domain.Reading[float64] {
		return domain.Reading[float64]{Value: ptrFloat(v), Basis: &measured, Freshness: &now}
	}

	goals := domain.GoalsView{ContractVersion: domain.ReadContractVersion, AsOf: now, DAG: []domain.DAGNode{}}
	for o := 1; o <= liveObjectives; o++ {
		goals.Objectives = append(goals.Objectives, domain.ObjectiveProgress{Objective: domain.Objective{ID: domain.ID(fmt.Sprintf("obj-%d", o)), Title: fmt.Sprintf("Objective title %d", o), Handle: domain.Handle{Handle: fmt.Sprintf("O%d", o)}}})
	}
	eff.DossierCosts = nil
	for i := 0; i < liveItems; i++ {
		o := i%liveObjectives + 1
		id := domain.ID(fmt.Sprintf("dos-%03d", i))
		goals.DAG = append(goals.DAG, domain.DAGNode{DossierID: id, Handle: fmt.Sprintf("O%d.KR1.W%d", o, i), Goal: fmt.Sprintf("Work item number %d", i), ObjectiveID: domain.ID(fmt.Sprintf("obj-%d", o)), State: domain.DossierConfirmed})
		eff.DossierCosts = append(eff.DossierCosts, domain.DossierCostRow{DossierID: id, State: domain.DossierConfirmed, CostUSD: reading(float64(i) + 1), MetaUSD: reading(float64(i) / 4), RunCount: i%7 + 1})
	}

	board := boardFixture(liveBoardSpec())
	team := liveTeamView(now)
	now_ := liveNowView(now)

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, board) })
	mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, team) })
	mux.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, now_) })
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, eff) })
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, goals) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, view := range webui.FirstScreenViews {
		resp, err := srv.Client().Get(srv.URL + view)
		if err != nil {
			t.Fatalf("%s: %v", view, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("%s: %v", view, err)
		}
		gz := gzipLen(t, body)
		t.Logf("%s: %d bytes raw, %d bytes gzip", view, len(body), gz)
		if gz > budgetBytes {
			t.Errorf("%s: gzip size = %d bytes, budget %d", view, gz, budgetBytes)
		}
	}
}

func gzipLen(t *testing.T, data []byte) int {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Len()
}

// liveBoardSpec spreads liveItems cells evenly over liveObjectives Key Results (one per
// Objective), across every board state, matching boardFixture's own shape
// (views_work_test.go).
func liveBoardSpec() [][]krSpec {
	perState := liveItems / liveObjectives / 5
	objectives := make([][]krSpec, liveObjectives)
	for o := 0; o < liveObjectives; o++ {
		objectives[o] = []krSpec{{
			id:     fmt.Sprintf("kr%d", o+1),
			title:  fmt.Sprintf("Key result %d", o+1),
			counts: [5]int{perState, perState, perState, perState, perState},
		}}
	}
	return objectives
}

// liveTeamView builds a Team read at live scale: a fleet-sized member and node roster,
// and one decision per ledger item (the feed Activity's first screen renders).
func liveTeamView(now time.Time) domain.TeamView {
	const members = 8
	team := domain.TeamView{ContractVersion: domain.ReadContractVersion, AsOf: now}
	for m := 0; m < members; m++ {
		id := domain.ID(fmt.Sprintf("member-%d", m))
		team.Members = append(team.Members, domain.TeamMemberStatus{
			Member:        domain.TeamMember{ID: id, Timezone: "UTC", JoinedAt: now.Add(-60 * 24 * time.Hour), UpdatedAt: now},
			OnlineNodes:   1,
			ActiveL3Count: 1,
			OwnedDossiers: liveItems / members,
		})
		team.Nodes = append(team.Nodes, domain.NodeStatus{ID: domain.ID(fmt.Sprintf("node-%d", m)), Owner: id, Healthy: true})
	}
	for i := 0; i < liveItems; i++ {
		o := i%liveObjectives + 1
		team.Decisions.Items = append(team.Decisions.Items, domain.TeamDecision{
			ID:    domain.ID(fmt.Sprintf("dec-%d", i)),
			Actor: domain.ID(fmt.Sprintf("member-%d", i%members)),
			Kind:  "landed",
			At:    now.Add(-time.Duration(i) * time.Minute),
			Items: []domain.TeamDecisionItem{{
				DossierID: domain.ID(fmt.Sprintf("dos-%03d", i)),
				Handle:    fmt.Sprintf("O%d.KR1.W%d", o, i),
				Text:      fmt.Sprintf("Landed work item number %d", i),
			}},
			Total:    1,
			EventIDs: []domain.ID{domain.ID(fmt.Sprintf("ev-%d", i))},
		})
	}
	// The team view pages its history lists (first page of 50 rows, true total), so the
	// first-screen payload carries one page, not the full history.
	team.Decisions.Total = len(team.Decisions.Items)
	if len(team.Decisions.Items) > 50 {
		team.Decisions.Items = team.Decisions.Items[:50]
		team.Decisions.NextCursor = "dec-50"
	}
	return team
}

// liveNowView builds a Now read at a live fleet's scale: one active run and heartbeat
// per node, which is what Now's size actually scales with (not the ledger's dossier
// count).
func liveNowView(now time.Time) domain.NowView {
	const nodes = 20
	view := domain.NowView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            now,
		Inbox:           domain.Measured([]domain.InboxGroup{}, now),
		Waiting:         domain.Measured([]domain.DossierWait{}, now),
		Unclaimed:       domain.Measured([]domain.UnclaimedItem{}, now),
		Repositories:    domain.Measured([]domain.RepositoryStatus{}, now),
		DetectorAlerts:  domain.Measured(0, now),
		NodeHealth:      domain.Measured(nodes, now),
		Quota:           domain.Measured(72.5, now),
		Budget:          domain.Measured(42.0, now),
		BudgetCapped:    true,
	}
	var runs []domain.ActiveRun
	var statuses []domain.NodeStatus
	var pools []domain.PoolSnapshot
	for n := 0; n < nodes; n++ {
		nodeID := domain.ID(fmt.Sprintf("node-%d", n))
		owner := domain.ID(fmt.Sprintf("member-%d", n%8))
		statuses = append(statuses, domain.NodeStatus{
			ID: nodeID, Owner: owner, Healthy: true,
			LastHeartbeat: domain.Measured(now, now),
		})
		runs = append(runs, domain.ActiveRun{
			Run:    domain.Run{ID: domain.ID(fmt.Sprintf("run-%d", n)), Role: domain.RunWorker, Runtime: "claude", NodeID: nodeID},
			Handle: fmt.Sprintf("O%d.KR1.W%d", n%liveObjectives+1, n),
			Title:  fmt.Sprintf("Work item number %d", n),
			Stage:  domain.StageWork,
		})
		pools = append(pools, domain.PoolSnapshot{ID: domain.ID(fmt.Sprintf("pool-%d", n))})
	}
	view.Nodes = domain.Measured(statuses, now)
	view.ActiveRuns = domain.Measured(runs, now)
	view.Pools = domain.Measured(pools, now)
	return view
}
