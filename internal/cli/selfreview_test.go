package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

// TestGoalsP0OnlyForEmergency covers requirement 8: an Objective's goals-list marker
// shows its priority rank, and reads "P0" only when it is the human-only Emergency
// marker (SPEC §7.3) — a non-emergency Objective at Priority 0 is still just rank 0,
// never rendered as if it were an emergency.
func TestGoalsP0OnlyForEmergency(t *testing.T) {
	view := domain.GoalsView{
		Objectives: []domain.ObjectiveProgress{
			{Objective: domain.Objective{ID: "id-obj-0000emerg111", Title: "Fix the outage", Priority: 0, Emergency: true}},
			{Objective: domain.Objective{ID: "id-obj-0000plain222", Title: "Ship the feature", Priority: 0, Emergency: false}},
			{Objective: domain.Objective{ID: "id-obj-0000plain333", Title: "Ship the other feature", Priority: 2, Emergency: false}},
		},
	}
	text := formatGoalsView(view, testTime)
	for _, want := range []string{
		"[P0] emerg111  Fix the outage",
		"[0] plain222  Ship the feature",
		"[2] plain333  Ship the other feature",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("goals text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "[P0] plain222") {
		t.Fatalf("a non-emergency Objective at priority 0 must not render as P0:\n%s", text)
	}
}

type m2KernelStub struct {
	*fleetKernelStub
	mu               sync.Mutex
	auditFindingsReq []kernel.SubmitAuditFindingsRequest
	submitPropReq    []kernel.SubmitProposalRequest
	shadowResReq     []kernel.RecordShadowResultRequest
	decideReq        []kernel.DecideFindingRequest
	blindReq         []kernel.ReviewBlindSampleRequest
	evalReq          []kernel.AddEvalCaseRequest
	coldStartReq     []kernel.EvaluateColdStartRequest
	coldStartReport  domain.ColdStartEvalReport
	coldStartErr     error
	replayReq        []domain.ID
	approveReq       []kernel.ApproveProposalRequest
	rejectReq        []kernel.RejectProposalRequest
	rollbackReq      []kernel.RollbackGenomeRequest
	efficiencyWin    domain.TimeRange

	submitFindingsErr error
	submitPropErr     error
	shadowErr         error

	proposals      []domain.Proposal
	goalsView      domain.GoalsView
	efficiencyView domain.EfficiencyView
	evolutionView  domain.EvolutionView
	nowView        domain.NowView
	auditRows      []domain.AuditRow
}

func newM2KernelStub() *m2KernelStub {
	return &m2KernelStub{fleetKernelStub: newFleetKernelStub()}
}

func (m *m2KernelStub) Audit(_ context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.AuditRow
	for _, row := range m.auditRows {
		if len(filter.Kinds) > 0 {
			matched := false
			for _, k := range filter.Kinds {
				if row.Kind == k {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (m *m2KernelStub) SubmitAuditFindings(_ context.Context, actor domain.Principal, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.auditFindingsReq = append(m.auditFindingsReq, req)
	if m.submitFindingsErr != nil {
		return nil, m.submitFindingsErr
	}
	out := make([]domain.AuditFinding, 0, len(req.Findings))
	for i, d := range req.Findings {
		out = append(out, domain.AuditFinding{
			ID:                domain.ID("id-fnd-0000aaaa000" + string(rune('1'+i))),
			DossierID:         d.DossierID,
			Category:          d.Category,
			Severity:          d.Severity,
			EvidenceRefs:      d.EvidenceRefs,
			EvidenceHash:      domain.EvidenceSetHash(d.EvidenceRefs),
			RecommendedAction: d.RecommendedAction,
			Scope:             d.Scope,
			AuditorRunID:      req.RunID,
			State:             domain.FindingOpen,
			CreatedAt:         testTime,
		})
	}
	return out, nil
}

func (m *m2KernelStub) SubmitProposal(_ context.Context, actor domain.Principal, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.submitPropReq = append(m.submitPropReq, req)
	if m.submitPropErr != nil {
		return domain.Proposal{}, m.submitPropErr
	}
	return domain.Proposal{
		ID:                "id-prp-00001111aaaa",
		Track:             req.Draft.Track,
		Layer:             req.Draft.Layer,
		LadderRung:        req.Draft.LadderRung,
		SkipJustification: req.Draft.SkipJustification,
		Title:             req.Draft.Title,
		Diff:              req.Draft.Diff,
		NamedFailures:     req.Draft.NamedFailures,
		ProposerRunID:     req.RunID,
		CreatedBy:         actor,
		BaseGenomeVer:     1,
		State:             domain.ProposalDraft,
		CreatedAt:         testTime,
		ExpiresAt:         testTime.Add(evolution.ProposalExpiry),
		UpdatedAt:         testTime,
	}, nil
}

func (m *m2KernelStub) RecordShadowResult(_ context.Context, actor domain.Principal, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.shadowResReq = append(m.shadowResReq, req)
	if m.shadowErr != nil {
		return domain.ShadowObservation{}, m.shadowErr
	}
	return domain.ShadowObservation{
		ID:                   "id-shd-00002222bbbb",
		ProposalID:           req.Result.ProposalID,
		DossierID:            req.Result.DossierID,
		BaselineRunID:        req.Result.BaselineRunID,
		ShadowRunID:          req.Result.ShadowRunID,
		BaselineFirstPass:    req.Result.BaselineFirstPass,
		ShadowFirstPass:      req.Result.ShadowFirstPass,
		BaselineCost:         req.Result.BaselineCost,
		ShadowCost:           req.Result.ShadowCost,
		BaselineBlockingP0P1: req.Result.BaselineBlockingP0P1,
		ShadowBlockingP0P1:   req.Result.ShadowBlockingP0P1,
		RecordedAt:           testTime,
	}, nil
}

func (m *m2KernelStub) DecideFinding(_ context.Context, actor domain.Principal, req kernel.DecideFindingRequest) (domain.AuditFinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.decideReq = append(m.decideReq, req)
	f := domain.AuditFinding{
		ID:        req.FindingID,
		DossierID: "id-dos-0000cccc3333",
		Category:  domain.AuditOverBuilding,
		Severity:  domain.SeverityP1,
		State:     req.Action,
		CreatedAt: testTime.Add(-time.Hour),
	}
	if req.Action == domain.FindingDismissed {
		f.DismissalSource = domain.DismissalHumanVerbatim
		f.SourceMsgID = req.SourceMsgID
		f.Quote = req.Quote
	}
	return f, nil
}

func (m *m2KernelStub) ReviewBlindSample(_ context.Context, actor domain.Principal, req kernel.ReviewBlindSampleRequest) (domain.BlindSample, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.blindReq = append(m.blindReq, req)
	return domain.BlindSample{
		ID:             req.SampleID,
		WeekKey:        "2026-W01",
		DossierID:      "id-dos-0000cccc3333",
		State:          req.Result,
		MissedCategory: req.MissedCategory,
		Notes:          req.Notes,
		EvidenceRefs:   req.EvidenceRefs,
		Reviewer:       &actor,
		SelectedAt:     testTime.Add(-24 * time.Hour),
		ReviewedAt:     ptr(testTime),
	}, nil
}

func (m *m2KernelStub) AddEvalCase(_ context.Context, actor domain.Principal, req kernel.AddEvalCaseRequest) (domain.EvalCase, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.evalReq = append(m.evalReq, req)
	return domain.EvalCase{
		ID:              "id-evl-00004444dddd",
		DossierID:       req.DossierID,
		Source:          req.Source,
		Category:        req.Category,
		ExpectedFinding: req.ExpectedFinding,
		EvidenceRefs:    req.EvidenceRefs,
		Description:     req.Description,
		PatternTags:     req.PatternTags,
		RecordedAt:      req.RecordedAt,
		CuratedBy:       actor,
		CreatedAt:       testTime,
	}, nil
}

func (m *m2KernelStub) EvaluateAuditColdStart(_ context.Context, actor domain.Principal, req kernel.EvaluateColdStartRequest) (domain.ColdStartEvalReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.coldStartReq = append(m.coldStartReq, req)
	if m.coldStartErr != nil {
		return domain.ColdStartEvalReport{}, m.coldStartErr
	}
	report := m.coldStartReport
	report.LensID = req.LensID
	return report, nil
}

func (m *m2KernelStub) Proposals(context.Context, *domain.ProposalState) ([]domain.Proposal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.Proposal{}, m.proposals...), nil
}

func (m *m2KernelStub) RunProposalReplay(_ context.Context, actor domain.Principal, proposalID domain.ID) (domain.Proposal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.replayReq = append(m.replayReq, proposalID)
	return domain.Proposal{
		ID:            proposalID,
		Track:         domain.TrackPolicyPack,
		Layer:         domain.LayerPolicy,
		LadderRung:    domain.LadderAntiPattern,
		Title:         "Avoid hidden retries in CLI",
		BaseGenomeVer: 1,
		State:         domain.ProposalDraft,
		ExpiresAt:     testTime.Add(10 * 24 * time.Hour),
		ReplayReport:  &domain.ReplayReport{TotalCases: 8, BaselineBlocked: 1, CandidateBlocked: 6, FalsePositives: 0, Passed: true},
	}, nil
}

func (m *m2KernelStub) ApproveProposal(_ context.Context, actor domain.Principal, req kernel.ApproveProposalRequest) (domain.Proposal, domain.GenomeVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.approveReq = append(m.approveReq, req)
	v := int64(2)
	return domain.Proposal{
		ID:                req.ProposalID,
		Track:             domain.TrackPolicyPack,
		Layer:             domain.LayerPolicy,
		LadderRung:        domain.LadderAntiPattern,
		Title:             "Guard API boundary",
		State:             domain.ProposalPromoted,
		PromotedGenomeVer: &v,
	}, domain.GenomeVersion{
		Track:     domain.TrackPolicyPack,
		Version:   2,
		Label:     "policy-v2",
		SHA256:    domain.Hash(strings.Repeat("c", 64)),
		Active:    true,
		CreatedBy: actor,
		CreatedAt: testTime,
	}, nil
}

func (m *m2KernelStub) RejectProposal(_ context.Context, actor domain.Principal, req kernel.RejectProposalRequest) (domain.Proposal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.rejectReq = append(m.rejectReq, req)
	return domain.Proposal{
		ID:             req.ProposalID,
		Track:          domain.TrackPolicyPack,
		Layer:          domain.LayerPolicy,
		LadderRung:     domain.LadderGlobalRule,
		Title:          "Overly broad rule",
		State:          domain.ProposalRejected,
		DecisionReason: req.Reason,
	}, nil
}

func (m *m2KernelStub) RollbackGenome(_ context.Context, actor domain.Principal, req kernel.RollbackGenomeRequest) (domain.GenomeVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.principals = append(m.principals, actor)
	m.rollbackReq = append(m.rollbackReq, req)
	from := int64(2)
	label := "policy-v3"
	if req.Track == domain.TrackRouterState {
		label = "router-v3"
	}
	return domain.GenomeVersion{
		Track:          req.Track,
		Version:        3,
		Label:          label,
		SHA256:         domain.Hash(strings.Repeat("d", 64)),
		ParentVer:      ptr(int64(2)),
		RolledBackFrom: &from,
		Active:         true,
		CreatedBy:      actor,
		CreatedAt:      testTime,
	}, nil
}

func (m *m2KernelStub) Now(context.Context) (domain.NowView, error) { return m.nowView, nil }
func (m *m2KernelStub) GoalsView(context.Context) (domain.GoalsView, error) {
	return m.goalsView, nil
}
func (m *m2KernelStub) EfficiencyView(_ context.Context, w domain.TimeRange) (domain.EfficiencyView, error) {
	m.mu.Lock()
	m.efficiencyWin = w
	m.mu.Unlock()
	return m.efficiencyView, nil
}
func (m *m2KernelStub) EvolutionView(context.Context) (domain.EvolutionView, error) {
	return m.evolutionView, nil
}

func TestBuildKernelConfigM2WiringWithSQLite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), ledgerName)
	db, err := store.OpenSQLite(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ids := &testIDs{remaining: []domain.ID{"obj-1", "ev-1", "seed-router", "seed-policy", "dig-1", "ev-2", "dig-2", "ev-3"}}
	cfg := buildKernelConfig(db, fixedClock{}, ids, commandNotifier("", nil), 0)
	if cfg.Broker == nil || cfg.Dispatch == nil || cfg.Coord == nil || cfg.Inbox == nil ||
		cfg.Audit == nil || cfg.Genome == nil || cfg.Evolution == nil || cfg.Metrics == nil {
		t.Fatalf("buildKernelConfig missing wired processor: %+v", cfg)
	}
	if cfg.Notifier != nil {
		t.Fatalf("expected nil notifier when command empty")
	}

	svc := kernel.New(db, fixedClock{}, ids, cfg, steer.New(ids), work.New(ids))
	obj, err := svc.CreateObjective(t.Context(), testActor, "Phase 2 readiness", 1)
	if err != nil || obj.ID != "obj-1" {
		t.Fatalf("CreateObjective = (%+v, %v)", obj, err)
	}
	if err := svc.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	nowView, err := svc.Now(t.Context())
	if err != nil || nowView.ContractVersion != domain.ReadContractVersion {
		t.Fatalf("Now = (%+v, %v), want contract_version=%d", nowView, err, domain.ReadContractVersion)
	}

	cfgWithNotif := buildKernelConfig(db, fixedClock{}, ids, commandNotifier("/bin/true", []string{"--flag"}), 0)
	if cfgWithNotif.Notifier == nil {
		t.Fatalf("expected notifier to be wired when command provided")
	}
}

func TestM2NodeRPCsAndSentinelErrors(t *testing.T) {
	home := t.TempDir()
	k := newM2KernelStub()
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	if status := Run(t.Context(), []string{"--home", home, "node", "register", "--id", "node-m2", "--runtime", "fake"}, nil, io.Discard, io.Discard); status != 0 {
		t.Fatalf("node register failed: %d", status)
	}
	rawToken, err := readTokenFile(defaultNodeTokenPath(home, "node-m2"))
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated requests are rejected across all three M2 endpoints.
	badClient := newSocketKernelClient(home, "bad-token")
	if _, err := badClient.SubmitAuditFindings(t.Context(), kernel.SubmitAuditFindingsRequest{RunID: "r-1", LeaseEpoch: 1}); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("unauth SubmitAuditFindings = %v, want ErrForbidden", err)
	}
	if _, err := badClient.SubmitProposal(t.Context(), kernel.SubmitProposalRequest{}); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("unauth SubmitProposal = %v, want ErrForbidden", err)
	}
	if _, err := badClient.RecordShadowResult(t.Context(), kernel.RecordShadowResultRequest{RunID: "r-s", LeaseEpoch: 1}); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("unauth RecordShadowResult = %v, want ErrForbidden", err)
	}

	client := newSocketKernelClient(home, rawToken)

	// 1. SubmitAuditFindings round-trip (non-empty and empty).
	findings, err := client.SubmitAuditFindings(t.Context(), kernel.SubmitAuditFindingsRequest{
		RunID:      "run-aud-1",
		LeaseEpoch: 2,
		Findings: []audit.FindingDraft{{
			DossierID:         "d-1",
			Category:          domain.AuditOverBuilding,
			Severity:          domain.SeverityP1,
			EvidenceRefs:      []string{"commit:abc"},
			RecommendedAction: "Drop speculative abstraction",
			Scope:             "internal/foo",
		}},
	})
	if err != nil || len(findings) != 1 || findings[0].Category != domain.AuditOverBuilding || findings[0].AuditorRunID != "run-aud-1" {
		t.Fatalf("SubmitAuditFindings = (%+v, %v)", findings, err)
	}
	emptyFindings, err := client.SubmitAuditFindings(t.Context(), kernel.SubmitAuditFindingsRequest{RunID: "run-aud-2", LeaseEpoch: 1})
	if err != nil || emptyFindings == nil || len(emptyFindings) != 0 {
		t.Fatalf("empty SubmitAuditFindings = (%#v, %v)", emptyFindings, err)
	}

	// 2. SubmitProposal round-trip.
	propRunID := domain.ID("run-prop-1")
	prop, err := client.SubmitProposal(t.Context(), kernel.SubmitProposalRequest{
		RunID:      &propRunID,
		LeaseEpoch: 4,
		Draft: evolution.ProposalDraft{
			Track:             domain.TrackPolicyPack,
			Layer:             domain.LayerPolicy,
			LadderRung:        domain.LadderAntiPattern,
			SkipJustification: "Static probe cannot capture semantic drift",
			Title:             "Tag-scoped retry anti-pattern",
			NamedFailures:     []domain.ID{"d-1", "d-2"},
		},
	})
	if err != nil || prop.ID == "" || prop.Title != "Tag-scoped retry anti-pattern" || prop.CreatedBy.Kind != domain.PrincipalNode {
		t.Fatalf("SubmitProposal = (%+v, %v)", prop, err)
	}

	// 3. RecordShadowResult round-trip.
	obs, err := client.RecordShadowResult(t.Context(), kernel.RecordShadowResultRequest{
		RunID:      "run-shd-1",
		LeaseEpoch: 3,
		Result: evolution.ShadowObservationDraft{
			ProposalID:           prop.ID,
			DossierID:            "d-1",
			BaselineRunID:        "run-base-1",
			ShadowRunID:          "run-shd-1",
			BaselineFirstPass:    false,
			ShadowFirstPass:      true,
			BaselineCost:         ptr(1.20),
			ShadowCost:           ptr(0.95),
			BaselineBlockingP0P1: 1,
			ShadowBlockingP0P1:   0,
		},
	})
	if err != nil || !obs.ShadowFirstPass || obs.BaselineBlockingP0P1 != 1 || *obs.ShadowCost != 0.95 {
		t.Fatalf("RecordShadowResult = (%+v, %v)", obs, err)
	}

	// 4. M2 sentinel errors preserve errors.Is across Unix socket.
	for _, sentinel := range []error{
		kernel.ErrStaleEpoch,
		genome.ErrForbiddenZone,
		genome.ErrRuleCapExceeded,
		genome.ErrComparingCapExceeded,
		genome.ErrColdStartActive,
		evolution.ErrProposalThrottled,
		evolution.ErrEvidenceGateUnmet,
	} {
		k.mu.Lock()
		k.submitPropErr = sentinel
		k.mu.Unlock()
		if _, err := client.SubmitProposal(t.Context(), kernel.SubmitProposalRequest{}); !errors.Is(err, sentinel) {
			t.Errorf("SubmitProposal err = %v, want errors.Is(%v)", err, sentinel)
		}
	}
}

