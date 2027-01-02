package nodeagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/docs"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

func TestCoordinatorPromptListsFailureClasses(t *testing.T) {
	const values = "intent_unclear wrong_approach capability verification_defect dependency environment quota other"
	if !strings.Contains(coordinatorPrompt, values) {
		t.Fatalf("prompt lacks allowed failure classes: %s", coordinatorPrompt)
	}
	if !strings.Contains(coordinatorPrompt, "evidence") {
		t.Errorf("coordinator prompt missing %q", "evidence")
	}
	for _, action := range []string{"patch, redesign", "close_as_right", "say", "restart", "route", "order", "limit"} {
		if strings.Contains(coordinatorPrompt, "\n- "+action+":") {
			t.Errorf("coordinator prompt must not offer %s unconditionally", action)
		}
	}
}

func TestCoordinatorPromptKeepsFindings(t *testing.T) {
	for _, want := range []string{
		"keep every review finding that still needs to be fixed in the brief, with its file and line",
		"State the findings directly in the brief. Do not send the worker to look them up.",
	} {
		if !strings.Contains(coordinatorPrompt, want) {
			t.Errorf("coordinator prompt missing %q", want)
		}
	}
}

func TestCoordinatorPromptTellsFaultFromWish(t *testing.T) {
	if docs.AuditFindingRule == "" || !strings.Contains(coordinatorPrompt, docs.AuditFindingRule) {
		t.Error("coordinator brief lacks the SPEC finding rule")
	}
	act, dismiss := strings.Index(coordinatorPrompt, "\n  act: "), strings.Index(coordinatorPrompt, "\n  dismiss: ")
	unsure := strings.Index(coordinatorPrompt, "\n  unsure: ")
	if act < 0 || dismiss < act || unsure < dismiss {
		t.Fatalf("the answers to a finding are at %d, %d and %d", act, dismiss, unsure)
	}
	for name, part := range map[string][]string{
		coordinatorPrompt[act:dismiss]:    {"the finding holds", "reopened"},
		coordinatorPrompt[dismiss:unsure]: {"the finding does not hold", "the rule above"},
	} {
		for _, want := range part {
			if !strings.Contains(name, want) {
				t.Errorf("%q lacks %q", name, want)
			}
		}
	}
}

func TestCoordinatorUnknownFailureClassBecomesOther(t *testing.T) {
	client := &fakeKernelClient{}
	a := &agent{client: client}
	var receipt kernel.RunReceipt
	const brief = `{"Triggered":[{"Dossier":{"ID":"alice","Rev":8}}]}`
	const output = `[{"dossier_id":"alice","base_rev":8,"decision":"patch","failure_class":"review_block"}]`
	a.finishCoordinatorRun(t.Context(), domain.Run{}, brief, output, &receipt)
	if len(client.decisions) != 1 || client.decisions[0].Decision.FailureClass != domain.FailureOther || receipt.ErrorMessage != "" {
		t.Fatalf("decisions = %+v, error = %q", client.decisions, receipt.ErrorMessage)
	}
}

func TestCoordinatorRejectsInvalidDecisionFields(t *testing.T) {
	const brief = `{"Triggered":[{"Dossier":{"ID":"alice","Rev":8}}]}`
	for _, tc := range []struct {
		id       string
		rev      int
		decision string
		want     string
	}{
		{"alice", 8, "invented", `decision "invented"`},
		{"bob", 8, "patch", `dossier_id "bob"`},
		{"alice", 7, "patch", "base_rev 7"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			client := &fakeKernelClient{}
			a := &agent{client: client}
			var receipt kernel.RunReceipt
			output := fmt.Sprintf(`[{"dossier_id":%q,"base_rev":%d,"decision":%q}]`, tc.id, tc.rev, tc.decision)
			a.finishCoordinatorRun(t.Context(), domain.Run{}, brief, output, &receipt)
			if len(client.decisions) != 0 || receipt.Outcome != domain.RunFailed || !strings.Contains(receipt.ErrorMessage, tc.want) {
				t.Fatalf("decisions = %+v, outcome = %q, error = %q", client.decisions, receipt.Outcome, receipt.ErrorMessage)
			}
		})
	}
}

