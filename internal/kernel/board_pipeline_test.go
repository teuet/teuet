package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestBoardPipelineStageStatuses(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ended := at.Add(time.Hour)
	ok, bad := domain.RunSucceeded, domain.RunFailed
	id := func(s string) *domain.ID { v := domain.ID(s); return &v }
	dos := func(i string, st domain.DossierState, wait domain.WaitingOn) domain.Dossier {
		d := domain.Dossier{ID: domain.ID(i), KRID: "kr-a", State: st, WaitingOn: wait}
		d.Handle.Handle = "O1.KR1." + i
		d.Intent.Acceptance = []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Required: true}}
		return d
	}
	ds := []domain.Dossier{
		dos("conf", domain.DossierConfirmed, domain.WaitNone),
		dos("run", domain.DossierRunning, domain.WaitNone),
		dos("wait", domain.DossierDelivered, domain.WaitHuman),
		dos("cancel", domain.DossierCancelled, domain.WaitNone),
	}
	runs := []domain.Run{
		{ID: "w1", DossierID: id("conf"), Role: domain.RunWorker, Runtime: "claude", Effort: "high", StartedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v1", DossierID: id("conf"), Role: domain.RunVerifier, StartedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v2", DossierID: id("conf"), Role: domain.RunVerifier, StartedAt: ended, EndedAt: &ended, Outcome: &ok},
		{ID: "w2", DossierID: id("run"), Role: domain.RunWorker, Runtime: "claude", Effort: "medium", LeaseEpoch: 1, StartedAt: at},
		{ID: "w3", DossierID: id("cancel"), Role: domain.RunWorker, Runtime: "claude", StartedAt: at, EndedAt: &ended, Outcome: &bad},
	}
	facts := map[domain.ID]*dossierFacts{}
	for _, d := range ds {
		facts[d.ID] = &dossierFacts{probed: true}
	}
	for _, r := range runs {
		facts[*r.DossierID].runs = append(facts[*r.DossierID].runs, r)
	}
	facts["conf"].probes = []domain.ProbeResult{
		{RunID: "v1", Result: domain.VerificationFail, RecordedAt: at},
		{RunID: "v2", Result: domain.VerificationPass, RecordedAt: ended},
	}
	facts["conf"].verdicts = []domain.Verdict{{ID: "vd", Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, CreatedAt: ended}}

	objs := []domain.Objective{{ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}}
	board := buildBoardView(buildGoalsView(objs, krs, ds, nil, at), runs, facts)
	rows := map[domain.ID]domain.BoardCell{}
	for _, c := range board.Lanes[0].KeyResults[0].Rows {
		rows[c.DossierID] = c
	}
	P := domain.PipelinePending
	for _, tc := range []struct {
		name     string
		id       domain.ID
		want     [6]domain.PipelineStatus
		attempts [6]int
	}{
		{"confirmed with retried verify", "conf", [6]domain.PipelineStatus{"passed", "passed", "skipped", "skipped", "skipped", "passed"}, [6]int{1, 2, 0, 0, 0, 1}},
		{"running worker", "run", [6]domain.PipelineStatus{"running", P, P, P, P, P}, [6]int{1, 0, 0, 0, 0, 0}},
		{"delivered waiting on human", "wait", [6]domain.PipelineStatus{"passed", P, P, P, P, "waiting_human"}, [6]int{0, 0, 0, 0, 0, 0}},
		{"cancelled", "cancel", [6]domain.PipelineStatus{"failed", "skipped", "skipped", "skipped", "skipped", "skipped"}, [6]int{1, 0, 0, 0, 0, 0}},
	} {
		p := rows[tc.id].Pipeline
		if len(p) != 6 {
			t.Fatalf("%s: %d steps", tc.name, len(p))
		}
		for i, stage := range []domain.PipelineStage{"work", "verify", "review", "audit", "merge", "confirm"} {
			if p[i].Stage != stage || p[i].Status != tc.want[i] || p[i].Attempts != tc.attempts[i] {
				t.Errorf("%s: step %d = %+v, want %s %s x%d", tc.name, i, p[i], stage, tc.want[i], tc.attempts[i])
			}
		}
	}
	if len(board.Lanes[0].KeyResults[0].Rows) != 4 {
		t.Errorf("rows must list every dossier, cancelled included")
	}
	if got := rows["run"].Worker.Effort; got != "medium" {
		t.Errorf("active worker effort = %q, want medium", got)
	}
	if got := rows["conf"].Pipeline[0].Worker.Effort; got != "high" {
		t.Errorf("work step worker effort = %q, want high", got)
	}
}