func TestM2OperatorCommands(t *testing.T) {
	const (
		dosFull  domain.ID = "id-dos-0000cccc3333"
		findFull domain.ID = "id-fnd-0000aaaa1111"
		bsFull   domain.ID = "id-bs--0000bbbb2222"
		propFull domain.ID = "id-prp-0000dddd4444"
	)
	richProposal := domain.Proposal{
		ID:                propFull,
		Track:             domain.TrackPolicyPack,
		Layer:             domain.LayerPolicy,
		LadderRung:        domain.LadderAntiPattern,
		SkipJustification: "Not detectable by regex probe",
		Title:             "Avoid hidden retries in CLI",
		NamedFailures:     []domain.ID{dosFull},
		BaseGenomeVer:     1,
		State:             domain.ProposalAwaitingApproval,
		ExpiresAt:         testTime.Add(10 * 24 * time.Hour),
		ReplayReport: &domain.ReplayReport{
			TotalCases: 12, BaselineBlocked: 2, CandidateBlocked: 9, FalsePositives: 0, Passed: true,
		},
		ShadowReport: &domain.ShadowReport{
			PairedCount: 5, BaselineFirstPass: 3, CandidateFirstPass: 5, BaselineBlockingP01: 2, CandidateBlocking01: 0, Passed: true,
		},
	}

	k := newM2KernelStub()
	k.proposals = []domain.Proposal{richProposal}
	k.auditRows = []domain.AuditRow{
		{EventID: "e1", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: dosFull},
		{EventID: "e2", Kind: domain.EventFindingOpened, EntityKind: domain.EntityFinding, EntityID: findFull},
		{EventID: "e3", Kind: domain.EventBlindSampleSelected, EntityKind: domain.EntityBlindSample, EntityID: bsFull},
		{EventID: "e4", Kind: domain.EventProposalCreated, EntityKind: domain.EntityProposal, EntityID: propFull},
	}
	k.coldStartReport = domain.ColdStartEvalReport{
		PolicyPackVer: "policy-v1", SplitAt: testTime, HeldOutCount: 10, TruePositives: 8, FalsePositives: 1, FalseNegatives: 1,
		Precision: domain.Measured(0.888889, testTime), CatchRate: domain.Measured(0.888889, testTime),
		Passed: true, EvaluatedAt: testTime,
	}

	home := t.TempDir()
	startCommandSocket(t, home, &operator{l0: k, actor: testActor, clock: fixedClock{}})

	// finding ack, act (--schedule-rework), dismiss (--source-msg-id, --quote)
	text := runRenderCommand(t, home, "finding", "ack", "aaaa1111", "--reason", "Investigating", "--text")
	if !strings.Contains(text, `finding aaaa1111 acknowledged on dossier cccc3333: "Investigating"`) {
		t.Fatalf("finding ack text = %q", text)
	}
	text = runRenderCommand(t, home, "finding", "act", "--finding", "aaaa1111", "--schedule-rework", "--text")
	if !strings.Contains(text, "finding aaaa1111 acted on dossier cccc3333 (rework scheduled)") {
		t.Fatalf("finding act text = %q", text)
	}
	text = runRenderCommand(t, home, "finding", "dismiss", "aaaa1111", "--source-msg-id", "msg-9", "--quote", "Intentional refactor", "--reason", "Accepted scope", "--text")
	if !strings.Contains(text, "human_verbatim") || !strings.Contains(text, "dismissed") {
		t.Fatalf("finding dismiss text = %q", text)
	}
	if len(k.decideReq) != 3 ||
		k.decideReq[0].FindingID != findFull || k.decideReq[0].Action != domain.FindingAcknowledged ||
		!k.decideReq[1].ScheduleRework || k.decideReq[1].Action != domain.FindingActed ||
		k.decideReq[2].SourceMsgID != "msg-9" || k.decideReq[2].Quote != "Intentional refactor" {
		t.Fatalf("decideReq = %+v", k.decideReq)
	}

	// blind-sample review (clean + missed_drift)
	text = runRenderCommand(t, home, "blind-sample", "review", "bbbb2222", "--result", "reviewed_clean", "--notes", "Looks good", "--text")
	if !strings.Contains(text, "blind sample bbbb2222 reviewed on dossier cccc3333: reviewed_clean") {
		t.Fatalf("blind-sample clean text = %q", text)
	}
	text = runRenderCommand(t, home, "blind-sample", "review", "--sample", "bbbb2222", "--result", "missed_drift", "--missed-category", "over_building", "--evidence", "commit:abc", "--text")
	if !strings.Contains(text, "missed_drift (over_building)") {
		t.Fatalf("blind-sample missed text = %q", text)
	}
	if len(k.blindReq) != 2 || k.blindReq[1].SampleID != bsFull || *k.blindReq[1].MissedCategory != domain.AuditOverBuilding || !reflect.DeepEqual(k.blindReq[1].EvidenceRefs, []string{"commit:abc"}) {
		t.Fatalf("blindReq = %+v", k.blindReq)
	}

	// eval add (with short dossier ID, defaults recorded_at to clock, plus explicit timestamp)
	text = runRenderCommand(t, home, "eval", "add", "cccc3333", "--source", "correction", "--category", "over_building", "--expected-finding", "--description", "Extra framework added", "--evidence", "ev-1", "--tag", "go", "--text")
	if !strings.Contains(text, "eval case 4444dddd added for dossier cccc3333 (correction, over_building, expected_finding=true)") {
		t.Fatalf("eval add text = %q", text)
	}
	if len(k.evalReq) != 1 || k.evalReq[0].DossierID != dosFull || !k.evalReq[0].ExpectedFinding || !k.evalReq[0].RecordedAt.Equal(testTime) || !reflect.DeepEqual(k.evalReq[0].PatternTags, []string{"go"}) {
		t.Fatalf("evalReq = %+v", k.evalReq)
	}

	// eval cold-start (predictions from a file, pre-live gate report)
	predictionsFile := filepath.Join(t.TempDir(), "predictions.json")
	if err := os.WriteFile(predictionsFile, []byte(`{"ec-1": "over_building", "ec-2": "intent_deviation"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	text = runRenderCommand(t, home, "eval", "cold-start", "--lens", "lens-1", "--policy-pack", "policy-v1",
		"--split-at", "2026-01-01T00:00:00Z", "--predictions", predictionsFile, "--text")
	if !strings.Contains(text, "cold-start eval for lens lens-1 on policy-v1: passed (held_out=10, precision=0.89 (measured), catch_rate=0.89 (measured))") {
		t.Fatalf("eval cold-start text = %q", text)
	}
	if len(k.coldStartReq) != 1 {
		t.Fatalf("coldStartReq = %+v", k.coldStartReq)
	}
	req := k.coldStartReq[0]
	if req.LensID != "lens-1" || req.PolicyPackVer != "policy-v1" || !req.SplitAt.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("coldStartReq = %+v", req)
	}
	if !reflect.DeepEqual(req.PredictedFindings, map[domain.ID]domain.AuditCategory{
		"ec-1": domain.AuditOverBuilding, "ec-2": domain.AuditIntentDeviation,
	}) {
		t.Fatalf("coldStartReq.PredictedFindings = %+v", req.PredictedFindings)
	}

	// eval cold-start fails before sending a request when the predictions file is missing
	if status := runCLI(t.Context(), []string{"--home", home, "eval", "cold-start", "--lens", "lens-1",
		"--split-at", "2026-01-01T00:00:00Z", "--predictions", filepath.Join(t.TempDir(), "missing.json")}, io.Discard, io.Discard, dialCommand, watchDeps{}, nil); status == 0 {
		t.Fatal("eval cold-start with a missing predictions file should fail")
	}
	if len(k.coldStartReq) != 1 {
		t.Fatalf("a missing predictions file must not reach the kernel: coldStartReq = %+v", k.coldStartReq)
	}

	// eval cold-start also rejects an invalid category before sending a request
	invalidFile := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalidFile, []byte(`{"ec-1": "not_a_category"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	if status := runCLI(t.Context(), []string{"--home", home, "eval", "cold-start", "--lens", "lens-1",
		"--split-at", "2026-01-01T00:00:00Z", "--predictions", invalidFile}, io.Discard, &stderr, dialCommand, watchDeps{}, nil); status == 0 {
		t.Fatalf("eval cold-start with an invalid category should fail, stderr=%q", &stderr)
	} else if !strings.Contains(stderr.String(), "invalid category") {
		t.Fatalf("eval cold-start invalid category stderr = %q", &stderr)
	}
	if len(k.coldStartReq) != 1 {
		t.Fatalf("an invalid category must not reach the kernel: coldStartReq = %+v", k.coldStartReq)
	}

	// proposal show (text + json + not found)
	text = runRenderCommand(t, home, "proposal", "show", "dddd4444", "--text")
	for _, want := range []string{
		"Proposal dddd4444 (awaiting_approval)",
		"Avoid hidden retries in CLI",
		"rung=3",
		"Skip why:   Not detectable by regex probe",
		"Failures:   cccc3333",
		"Replay:     passed (cases=12, baseline_blocked=2, candidate_blocked=9, fp=0)",
		"Shadow:     passed (paired=5, first_pass=3->5, blocking_p0_p1=2->0)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("proposal show text missing %q:\n%s", want, text)
		}
	}
	var gotProp domain.Proposal
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "proposal", "show", "dddd4444", "--json")), &gotProp); err != nil || gotProp.ID != propFull {
		t.Fatalf("proposal show json = (%+v, %v)", gotProp, err)
	}
	var errOut bytes.Buffer
	if status := Run(t.Context(), []string{"--home", home, "proposal", "show", "missing-id"}, nil, io.Discard, &errOut); status != 1 || !strings.Contains(errOut.String(), "not found") {
		t.Fatalf("missing proposal status=%d stderr=%q", status, &errOut)
	}

	// proposal replay
	replayText := runRenderCommand(t, home, "proposal", "replay", "dddd4444", "--text")
	if !strings.Contains(replayText, "Proposal dddd4444 (draft)") || !strings.Contains(replayText, "Replay:     passed (cases=8, baseline_blocked=1, candidate_blocked=6, fp=0)") {
		t.Fatalf("proposal replay text = %q", replayText)
	}
	if len(k.replayReq) != 1 || k.replayReq[0] != propFull {
		t.Fatalf("replay requests = %+v", k.replayReq)
	}

	// proposal approve & reject
	approveJSON := runRenderCommand(t, home, "proposal", "approve", "dddd4444", "--source-msg-id", "m-1", "--quote", "Ship it", "--json")
	var gotApproval proposalApprovalResult
	if err := json.Unmarshal([]byte(approveJSON), &gotApproval); err != nil || gotApproval.Proposal.State != domain.ProposalPromoted || gotApproval.GenomeVersion.Version != 2 {
		t.Fatalf("proposal approve json = (%+v, %v)", gotApproval, err)
	}
	approveText := runRenderCommand(t, home, "proposal", "approve", "dddd4444", "--text")
	if !strings.Contains(approveText, "proposal dddd4444 approved; promoted policy_pack v2 (policy-v2)") {
		t.Fatalf("proposal approve text = %q", approveText)
	}
	rejectText := runRenderCommand(t, home, "proposal", "reject", "dddd4444", "--reason", "Too narrow", "--text")
	if !strings.Contains(rejectText, `proposal dddd4444 rejected: "Too narrow"`) {
		t.Fatalf("proposal reject text = %q", rejectText)
	}
	if k.approveReq[0].ProposalID != propFull || k.approveReq[0].SourceMsgID != "m-1" || k.rejectReq[0].ProposalID != propFull {
		t.Fatalf("approve/reject requests = %+v / %+v", k.approveReq, k.rejectReq)
	}
	const duplicateSuffix domain.ID = "id-prp-1234dddd4444"
	k.mu.Lock()
	k.proposals = append(k.proposals, domain.Proposal{ID: duplicateSuffix})
	k.auditRows = append(k.auditRows, domain.AuditRow{Kind: domain.EventProposalCreated, EntityKind: domain.EntityProposal, EntityID: duplicateSuffix})
	k.mu.Unlock()
	for _, name := range []string{"show", "reject"} {
		var stderr strings.Builder
		status := Run(t.Context(), []string{"--home", home, "proposal", name, "--proposal", "dddd4444"}, nil, io.Discard, &stderr)
		if status != 1 || !strings.Contains(stderr.String(), "ambiguous proposal ID") || !strings.Contains(stderr.String(), string(duplicateSuffix)) {
			t.Fatalf("ambiguous proposal %s status=%d, stderr=%q", name, status, &stderr)
		}
	}

	// genome rollback
	rbText := runRenderCommand(t, home, "genome", "rollback", "--track", "policy_pack", "--to-version", "1", "--reason", "Regression observed", "--text")
	if !strings.Contains(rbText, `genome policy_pack rolled back to v3 (policy-v3) from v2: "Regression observed"`) {
		t.Fatalf("genome rollback text = %q", rbText)
	}
	if len(k.rollbackReq) != 1 || k.rollbackReq[0].Track != domain.TrackPolicyPack || *k.rollbackReq[0].ToVersion != 1 {
		t.Fatalf("rollbackReq = %+v", k.rollbackReq)
	}

	// item creation with M2 --task-type and --tag
	l0 := new(routes)
	p := newOperatorOptions("do")
	_, validate, create := createItemOptions(p)
	if err := p.parse([]string{"--kr", "kr-1", "--goal", "Bandit work", "--task-type", "bugfix", "--tag", "go", "--tag", "sqlite"}); err != nil {
		t.Fatal(err)
	}
	if err := validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := create(t.Context(), &operator{l0: l0, actor: testActor, clock: fixedClock{}}, "/fixture"); err != nil {
		t.Fatal(err)
	}
	gotDraft := l0.invoked[2].(domain.DossierDraft)
	if gotDraft.TaskType != "bugfix" || !reflect.DeepEqual(gotDraft.Tags, []string{"go", "sqlite"}) {
		t.Fatalf("item M2 fields = %+v", gotDraft)
	}
}