func TestCoordinatorPromptIncludesPlainSpaceContextUnder3KB(t *testing.T) {
	// Build a space context page close to 3 KB with angle brackets, quotes, several entries, and Chinese text.
	page := domain.KnownPage{
		Version: 4,
		Entries: []domain.KnownEntry{
			{
				ID: "k1", Text: `Keep <billing> "v1" frozen <a & b> until cut`,
				Source: domain.KnownSourcePerson, Whose: "alice", Date: "2026-12-23",
				SourceMsgID: "msg-1", Quote: `Keep <billing> "v1" frozen`,
			},
			{
				ID: "k2", Text: `发布冻结期间禁止修改数据库结构 <schema> "strict"`,
				Source: domain.KnownSourcePerson, Whose: "bob", Date: "2026-12-23",
			},
			{
				ID: "k3", Text: strings.Repeat(`<"限">`, 180) + strings.Repeat("禁", 350),
				Source: domain.KnownSourcePerson, Whose: "alice", Date: "2026-12-23",
			},
		},
		MaxBytes: domain.KnownMaxBytes,
	}
	rendered := domain.RenderKnown(page)
	if len(rendered) < 2500 || len(rendered) > domain.KnownMaxBytes {
		t.Fatalf("rendered known size = %d, want in [2500, %d]", len(rendered), domain.KnownMaxBytes)
	}
	// Confirm that JSON-escaping this page would have exceeded 3 KB.
	if encoded, _ := json.Marshal(rendered); len(encoded) <= domain.KnownMaxBytes {
		t.Fatalf("expected JSON-encoded known page (%d bytes) to exceed %d bytes", len(encoded), domain.KnownMaxBytes)
	}

	packRaw, err := json.Marshal(coord.ContextPack{ShardKey: "repo:r1", ShardEpoch: 1})
	if err != nil {
		t.Fatal(err)
	}
	packJSON := string(packRaw)
	if strings.Contains(packJSON, "Space context") || strings.Contains(packJSON, rendered) {
		t.Fatalf("pack unexpectedly contains space context: %s", packJSON)
	}

	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			_ = emit(plugin.Event{Output: "[]"})
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{
		ID: "run-l2-known", Role: domain.RunCoordinator, ShardKey: "repo:r1",
		Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1, KnownVersion: 4,
	}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, Brief: packJSON, SpaceContext: rendered,
	}}}
	ag := New(Config{
		NodeID: "node-1", CASRoot: t.TempDir(),
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
	}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(rt.startReqs) != 1 {
		t.Fatalf("expected 1 runtime start, got %d", len(rt.startReqs))
	}
	gotPrompt := rt.startReqs[0].Prompt
	if strings.Count(gotPrompt, rendered) != 1 {
		t.Fatalf("expected RenderKnown text verbatim once in L2 prompt, got count=%d", strings.Count(gotPrompt, rendered))
	}
	wantPrompt := coordinatorPrompt + rendered + "\n" + packJSON
	if gotPrompt != wantPrompt {
		t.Fatalf("L2 prompt mismatch:\ngot prefix=%q\nwant prefix=%q", gotPrompt[:min(len(gotPrompt), 200)], wantPrompt[:min(len(wantPrompt), 200)])
	}
}

type directKernelClient struct {
	*fakeKernelClient
	svc   kernel.Service
	actor domain.Principal
}

func (c *directKernelClient) ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	return c.svc.ApplyCoordinatorDecision(ctx, c.actor, req)
}

type seqIDs struct {
	n int
}

func (s *seqIDs) NewID() domain.ID {
	s.n++
	return domain.ID(fmt.Sprintf("id-%d", s.n))
}

type testClock struct{ at time.Time }

func (c *testClock) Now() time.Time { return c.at }

type restartingCoordinatorClient struct {
	*directKernelClient
	restart func() kernel.Service
	first   *kernel.ApplyCoordinatorDecisionResult
}

func (c *restartingCoordinatorClient) ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	result, err := c.directKernelClient.ApplyCoordinatorDecision(ctx, req)
	if err != nil {
		return result, err
	}
	c.decisions = append(c.decisions, req)
	switch len(c.decisions) {
	case 1:
		c.first = &result
		c.svc = c.restart()
		return kernel.ApplyCoordinatorDecisionResult{}, io.ErrUnexpectedEOF
	case 2:
		if !reflect.DeepEqual(req, c.decisions[0]) || !reflect.DeepEqual(result, *c.first) {
			return result, fmt.Errorf("replay returned %+v, first result %+v", result, *c.first)
		}
	}
	return result, nil
}

func TestCoordinatorDecisionSurvivesServerRestart(t *testing.T) {
	testCoordinatorCloseAsRight(t, true)
}

