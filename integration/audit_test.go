package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestM2AuditorPreemptsScopeDrift(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	transitive := f.delivered(f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Private transitive context"}}), domain.DossierConfirmed)
	direct := f.delivered(f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Direct prerequisite"}, DependsOn: []domain.ID{transitive.ID},
	}), domain.DossierConfirmed)
	prompt := "Compare the proposed approach to the acceptance criteria"
	_, err := f.promotePolicy(genome.PromotePolicyRequest{
		Layer: domain.LayerAudit, LadderRung: domain.LadderProbe,
		Diff: domain.PolicyDiff{UpsertLenses: []domain.Lens{{
			ID: "scope-lens", Kind: "audit", Name: "Scope", Active: true, Category: domain.AuditOverBuilding,
			Prompt: prompt,
		}, {
			ID: "unchecked-lens", Kind: "audit", Name: "Unchecked", Active: true,
			Prompt: "An untested prompt", ValidatedAt: new(f.clock.Now()),
		}}},
	})
	check(t, err)
	d := f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Add a status field to the existing response"}, DependsOn: []domain.ID{direct.ID},
		Budget: domain.Budget{WallCap: new(200 * time.Second)},
	})

	f.registerRuntime("worker-node", m1Runtime)
	f.reportProbe("worker-node", "worker-pool", 100, true, "", nil)
	queued := f.enqueue(dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework,
	})
	worker := mustPull(t, f.fleet, "worker-node")
	equal(t, "replayed worker lease", worker.ID, queued.ID)
	plan := fixtureArtifact(domain.ArtifactPlan, "Add a background scheduler, a new queue, and the requested response field")
	f.advance(100 * time.Second) // half the wall-time cap: budget_50 (cost never triggers it)
	f.succeed("worker-node", worker, []domain.Artifact{plan}, nil, nil, 20)
	d = f.dossier(d.ID)
	d.ReworkCount = 2
	d.Attempts = append(d.Attempts,
		domain.Attempt{AttemptNo: len(d.Attempts) + 1, IntentRev: d.Intent.Rev, CountsAgainstBudget: true},
		domain.Attempt{AttemptNo: len(d.Attempts) + 2, IntentRev: d.Intent.Rev, CountsAgainstBudget: true})
	d = f.recordSnapshot(d)
	if brief := f.auditTrigger(d.ID).ContextBrief; brief == "" || strings.Contains(brief, prompt) {
		t.Fatalf("unvalidated lens reached the live brief: %s", brief)
	}
	f.calibrateAuditor(d.ID)

	draft := audit.FindingDraft{
		DossierID: d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
		RecommendedAction: "Remove the new scheduler and extend the existing response",
		EvidenceRefs:      []string{string(revisionEvent(t, f.audit(), d).EventID), string(plan.SHA256)},
	}
	duplicate := draft
	duplicate.EvidenceRefs = []string{draft.EvidenceRefs[1], draft.EvidenceRefs[0], draft.EvidenceRefs[0]}
	cooling := draft
	cooling.EvidenceRefs = []string{"replay:second-observation"}
	output, err := json.Marshal([]audit.FindingDraft{draft, duplicate, cooling})
	check(t, err)
	host := &observedRuntimeHost{Host: plugin.NewHost(), t: t, output: output}
	f.registerRuntime("audit-node", auditRuntime)
	agent := f.agent("audit-node", auditRuntime, nil, host)

	f.sweep()
	auditor := f.queuedRun(&d.ID, domain.RunAuditor, false)
	equal(t, "persisted trigger", auditor.TriggerKind, string(domain.TriggerSecondRework))
	worked, err := agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "auditor executed", worked, true)
	equal(t, "auditor lease execution", host.request.RunID, auditor.ID)
	for _, run := range f.runs(d.ID) {
		if run.ID == auditor.ID {
			equal(t, "cross-vendor runtime", run.Runtime, auditRuntime)
		}
	}
	equal(t, "auditor sandbox network", host.request.Sandbox.Network, false)
	contextPack := decodeJSON[struct {
		Dossier struct {
			Artifacts []domain.Hash `json:"artifacts"`
		} `json:"dossier"`
		Dependencies []struct{ ID domain.ID } `json:"direct_dependencies"`
		Lenses       []struct{ ID domain.ID } `json:"audit_lenses"`
	}](t, []byte(host.request.Prompt))
	equal(t, "audit brief includes replayed plan artifact", slices.Contains(contextPack.Dossier.Artifacts, plan.SHA256), true)
	equal(t, "audit brief direct dependency count", len(contextPack.Dependencies), 1)
	equal(t, "audit brief direct dependency", contextPack.Dependencies[0].ID, direct.ID)
	equal(t, "active audit lens count", len(contextPack.Lenses), 1)
	equal(t, "active audit lens", contextPack.Lenses[0].ID, "scope-lens")
	if !strings.Contains(host.request.Prompt, d.Intent.Goal) || strings.Contains(host.request.Prompt, transitive.Intent.Goal) {
		t.Fatalf("runtime did not receive a scoped dossier brief: %s", host.request.Prompt)
	}
	equal(t, "auditor receipt", mustOutcome(t, runByID(t, f.runs(d.ID), auditor.ID)), domain.RunSucceeded)

	findings := f.findings(d.ID)
	equal(t, "finding count after dedupe and cooldown", len(findings), 1)
	finding := findings[0]
	equal(t, "finding evidence hash", finding.EvidenceHash, domain.EvidenceSetHash(draft.EvidenceRefs))
	equal(t, "finding contains replay recommendation", finding.RecommendedAction, draft.RecommendedAction)
	equal(t, "finding is attached to auditor run", finding.AuditorRunID, auditor.ID)

	equal(t, "budget trigger remains eligible before audit rework", f.auditTrigger(d.ID).Kind, domain.TriggerBudget50)
	f.advance(time.Minute)
	_, err = f.l0.DecideFinding(f.ctx(), owner, kernel.DecideFindingRequest{FindingID: finding.ID, Action: domain.FindingAcknowledged})
	check(t, err)
	acted, err := f.l0.DecideFinding(f.ctx(), owner, kernel.DecideFindingRequest{
		FindingID: finding.ID, Action: domain.FindingActed, ScheduleRework: true,
	})
	check(t, err)
	equal(t, "decision", acted.State, domain.FindingActed)
	if !slices.ContainsFunc(f.runs(d.ID), func(r domain.Run) bool {
		return r.Role == domain.RunWorker && r.Provenance != nil && *r.Provenance == domain.RunFromAudit
	}) {
		t.Fatal("finding decision did not schedule audit-provenance rework")
	}
	equal(t, "audit-provenance rework suppressed further audit", f.auditTrigger(d.ID).DossierID, "")

	current := f.dossier(d.ID)
	correction, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		BaseRev: &current.Rev, Payload: domain.SteerPayload{Approach: new(draft.RecommendedAction)},
	})
	check(t, err)
	equal(t, "human correction", correction.Outcome, steer.Applied)
	health := f.efficiency().AuditHealth
	checkMetricRatio(t, health.Precision, 1, 1, d.ID)
	checkMetricRatio(t, health.CatchRate, 1, 1, d.ID)
	if readValue(t, "findings per 100 dossiers", health.FindingsPer100Dossiers) <= 0 {
		t.Fatal("finding density omitted the replayed finding")
	}
	events := pairedEvents(t, f.db)
	equal(t, "finding opened once", countEvents(events, domain.EventFindingOpened, finding.ID), 1)
	equal(t, "finding acted once", countEvents(events, domain.EventFindingActed, finding.ID), 1)
}