func TestM2HelpAndValidationErrors(t *testing.T) {
	for _, args := range []string{
		"finding --help", "finding ack --help", "finding act --help", "finding dismiss --help",
		"blind-sample --help", "blind-sample review --help",
		"eval --help", "eval add --help", "eval cold-start --help",
		"proposal --help", "proposal show --help", "proposal replay --help", "proposal approve --help", "proposal reject --help",
		"rules --help", "rule --help", "rule add --help", "rule keep --help", "rule drop --help", "rule rollback --help",
		"genome --help", "genome rollback --help",
		"goals --help", "efficiency --help", "evolution --help",
	} {
		t.Run("help "+args, func(t *testing.T) {
			var out bytes.Buffer
			if status := Run(t.Context(), strings.Fields(args), nil, &out, io.Discard); status != 0 || !strings.Contains(out.String(), "Usage:") {
				t.Fatalf("status=%d output=%q", status, &out)
			}
		})
	}

	for _, args := range []string{
		"finding ack",
		"finding ack f-1 --finding f-2",
		"finding dismiss f-1 --schedule-rework",
		"blind-sample review",
		"blind-sample review bs-1 --result invalid",
		"blind-sample review bs-1 --result missed_drift",
		"blind-sample review bs-1 --result reviewed_clean --missed-category over_building",
		"blind-sample review bs-1 --result missed_drift --missed-category badcat",
		"eval add d-1 --source bad --category over_building --description x",
		"eval add d-1 --source correction --category bad --description x",
		"eval add d-1 --source correction --category over_building",
		"eval cold-start",
		"eval cold-start --lens lens-1",
		"eval cold-start --lens lens-1 --split-at not-a-time --predictions /nonexistent",
		"proposal show",
		"proposal replay",
		"proposal approve",
		"proposal reject",
		"rule add",
		"rule add hello --for invalid --why d-1",
		"rule keep",
		"rule drop",
		"genome rollback",
		"genome rollback --track unknown",
		"genome rollback --track policy_pack --to-version 0",
		"efficiency --from 2026-01-02T03:04:05Z --to 2026-01-02T03:04:05Z",
		"goals extra",
		"evolution extra",
	} {
		t.Run("bad "+args, func(t *testing.T) {
			var stderr bytes.Buffer
			if status := Run(t.Context(), strings.Fields(args), nil, io.Discard, &stderr); status != 2 || stderr.Len() == 0 {
				t.Fatalf("args=%q status=%d stderr=%q, want exit 2", args, status, &stderr)
			}
		})
	}
}

