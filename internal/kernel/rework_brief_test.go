package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestReworkBriefCarriesRejectReasonAndNoCommitIsExplained proves two live-incident fixes:
//
//  1. once a human reject verdict sends a delivered dossier back to rework, the reject
//     reason and a pointer at the delivered bundle ride along in the
//     dossier's Approach, so the very next worker's rendered lease brief carries it
//     (not just a generic "acceptance_failed" code the worker cannot act on).
//  2. a rework run that burns through the rework cap without a confirmed delivery is not
//     silently parked on waiting_on=l3: the kernel opens an Ask addressed to the owner
//     carrying the triggering run's final message (e.g. "no new commit") and the latest
//     human reject reason, while the dossier itself stays on WaitL3 rather than being
//     reclassified as an ordinary WaitHuman ask.
func TestReworkBriefCarriesRejectReasonAndNoCommitIsExplained(t *testing.T) {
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
	d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	// First worker delivers; the owner reviews and rejects it with a detailed reason.
	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "first lease", pull.Leased, true)
	run := *pull.Run
	delivered := bundleReceipt(t, run, string(run.ID))
	unwrap(svc.RecordReceipt(ctx, actorFor(run), delivered))(t)

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "delivered before reject", d.State, domain.DossierDelivered)
	rejectReason := "Insights now prints the full goal; add handle+title to dossier_costs rows."
	rejectReq := verdict(d, "reject-1", domain.DecisionReject)
	rejectReq.Reason = rejectReason
	unwrap(svc.RecordVerdict(ctx, owner, rejectReq))(t)

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "back to running after reject", d.State, domain.DossierRunning)
	rows := unwrap(svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID}))(t)
	equal(t, "a delivery now follows a rejection", returnedAfter(rows), domain.Returns{Rejections: 1})
	if !strings.Contains(d.Approach, rejectReason) {
		t.Fatalf("dossier approach missing reject reason; got %q", d.Approach)
	}
	deliveredSHA := string(*delivered.DeliverySHA256)
	if !strings.Contains(d.Approach, deliveredSHA) || !strings.Contains(strings.ToLower(d.Approach), "reached no outside target") {
		t.Fatalf("dossier approach missing previous-delivery note; got %q", d.Approach)
	}

	// The next worker's own rendered lease brief must carry that note, not just the
	// bare "acceptance_failed" audit code.
	check(t, svc.Sweep(ctx))
	reworkPull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "rework lease", reworkPull.Leased, true)
	if !strings.Contains(reworkPull.Brief, rejectReason) {
		t.Fatalf("rework worker brief missing reject reason; got %q", reworkPull.Brief)
	}
	if !strings.Contains(reworkPull.Brief, deliveredSHA) || !strings.Contains(strings.ToLower(reworkPull.Brief), "reached no outside target") {
		t.Fatalf("rework worker brief missing previous-delivery note; got %q", reworkPull.Brief)
	}

	// The rework run exits cleanly without a new commit, twice, and burns through the
	// rework cap: this must not park silently on waiting_on=l3 with no explanation.
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	noCommitMessage := "worker run exited cleanly but produced no new commit"
	_, err := write(ctx, svc.(*service), l0, func(c command) (struct{}, error) {
		return struct{}{}, c.escalateReworkCap(d, noCommitMessage)
	})
	check(t, err)

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "parked on l3", d.WaitingOn, domain.WaitL3)

	brief := unwrap(svc.L3Brief(ctx, owner, owner.ID))(t)
	var found *domain.Ask
	for i := range brief.OpenAsks {
		if slicesContainsID(brief.OpenAsks[i].DossierIDs, d.ID) {
			found = &brief.OpenAsks[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected an open Ask explaining the rework-cap stall; brief asks = %+v", brief.OpenAsks)
	}
	if !strings.Contains(found.Question, noCommitMessage) {
		t.Fatalf("rework-cap ask missing the run's final message; got %q", found.Question)
	}
	if !strings.Contains(found.Question, rejectReason) {
		t.Fatalf("rework-cap ask missing the latest human reject reason; got %q", found.Question)
	}
}

func slicesContainsID(ids []domain.ID, want domain.ID) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}