func (f *m2Fleet) calibrateAuditor(dossier domain.ID) {
	f.t.Helper()
	split := f.clock.Now().Add(-time.Hour)
	fixture := make(map[domain.ID]domain.AuditCategory)
	var negative domain.ID
	for _, sample := range []struct {
		name       string
		at         time.Time
		expected   bool
		prediction domain.AuditCategory
	}{
		{"train scope drift", split.Add(-time.Microsecond), true, domain.AuditIntentDeviation},
		{"held-out scope drift on split boundary", split, true, domain.AuditOverBuilding},
		{"held-out on-scope delivery", split.Add(time.Minute), false, ""},
	} {
		c, err := f.l0.AddEvalCase(f.ctx(), owner, kernel.AddEvalCaseRequest{
			DossierID: dossier, RecordedAt: sample.at, Source: domain.EvalSourceCorrection,
			Category: domain.EvalCategoryOverBuilding, ExpectedFinding: sample.expected,
			EvidenceRefs: []string{"replay:" + sample.name}, Description: sample.name,
		})
		check(f.t, err)
		if sample.prediction != "" {
			fixture[c.ID] = sample.prediction
		} else {
			negative = c.ID
		}
	}
	bin := fakeBinary(f.t)
	rt := startFake(f.t, bin)
	output, err := json.Marshal(fixture)
	check(f.t, err)
	var received strings.Builder
	check(f.t, rt.Start(f.ctx(), plugin.StartRequest{
		RunID: "cold-start-evaluation", LeaseEpoch: 1,
		Env: map[string]string{"TEUET_RUN_ROLE": string(domain.RunAuditor), "TEUET_FAKE_OUTPUT": string(output)},
	}, func(ev plugin.Event) error {
		received.WriteString(ev.Output)
		return nil
	}))
	predictions := decodeJSON[map[domain.ID]domain.AuditCategory](f.t, []byte(received.String()))
	req := kernel.EvaluateColdStartRequest{LensID: "scope-lens", SplitAt: split, PredictedFindings: predictions}
	predictions[negative] = domain.AuditOverBuilding
	failed, err := f.l0.EvaluateAuditColdStart(f.ctx(), owner, req)
	check(f.t, err)
	equal(f.t, "false positive blocks calibration", failed.Passed, false)
	if brief := f.auditTrigger(dossier).ContextBrief; brief == "" || strings.Contains(brief, "scope-lens") {
		f.t.Fatalf("failing lens reached the live brief: %s", brief)
	}
	delete(predictions, negative)
	report, err := f.l0.EvaluateAuditColdStart(f.ctx(), owner, req)
	check(f.t, err)
	equal(f.t, "training set size", report.TrainCount, 1)
	equal(f.t, "held-out set size", report.HeldOutCount, 2)
	equal(f.t, "cold-start gate passed", report.Passed, true)
	near(f.t, "held-out precision", readValue(f.t, "held-out precision", report.Precision), 1)
	near(f.t, "held-out catch rate", readValue(f.t, "held-out catch rate", report.CatchRate), 1)
}