func TestV3ViewsNowDossierGoalsEfficiencyEvolution(t *testing.T) {
	const (
		objID   domain.ID = "id-obj-00001111aaaa"
		krID    domain.ID = "id-kr--00002222bbbb"
		dos1ID  domain.ID = "id-dos-00003333cccc"
		dos2ID  domain.ID = "id-dos-00004444dddd"
		findID  domain.ID = "id-fnd-00005555eeee"
		propID  domain.ID = "id-prp-00006666ffff"
		ruleID  domain.ID = "id-rul-00008888bbbb"
		repoID  domain.ID = "id-rep-00009999cccc"
		runID   domain.ID = "id-run-0000aaaa1111"
		shdProp domain.ID = propID
	)
	estimated := domain.BasisEstimated
	tierM := domain.ComplexityM
	window := domain.TimeRange{From: testTime.Add(-28 * 24 * time.Hour), To: testTime}
	finding := domain.AuditFinding{
		ID: findID, DossierID: dos1ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
		EvidenceRefs: []string{"ev-1"}, RecommendedAction: "Keep implementation minimal", State: domain.FindingOpen,
		HeldFromDigest: true, CreatedAt: testTime.Add(-time.Hour),
	}

	k := newM2KernelStub()
	k.nowView = domain.NowView{
		Status:          []domain.StatusLine{},
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Inbox: measured([]domain.InboxGroup{{
			Addressee: testActor.ID, Tier: domain.InboxP0, RootCauseKey: "audit:" + string(dos1ID),
			Asks: []domain.Ask{}, Alerts: []domain.Alert{},
			Findings: []domain.AuditFinding{{
				ID: findID, DossierID: dos1ID, Category: domain.AuditIntentDeviation, Severity: domain.SeverityP0,
				EvidenceRefs: []string{"ev-1"}, RecommendedAction: "Realign with KR acceptance checks", State: domain.FindingOpen,
			}},
			DossierIDs: []domain.ID{dos1ID}, Evidence: domain.EmptyEvidence(),
		}}),
		Waiting: measured([]domain.DossierWait{}),
		ActiveRuns: measured([]domain.ActiveRun{{Run: domain.Run{
			ID: runID, DossierID: ptr(dos1ID), Role: domain.RunWorker, Runtime: "fake", NodeID: "node-1",
			LeaseEpoch: 1, QueuedAt: testTime.Add(-time.Minute), PolicyPackVer: "policy-v2",
			ShadowProposalID: ptr(shdProp), TriggerKind: "shadow",
		}}}),
		Unclaimed:      measured([]domain.UnclaimedItem{}),
		Repositories:   measured([]domain.RepositoryStatus{}),
		Nodes:          measured([]domain.NodeStatus{}),
		Pools:          measured([]domain.PoolSnapshot{}),
		DetectorAlerts: measured(2),
		NodeHealth:     measured(1),
		Quota:          measured(0.8),
		Budget:         measured(0.75),
	}
	k.dossierViewValue = domain.DossierView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Dossier: domain.Dossier{
			ID: dos1ID, KRID: krID, Owner: testActor.ID, Rev: 2, State: domain.DossierRunning,
			WaitingOn: domain.WaitNone, ComplexityTier: &tierM,
			TaskType: "feature", Tags: []string{"go", "cli"}, PolicyPackVer: "policy-v2",
			Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Render v3 views"}},
		},
		IntentHistory: []domain.IntentRevision{},
		Attempts:      []domain.Attempt{},
		Runs:          []domain.Run{},
		Artifacts:     []domain.Artifact{},
		ArtifactLinks: []domain.ArtifactLink{},
		ProbeResults:  []domain.ProbeResult{},
		Verdicts:      []domain.Verdict{},
		SideEffects:   []domain.SideEffect{},
		Asks:          []domain.Ask{},
		Findings:      []domain.AuditFinding{finding},
		Cost:          measured(0.45),
		Evidence:      domain.Evidence{EventIDs: []domain.ID{"ev-dos-1"}, ArtifactHashes: []domain.Hash{}},
	}
	k.goalsView = domain.GoalsView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Objectives: []domain.ObjectiveProgress{{
			Objective: domain.Objective{ID: objID, Title: "Deliver Phase 2", Priority: 1},
			KeyResults: []domain.KRProgress{
				{
					KeyResult:     domain.KeyResult{ID: krID, ObjectiveID: objID, Title: "Ship visibility views"},
					TotalDossiers: 7, RunningCount: 1, OpenCount: 1, ConfirmedCount: 5,
					Checks:         domain.ClosedChecks{Right: 2, Wrong: 1, NotYet: 1, Impossible: 1},
					ConfirmedRatio: measured(0.0), DossierIDs: []domain.ID{dos1ID, dos2ID},
				},
				{
					KeyResult:      domain.KeyResult{ID: "id-kr--0000paused99", ObjectiveID: objID, Title: "Paused KR", Paused: true},
					ConfirmedRatio: domain.Unavailable[float64]("no_dossiers", testTime),
					DossierIDs:     []domain.ID{},
				},
			},
		}},
		// Goal is kept off the wire (live-budget requirement 2); only Title (the DAG node's
		// equivalent of a display title) survives a JSON round trip, so the fixture sets that, not Goal.
		DAG: []domain.DAGNode{
			{DossierID: dos1ID, KRID: krID, ObjectiveID: objID, Title: "Base work", State: domain.DossierRunning, WaitingOn: domain.WaitNone, ComplexityTier: &tierM, DependsOn: []domain.ID{}, BlockedBy: []domain.ID{}, OnCriticalPath: true},
			{DossierID: dos2ID, KRID: krID, ObjectiveID: objID, Title: "Dependent work", State: domain.DossierOpen, WaitingOn: domain.WaitDeps, DependsOn: []domain.ID{dos1ID}, BlockedBy: []domain.ID{dos1ID}, OnCriticalPath: true},
		},
		CriticalPath: []domain.ID{dos1ID, dos2ID},
		WaitChains: []domain.WaitChain{{
			DossierID: dos2ID, Chain: []domain.ID{dos2ID, dos1ID}, RootBlocker: dos1ID, RootState: "running", RootWait: domain.WaitNone,
		}},
		Evidence: domain.Evidence{EventIDs: []domain.ID{"ev-goal-1"}, ArtifactHashes: []domain.Hash{}},
	}
	k.efficiencyView = domain.EfficiencyView{
		ContractVersion:  domain.ReadContractVersion,
		MetricDefVer:     metrics.DefinitionVersion,
		AsOf:             testTime,
		Window:           window,
		ConfirmedByBasis: map[domain.ConfirmBasis]int{domain.ConfirmHuman: 3, domain.ConfirmProbe: 2},
		Primary: []domain.MetricReading{
			{
				Name: string(metrics.ActiveCorrections), Category: "primary",
				Reading:       domain.Reading[float64]{Basis: ptr(domain.BasisMeasured), Freshness: ptr(testTime)},
				Ratio:         &domain.MetricRatio{Numerator: 1, Denominator: 5},
				SampleSize:    5,
				NamedDossiers: []domain.ID{dos1ID, dos2ID},
				Evidence:      domain.Evidence{EventIDs: []domain.ID{"ev-corr-1"}, ArtifactHashes: []domain.Hash{}},
			},
			{
				Name: string(metrics.ReportedDefectRate), Category: "primary",
				Reading:  domain.Unavailable[float64]("no_mature_confirmations", testTime),
				Evidence: domain.EmptyEvidence(),
			},
			{
				Name: string(metrics.CostPerConfirmed), Category: "primary",
				Reading:    domain.Reading[float64]{Value: ptr(3.40), Basis: &estimated, Freshness: ptr(testTime)},
				SampleSize: 5,
				Evidence:   domain.EmptyEvidence(),
			},
		},
		Diagnostic: []domain.MetricReading{
			{
				Name: string(metrics.AIOverturnRate), Category: "diagnostic",
				Reading:    measured(0.10),
				Ratio:      &domain.MetricRatio{Numerator: 1, Denominator: 10},
				SampleSize: 10,
				Evidence:   domain.EmptyEvidence(),
			},
		},
		Weight: []domain.MetricReading{
			{
				Name: string(metrics.ActiveGlobalRuleCount), Category: "weight",
				Reading: measured(2.0), SampleSize: 2,
				Evidence: domain.EmptyEvidence(),
			},
		},
		Predictability: []domain.TierPredictability{{
			Tier:               domain.ComplexityM,
			SampleSize:         12,
			ExpectedWorkingSec: measured(60.0),
			ExpectedTokens:     domain.Unavailable[float64]("tokens_missing", testTime),
			MedianWorkingRatio: measured(1.05),
			P95WorkingRatio:    measured(1.80),
			MedianTokensRatio:  domain.Unavailable[float64]("tokens_missing", testTime),
			P95TokensRatio:     domain.Unavailable[float64]("tokens_missing", testTime),
		}},
		AuditHealth: domain.AuditHealthReading{
			Precision: domain.MetricReading{
				Name: string(metrics.AuditPrecision), Category: "diagnostic",
				Reading:    measured(0.85),
				Ratio:      &domain.MetricRatio{Numerator: 17, Denominator: 20},
				SampleSize: 20,
				Evidence:   domain.EmptyEvidence(),
			},
			CatchRate: domain.MetricReading{
				Name: string(metrics.AuditCatchRate), Category: "diagnostic",
				Reading:       domain.Reading[float64]{Basis: ptr(domain.BasisMeasured), Freshness: ptr(testTime)},
				Ratio:         &domain.MetricRatio{Numerator: 2, Denominator: 3},
				SampleSize:    3,
				NamedDossiers: []domain.ID{dos1ID},
				Evidence:      domain.EmptyEvidence(),
			},
			FindingsPer100Dossiers: measured(12.5),
			WrongShare: domain.WrongShare{
				Reviewed: 5, Wrong: 1, Dismissed: 1, Share: measured(0.2), Low: ptr(0.036), High: ptr(0.624),
				NamedDossiers: []domain.ID{dos2ID}, Evidence: domain.EmptyEvidence(),
			},
			L3ProvisionalDismissals: 1,
			HumanVerbatimDismissals: 2,
			UndecidedFindings:       1,
			ColdStartEval: &domain.ColdStartEvalReport{
				PolicyPackVer: "policy-v1", HeldOutCount: 10,
				Precision: measured(0.90), CatchRate: measured(0.80), Passed: true,
			},
		},
		DossierCosts: []domain.DossierCostRow{{
			DossierID: dos1ID, State: domain.DossierConfirmed, CostUSD: measured(1.50), MetaUSD: domain.Reading[float64]{Value: ptr(0.20), Basis: &estimated, Freshness: ptr(testTime)}, RunCount: 2,
		}},
		Repositories: []domain.RepositoryStatus{{RepoID: repoID, LastSuccess: measured(testTime.Add(-4 * time.Minute))}},
		Evidence:     domain.Evidence{EventIDs: []domain.ID{"ev-eff-1"}, ArtifactHashes: []domain.Hash{}},
	}
	activeRouter := domain.GenomeVersion{
		Track: domain.TrackRouterState, Version: 1, Label: "router-v1", SHA256: domain.Hash(strings.Repeat("a", 64)),
		CreatedBy: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}, Active: true, CreatedAt: testTime.Add(-2 * time.Hour),
	}
	observedRouter := domain.GenomeVersion{
		Track: domain.TrackRouterState, Version: 2, Label: "router-v2", SHA256: domain.Hash(strings.Repeat("c", 64)),
		CreatedBy: activeRouter.CreatedBy, CreatedAt: testTime.Add(-time.Hour),
	}
	activePolicy := domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 3, Label: "policy-v3", SHA256: domain.Hash(strings.Repeat("b", 64)),
		RolledBackFrom: ptr(int64(2)), CreatedBy: testActor, Active: true, CreatedAt: testTime.Add(-time.Hour),
	}
	k.evolutionView = domain.EvolutionView{
		ContractVersion:  domain.ReadContractVersion,
		AsOf:             testTime,
		ColdStartActive:  true,
		ColdStartUntil:   ptr(testTime.Add(7 * 24 * time.Hour)),
		LearnedRouting:   true,
		ActiveRouter:     &activeRouter,
		ActivePolicy:     &activePolicy,
		RouterTrajectory: []domain.GenomeVersion{activeRouter, observedRouter},
		PolicyVersions:   []domain.GenomeVersion{activePolicy},
		Proposals: []domain.Proposal{{
			ID: propID, Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
			Title: "Tighten verifier prompt", NamedFailures: []domain.ID{dos1ID, dos2ID}, State: domain.ProposalAwaitingApproval,
			ExpiresAt: testTime.Add(10 * 24 * time.Hour), ReplayReport: &domain.ReplayReport{
				Passed: true, NamedCasesImproved: []domain.ID{}, NamedCasesRegress: []domain.ID{},
			},
		}},
		GlobalRules: []domain.GlobalRule{{
			ID: ruleID, Text: "Always verify migration invariants", SourceProposalID: ptr(propID),
			HitCount: 0, DeletionCandidate: true, AddedAt: testTime.Add(-35 * 24 * time.Hour),
		}},
		AntiPatterns:    []domain.AntiPattern{{ID: "id-ap--000011112222", Tags: []string{"go"}, Text: "Avoid unchecked error discard", MatchCount: 4}},
		VerifierScripts: []domain.VerifierScript{{ID: "id-vs--000033334444", Name: "check-fmt", Tags: []string{"go"}, Spec: "gofmt -l ."}},
		AuditLenses:     []domain.Lens{{ID: "id-lns-000055556666", Name: "scope-guard", Kind: "audit", Category: domain.AuditOverBuilding, Active: true}},
		ForbiddenZone:   domain.ForbiddenZoneTargets[:3],
		Evidence:        domain.Evidence{EventIDs: []domain.ID{"ev-evo-1"}, ArtifactHashes: []domain.Hash{}},
	}

	home := t.TempDir()
	startCommandSocket(t, home, &operator{l0: k, actor: testActor, clock: fixedClock{}})

	// 1. Now v3: measured detector count + inbox finding + shadow run metadata.
	nowJSON := runRenderCommand(t, home, "status", "--json")
	var gotNow struct {
		domain.NowView
		ActiveRuns domain.Reading[[]runJSON] `json:"active_runs"`
	}
	if err := json.Unmarshal([]byte(nowJSON), &gotNow); err != nil {
		t.Fatal(err)
	}
	if gotNow.ContractVersion != domain.ReadContractVersion || gotNow.DetectorAlerts.Value == nil || *gotNow.DetectorAlerts.Value != 2 {
		t.Fatalf("now v3 detector alerts = %+v", gotNow.DetectorAlerts)
	}
	if len((*gotNow.Inbox.Value)[0].Findings) != 1 || (*gotNow.ActiveRuns.Value)[0].TriggerKind != "shadow" {
		t.Fatalf("now v3 inbox/runs = %+v / %+v", gotNow.Inbox, gotNow.ActiveRuns)
	}

	// 2. Dossier show v3: TaskType, Tags, PolicyPackVer, Findings (held).
	var gotDossier domain.DossierView
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "dossier", "show", string(dos1ID), "--json")), &gotDossier); err != nil {
		t.Fatal(err)
	}
	if gotDossier.ContractVersion != domain.ReadContractVersion || len(gotDossier.Findings) != 1 || !gotDossier.Findings[0].HeldFromDigest {
		t.Fatalf("dossier v3 json = %+v", gotDossier)
	}
	dossierText := runRenderCommand(t, home, "show", string(dos1ID), "--text")
	for _, want := range []string{"TaskType: feature", "Tags: go,cli", "Policy: policy-v2", "Findings (1):", "[P1] 5555eeee  over_building  state=open  (held)"} {
		if !strings.Contains(dossierText, want) {
			t.Errorf("dossier v3 text missing %q:\n%s", want, dossierText)
		}
	}

	// 3. Goals v3: text + JSON.
	var gotGoals domain.GoalsView
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "goals", "--json")), &gotGoals); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotGoals, k.goalsView) {
		t.Fatalf("goals v3 json = %+v", gotGoals)
	}
	goalsText := runRenderCommand(t, home, "goals", "--text")
	for _, want := range []string{
		"Goals (as of 2026-01-02 03:04 UTC)",
		"[1] 1111aaaa  Deliver Phase 2",
		"KR 2222bbbb  Ship visibility views",
		"closed=5 (checked right=2 judged wrong=1 not checked yet=1 cannot be checked=1)",
		"Paused KR (paused)",
		"unavailable (no_dossiers)",
		"Critical path (2)",
		"3333cccc -> 4444dddd",
		"Wait chains (1)",
		"root=3333cccc (running, waiting_on=none)",
		"[critical]",
	} {
		if !strings.Contains(goalsText, want) {
			t.Errorf("goals v3 text missing %q:\n%s", want, goalsText)
		}
	}

	// 4. Efficiency v3: text + JSON + window flags + small sample + K7 + paired audit health.
	effJSON := runRenderCommand(t, home, "efficiency", "--from", window.From.Format(time.RFC3339), "--to", window.To.Format(time.RFC3339), "--json")
	if strings.Contains(effJSON, "%") {
		t.Fatalf("efficiency JSON must not contain percentage signs: %s", effJSON)
	}
	var gotEff domain.EfficiencyView
	if err := json.Unmarshal([]byte(effJSON), &gotEff); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotEff, k.efficiencyView) || k.efficiencyWin != window {
		t.Fatalf("efficiency v3 json/window = (%+v, %+v)", gotEff, k.efficiencyWin)
	}
	if gotEff.Primary[0].Reading.Value != nil || gotEff.Primary[0].Reading.Unavailable != "" || gotEff.Primary[0].Ratio.Denominator != 5 {
		t.Fatalf("small sample primary metric should keep raw ratio with nil value and empty unavailable: %+v", gotEff.Primary[0])
	}
	if gotEff.AuditHealth.CatchRate.Reading.Value != nil || gotEff.AuditHealth.CatchRate.Reading.Unavailable != "" {
		t.Fatalf("small sample catch rate should keep raw ratio: %+v", gotEff.AuditHealth.CatchRate)
	}
	effText := runRenderCommand(t, home, "efficiency", "--text")
	// Only the wrong share shows a percentage: its interval says how uncertain a small n is.
	if strings.Contains(strings.ReplaceAll(effText, "share=20% (95% interval 4%-62%)", ""), "%") {
		t.Fatalf("efficiency text must not display percentages for small cohorts:\n%s", effText)
	}
	for _, want := range []string{
		"Efficiency (def v3,",
		"1/5 (small sample) [3333cccc,4444dddd]",
		"unavailable (no_mature_confirmations)",
		"estimated",
		"Audit health (paired)",
		"precision:               0.85 (17/20)",
		"catch_rate:              2/3 (small sample) [3333cccc]",
		"findings_per_100:        12.50 (measured)",
		"wrong_share:             reviewed=5, wrong=1, dismissed_by_l3=1, share=20% (95% interval 4%-62%) [4444dddd]",
		"l3_provisional=1, human_verbatim=2; undecided findings=1",
		"cold_start_eval:         policy-v1 passed (held_out=10, precision=0.90 (measured), catch_rate=0.80 (measured))",
		"tier=M  n=12  working_med=1.05 (measured)",
		"tokens_med=unavailable (tokens_missing)",
		"cost=$1.50 (measured)  meta=$0.20 (estimated)  runs=2",
		"9999cccc (scanned 4m ago)",
	} {
		if !strings.Contains(effText, want) {
			t.Errorf("efficiency v3 text missing %q:\n%s", want, effText)
		}
	}

	// 5. Evolution v3: text + JSON.
	var gotEvo domain.EvolutionView
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "evolution", "--json")), &gotEvo); err != nil {
		t.Fatal(err)
	}
	if gotEvo.ContractVersion != domain.ReadContractVersion || !gotEvo.ColdStartActive || len(gotEvo.GlobalRules) != 1 || !gotEvo.GlobalRules[0].DeletionCandidate || gotEvo.Evidence.EventIDs[0] != "ev-evo-1" {
		t.Fatalf("evolution v3 json = %+v", gotEvo)
	}
	if gotEvo.ActiveRouter == nil || gotEvo.ActiveRouter.Version != 1 || !reflect.DeepEqual(gotEvo.RouterTrajectory, k.evolutionView.RouterTrajectory) {
		t.Fatalf("cold-start observations must stay inactive: %+v", gotEvo.RouterTrajectory)
	}
	replay := gotEvo.Proposals[0].ReplayReport
	if replay == nil || replay.NamedCasesImproved == nil || replay.NamedCasesRegress == nil {
		t.Fatalf("legacy replay evidence lists must be arrays: %+v", replay)
	}
	evoText := runRenderCommand(t, home, "evolution", "--text")
	for _, want := range []string{
		"Evolution (as of 2026-01-02 03:04 UTC)",
		"Cold start:    active",
		"Active router: v1 (router-v1",
		"Router trajectory (2)",
		"Active policy: v3 (policy-v3",
		"rolled_back_from=v2",
		"Proposals (1)",
		"Global rules (1, at most 15 for each reader)",
		"[deletion_candidate]",
		"Anti-patterns (1)",
		"Verifier scripts (1)",
		"Audit lenses (1)",
		"Forbidden zone (3):",
	} {
		if !strings.Contains(evoText, want) {
			t.Errorf("evolution v3 text missing %q:\n%s", want, evoText)
		}
	}

	k.evolutionView.LearnedRouting = false
	offText := runRenderCommand(t, home, "evolution", "--text")
	for _, want := range []string{"recording only", "teuet autonomy set --learned-routing on"} {
		if !strings.Contains(offText, want) {
			t.Errorf("evolution text with learned routing off missing %q:\n%s", want, offText)
		}
	}
	if strings.Contains(strings.ToLower(offText), "cold start") {
		t.Errorf("evolution text with learned routing off must not say cold start:\n%s", offText)
	}
}