// TestReviewStageCountsReviewerRuns reproduces a live L3 finding: a confirmed dossier whose two
// reviewer runs both succeeded, but neither recorded an agent verdict, must not read as "skipped"
// (the terminal fold-to-skipped rule is for a stage nothing ever attempted, Attempts == 0; two real
// reviewer runs is not that) and must keep counting both of those runs as attempts.
func TestReviewStageCountsReviewerRuns(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ended := at.Add(time.Hour)
	ok := domain.RunSucceeded
	dossierID := domain.ID("w54")
	d := domain.Dossier{ID: dossierID, KRID: "kr-a", State: domain.DossierConfirmed}
	d.Handle.Handle = "O3.KR4.W54"
	d.Intent.Acceptance = []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Required: true}}
	runs := []domain.Run{
		{ID: "KVJN3IQG", DossierID: &dossierID, Role: domain.RunReviewer, StartedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "KQKILPLF", DossierID: &dossierID, Role: domain.RunReviewer, StartedAt: ended, EndedAt: &ended, Outcome: &ok},
	}
	facts := map[domain.ID]*dossierFacts{dossierID: {probed: true, runs: runs}}

	objs := []domain.Objective{{ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}}
	board := buildBoardView(buildGoalsView(objs, krs, []domain.Dossier{d}, nil, at), runs, facts)
	row := board.Lanes[0].KeyResults[0].Rows[0]
	review := row.Pipeline[2]
	if review.Stage != domain.StageReview {
		t.Fatalf("step 2 = %s, want review", review.Stage)
	}
	if review.Status != domain.PipelinePassed || review.DurationSeconds == nil || *review.DurationSeconds != 0 {
		t.Errorf("completed review must carry a passed result and measured duration: %+v", review)
	}
	if row.Headline.Stage != domain.StageConfirm {
		t.Errorf("landed item headline = %s, want confirm", row.Headline.Stage)
	}
	if review.Attempts != 2 {
		t.Errorf("review attempts = %d, want 2 (both reviewer runs counted)", review.Attempts)
	}
	if review.RunID != "KQKILPLF" {
		t.Errorf("review run = %q, want the later reviewer run KQKILPLF", review.RunID)
	}
}

