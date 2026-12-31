package kernel

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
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
		{ID: "w1", DossierID: id("conf"), Role: domain.RunWorker, Runtime: "claude", Effort: "high", QueuedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v1", DossierID: id("conf"), Role: domain.RunVerifier, QueuedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v2", DossierID: id("conf"), Role: domain.RunVerifier, QueuedAt: ended, EndedAt: &ended, Outcome: &ok},
		{ID: "w2", DossierID: id("run"), Role: domain.RunWorker, Runtime: "claude", Effort: "medium", LeaseEpoch: 1, QueuedAt: at},
		{ID: "w3", DossierID: id("cancel"), Role: domain.RunWorker, Runtime: "claude", QueuedAt: at, EndedAt: &ended, Outcome: &bad},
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
	board := buildBoardView(goalsOf(objs, krs, ds, nil, at), runs, facts)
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
	equal(t, "missing lease", rows["run"].RunningSince.Unavailable, "lease_time_missing")
	equal(t, "missing model", rows["run"].ModelUnavailable, "model_missing")
	equal(t, "missing change", board.Lanes[0].KeyResults[0].LatestRunningUnavailable, "changed_at_missing")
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
		{ID: "KVJN3IQG", DossierID: &dossierID, Role: domain.RunReviewer, QueuedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "KQKILPLF", DossierID: &dossierID, Role: domain.RunReviewer, QueuedAt: ended, EndedAt: &ended, Outcome: &ok},
	}
	facts := map[domain.ID]*dossierFacts{dossierID: {probed: true, runs: runs}}

	objs := []domain.Objective{{ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}}
	board := buildBoardView(goalsOf(objs, krs, []domain.Dossier{d}, nil, at), runs, facts)
	row := board.Lanes[0].KeyResults[0].Rows[0]
	review := row.Pipeline[2]
	if review.Stage != domain.StageReview {
		t.Fatalf("step 2 = %s, want review", review.Stage)
	}
	if review.Status != domain.PipelinePassed || review.WaitingSeconds == nil || *review.WaitingSeconds != 0 {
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

// TestMarkFirstKeepsRunningItemsAndFillsToEight: a Key Result shows min(scope, max(8, running)) items
// first, every running one among them, the free places going to the next in order.
func TestMarkFirstKeepsRunningItemsAndFillsToEight(t *testing.T) {
	build := func(states string) []domain.BoardCell {
		cells := make([]domain.BoardCell, len(states))
		for i, s := range states {
			cells[i].State = map[rune]domain.DossierState{'r': domain.DossierRunning, 'l': domain.DossierConfirmed, 'c': domain.DossierCancelled}[s]
			cells[i].DisplayState = map[rune]string{'r': "running", 'l': "landed"}[s]
		}
		return cells
	}
	for _, tc := range []struct{ states, want string }{
		{"lll", "111"},
		{"lcllllllllllr", "1011111100001"},
		{"rrrrrlrrrrlc", "111110111100"},
	} {
		cells := build(tc.states)
		p := treeProgress(cells, time.Now())
		displayOrder(&domain.BoardKR{Rows: cells, Tree: p})
		got, shown := "", 0
		for _, c := range cells {
			if c.First {
				got += "1"
				shown++
			} else {
				got += "0"
			}
		}
		if got != tc.want || shown != min(p.Scope, max(8, p.Running)) {
			t.Errorf("%s: first = %s (%d shown), want %s; progress %+v", tc.states, got, shown, tc.want, p)
		}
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
		{ID: "w1", DossierID: id("landed"), Role: domain.RunWorker, Runtime: "claude", QueuedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v1", DossierID: id("landed"), Role: domain.RunVerifier, QueuedAt: at, EndedAt: &ended, Outcome: &ok},
		{ID: "v2", DossierID: id("landed"), Role: domain.RunVerifier, QueuedAt: postMerge, EndedAt: &postMerge, Outcome: &ok},
	}
	facts := &dossierFacts{probed: true, runs: runs}
	facts.probes = []domain.ProbeResult{
		{RunID: "v1", Result: domain.VerificationPass, RecordedAt: ended},
		{RunID: "v2", Result: domain.VerificationFail, RecordedAt: postMerge}, // the post-merge flake
	}
	facts.verdicts = []domain.Verdict{{ID: "vd", Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, CreatedAt: ended}}

	objs := []domain.Objective{{ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}}
	board := buildBoardView(goalsOf(objs, krs, []domain.Dossier{d}, nil, at), runs, map[domain.ID]*dossierFacts{"landed": facts})
	cell := board.Lanes[0].KeyResults[0].Rows[0]

	if i := slices.IndexFunc(cell.Pipeline, func(s domain.PipelineStep) bool { return s.Stage == domain.StageVerify }); i < 0 || cell.Pipeline[i].Status != domain.PipelineFailed {
		t.Fatalf("the post-merge flake must stay visible as verify history: %+v", cell.Pipeline)
	}
	if cell.Headline.Stage != domain.StageConfirm || cell.Headline.Status != domain.PipelinePassed {
		t.Fatalf("a confirmed item must read as landed, not %q · %q", cell.Headline.Stage, cell.Headline.Status)
	}
}

func TestPresentRoundPipelineAndStatus(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t1, t2, t3 := t0.Add(time.Minute), t0.Add(2*time.Minute), t0.Add(3*time.Minute)
	ok, bad := domain.RunSucceeded, domain.RunFailed
	idPtr := func(s domain.ID) *domain.ID { return &s }
	sha1 := domain.SHA256Hex([]byte("delivery-1"))

	// 1. Queued writer without a lease: waiting, not running, Build queued.
	queued := domain.Dossier{ID: "queued", KRID: "kr-a", State: domain.DossierRunning, WaitingOn: domain.WaitNone}
	queued.Handle.Handle = "O1.KR1.W1"
	queued.Intent.Rev = 1
	queuedRun := domain.Run{ID: "w-q", DossierID: idPtr(queued.ID), Role: domain.RunWorker, IntentRev: 1, QueuedAt: t0, LeaseEpoch: 0}

	// 2. Reopened item: rev 1 had passed Build and Verify; rev 2 was reopened with a reason and a queued worker.
	reopened := domain.Dossier{
		ID: "reopened", KRID: "kr-a", State: domain.DossierRunning, WaitingOn: domain.WaitNone,
		Delivery: &domain.Delivery{ArtifactSHA256: sha1, IntentRev: 1, DeliveredAt: t1},
	}
	reopened.Handle.Handle = "O1.KR1.W2"
	reopened.Intent.Rev = 2
	reopened.Intent.Acceptance = []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Required: true}}
	reopenEv := domain.AuditRow{
		EventID: "ev-reopen", Kind: domain.EventDossierReopened, EntityKind: domain.EntityDossier,
		DossierID: idPtr(reopened.ID), Actor: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, At: t2,
		Detail: domain.EventDetail{ReasonCode: "reopened", Changes: []domain.FieldChange{{Field: "reason", After: []byte(`"Pagination breaks on empty page"`)}}},
	}

	// 3. Rejected item: rev 1 had a failed audit run and a human rejection; now back in running with a leased worker.
	rejected := domain.Dossier{
		ID: "rejected", KRID: "kr-a", State: domain.DossierRunning, WaitingOn: domain.WaitNone,
		Delivery: &domain.Delivery{ArtifactSHA256: sha1, IntentRev: 1, DeliveredAt: t1},
	}
	rejected.Handle.Handle = "O1.KR1.W3"
	rejected.Intent.Rev = 1
	rejected.Intent.Acceptance = []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Required: true}}

	runs := []domain.Run{
		queuedRun,
		{ID: "r-w1", DossierID: idPtr(reopened.ID), Role: domain.RunWorker, IntentRev: 1, QueuedAt: t0, EndedAt: &t1, Outcome: &ok},
		{ID: "r-v1", DossierID: idPtr(reopened.ID), Role: domain.RunVerifier, IntentRev: 1, QueuedAt: t0, EndedAt: &t1, Outcome: &ok},
		{ID: "r-w2", DossierID: idPtr(reopened.ID), Role: domain.RunWorker, IntentRev: 2, QueuedAt: t3, LeaseEpoch: 0},
		{ID: "j-w1", DossierID: idPtr(rejected.ID), Role: domain.RunWorker, IntentRev: 1, QueuedAt: t0, EndedAt: &t1, Outcome: &ok},
		{ID: "j-a1", DossierID: idPtr(rejected.ID), Role: domain.RunAuditor, IntentRev: 1, QueuedAt: t0, EndedAt: &t1, Outcome: &bad},
		{ID: "j-w2", DossierID: idPtr(rejected.ID), Role: domain.RunWorker, IntentRev: 1, QueuedAt: t3, LeasedAt: &t3, LeaseEpoch: 1},
	}
	dossiers := []domain.Dossier{queued, reopened, rejected}
	tx := &testTx{
		dossiers: map[domain.ID]domain.Dossier{queued.ID: queued, reopened.ID: reopened, rejected.ID: rejected},
		probes: []domain.ProbeResult{
			{ID: "p-r1", DossierID: reopened.ID, RunID: "r-v1", CheckID: "c1", Result: domain.VerificationPass, IntentRev: 1, DeliverySHA256: sha1, RecordedAt: t1},
		},
		verdicts: []domain.Verdict{
			{ID: "v-rej", DossierID: rejected.ID, IntentRev: 1, ArtifactSHA256: sha1, Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Reason: "Missing nil guard", CreatedAt: t2},
		},
		events: []domain.AuditRow{reopenEv},
	}
	for i := range dossiers {
		dossiers[i].RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		tx.dossiers[dossiers[i].ID] = dossiers[i]
	}

	facts, err := collectFacts(t.Context(), tx, dossiers, runs)
	if err != nil {
		t.Fatal(err)
	}
	objs := []domain.Objective{{ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}}
	board := buildBoardView(goalsOf(objs, krs, dossiers, nil, t3), runs, facts)
	rows := map[domain.ID]domain.BoardCell{}
	for _, c := range board.Lanes[0].KeyResults[0].Rows {
		rows[c.DossierID] = c
	}

	// Case 1: queued writer is waiting, not running; tree progress counts queued/reopened as waiting, only leased as running.
	qCell := rows[queued.ID]
	if qCell.Headline.Kind != "waiting" || qCell.Headline.Working || !qCell.Pipeline[0].Queued {
		t.Fatalf("queued cell headline/work = %+v / %+v, want kind=waiting working=false queued=true", qCell.Headline, qCell.Pipeline[0])
	}
	if tp := board.Lanes[0].Progress; tp.Running != 1 || tp.Waiting != 2 {
		t.Fatalf("lane progress = %+v, want running=1 waiting=2 (queued and reopened without leases are waiting)", tp)
	}

	// Case 2: reopened item carries its reason, resets Build/Verify to present round, and has no empty Feedback stage.
	rCell := rows[reopened.ID]
	if rCell.Headline.Return == nil || rCell.Headline.Return.Kind != "reopened" || rCell.Headline.Return.Reason != "Pagination breaks on empty page" {
		t.Fatalf("reopened headline return = %+v", rCell.Headline.Return)
	}
	if rCell.Headline.Kind != "waiting" || rCell.Pipeline[0].Status != domain.PipelinePending || !rCell.Pipeline[0].Queued {
		t.Fatalf("reopened Build step = %+v headline = %+v, want pending+queued/waiting", rCell.Pipeline[0], rCell.Headline)
	}
	if rCell.Pipeline[1].Status != domain.PipelinePending {
		t.Fatalf("reopened Verify step = %+v, want pending (not passed from rev 1)", rCell.Pipeline[1])
	}
	if slices.ContainsFunc(rCell.Pipeline, func(s domain.PipelineStep) bool { return s.Stage == domain.StageFeedback }) {
		t.Fatalf("reopened item must not emit empty Feedback stage: %+v", rCell.Pipeline)
	}

	// Case 3: rejected item leads with Build running and sent_back reason, not the old failed Audit.
	jCell := rows[rejected.ID]
	if jCell.Headline.Return == nil || jCell.Headline.Return.Kind != "sent_back" || jCell.Headline.Return.Reason != "Missing nil guard" {
		t.Fatalf("rejected headline return = %+v", jCell.Headline.Return)
	}
	if jCell.Headline.Stage != domain.StageWork || jCell.Headline.Kind != "running" || !jCell.Headline.Working {
		t.Fatalf("rejected headline = %+v, want work/running/working=true", jCell.Headline)
	}
	if i := slices.IndexFunc(jCell.Pipeline, func(s domain.PipelineStep) bool { return s.Stage == domain.StageAudit }); i < 0 || jCell.Pipeline[i].Status != domain.PipelinePending {
		t.Fatalf("rejected Audit step = %+v, want pending (old audit failure from round 1 cleared)", jCell.Pipeline)
	}
}