func TestEfficiencyModelUseCLI(t *testing.T) {
	now := testTime
	k := newM2KernelStub()
	k.efficiencyView = domain.EfficiencyView{
		ContractVersion: domain.ReadContractVersion,
		MetricDefVer:    1,
		AsOf:            now,
		Window:          domain.TimeRange{From: now.Add(-7 * 24 * time.Hour), To: now},
		TokenReport: &domain.TokenReport{Stages: []domain.TokenGroup{{
			Name: "rework", Runs: 1,
			TokenTally: domain.TokenTally{Tokens: new(int64(1000)), TokenParts: domain.TokenParts{Input: new(int64(400)), CacheRead: new(int64(500)), Output: new(int64(100))}},
			Share:      new(1.0),
		}, {Name: "supervisor", Runs: 1, TokenTally: domain.TokenTally{Unavailable: "transcript_unavailable"}}}},
		ModelUse: []domain.ModelUseRow{
			{
				Runtime:            "claude",
				Model:              "alice-pro",
				Effort:             "high",
				Role:               domain.RunWorker,
				Runs:               10,
				Tokens:             domain.Measured(250_000.0, now),
				RuntimeTokenShare:  domain.Measured(0.625, now),
				FirstPassRate:      domain.Measured(0.8, now),
				TokensPerConfirmed: domain.Measured(125_000.0, now),
				CostPerConfirmed:   domain.Measured(1.75, now),
			},
		},
		Evidence: domain.EmptyEvidence(),
	}
	home := t.TempDir()
	startCommandSocket(t, home, &operator{l0: k, actor: testActor, clock: fixedClock{}})

	effJSON := runRenderCommand(t, home, "efficiency", "--json")
	var got domain.EfficiencyView
	if err := json.Unmarshal([]byte(effJSON), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.ModelUse) != 1 || got.ModelUse[0].Model != "alice-pro" || got.ModelUse[0].Runs != 10 {
		t.Fatalf("efficiency --json model_use = %+v", got.ModelUse)
	}

	if got.TokenReport == nil || len(got.TokenReport.Stages) != 2 || *got.TokenReport.Stages[0].CacheRead != 500 ||
		got.TokenReport.Stages[1].Tokens != nil || got.TokenReport.Stages[1].Unavailable != "transcript_unavailable" {
		t.Fatalf("efficiency --json token_report = %+v", got.TokenReport)
	}
	effText := runRenderCommand(t, home, "efficiency", "--text")
	for _, want := range []string{
		"Model use (1)", "RUNTIME TOKEN SHARE", "Tokens by stage", "CACHE READ", "rework", "100.0%",
		"unavailable (transcript unavailable)",
		"claude",
		"alice-pro@high",
		"worker",
		"250000 (measured)",
		"62.5% (measured)",
		"80.0% (measured)",
		"125000 (measured)",
		"$1.75 (measured)",
	} {
		if !strings.Contains(effText, want) {
			t.Errorf("efficiency --text missing %q:\n%s", want, effText)
		}
	}
}