func (f *m2Fleet) auditTrigger(dossier domain.ID) audit.AuditTrigger {
	f.t.Helper()
	var triggers []audit.AuditTrigger
	f.view(func(r store.Reader) (err error) {
		triggers, err = f.auditEngine.SelectTriggers(f.ctx(), r, f.clock.Now())
		return err
	})
	for _, trigger := range triggers {
		if trigger.DossierID == dossier {
			return trigger
		}
	}
	return audit.AuditTrigger{}
}

func TestM2FindingQuotas(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	// One replayed auditor lease submits the batch through the real fenced kernel command.
	run := f.insertRun(domain.Run{
		Role: domain.RunAuditor, Runtime: auditRuntime, NodeID: "audit-node",
		LeaseEpoch: 1, RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
	})
	var drafts []audit.FindingDraft
	for shard := range 4 {
		kr := f.newKR(fmt.Sprintf("Quota shard %d", shard))
		for i := range 4 {
			d := f.create(domain.DossierDraft{KRID: kr, Intent: domain.IntentDraft{Goal: fmt.Sprintf("Quota case %d", i)}})
			draft := audit.FindingDraft{
				DossierID: d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
				EvidenceRefs: []string{"replay:quota-case"}, RecommendedAction: "Use the existing interface",
			}
			drafts = append(drafts, draft)
		}
	}
	critical := drafts[len(drafts)-1]
	critical.Category, critical.Severity = domain.AuditIntentDeviation, domain.SeverityP0
	req := kernel.SubmitAuditFindingsRequest{RunID: run.ID, LeaseEpoch: run.LeaseEpoch + 1, Findings: drafts}
	_, err := f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal(run.NodeID), req)
	expectError(t, err, kernel.ErrStaleEpoch)
	req.LeaseEpoch = run.LeaseEpoch
	accepted, err := f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal(run.NodeID), req)
	check(t, err)
	equal(t, "persisted non-P0 after shard cap", len(accepted), 12)
	req.Findings = []audit.FindingDraft{critical}
	p0, err := f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal(run.NodeID), req)
	check(t, err)
	equal(t, "P0 bypasses saturated daily and shard caps", len(p0), 1)
	accepted = append(accepted, p0...)

	inbox := readValue(t, "inbox", f.now().Inbox)
	var visible, held int
	for _, finding := range accepted {
		group := slices.IndexFunc(inbox, func(group domain.InboxGroup) bool {
			return slices.ContainsFunc(group.Findings, func(item domain.AuditFinding) bool { return item.ID == finding.ID })
		})
		switch {
		case finding.Severity == domain.SeverityP0:
			if group < 0 {
				t.Fatal("P0 finding was capped")
			}
			equal(t, "P0 inbox tier", inbox[group].Tier, domain.InboxP0)
		case finding.HeldFromDigest:
			held++
			equal(t, "held finding absent from inbox", group, -1)
			rows := f.findings(finding.DossierID)
			equal(t, "held finding visible in dossier-scoped query", slices.ContainsFunc(rows, func(item domain.AuditFinding) bool {
				return item.ID == finding.ID && item.HeldFromDigest
			}), true)
		default:
			visible++
			if group < 0 {
				t.Fatalf("non-held finding %s missing from inbox", finding.ID)
			}
		}
	}
	equal(t, "visible P1 findings", visible, 10)
	equal(t, "held P1 findings", held, 2)

	original := drafts[0]
	newEvidence := original
	newEvidence.EvidenceRefs = []string{"replay:independent-evidence"}
	f.advance(4*time.Hour - time.Microsecond)
	req.Findings = []audit.FindingDraft{newEvidence}
	rows, err := f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal(run.NodeID), req)
	check(t, err)
	equal(t, "new evidence before cooldown is suppressed", len(rows), 0)
	f.advance(time.Microsecond)
	req.Findings = []audit.FindingDraft{original, newEvidence}
	rows, err = f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal(run.NodeID), req)
	check(t, err)
	equal(t, "only new evidence is accepted at the cooldown boundary", len(rows), 1)
	equal(t, "same active evidence remains deduplicated", rows[0].EvidenceHash, domain.EvidenceSetHash(newEvidence.EvidenceRefs))
	pairedEvents(t, f.db)
}

