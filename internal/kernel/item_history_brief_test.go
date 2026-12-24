package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

// TestThreeRoundCrossVendorBriefAndReviewerIsolation exercises the full L0 -> dispatch ->
// renderLeaseBrief path across three vendors:
//   - Round 1 (claude/sonnet-4) delivers with closing lines, rejected by reviewer.
//   - Owner answers a question on the item.
//   - Round 2 (codex/gpt-5) delivers with closing lines; its reviewer sees the round-1 objection
//     and the tightened standing instruction, and none of the author's closing lines; it rejects.
//   - Round 3 (agy/gemini-2.5) sees both earlier rounds (runtime/model, closing lines, rejection
//     reasons), the answered question, and the current finding once outside the reference block.
func TestThreeRoundCrossVendorBriefAndReviewerIsolation(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: at}
	ids := &sequentialIDs{}
	cfg := Config{}
	cfg.Audit = testutil.QuietAudit{Engine: audit.New(ids)}
	svc := New(db, clock, ids, cfg, steer.New(ids), nil)

	o := unwrap(svc.CreateObjective(ctx, owner, "Ship item context", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Cross-vendor continuity"))(t)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("history-node-token")),
		Runtimes: []string{"claude", "codex", "agy"}, QuotaSharing: domain.QuotaTeamPool, AcceptFrom: []domain.ID{"team"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	for _, p := range []struct{ id, rt, model string }{
		{"pool-claude", "claude", "sonnet-4"},
		{"pool-codex", "codex", "gpt-5"},
		{"pool-agy", "agy", "gemini-2.5"},
	} {
		unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
			NodeID: node.ID, PoolID: domain.ID(p.id), Runtime: p.rt, Vendor: p.rt, OK: true, Models: []string{p.model},
		}))(t)
	}
	unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID:                 kr.ID,
		Owner:                owner.ID,
		RequiredCapabilities: []string{"claude/sonnet-4"},
		Intent:               domain.IntentDraft{Goal: "Normalize input records"},
	}))(t)

	// Round 1: claude/sonnet-4 delivers, then reviewer (other vendor) rejects.
	check(t, svc.Sweep(ctx))
	w1 := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunWorker)))(t)
	equal(t, "w1 leased", w1.Leased, true)
	equal(t, "w1 runtime", w1.Run.Runtime, "claude")
	if strings.Contains(w1.Brief, "BEGIN ITEM HISTORY") {
		t.Fatalf("first round must not contain history block:\n%s", w1.Brief)
	}
	r1Rec := bundleReceipt(t, *w1.Run, "round-1-bundle")
	r1Rec.Approach = "Changed: trimmed whitespace.\nDecision: kept single pass.\nEvidence: go test ./...\nRisk: none"
	unwrap(svc.RecordReceipt(ctx, actorFor(*w1.Run), r1Rec))(t)

	rev1 := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, unwrap(svc.Dossier(ctx, d.ID))(t), domain.RunReviewer)))(t)
	equal(t, "rev1 leased", rev1.Leased, true)
	if strings.Contains(rev1.Brief, "BEGIN EARLIER OBJECTIONS") {
		t.Fatalf("first reviewer must not see earlier objections:\n%s", rev1.Brief)
	}
	if strings.Contains(rev1.Brief, "trimmed whitespace") {
		t.Fatalf("first reviewer must not see author's closing lines:\n%s", rev1.Brief)
	}
	const reason1 = "norm.go:18 drops leading tabs on quoted fields"
	revArt1 := domain.SHA256Hex([]byte(reason1))
	unwrap(svc.RecordReceipt(ctx, actorFor(*rev1.Run), RunReceipt{
		RunID: rev1.Run.ID, LeaseEpoch: rev1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{{
			SHA256: revArt1, Type: domain.ArtifactReview, SchemaVer: 1,
			CASRef: "cas:sha256:" + string(revArt1), Size: int64(len(reason1)), SecretScan: domain.ScanClean,
		}},
		Review: &ReviewDisposition{
			ArtifactSHA256: r1Rec.Artifacts[0].SHA256, Decision: domain.DecisionReject, Findings: findings(reason1),
		},
	}))(t)

	// Ask a question on the item and have alice (owner) answer it.
	ask := unwrap(svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		Question: "Should quoted tabs be preserved?", Options: []string{"preserve", "strip"},
		Deadline: ptr(at.Add(24 * time.Hour)),
	}))(t)
	unwrap(svc.AnswerAsk(ctx, owner, AskAnswer{
		AskID: ask.ID, Option: "preserve", Reason: "downstream CSV reader needs them",
	}))(t)

	// Switch routing to codex/gpt-5 and trigger Round 2 rework on the same goal revision.
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	caps2 := []string{"codex/gpt-5"}
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &caps2},
	}))(t)
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("Fix quoted tabs per review: " + reason1)},
	}))(t)

	// Round 2: codex/gpt-5 delivers, then reviewer sees round-1 objection (no author words) and rejects.
	check(t, svc.Sweep(ctx))
	w2 := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunWorker)))(t)
	if !w2.Leased {
		d = unwrap(svc.Dossier(ctx, d.ID))(t)
		t.Fatalf("w2 not leased: state=%s wait=%s caps=%v runs=%+v", d.State, d.WaitingOn, d.RequiredCapabilities, runsFor(t, db, d.ID))
	}
	equal(t, "w2 runtime", w2.Run.Runtime, "codex")
	r2Rec := bundleReceipt(t, *w2.Run, "round-2-bundle")
	r2Rec.Approach = "Changed: preserved quoted tabs.\nDecision: added quote state.\nEvidence: go test ./...\nRisk: none"
	unwrap(svc.RecordReceipt(ctx, actorFor(*w2.Run), r2Rec))(t)

	rev2 := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, unwrap(svc.Dossier(ctx, d.ID))(t), domain.RunReviewer)))(t)
	equal(t, "rev2 leased", rev2.Leased, true)
	for _, want := range []string{
		"--- BEGIN EARLIER OBJECTIONS ---",
		reason1,
		"Say for each finding below whether it is settled",
		"Is it settled?",
		"Report only problems that this change introduces",
	} {
		if !strings.Contains(rev2.Brief, want) {
			t.Fatalf("second reviewer brief missing %q\nbrief:\n%s", want, rev2.Brief)
		}
	}
	for _, forbid := range []string{"trimmed whitespace", "preserved quoted tabs", "BEGIN ITEM HISTORY"} {
		if strings.Contains(rev2.Brief, forbid) {
			t.Fatalf("second reviewer brief leaked author text %q\nbrief:\n%s", forbid, rev2.Brief)
		}
	}

	const reason2 = "norm.go:44 fails on escaped quotes inside quoted fields"
	revArt2 := domain.SHA256Hex([]byte(reason2))
	unwrap(svc.RecordReceipt(ctx, actorFor(*rev2.Run), RunReceipt{
		RunID: rev2.Run.ID, LeaseEpoch: rev2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{{
			SHA256: revArt2, Type: domain.ArtifactReview, SchemaVer: 1,
			CASRef: "cas:sha256:" + string(revArt2), Size: int64(len(reason2)), SecretScan: domain.ScanClean,
		}},
		Review: &ReviewDisposition{
			ArtifactSHA256: r2Rec.Artifacts[0].SHA256, Decision: domain.DecisionReject, Findings: findings(reason2),
		},
	}))(t)

	// Switch routing to third vendor (agy/gemini-2.5) and trigger Round 3 on the same goal revision.
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	caps3 := []string{"agy/gemini-2.5"}
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &caps3},
	}))(t)
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("Handle escaped quotes: " + reason2)},
	}))(t)

	check(t, svc.Sweep(ctx))
	w3 := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunWorker)))(t)
	equal(t, "w3 leased", w3.Leased, true)
	equal(t, "w3 runtime", w3.Run.Runtime, "agy")
	for _, want := range []string{
		"--- BEGIN ITEM HISTORY ---",
		"runtime=claude/sonnet-4",
		"Changed: trimmed whitespace.",
		reason1,
		"runtime=codex/gpt-5",
		"Changed: preserved quoted tabs.",
		reason2,
		"Question [answered]: Should quoted tabs be preserved? -> preserve",
		"Rework: Handle escaped quotes: " + reason2,
	} {
		if !strings.Contains(w3.Brief, want) {
			t.Fatalf("round 3 brief missing %q\nbrief:\n%s", want, w3.Brief)
		}
	}
	if strings.Contains(w3.Brief, "Approach: Handle escaped quotes:") {
		t.Fatalf("round 3 brief duplicated instruction in Approach: and Rework:\n%s", w3.Brief)
	}
}