type stepClock struct{ at time.Time }

func (c *stepClock) Now() time.Time { return c.at }

func ruleNode(t *testing.T, svc kernel.Service, owner domain.Principal) directKernelClient {
	t.Helper()
	node, err := svc.RegisterNode(t.Context(), owner, kernel.RegisterNodeRequest{
		ID: "node-alice", Owner: owner.ID, TokenHash: api.TokenHash("node-alice"),
		AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"fake", "other"},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := directKernelClient{svc: svc, actor: domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}}
	for _, runtime := range node.Runtimes {
		if _, err := client.ReportProbe(t.Context(), kernel.ReportProbeRequest{
			NodeID: node.ID, PoolID: domain.ID("pool-" + runtime), Runtime: runtime, OK: true,
			ModelCapabilities: []domain.ModelCapability{{Name: "mid", Tier: domain.TierMid}, {Name: "strong", Tier: domain.TierStrong}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return client
}

func ruleLease(t *testing.T, node directKernelClient, role domain.RunRole) kernel.PullLeaseResult {
	t.Helper()
	if err := node.svc.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	for {
		lease, err := node.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: node.actor.ID})
		if err != nil || !lease.Leased {
			t.Fatalf("missing %s lease: %v", role, err)
		}
		if lease.Run.Role == role {
			return lease
		}
	}
}

func deliverRuleItem(t *testing.T, node directKernelClient, worker *domain.Run) {
	t.Helper()
	artifacts, files := testutil.Bundle(t, string(worker.ID))
	if _, err := node.RecordReceipt(t.Context(), kernel.RunReceipt{
		RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: artifacts, BundleFiles: files, DeliverySHA256: &artifacts[0].SHA256, ChangedPaths: []string{files[0].Path},
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCLIRemotePersonRule passes the words of alice on from a remote supervisor, repeats them and vetoes.
func TestCLIRemotePersonRule(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := &stepClock{at: time.Date(2030, 5, 1, 9, 0, 0, 0, time.UTC)}
	ids := localIDs{"alice"}
	cfg := kernel.NewFleetConfig(db, clock, ids, nil, 0)
	cfg.VerifyMessage = func(_ context.Context, human domain.ID, msg, _ string, _ time.Time) (bool, error) {
		return human == "alice" && msg == "msg-1", nil
	}
	svc := kernel.New(db, clock, ids, cfg, steer.New(ids), work.New(ids))
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	secrets := map[domain.ID]string{alice.ID: strings.Repeat("a", 64), bob.ID: strings.Repeat("b", 64)}
	for _, who := range []domain.Principal{alice, bob} {
		if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: who, Owner: alice.ID, TokenHash: api.TokenHash(secrets[who.ID])}); err != nil {
			t.Fatal(err)
		}
	}
	server, err := api.NewServer(api.Config{Service: svc, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer httpSrv.Close()
	dir := t.TempDir()
	run := func(who domain.ID, want string, args ...string) string {
		t.Helper()
		file := filepath.Join(dir, string(who))
		if err := os.WriteFile(file, []byte(secrets[who]), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		Run(ctx, append([]string{"--server", httpSrv.URL, "--token-file", file, "--text"}, args...), nil, &out, &errOut)
		if text := out.String() + errOut.String(); !strings.Contains(text, want) {
			t.Fatalf("%s %v: want %q in\n%s", who, args, want, text)
		}
		return out.String()
	}
	said := []string{"--from", "alice", "--source-msg-id", "msg-1", "--quote", "one line please"}
	out := run("bob", "Tell alice: rule", append([]string{"rule", "add", "Answer in one line", "--for", "supervisor"}, said...)...)
	if last := out[strings.LastIndex(strings.TrimSpace(out), "\n")+1:]; !strings.HasPrefix(last, "Tell alice:") || !strings.Contains(last, "To veto it: teuet rule drop ") {
		t.Fatalf("the command must end with the line to pass on: %q", out)
	}
	out = run("bob", "added (active, for=supervisor", append([]string{"rule", "add", "Be brief", "--for", "supervisor,worker"}, said...)...)
	if !strings.HasPrefix(out, "Rules (1)\n") || !strings.Contains(out, "Answer in one line") {
		t.Fatalf("existing rules must come first: %q", out)
	}
	run("bob", "did not confirm", "rule", "add", "Invented", "--for", "worker", "--from", "alice", "--source-msg-id", "msg-2", "--quote", "x")
	rules, err := svc.Rules(ctx)
	if err != nil || len(rules) != 2 {
		t.Fatalf("rules = (%+v, %v)", rules, err)
	}
	id := string(rules[0].Rule.ID)
	run("bob", "repeated (not reached): said 2x", append([]string{"rule", "again", id}, said...)...)
	run("bob", "Rules (2)\n", "l3", "brief")
	run("bob", "repeated (not followed): said 3x", append([]string{"rule", "again", id}, said...)...)
	run("alice", `from=alice quote="one line please"  said 3x`, "rules")
	run("bob", "alice, who must approve", "rule", "drop", id)
	run("alice", "added (active, for=reviewer", "rule", "add", "Check the tests", "--for", "reviewer")
	obj, err := svc.CreateObjective(ctx, alice, "Objective", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "KR")
	if err != nil {
		t.Fatal(err)
	}
	item, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Report"}})
	if err != nil {
		t.Fatal(err)
	}
	oneLine := rules[slices.IndexFunc(rules, func(r domain.RuleSummary) bool { return r.Rule.Role == domain.ReaderSupervisor })].Rule.ID
	out = run("bob", "reach workers: teuet proposal approve ", append([]string{"rule", "again", string(oneLine), "--item", string(item.ID)}, said...)...)
	run("bob", "approved; promoted policy_pack", "proposal", "approve", strings.TrimSpace(out[strings.LastIndex(out, " ")+1:]))
	run("alice", "for=supervisor,worker", "rules")
	run("alice", "dropped", "rule", "drop", id)
	run("bob", "Tell alice: rule", append([]string{"rule", "drop", string(rules[1].Rule.ID)}, said...)...)
}

func TestCLIRemoteRulesSupervisorAndOwner(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	clock := &stepClock{at: time.Date(2030, 5, 1, 9, 0, 0, 0, time.UTC)}
	ids := localIDs{"alice"}
	var pushed []string
	notify := inbox.NotifyFunc(func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		pushed = append(pushed, text)
		return true, "", nil
	})
	cfg := kernel.NewFleetConfig(db, clock, ids, notify, 0)
	svc := kernel.New(db, clock, ids, cfg, steer.New(ids), work.New(ids))

	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	if _, err := svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	obj, err := svc.CreateObjective(ctx, alice, "Remote rules goal", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Remote rules KR")
	if err != nil {
		t.Fatal(err)
	}
	aliceSecret := strings.Repeat("a", 64)
	bobSecret := strings.Repeat("b", 64)
	if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: alice, Owner: alice.ID, TokenHash: api.TokenHash(aliceSecret)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: bob, Owner: alice.ID, TokenHash: api.TokenHash(bobSecret)}); err != nil {
		t.Fatal(err)
	}

	server, err := api.NewServer(api.Config{Service: svc, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer httpSrv.Close()

	tokenDir := t.TempDir()
	runRemote := func(token string, args ...string) (int, string, string) {
		t.Helper()
		tf := filepath.Join(tokenDir, token[:8]+".tok")
		if err := os.WriteFile(tf, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		full := append([]string{"--server", httpSrv.URL, "--token-file", tf}, args...)
		code := Run(ctx, full, nil, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	// Supervisor (bob) adds a rule over --server; author is taken from the credential.
	code, out, errOut := runRemote(bobSecret, "rule", "add", "Keep diffs minimal", "--for", "worker", "--why", "item-1", "--text")
	if code != 0 || !strings.Contains(out, "added (comparing, for=worker, policy-v2)") {
		t.Fatalf("supervisor rule add: code=%d out=%q err=%q", code, out, errOut)
	}
	code, rulesJSON, errOut := runRemote(bobSecret, "rules", "--json")
	if code != 0 {
		t.Fatalf("rules --json: code=%d err=%q", code, errOut)
	}
	var rows []domain.RuleSummary
	if err := json.Unmarshal([]byte(rulesJSON), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("rules = (%+v, %v)", rows, err)
	}
	if rows[0].Rule.Author != bob || rows[0].Rule.Reason != "item-1" || rows[0].Rule.Version != 2 {
		t.Fatalf("unexpected rule metadata: %+v", rows[0].Rule)
	}

	code, _, errOut = runRemote(bobSecret, "rule", "add", "Move the check", "--for", "coordinator", "--why", "item-1", "--replace", string(rows[0].Rule.ID))
	if code == 0 || !strings.Contains(errOut, "same role") {
		t.Fatalf("cross-role replacement: code=%d err=%q", code, errOut)
	}

	// Supervisor drops the rule with a reason; author and reason persist in the resulting version.
	code, out, errOut = runRemote(bobSecret, "rule", "drop", string(rows[0].Rule.ID), "--reason", "too noisy", "--text")
	if code != 0 || !strings.Contains(out, "dropped (policy-v3)") {
		t.Fatalf("supervisor rule drop: code=%d out=%q err=%q", code, out, errOut)
	}

	// Supervisor adds a second rule; owner (alice) vetoes it without --reason -> owner_veto.
	code, _, errOut = runRemote(bobSecret, "rule", "add", "Second trial rule", "--for", "worker", "--why", "item-2", "--text")
	if code != 0 {
		t.Fatalf("second rule add: code=%d err=%q", code, errOut)
	}
	code, rulesJSON, _ = runRemote(aliceSecret, "rules", "--json")
	if code != 0 || json.Unmarshal([]byte(rulesJSON), &rows) != nil || len(rows) != 1 {
		t.Fatalf("rules after second add: code=%d rows=%+v", code, rows)
	}
	code, out, errOut = runRemote(aliceSecret, "rule", "drop", string(rows[0].Rule.ID), "--text")
	if code != 0 || !strings.Contains(out, "dropped (policy-v5)") {
		t.Fatalf("owner veto: code=%d out=%q err=%q", code, out, errOut)
	}

	// Verify both drop and veto reasons persisted in policy versions and appear in the daily digest.
	evo, err := svc.EvolutionView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sawDrop, sawVeto bool
	for _, gv := range evo.PolicyVersions {
		var diff domain.PolicyDiff
		if json.Unmarshal([]byte(gv.DiffJSON), &diff) != nil {
			continue
		}
		if gv.Version == 3 && gv.CreatedBy == bob && diff.Reason == "too noisy" {
			sawDrop = true
		}
		if gv.Version == 5 && gv.CreatedBy == alice && diff.Reason == "owner_veto" {
			sawVeto = true
		}
	}
	if !sawDrop || !sawVeto {
		t.Fatalf("missing persisted drop/veto reasons in PolicyVersions: sawDrop=%v sawVeto=%v versions=%+v", sawDrop, sawVeto, evo.PolicyVersions)
	}

	const rule = "Record every changed path"
	code, out, errOut = runRemote(bobSecret, "rule", "add", rule, "--for", "worker", "--all", "--why", "item-3")
	if code != 0 {
		t.Fatalf("add before rollback: out=%q err=%q", out, errOut)
	}
	create := func(goal string) domain.Dossier {
		t.Helper()
		item, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: goal},
		})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	running := create("Already running")

	clock.at = clock.at.Add(24 * time.Hour)
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	digestText := strings.Join(pushed, "\n")
	if !strings.Contains(digestText, "too noisy") || !strings.Contains(digestText, "owner_veto") {
		t.Fatalf("daily digest missing remote drop/veto reasons:\n%s", digestText)
	}

	// Supervisor cannot rollback; owner can.
	code, _, _ = runRemote(bobSecret, "rule", "rollback", "--reason", "supervisor try")
	if code == 0 {
		t.Fatal("supervisor rule rollback must be forbidden")
	}
	node := ruleNode(t, svc, alice)
	worker := ruleLease(t, node, domain.RunWorker)
	if *worker.Run.DossierID != running.ID || worker.Run.PolicyPackVer != "policy-v6" || !strings.Contains(worker.Brief, rule) {
		t.Fatalf("unexpected lease before rollback: %s", worker.Brief)
	}
	open := create("Unstarted before rollback")
	code, out, errOut = runRemote(aliceSecret, "rule", "rollback", "--reason", "owner rollback", "--text")
	if code != 0 || !strings.Contains(out, "rolled back to v7 (policy-v7)") {
		t.Fatalf("owner rule rollback: code=%d out=%q err=%q", code, out, errOut)
	}
	for id, state := range map[domain.ID]domain.DossierState{running.ID: domain.DossierRunning, open.ID: domain.DossierOpen} {
		got, err := svc.Dossier(ctx, id)
		if err != nil || got.PolicyPackVer != "policy-v6" || got.State != state {
			t.Fatalf("item %s after rollback: state=%s pack=%s err=%v", id, got.State, got.PolicyPackVer, err)
		}
	}
	pending := ruleLease(t, node, domain.RunWorker)
	if *pending.Run.DossierID != open.ID || pending.Run.PolicyPackVer != "policy-v6" || !strings.Contains(pending.Brief, rule) {
		t.Fatalf("unstarted item lost its rule: %s", pending.Brief)
	}
	deliverRuleItem(t, node, worker.Run)
	review := ruleLease(t, node, domain.RunReviewer)
	if *review.Run.DossierID != running.ID || review.Run.PolicyPackVer != "policy-v6" {
		t.Fatalf("running item's review lost its pin: %s", review.Brief)
	}
	fresh := create("Created after rollback")
	next := ruleLease(t, node, domain.RunWorker)
	if *next.Run.DossierID != fresh.ID || fresh.PolicyPackVer != "policy-v7" || next.Run.PolicyPackVer != fresh.PolicyPackVer || strings.Contains(next.Brief, rule) {
		t.Fatalf("unexpected lease after rollback: %s", next.Brief)
	}
}

func TestCLIRulesDecideAutoChanges(t *testing.T) {
	ctx := t.Context()
	for _, remote := range []bool{false, true} {
		mode := "local"
		if remote {
			mode = "remote"
		}
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			if !remote {
				home = newTestLedgerHome(t)
			}
			dbPath := filepath.Join(home, ledgerName)
			db, err := store.OpenSQLite(ctx, dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			clock := &stepClock{at: time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)}
			ids := localIDs{"alice"}
			cfg := kernel.NewFleetConfig(db, clock, ids, nil, 0)
			svc := kernel.New(db, clock, ids, cfg, steer.New(ids), work.New(ids))

			alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
			bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
			if _, err := svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: alice.ID, Timezone: "UTC"}); err != nil {
				t.Fatal(err)
			}
			client := ruleNode(t, svc, alice)
			node := client.actor
			obj, err := svc.CreateObjective(ctx, alice, "Decide automatic changes", 1)
			if err != nil {
				t.Fatal(err)
			}
			kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Keep or drop anti-patterns and lenses")
			if err != nil {
				t.Fatal(err)
			}

			// Seed two confirmed items with 3 defects to satisfy proposal recurrence thresholds.
			var failureIDs []domain.ID
			for i := range 2 {
				d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
					KRID: kr.ID, Owner: alice.ID, Tags: []string{"service"},
					Intent: domain.IntentDraft{Goal: "Historical failure " + string(rune('A'+i))},
				})
				if err != nil {
					t.Fatal(err)
				}
				art := domain.Artifact{
					SHA256: domain.SHA256Hex([]byte("art-" + string(d.ID))), Type: domain.ArtifactCommit,
					SchemaVer: 1, CASRef: "cas/" + string(d.ID), Size: 10, RetentionClass: "verdict",
					SecretScan: domain.ScanClean,
				}
				if err := db.Update(ctx, func(tx store.Tx) error {
					evArt := domain.AuditRow{EventID: ids.NewID(), Kind: domain.EventArtifactRecorded, EntityKind: domain.EntityArtifact, EntityID: domain.ID(art.SHA256), Actor: alice, At: clock.at}
					if err := tx.InsertArtifact(ctx, art, evArt); err != nil {
						return err
					}
					prevRev := d.Rev
					d.Rev++
					d.State = domain.DossierConfirmed
					d.Delivery = &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: 1, DeliveredAt: clock.at}
					d.ConfirmedAt = &clock.at
					basis := domain.ConfirmHuman
					d.ConfirmBasis = &basis
					ev := domain.AuditRow{EventID: ids.NewID(), Kind: domain.EventDossierStateChanged, EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID, DossierRev: &d.Rev, Actor: alice, At: clock.at}
					return tx.UpdateDossier(ctx, prevRev, d, ev)
				}); err != nil {
					t.Fatal(err)
				}
				failureIDs = append(failureIDs, d.ID)
			}
			if err := svc.ReportDefect(ctx, alice, kernel.DefectReport{DossierID: failureIDs[0]}); err != nil {
				t.Fatal(err)
			}
			if err := svc.ReportDefect(ctx, alice, kernel.DefectReport{DossierID: failureIDs[1]}); err != nil {
				t.Fatal(err)
			}
			artifactEvidence := domain.SHA256Hex([]byte("art-" + string(failureIDs[0])))
			if err := svc.ReportDefect(ctx, alice, kernel.DefectReport{DossierID: failureIDs[0], EvidenceSHA256: &artifactEvidence}); err != nil {
				t.Fatal(err)
			}

			submitAuto := func(title string, diff domain.PolicyDiff, layer domain.EvolutionLayer, rung domain.LadderRung) domain.Proposal {
				t.Helper()
				run := domain.Run{
					ID: ids.NewID(), Role: domain.RunProposer, NodeID: node.ID, Runtime: "fake",
					LeaseEpoch: 1, LeaseExpiresAt: ptr(clock.at.Add(time.Hour)), QueuedAt: clock.at,
					RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
				}
				if err := db.Update(ctx, func(tx store.Tx) error {
					ev := domain.AuditRow{EventID: ids.NewID(), Kind: domain.EventRunLeased, EntityKind: domain.EntityRun, EntityID: run.ID, Actor: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}, At: clock.at}
					return tx.InsertRun(ctx, run, ev)
				}); err != nil {
					t.Fatal(err)
				}
				p, err := svc.SubmitProposal(ctx, node, kernel.SubmitProposalRequest{
					RunID: &run.ID, LeaseEpoch: run.LeaseEpoch,
					Draft: evolution.ProposalDraft{
						Track: domain.TrackPolicyPack, Layer: layer, LadderRung: rung,
						SkipJustification: "Recurring failure", Title: title,
						NamedFailures: failureIDs, Diff: diff, ProposerRunID: &run.ID,
					},
				})
				if err != nil {
					t.Fatalf("SubmitProposal(%s): %v", title, err)
				}
				return p
			}

			var runCLI func(asHuman bool, args ...string) (int, string, string)
			if remote {
				aliceSecret := strings.Repeat("c", 64)
				bobSecret := strings.Repeat("d", 64)
				if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: alice, Owner: alice.ID, TokenHash: api.TokenHash(aliceSecret)}); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: bob, Owner: alice.ID, TokenHash: api.TokenHash(bobSecret)}); err != nil {
					t.Fatal(err)
				}
				server, err := api.NewServer(api.Config{Service: svc, Clock: clock})
				if err != nil {
					t.Fatal(err)
				}
				httpSrv := httptest.NewServer(server.Handler(api.TransportHTTP))
				t.Cleanup(httpSrv.Close)
				tokenDir := t.TempDir()
				aliceTok := filepath.Join(tokenDir, "alice.tok")
				bobTok := filepath.Join(tokenDir, "bob.tok")
				if err := os.WriteFile(aliceTok, []byte(aliceSecret), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(bobTok, []byte(bobSecret), 0o600); err != nil {
					t.Fatal(err)
				}
				runCLI = func(asHuman bool, args ...string) (int, string, string) {
					tok := bobTok
					if asHuman {
						tok = aliceTok
					}
					var out, errBuf bytes.Buffer
					full := append([]string{"--server", httpSrv.URL, "--token-file", tok}, args...)
					code := Run(ctx, full, nil, &out, &errBuf)
					return code, out.String(), errBuf.String()
				}
			} else {
				op := &operator{l0: svc, actor: alice}
				server, err := api.NewServer(api.Config{Service: svc, Clock: clock, LocalOwner: &alice, LocalCommand: http.HandlerFunc(op.handleCommand)})
				if err != nil {
					t.Fatal(err)
				}
				listener, err := listenLocked(home)
				if err != nil {
					t.Fatal(err)
				}
				httpd := &http.Server{Handler: server.Handler(api.TransportUnix)}
				go httpd.Serve(listener)
				t.Cleanup(func() { _ = httpd.Close() })
				runCLI = func(_ bool, args ...string) (int, string, string) {
					var out, errBuf bytes.Buffer
					full := append([]string{"--home", home}, args...)
					code := Run(ctx, full, nil, &out, &errBuf)
					return code, out.String(), errBuf.String()
				}
			}

			// 1. Submit automatic anti-pattern and automatic review lens -> both enter comparing.
			apKeep := domain.AntiPattern{ID: "ap-keep-1", Tags: []string{"service"}, Text: "Keep SQL queries parameterized"}
			lensKeep := domain.Lens{ID: "lens-keep-1", Kind: "review", Name: "SQL safety", Prompt: "Check every query binds parameters", Active: true}
			pAP := submitAuto("Keep SQL safe", domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{apKeep}}, domain.LayerPolicy, domain.LadderAntiPattern)
			pLens := submitAuto("Review SQL safety", domain.PolicyDiff{UpsertLenses: []domain.Lens{lensKeep}}, domain.LayerPolicy, domain.LadderProbe)
			if pAP.State != domain.ProposalPromoted || pLens.State != domain.ProposalPromoted {
				t.Fatalf("expected auto proposals to start comparing: ap=%s lens=%s", pAP.State, pLens.State)
			}

			// teuet rules shows both with their IDs.
			code, out, errOut := runCLI(false, "rules", "--text")
			if code != 0 || !strings.Contains(out, string(apKeep.ID)) || !strings.Contains(out, string(lensKeep.ID)) {
				t.Fatalf("rules --text should list comparing anti-pattern and lens: code=%d out=%q err=%q", code, out, errOut)
			}

			// proposal approve and reject must not report success without effect; they name teuet rule keep|drop.
			code, _, errOut = runCLI(true, "proposal", "approve", string(pAP.ID))
			if code == 0 || !strings.Contains(errOut, "teuet rule keep") {
				t.Fatalf("proposal approve on comparing change: code=%d err=%q", code, errOut)
			}
			code, _, errOut = runCLI(true, "proposal", "reject", string(pLens.ID), "--reason", "nope")
			if code == 0 || !strings.Contains(errOut, "teuet rule drop") {
				t.Fatalf("proposal reject on comparing change: code=%d err=%q", code, errOut)
			}

			// Keep both anti-pattern and lens via teuet rule keep <id>.
			code, out, errOut = runCLI(false, "rule", "keep", string(apKeep.ID), "--reason", "verified helpful", "--text")
			if code != 0 || !strings.Contains(out, "kept") {
				t.Fatalf("rule keep anti-pattern: code=%d out=%q err=%q", code, out, errOut)
			}
			code, out, errOut = runCLI(false, "rule", "keep", string(lensKeep.ID), "--reason", "catches issues", "--text")
			if code != 0 || !strings.Contains(out, "kept") {
				t.Fatalf("rule keep lens: code=%d out=%q err=%q", code, out, errOut)
			}

			// Kept changes still reach new worker and reviewer leases after the comparison window.
			clock.at = clock.at.Add(genome.RuleCompareWindow + time.Hour)
			if err := svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
			for _, goal := range []string{"Check service reads", "Check service writes"} {
				item, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
					KRID: kr.ID, Owner: alice.ID, Tags: []string{"service"},
					Intent: domain.IntentDraft{Goal: goal},
				})
				if err != nil {
					t.Fatal(err)
				}
				worker := ruleLease(t, client, domain.RunWorker)
				if *worker.Run.DossierID != item.ID || !strings.Contains(worker.Brief, apKeep.Text) {
					t.Fatalf("missing kept anti-pattern for %s: %s", item.ID, worker.Brief)
				}
				deliverRuleItem(t, client, worker.Run)
				review := ruleLease(t, client, domain.RunReviewer)
				if *review.Run.DossierID != item.ID || !strings.Contains(review.Brief, lensKeep.Prompt) {
					t.Fatalf("missing kept review lens for %s: %s", item.ID, review.Brief)
				}
			}

			// 2. Submit another automatic anti-pattern and lens (advance 8 days to reset weekly proposal cap),
			// then drop one with an explicit reason and veto the other as owner.
			clock.at = clock.at.Add(8 * 24 * time.Hour)
			apDrop := domain.AntiPattern{ID: "ap-drop-1", Tags: []string{"service"}, Text: "Overbroad anti-pattern"}
			lensDrop := domain.Lens{ID: "lens-drop-1", Kind: "audit", Name: "Noisy audit lens", Prompt: "Noisy check", Active: true}
			submitAuto("Drop AP", domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{apDrop}}, domain.LayerPolicy, domain.LadderAntiPattern)
			submitAuto("Drop Lens", domain.PolicyDiff{UpsertLenses: []domain.Lens{lensDrop}}, domain.LayerAudit, domain.LadderProbe)

			code, out, errOut = runCLI(false, "rule", "drop", string(apDrop.ID), "--reason", "too noisy for service", "--text")
			if code != 0 || !strings.Contains(out, "dropped") {
				t.Fatalf("rule drop anti-pattern: code=%d out=%q err=%q", code, out, errOut)
			}
			code, out, errOut = runCLI(true, "rule", "drop", string(lensDrop.ID), "--text")
			if code != 0 || !strings.Contains(out, "dropped") {
				t.Fatalf("owner veto lens: code=%d out=%q err=%q", code, out, errOut)
			}

			// Verify both reasons stand in the persisted policy versions and neither dropped item remains active.
			evo, err := svc.EvolutionView(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var sawDropReason, sawVetoReason bool
			for _, gv := range evo.PolicyVersions {
				var diff domain.PolicyDiff
				if json.Unmarshal([]byte(gv.DiffJSON), &diff) != nil {
					continue
				}
				if diff.Reason == "too noisy for service" {
					sawDropReason = true
				}
				if diff.Reason == "owner_veto" {
					sawVetoReason = true
				}
			}
			if !sawDropReason || !sawVetoReason {
				t.Fatalf("missing drop/veto reasons in PolicyVersions: drop=%v veto=%v", sawDropReason, sawVetoReason)
			}
			for _, ap := range evo.AntiPatterns {
				if ap.ID == apDrop.ID {
					t.Fatalf("dropped anti-pattern still in active pack: %+v", ap)
				}
			}
			for _, l := range evo.AuditLenses {
				if l.ID == lensDrop.ID {
					t.Fatalf("vetoed lens still in active pack: %+v", l)
				}
			}
		})
	}
}