func checkMetricRatio(t *testing.T, reading domain.MetricReading, numerator, denominator int, dossier domain.ID) {
	t.Helper()
	if reading.Ratio == nil {
		t.Fatalf("%s missing raw ratio: %+v", reading.Name, reading)
	}
	equal(t, reading.Name+" ratio", *reading.Ratio, domain.MetricRatio{Numerator: numerator, Denominator: denominator})
	if dossier != "" && !slices.Contains(reading.NamedDossiers, dossier) {
		t.Fatalf("%s missing named dossier %s: %+v", reading.Name, dossier, reading.NamedDossiers)
	}
}

// Observe requests to the real subprocess and inject its deterministic replay output.
type observedRuntimeHost struct {
	plugin.Host
	t       *testing.T
	output  []byte
	request plugin.StartRequest
}

func (h *observedRuntimeHost) StartRuntime(ctx context.Context, command string, args ...string) (plugin.Runtime, error) {
	r, err := h.Host.StartRuntime(ctx, command, args...)
	if err != nil {
		return nil, err
	}
	h.t.Cleanup(func() { _ = r.Close() })
	return observedRuntime{Runtime: r, host: h}, nil
}

type observedRuntime struct {
	plugin.Runtime
	host *observedRuntimeHost
}

func (r observedRuntime) Start(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	if req.Env["TEUET_QUALIFY_PROBE"] != "1" {
		r.host.request = req
		if len(r.host.output) != 0 {
			req.Env["TEUET_FAKE_OUTPUT"] = string(r.host.output)
		}
	}
	return r.Runtime.Start(ctx, req, onEvent)
}