// TestPipelineShowsEarlyStagesOnlyWhenTheyHappened covers WP-1 (SPEC §14.1): Requirement and Design
// steps appear only when a plan/design note exists, own or upstream, and Feedback only when a defect
// was reported; absent, the pipeline is still exactly the six fixed steps it is today.
func TestPipelineShowsEarlyStagesOnlyWhenTheyHappened(t *testing.T) {
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	older, newer := at.Add(-2*time.Hour), at.Add(-time.Hour)
	handle := func(d *domain.Dossier, h string) { d.Handle.Handle = h }

	plain := domain.Dossier{ID: "plain", State: domain.DossierRunning}
	handle(&plain, "O1.KR1.W1")

	design := domain.Artifact{Type: domain.ArtifactDesign, SHA256: "design-hash"}
	ownDesign := domain.Dossier{ID: "owndesign", State: domain.DossierRunning}
	handle(&ownDesign, "O1.KR1.W2")
	ownLink := domain.ArtifactLink{ID: "l1", ArtifactSHA256: design.SHA256, DossierID: ownDesign.ID, LinkedAt: newer}

	designItem := domain.Dossier{ID: "designItem", State: domain.DossierRunning, TaskType: "design"}
	handle(&designItem, "O1.KR1.W3")
	buildsOnDesign := domain.Dossier{ID: "buildsOnDesign", State: domain.DossierOpen, DependsOn: []domain.ID{designItem.ID}}
	handle(&buildsOnDesign, "O1.KR1.W4")

	plan1, plan2 := domain.Artifact{Type: domain.ArtifactPlan, SHA256: "plan-older"}, domain.Artifact{Type: domain.ArtifactPlan, SHA256: "plan-newer"}
	twoNotes := domain.Dossier{ID: "twonotes", State: domain.DossierRunning}
	handle(&twoNotes, "O1.KR1.W5")
	planLinks := []domain.ArtifactLink{
		{ID: "l2", ArtifactSHA256: plan2.SHA256, DossierID: twoNotes.ID, LinkedAt: newer},
		{ID: "l3", ArtifactSHA256: plan1.SHA256, DossierID: twoNotes.ID, LinkedAt: older},
	}

	landed := domain.Dossier{ID: "landed", State: domain.DossierConfirmed}
	handle(&landed, "O1.KR1.W6")
	defectEvent := domain.AuditRow{EventID: "ev1", Kind: domain.EventDefectReported, EntityKind: domain.EntityDossier, DossierID: &landed.ID, At: at}

	dossiers := []domain.Dossier{plain, ownDesign, designItem, buildsOnDesign, twoNotes, landed}
	tx := &testTx{
		dossiers:  map[domain.ID]domain.Dossier{},
		artifacts: map[domain.Hash]domain.Artifact{design.SHA256: design, plan1.SHA256: plan1, plan2.SHA256: plan2},
		links:     append([]domain.ArtifactLink{ownLink}, planLinks...),
		events:    []domain.AuditRow{defectEvent},
	}
	for i := range dossiers {
		dossiers[i].RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		d := dossiers[i]
		tx.dossiers[d.ID] = d
	}

	facts, err := collectFacts(t.Context(), tx, dossiers, nil)
	if err != nil {
		t.Fatal(err)
	}

	if p := pipeline(plain.State, domain.WaitNone, facts[plain.ID]); len(p) != 6 {
		t.Errorf("no note: %d steps, want 6", len(p))
	}

	p := pipeline(ownDesign.State, domain.WaitNone, facts[ownDesign.ID])
	if len(p) != 7 || p[0].Stage != domain.StageDesign || p[0].Status != domain.PipelinePassed ||
		p[0].From != "" || len(p[0].Artifacts) != 1 || p[0].Artifacts[0] != design.SHA256 || p[1].Stage != domain.StageWork {
		t.Errorf("own design note: %+v", p)
	}

	p = pipeline(buildsOnDesign.State, buildsOnDesign.WaitingOn, facts[buildsOnDesign.ID])
	if len(p) != 7 || p[0].Stage != domain.StageDesign || p[0].Status != domain.PipelineRunning ||
		p[0].From != designItem.Handle.Handle || len(p[0].Artifacts) != 0 {
		t.Errorf("design step from a running dependency: %+v", p)
	}

	p = pipeline(twoNotes.State, domain.WaitNone, facts[twoNotes.ID])
	if len(p) != 7 || p[0].Stage != domain.StageRequirement || len(p[0].Artifacts) != 2 ||
		p[0].Artifacts[0] != plan1.SHA256 || p[0].Artifacts[1] != plan2.SHA256 {
		t.Errorf("two requirement notes collapse into one step with both hashes oldest first: %+v", p)
	}

	p = pipeline(landed.State, domain.WaitNone, facts[landed.ID])
	if len(p) != 7 || p[6].Stage != domain.StageFeedback || p[6].Status != domain.PipelineFailed {
		t.Errorf("reported defect adds a failed feedback step: %+v", p)
	}
}