// TestCoordinatorCloseAsRightEndToEnd exercises L2's close_as_right path from raw coordinator
// response text through finishCoordinatorRun (real parser) and ApplyCoordinatorDecision (real
// kernel + coord + SQLite): confirms the reopened item unchanged, records evidence, restores KR
// ConfirmedCount and marks the triggering blind sample wrongly_judged, although the decision before
// it in the same answer is refused.
func TestCoordinatorCloseAsRightEndToEnd(t *testing.T) {
	testCoordinatorCloseAsRight(t, false)
}

func testCoordinatorCloseAsRight(t *testing.T, restart bool) {
	t.Helper()
	ctx := t.Context()
	db := openTestLedger(t)

	ids := &seqIDs{}
	clk := &testClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
	newService := func() kernel.Service {
		return kernel.New(db, clk, ids, kernel.Config{}, steer.New(ids), work.New(ids))
	}
	svc := newService()

	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	nodeAct := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
	obj, err := svc.CreateObjective(ctx, alice, "Keep items accurate", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Confirm right results")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{
		ID: "node-1", Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("tok")),
		AcceptFrom: []domain.ID{alice.ID}, Runtimes: []string{"fake"}, QuotaSharing: domain.QuotaOwnOnly,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReportProbe(ctx, nodeAct, kernel.ReportProbeRequest{
		PoolID: "pool-1", NodeID: "node-1", Runtime: "fake",
		ModelCapabilities: []domain.ModelCapability{
			{Name: "m-low", Tier: domain.TierLow},
			{Name: "m-mid", Tier: domain.TierMid},
			{Name: "m-high", Tier: domain.TierHigh},
		},
		OK: true,
	}); err != nil {
		t.Fatal(err)
	}

	makeHash := func(s string) domain.Hash {
		sum := sha256.Sum256([]byte(s))
		return domain.Hash(hex.EncodeToString(sum[:]))
	}
	fileHash := makeHash("file-1")
	bundleFile := domain.Artifact{SHA256: fileHash, Type: domain.ArtifactOther, SchemaVer: 1, CASRef: "cas:sha256:" + string(fileHash), Size: 4, RetentionClass: "standard", SecretScan: domain.ScanClean}
	files := []domain.BundleFile{{Path: "out.txt", SHA256: bundleFile.SHA256, ArtifactSHA256: bundleFile.SHA256, Size: 4}}
	bundleHash, err := domain.BundleHash(files)
	if err != nil {
		t.Fatal(err)
	}
	bundleArt := domain.Artifact{SHA256: bundleHash, Type: domain.ArtifactBundle, SchemaVer: 1, CASRef: "cas:sha256:" + string(bundleHash), Size: 10, RetentionClass: "standard", SecretScan: domain.ScanClean}

	// Create two items: dReopened (will be confirmed, reopened by a blind sample, then closed as right)
	// and dFresh (never reopened: close_as_right must be refused on it).
	dReopened, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Deliver alice report"}, RepoTargets: []domain.RepoTarget{},
	})
	if err != nil {
		t.Fatal(err)
	}
	dFresh, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Fresh unconfirmed item"}, RepoTargets: []domain.RepoTarget{},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pull worker for dReopened, deliver, and confirm it.
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var wRun *domain.Run
	for range 4 {
		pull, err := svc.PullLease(ctx, nodeAct, kernel.PullLeaseRequest{NodeID: "node-1"})
		if err != nil || !pull.Leased {
			t.Fatalf("pull worker: (%+v, %v)", pull, err)
		}
		if *pull.Run.DossierID == dReopened.ID {
			wRun = pull.Run
			break
		}
		// Keep dFresh's worker failing so it wakes L2 later.
		if _, err := svc.RecordReceipt(ctx, nodeAct, kernel.RunReceipt{
			RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure", ErrorMessage: "bob stuck",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if wRun == nil {
		t.Fatal("did not lease worker for dReopened")
	}
	if _, err := svc.RecordReceipt(ctx, nodeAct, kernel.RunReceipt{
		RunID: wRun.ID, LeaseEpoch: wRun.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{bundleArt, bundleFile}, DeliverySHA256: &bundleArt.SHA256, BundleFiles: files,
	}); err != nil {
		t.Fatal(err)
	}
	revPull, err := svc.PullLease(ctx, nodeAct, kernel.PullLeaseRequest{NodeID: "node-1"})
	if err != nil || !revPull.Leased || revPull.Run == nil {
		t.Fatalf("pull reviewer: (%+v, %v)", revPull, err)
	}
	revLogHash := makeHash("review-log")
	if _, err := svc.RecordReceipt(ctx, nodeAct, kernel.RunReceipt{
		RunID: revPull.Run.ID, LeaseEpoch: revPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{{SHA256: revLogHash, Type: domain.ArtifactLog, SchemaVer: 1, CASRef: "cas:sha256:" + string(revLogHash), Size: 4, RetentionClass: "standard", SecretScan: domain.ScanClean}},
		Review:    &kernel.ReviewDisposition{ArtifactSHA256: bundleArt.SHA256, Decision: domain.DecisionApprove},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordVerdict(ctx, alice, kernel.VerdictRequest{
		DossierID: dReopened.ID, IntentRev: 1, ArtifactSHA256: bundleArt.SHA256, Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, IdempotencyKey: "ok-1",
	}); err != nil {
		t.Fatal(err)
	}
	dReopened, err = svc.Dossier(ctx, dReopened.ID)
	if err != nil || dReopened.State != domain.DossierConfirmed {
		t.Fatalf("dReopened = (%+v, %v), want confirmed", dReopened, err)
	}

	// Seed a missed_drift blind sample and reopen dReopened linked to that sample, then trigger L2.
	sampleID := domain.ID("sample-1")
	cat := domain.AuditIntentDeviation
	if err := db.Update(ctx, func(tx store.Tx) error {
		s := domain.BlindSample{
			ID: sampleID, DossierID: dReopened.ID, WeekKey: "2030-W22", State: domain.BlindSampleMissedDrift,
			MissedCategory: &cat, ReviewedAt: &clk.at,
		}
		ev := domain.AuditRow{EventID: ids.NewID(), Kind: domain.EventBlindSampleSelected, EntityKind: domain.EntityBlindSample, EntityID: sampleID, DossierID: &dReopened.ID, Actor: alice, At: clk.at}
		if err := tx.InsertBlindSample(ctx, s, ev); err != nil {
			return err
		}
		next := dReopened
		next.Rev = dReopened.Rev + 1
		next.Intent.Rev = 2
		next.State = domain.DossierRunning
		next.ConfirmedAt = nil
		next.ConfirmBasis = nil
		reopenEv := domain.AuditRow{
			EventID: ids.NewID(), Kind: domain.EventDossierReopened, EntityKind: domain.EntityDossier, EntityID: dReopened.ID, DossierID: &dReopened.ID,
			DossierRev: &next.Rev,
			Actor:      domain.Principal{ID: "l0", Kind: domain.PrincipalKernel}, At: clk.at,
			Detail: domain.EventDetail{
				ReasonCode: "reopened", BlindSampleID: &sampleID,
				Changes: []domain.FieldChange{
					{Field: "intent", After: mustJSON(next.Intent)},
					{Field: "confirm_basis", Before: mustJSON(domain.ConfirmHuman)},
					{Field: "reason", After: mustJSON("sample claimed bug")},
					{Field: "evidence", After: mustJSON([]string{"blind_sample:sample-1"})},
				},
			},
		}
		return tx.UpdateDossier(ctx, dReopened.Rev, next, reopenEv)
	}); err != nil {
		t.Fatal(err)
	}

	// Verify KR confirmed count dropped to 0 after reopening.
	goals, err := svc.GoalsView(ctx)
	if err != nil || goals.Objectives[0].KeyResults[0].ConfirmedCount != 0 {
		t.Fatalf("confirmed count after reopen = %d, err = %v", goals.Objectives[0].KeyResults[0].ConfirmedCount, err)
	}

	// Queue and fail a worker on dReopened (rev 2) and dFresh (rev 1) so L2 wakes for both.
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		pull, err := svc.PullLease(ctx, nodeAct, kernel.PullLeaseRequest{NodeID: "node-1"})
		if err != nil {
			t.Fatal(err)
		}
		if !pull.Leased {
			break
		}
		if _, err := svc.RecordReceipt(ctx, nodeAct, kernel.RunReceipt{
			RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure", ErrorMessage: "prior result already right",
		}); err != nil {
			t.Fatal(err)
		}
	}

	clk.at = clk.at.Add(coord.CoalesceWindow + time.Minute)
	if _, err := svc.Heartbeat(ctx, nodeAct, kernel.HeartbeatRequest{NodeID: "node-1"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	coordPull, err := svc.PullLease(ctx, nodeAct, kernel.PullLeaseRequest{NodeID: "node-1"})
	if err != nil || !coordPull.Leased || coordPull.Run == nil {
		t.Fatalf("pull coordinator: (%+v, %v)", coordPull, err)
	}
	var pack coord.ContextPack
	if err := json.Unmarshal([]byte(coordPull.Brief), &pack); err != nil {
		t.Fatalf("unmarshal coordinator brief: %v", err)
	}
	if !strings.Contains(pack.IntentGuidance, "close_as_right (for "+string(dReopened.ID)+"):") {
		t.Fatalf("expected close_as_right offered only for reopened item %s, got %q", dReopened.ID, pack.IntentGuidance)
	}

	dReopened, _ = svc.Dossier(ctx, dReopened.ID)
	dFresh, _ = svc.Dossier(ctx, dFresh.ID)
	client := &directKernelClient{fakeKernelClient: &fakeKernelClient{}, svc: svc, actor: nodeAct}
	ag := &agent{client: client}
	if restart {
		ag.client = &restartingCoordinatorClient{directKernelClient: client, restart: newService}
	}

	// The first decision is refused, the second closes dReopened as right with evidence.
	okOutput, _ := json.Marshal([]domain.CoordinatorDecision{
		{DossierID: dFresh.ID, BaseRev: dFresh.Rev, Decision: domain.CoordCloseAsRight, Brief: "not reopened", Evidence: []string{"pkg/caller.go:99"}},
		{DossierID: dReopened.ID, BaseRev: dReopened.Rev, Decision: domain.CoordCloseAsRight, Brief: "caller already validates input", Evidence: []string{"pkg/caller.go:12", "run:r-check"}},
	})
	var okReceipt kernel.RunReceipt
	ag.finishCoordinatorRun(ctx, *coordPull.Run, coordPull.Brief, string(okOutput), &okReceipt)
	if okReceipt.Outcome == domain.RunFailed {
		t.Fatalf("finishCoordinatorRun failed: %s", okReceipt.ErrorMessage)
	}
	if restart && len(client.decisions) != 3 {
		t.Fatalf("submissions = %+v", client.decisions)
	}
	var asks []domain.Ask
	if err := db.View(ctx, func(r store.Reader) error {
		asks, err = r.Asks(ctx, &dFresh.ID)
		return err
	}); err != nil || !slices.ContainsFunc(asks, func(a domain.Ask) bool {
		return a.State == domain.AskOpen && strings.Contains(a.Question, "L0 refused close_as_right") &&
			strings.Contains(a.Question, "only a reopened item can be closed as right")
	}) {
		t.Fatalf("the refusal did not reach the supervisor: %+v, %v", asks, err)
	}

	// Verify item is confirmed again unchanged, evidence recorded, KR count restored, and sample wrongly_judged.
	got, err := svc.Dossier(ctx, dReopened.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != domain.DossierConfirmed {
		t.Fatalf("state = %s, want confirmed", got.State)
	}
	if got.Delivery == nil || got.Delivery.ArtifactSHA256 != bundleArt.SHA256 {
		t.Fatalf("delivery changed: %+v", got.Delivery)
	}
	goals, err = svc.GoalsView(ctx)
	if err != nil || goals.Objectives[0].KeyResults[0].ConfirmedCount != 1 {
		t.Fatalf("KR ConfirmedCount = %d, want 1 (err=%v)", goals.Objectives[0].KeyResults[0].ConfirmedCount, err)
	}
	var sample domain.BlindSample
	if err := db.View(ctx, func(r store.Reader) error {
		sample, err = r.BlindSample(ctx, sampleID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if sample.State != domain.BlindSampleWronglyJudged {
		t.Fatalf("sample state = %s, want wrongly_judged", sample.State)
	}
	rows, err := svc.Audit(ctx, store.AuditFilter{DossierID: &dReopened.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil {
		t.Fatal(err)
	}
	foundEvidence := false
	for _, row := range rows {
		if row.Detail.ReasonCode == "closed_as_right" {
			for _, ch := range row.Detail.Changes {
				if ch.Field == "evidence" && strings.Contains(string(ch.After), "pkg/caller.go:12") {
					foundEvidence = true
				}
			}
		}
	}
	if !foundEvidence {
		t.Fatalf("closed_as_right audit event missing recorded evidence: %+v", rows)
	}
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}