func TestStoppedWorkerClosingLinesCarryToNextRound(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2030, 5, 2, 12, 0, 0, 0, time.UTC)
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: at}
	ids := &sequentialIDs{}
	cfg := Config{}
	cfg.Audit = testutil.QuietAudit{Engine: audit.New(ids)}
	svc := New(db, clock, ids, cfg, steer.New(ids), nil)

	o := unwrap(svc.CreateObjective(ctx, owner, "Keep closing lines on stop", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Plan-settled continuity"))(t)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("stopped-node-token")),
		Runtimes: []string{"claude"}, QuotaSharing: domain.QuotaTeamPool, AcceptFrom: []domain.ID{"team"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		NodeID: node.ID, PoolID: "pool-claude", Runtime: "claude", Vendor: "claude", OK: true, Models: []string{"sonnet-4"},
	}))(t)
	unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID:                 kr.ID,
		Owner:                owner.ID,
		RequiredCapabilities: []string{"claude/sonnet-4"},
		Intent:               domain.IntentDraft{Goal: "Plan then implement parser"},
	}))(t)

	check(t, svc.Sweep(ctx))
	w1 := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunWorker)))(t)
	equal(t, "w1 leased", w1.Leased, true)

	const closing = "Changed: mapped parser entry points.\nDecision: split tokenizer from AST.\nEvidence: plan settled, no commit yet\nRisk: none"
	r1 := unwrap(svc.RecordReceipt(ctx, actorFor(*w1.Run), RunReceipt{
		RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: "failure", ErrorMessage: "worker exited without a new commit",
		SessionID: "sess-1", Approach: closing,
	}))(t)
	equal(t, "w1 stays failed", *r1.Outcome, domain.RunFailed)

	after := unwrap(svc.Dossier(ctx, d.ID))(t)
	if after.Delivery != nil {
		t.Fatalf("stopped worker must not record a delivery: %+v", after.Delivery)
	}
	equal(t, "rework count unchanged", after.ReworkCount, 0)
	equal(t, "attempt recorded", len(after.Attempts), 1)
	equal(t, "does not consume budget", after.Attempts[0].CountsAgainstBudget, false)

	check(t, svc.Sweep(ctx))
	w2 := unwrap(svc.PullLease(ctx, nodeActor, acceptancePull(node.ID, d, domain.RunWorker)))(t)
	equal(t, "w2 leased", w2.Leased, true)
	for _, want := range []string{
		"--- BEGIN ITEM HISTORY ---",
		"runtime=claude/sonnet-4",
		"Changed: mapped parser entry points.",
		"Decision: split tokenizer from AST.",
	} {
		if !strings.Contains(w2.Brief, want) {
			t.Fatalf("next worker brief missing %q\nbrief:\n%s", want, w2.Brief)
		}
	}
}