// TestTreeProgressLandedItemIsNeverStuck covers SPEC §5.2 item 2: a confirmed or parked item is
// done, so a stale Failed headline left on it (history, not an open problem) must not add to the
// tree's Failed "stuck" count. Only an item still live and genuinely failed does.
func TestTreeProgressLandedItemIsNeverStuck(t *testing.T) {
	cells := []domain.BoardCell{
		{DossierID: "confirmed-flake", State: domain.DossierConfirmed, Headline: domain.CellHeadline{Stage: domain.StageVerify, Status: domain.PipelineFailed}},
		{DossierID: "parked-flake", State: domain.DossierParked, Headline: domain.CellHeadline{Stage: domain.StageVerify, Status: domain.PipelineFailed}},
		{DossierID: "cancelled-flake", State: domain.DossierCancelled, Headline: domain.CellHeadline{Stage: domain.StageWork, Status: domain.PipelineFailed}},
		{DossierID: "still-stuck", State: domain.DossierRunning, Headline: domain.CellHeadline{Stage: domain.StageWork, Status: domain.PipelineFailed}},
	}
	p := treeProgress(cells, time.Now())
	if p.Failed != 1 {
		t.Fatalf("failed = %d, want 1 (only the still-live item is stuck): %+v", p.Failed, p)
	}
	if p.Landed != 1 || p.Parked != 1 || p.Cancelled != 1 || p.Running != 1 {
		t.Fatalf("counts = %+v, want one landed, one parked, one cancelled, one running", p)
	}
}

// TestConfirmedItemHeadlineReadsLanded covers SPEC §5.2 item 2: once an item is confirmed, its
// board headline rests on Confirm (landed), even when the latest post-merge verification run
// failed (a flake already answered by the owner). That failed run stays visible as Verify's own
// history in the pipeline detail; it just is not what the headline reports as happening now.
func TestConfirmedItemHeadlineReadsLanded(t *testing.T) {
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	ended := at.Add(time.Hour)
	postMerge := ended.Add(time.Hour) // a verification run recorded after the item already landed
	ok := domain.RunSucceeded
	id := func(s string) *domain.ID { v := domain.ID(s); return &v }

	d := domain.Dossier{ID: "landed", KRID: "kr-a", State: domain.DossierConfirmed, WaitingOn: domain.WaitNone}
	d.Handle.Handle = "O1.KR1.landed"
	d.Intent.Acceptance = []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Required: true}}

	runs := []domain.Run{
		{ID: "w1", DossierID: id("landed"), Role: domain.RunWorker, Runtime: "claude", StartedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v1", DossierID: id("landed"), Role: domain.RunVerifier, StartedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v2", DossierID: id("landed"), Role: domain.RunVerifier, StartedAt: postMerge, EndedAt: &postMerge, Outcome: &ok},
	}
	facts := &dossierFacts{probed: true, runs: runs}
	facts.probes = []domain.ProbeResult{
		{RunID: "v1", Result: domain.VerificationPass, RecordedAt: ended},
		{RunID: "v2", Result: domain.VerificationFail, RecordedAt: postMerge}, // the post-merge flake
	}
	facts.verdicts = []domain.Verdict{{ID: "vd", Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, CreatedAt: ended}}

	objs := []domain.Objective{{ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}}
	board := buildBoardView(buildGoalsView(objs, krs, []domain.Dossier{d}, nil, at), runs, map[domain.ID]*dossierFacts{"landed": facts})
	cell := board.Lanes[0].KeyResults[0].Rows[0]

	if i := slices.IndexFunc(cell.Pipeline, func(s domain.PipelineStep) bool { return s.Stage == domain.StageVerify }); i < 0 || cell.Pipeline[i].Status != domain.PipelineFailed {
		t.Fatalf("the post-merge flake must stay visible as verify history: %+v", cell.Pipeline)
	}
	if cell.Headline.Stage != domain.StageConfirm || cell.Headline.Status != domain.PipelinePassed {
		t.Fatalf("a confirmed item must read as landed, not %q · %q", cell.Headline.Stage, cell.Headline.Status)
	}
}