func TestPresentRoundConfirmedSeparationAndConcurrentStage(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t1, t2, t3, t4 := t0.Add(time.Minute), t0.Add(2*time.Minute), t0.Add(3*time.Minute), t0.Add(4*time.Minute)
	ok, bad := domain.RunSucceeded, domain.RunFailed
	idPtr := func(s domain.ID) *domain.ID { return &s }
	sha1 := domain.SHA256Hex([]byte("round-1"))
	sha2 := domain.SHA256Hex([]byte("round-2"))

	// Confirmed after rejection: round 1 had a failed audit and a rejection; round 2 delivered sha2 and was confirmed.
	confRej := domain.Dossier{
		ID: "conf-rej", KRID: "kr-a", State: domain.DossierConfirmed, WaitingOn: domain.WaitNone,
		Delivery:    &domain.Delivery{ArtifactSHA256: sha2, IntentRev: 1, DeliveredAt: t3},
		ConfirmedAt: &t4, RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}},
	}
	confRej.Handle.Handle = "O1.KR1.W1"
	confRej.Intent.Rev = 1

	// Concurrent reviewer (started at t1) and verifier (started at t2) on a delivered item: CLI and board must agree on Review.
	concurrent := domain.Dossier{
		ID: "concurrent", KRID: "kr-a", State: domain.DossierDelivered, WaitingOn: domain.WaitNone,
		Delivery:    &domain.Delivery{ArtifactSHA256: sha1, IntentRev: 1, DeliveredAt: t0},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}},
	}
	concurrent.Handle.Handle = "O1.KR1.W2"
	concurrent.Intent.Rev = 1
	concurrent.Intent.Acceptance = []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Required: true}}

	runs := []domain.Run{
		{ID: "c-w1", DossierID: idPtr(confRej.ID), Role: domain.RunWorker, IntentRev: 1, QueuedAt: t0, EndedAt: &t1, Outcome: &ok},
		{ID: "c-a1", DossierID: idPtr(confRej.ID), Role: domain.RunAuditor, IntentRev: 1, QueuedAt: t0, EndedAt: &t1, Outcome: &bad},
		{ID: "c-w2", DossierID: idPtr(confRej.ID), Role: domain.RunWorker, IntentRev: 1, QueuedAt: t2, EndedAt: &t3, Outcome: &ok},
		{ID: "p-w1", DossierID: idPtr(concurrent.ID), Role: domain.RunWorker, IntentRev: 1, QueuedAt: t0, EndedAt: &t0, Outcome: &ok},
		{ID: "p-rev", DossierID: idPtr(concurrent.ID), Role: domain.RunReviewer, IntentRev: 1, QueuedAt: t1, LeasedAt: &t1, LeaseEpoch: 1},
		{ID: "p-ver", DossierID: idPtr(concurrent.ID), Role: domain.RunVerifier, IntentRev: 1, QueuedAt: t0, LeasedAt: &t2, LeaseEpoch: 1},
	}
	dossiers := []domain.Dossier{confRej, concurrent}
	tx := &testTx{
		dossiers: map[domain.ID]domain.Dossier{confRej.ID: confRej, concurrent.ID: concurrent},
		verdicts: []domain.Verdict{
			{ID: "v-rej", DossierID: confRej.ID, IntentRev: 1, ArtifactSHA256: sha1, Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Reason: "Missing nil guard", CreatedAt: t2},
			{ID: "v-ok", DossierID: confRej.ID, IntentRev: 1, ArtifactSHA256: sha2, Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, Reason: "Looks good", CreatedAt: t4},
		},
	}

	facts, err := collectFacts(t.Context(), tx, dossiers, runs)
	if err != nil {
		t.Fatal(err)
	}
	objs := []domain.Objective{{ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}}
	board := buildBoardView(goalsOf(objs, krs, dossiers, nil, t4), runs, facts)
	rows := map[domain.ID]domain.BoardCell{}
	for _, c := range board.Lanes[0].KeyResults[0].Rows {
		rows[c.DossierID] = c
	}

	// Approval settles the reason while the round boundary still excludes the old failed Audit.
	cCell := rows[confRej.ID]
	if cCell.Headline.Return != nil {
		t.Fatalf("confirmed after rejection Return = %+v, want nil", cCell.Headline.Return)
	}
	if i := slices.IndexFunc(cCell.Pipeline, func(s domain.PipelineStep) bool { return s.Stage == domain.StageAudit }); i >= 0 && cCell.Pipeline[i].Status == domain.PipelineFailed {
		t.Fatalf("confirmed after rejection Audit step = %+v, must not be failed from earlier round", cCell.Pipeline[i])
	}
	pv := presentRoundView(facts[confRej.ID])
	if !pv.DeliveryCurrent || slices.Contains(pv.RunIDs, "c-a1") || slices.Contains(pv.VerdictIDs, "v-rej") || !slices.Contains(pv.VerdictIDs, "v-ok") {
		t.Fatalf("presentRoundView(confRej) = %+v, want only round-2 records", pv)
	}

	// Concurrent reviewer (t1) + verifier (t2): headline and place both pick Review.
	pCell := rows[concurrent.ID]
	equal(t, "worker for the headline", pCell.Worker.Role, domain.RunReviewer)
	equal(t, "review lease", *pCell.RunningSince.Value, t1)
	var line domain.StatusLine
	place(&line, concurrent, domain.DossierWait{}, facts[concurrent.ID], nil, false)
	if pCell.Headline.Stage != domain.StageReview || line.Stage != domain.StageReview {
		t.Fatalf("concurrent review+verify stages: headline=%s cli=%s, want both review", pCell.Headline.Stage, line.Stage)
	}
}

// collectFacts returns what the pipelines of these items show.
func collectFacts(ctx context.Context, r store.Reader, dossiers []domain.Dossier, runs []domain.Run) (map[domain.ID]*dossierFacts, error) {
	w := workFacts{dossiers: dossiers, ids: dossierIDs(dossiers), byID: indexDossiers(dossiers), runs: runs}
	err := w.readHistory(ctx, r)
	return w.facts, err
}
