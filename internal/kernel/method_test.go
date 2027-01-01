package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestStandardDossierWorkerBriefCarriesMethodDirective covers the seeded worker instructions
// in the brief returned by a real lease.
func TestStandardDossierWorkerBriefCarriesMethodDirective(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, nil, nil)

	o := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Meet acceptance"))(t)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("fixture-node-token")), Runtimes: []string{"test"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"test-model"},
	}))(t)
	unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the change"}}
	unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "worker leased", pull.Leased, true)
	equal(t, "worker role", pull.Run.Role, domain.RunWorker)

	lower := strings.ToLower(pull.Brief)
	for _, want := range []string{
		"while working, run by name",
		"the tests of each package you changed, then deliver",
		"after delivery, the node runs the tests of dependent packages and every other listed check command once",
		"commit sha",
		"repair in this session what your change broke",
		"symbol-navigation",
		"code-graph",
	} {
		if !strings.Contains(lower, want) {
			t.Fatalf("rendered worker brief missing %q; got %q", want, pull.Brief)
		}
	}
}
