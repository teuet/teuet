package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func readTokenReport(ctx context.Context, r Reader, w domain.TimeRange) (domain.TokenReport, error) {
	dossiers, err := r.MetricDossiers(ctx)
	if err != nil {
		return domain.TokenReport{}, err
	}
	runs, err := r.MetricRuns(ctx, domain.TimeRange{}, nil, domain.TimeRange{})
	if err != nil {
		return domain.TokenReport{}, err
	}
	rows, err := r.Audit(ctx, AuditFilter{})
	if err != nil {
		return domain.TokenReport{}, err
	}
	verdicts, err := r.VerdictsOf(ctx, nil)
	if err != nil {
		return domain.TokenReport{}, err
	}
	byID := map[domain.ID]domain.Verdict{}
	for _, v := range verdicts {
		byID[v.ID] = v
	}
	return TokenReport(w, dossiers, runs, rows, byID), nil
}

func TestTokenReportStagesAndWaste(t *testing.T) { onBothStores(t, testTokenReportStagesAndWaste) }

func testTokenReportStagesAndWaste(t *testing.T, open func() *ledgerDB) {
	db := open()
	ctx := t.Context()
	d := makeDossier("example")
	insertDossiers(t, db, d)
	at := testTime
	hash := domain.Hash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	must(t, db.Update(ctx, func(tx Tx) error {
		artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash), Size: 1, RetentionClass: "evidence", SecretScan: domain.ScanClean}
		must(t, tx.InsertArtifact(ctx, artifact, event("artifact", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))))
		add := func(id domain.ID, rev domain.Revision, role domain.RunRole, outcome domain.RunOutcome, tokens int64) {
			at = at.Add(time.Second)
			run := domain.Run{ID: id, DossierID: &d.ID, Role: role, Runtime: "claude", Model: new("example"), IntentRev: rev,
				QueuedAt: at, EndedAt: new(at.Add(3 * time.Second)), Outcome: &outcome, Tokens: &tokens}
			if id != "old-run" {
				run.TokenParts = domain.TokenParts{Input: new(tokens - 2), CacheRead: new(int64(1)), Output: new(int64(1)), Turns: new(int64(2))}
			}
			// Cancellation advances the epoch even when the run never got a node.
			run.LeaseEpoch = 1
			if outcome != domain.RunCancelled {
				run.NodeID = "alice"
				run.LeasedAt = new(at.Add(time.Second))
			}
			queued := event(id+"-queued", domain.EventRunQueued, domain.EntityRun, id)
			queued.At = at
			must(t, tx.InsertRun(ctx, run, queued))
			if run.NodeID != "" {
				leased := event(id+"-leased", domain.EventRunLeased, domain.EntityRun, id)
				leased.At = at.Add(time.Second)
				must(t, tx.AppendEvent(ctx, leased))
			}
			at = *run.EndedAt
		}
		add("delivery", 1, domain.RunWorker, domain.RunFailed, 70)
		delivery := event("delivered", domain.EventDossierStateChanged, domain.EntityDossier, d.ID)
		raw, err := json.Marshal(domain.Delivery{IntentRev: 1, ArtifactSHA256: hash, DeliveredAt: at})
		must(t, err)
		delivery.At, delivery.DossierID = at, &d.ID
		delivery.Detail = domain.EventDetail{ReasonCode: "run_receipt", RelatedIDs: []domain.ID{"delivery"}, ArtifactHashes: []domain.Hash{hash},
			Changes: []domain.FieldChange{{Field: "delivery", After: raw}}}
		must(t, tx.AppendEvent(ctx, delivery))
		at = at.Add(time.Second)
		v := domain.Verdict{ID: "rejected", DossierID: d.ID, IntentRev: 1, ArtifactSHA256: hash, Decision: domain.DecisionReject,
			Principal: testActor, Provenance: domain.VerdictHuman, CreatedAt: at, IdempotencyKey: "reject"}
		rejected := event("verdict", domain.EventVerdictRecorded, domain.EntityVerdict, v.ID)
		rejected.At = at
		must(t, tx.InsertVerdict(ctx, v, rejected))
		add("rework", 1, domain.RunWorker, domain.RunSucceeded, 20)
		add("revision-two", 2, domain.RunWorker, domain.RunSucceeded, 30)
		add("old-run", 2, domain.RunReviewer, domain.RunSucceeded, 10)
		add("cancelled", 2, domain.RunCoordinator, domain.RunCancelled, 5)
		e := event("hosted", domain.EventHostedTokenUsage, domain.EntityMember, "bob")
		e.At = at
		e.Detail.TokenIncrease = &domain.HostedTokenUsage{Session: "example-session", Tokens: new(int64(5))}
		must(t, tx.AppendEvent(ctx, e))
		e = event("hosted-item", domain.EventHostedTokenUsage, domain.EntityMember, "bob")
		e.At = at
		e.Detail.TokenIncrease = &domain.HostedTokenUsage{Session: "example-session", Tokens: new(int64(7)), Item: d.ID}
		must(t, tx.AppendEvent(ctx, e))
		d.Rev++
		d.State, d.ConfirmBasis, d.ConfirmedAt, d.LastEventAt = domain.DossierConfirmed, new(domain.ConfirmHuman), &at, at
		d.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: 1, DeliveredAt: at}
		return tx.UpdateDossier(ctx, 1, d, dossierEvent("confirmed", domain.EventDossierStateChanged, d))
	}))
	report := readValue(t, db, func(r Reader) (domain.TokenReport, error) {
		w := domain.TimeRange{From: testTime, To: at.Add(time.Second)}
		return readTokenReport(ctx, r, w)
	})
	var total int64
	var share float64
	for _, group := range report.Stages {
		if group.Tokens != nil {
			total += *group.Tokens
			share += *group.Share
		}
	}
	equal(t, total, int64(147))
	equal(t, *report.SupervisorNotAssigned, int64(5))
	equal(t, *report.Total, total)
	equal(t, report.Confirmed.Count, 1)
	equal(t, *report.Confirmed.Mean, 135.0)
	equal(t, *report.Confirmed.Median, 135.0)
	equal(t, *report.Confirmed.TopTenthMean, 135.0)
	if share < 0.999999 || share > 1.000001 {
		t.Fatalf("stage shares sum to %v", share)
	}
	equal(t, *report.Stages[0].Tokens, int64(100))
	equal(t, *report.Stages[1].Tokens, int64(20))
	equal(t, *report.Stages[6].Tokens, int64(5))
	equal(t, *report.Waste[0].Tokens, int64(70))
	equal(t, *report.Waste[3].Tokens, int64(0))
	most, old, cancelled := report.Expensive[0], report.Expensive[3], report.Expensive[4]
	equal(t, *most.WorkingSeconds, 2.0)
	equal(t, *most.WaitingSeconds, 1.0)
	equal(t, *most.InputPerTurn, 34.0)
	equal(t, old.TokenParts, domain.TokenParts{})
	equal(t, old.Unavailable, "token_parts_not_reported")
	equal(t, cancelled.WorkingSeconds, nil)
	equal(t, *cancelled.WaitingSeconds, 3.0)
}

func TestTokenReportCountsRejectionWithReviewerRepair(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		ctx := t.Context()
		d := makeDossier("example")
		insertDossiers(t, db, d)
		original := domain.Hash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		repair := domain.Hash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		reviewedAt := testTime.Add(2 * time.Second)
		must(t, db.Update(ctx, func(tx Tx) error {
			deliver := func(id domain.ID, role domain.RunRole, hash domain.Hash, at time.Time, tokens int64) {
				artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash), Size: 1, RetentionClass: "evidence", SecretScan: domain.ScanClean}
				must(t, tx.InsertArtifact(ctx, artifact, event(id+"-artifact", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))))
				start := at.Add(-time.Second)
				run := domain.Run{ID: id, DossierID: &d.ID, Role: role, Runtime: "claude", Model: new("example"), IntentRev: 1,
					QueuedAt: start, LeasedAt: &start, EndedAt: &at, LeaseEpoch: 1, NodeID: "alice", Outcome: new(domain.RunSucceeded), Tokens: &tokens}
				queued := event(id+"-queued", domain.EventRunQueued, domain.EntityRun, id)
				queued.At = start
				must(t, tx.InsertRun(ctx, run, queued))
				raw, err := json.Marshal(domain.Delivery{IntentRev: 1, ArtifactSHA256: hash, DeliveredAt: at})
				must(t, err)
				delivery := event(id+"-delivered", domain.EventDossierStateChanged, domain.EntityDossier, d.ID)
				delivery.At, delivery.DossierID = at, &d.ID
				delivery.Detail = domain.EventDetail{ReasonCode: "run_receipt", RelatedIDs: []domain.ID{id}, ArtifactHashes: []domain.Hash{hash},
					Changes: []domain.FieldChange{{Field: "delivery", After: raw}}}
				must(t, tx.AppendEvent(ctx, delivery))
			}
			deliver("worker", domain.RunWorker, original, testTime.Add(time.Second), 70)
			deliver("reviewer", domain.RunReviewer, repair, reviewedAt, 20)
			for _, id := range []domain.ID{"reject", "confirm-rejection"} {
				v := domain.Verdict{ID: id, DossierID: d.ID, IntentRev: 1, ArtifactSHA256: original, Decision: domain.DecisionReject,
					Principal: testActor, Provenance: domain.VerdictHuman, CreatedAt: reviewedAt, IdempotencyKey: string(id)}
				rejected := event(id+"-recorded", domain.EventVerdictRecorded, domain.EntityVerdict, id)
				rejected.At = reviewedAt
				must(t, tx.InsertVerdict(ctx, v, rejected))
			}
			return nil
		}))
		report := readValue(t, db, func(r Reader) (domain.TokenReport, error) {
			w := domain.TimeRange{From: testTime, To: reviewedAt.Add(time.Second)}
			return readTokenReport(ctx, r, w)
		})
		rejected := report.Waste[3]
		equal(t, rejected.Runs, 1)
		equal(t, *rejected.Tokens, int64(70))
	})
}

func TestTokenReportAvailability(t *testing.T) { onBothStores(t, testTokenReportAvailability) }

func testTokenReportAvailability(t *testing.T, open func() *ledgerDB) {
	db := open()
	ctx := t.Context()
	d := makeDossier("alice-item")
	insertDossiers(t, db, d)
	parts := domain.TokenParts{Input: new(int64(3)), CacheWrite: new(int64(1)), CacheRead: new(int64(3)), Output: new(int64(2))}
	must(t, db.Update(ctx, func(tx Tx) error {
		add := func(id domain.ID, role domain.RunRole, outcome *domain.RunOutcome, tokens *int64, parts domain.TokenParts) {
			run := domain.Run{ID: id, DossierID: &d.ID, IntentRev: 1, Role: role, Runtime: "claude",
				QueuedAt: testTime, Outcome: outcome, Tokens: tokens, TokenParts: parts}
			if outcome != nil {
				run.EndedAt, run.LeaseEpoch = &testTime, 1
			}
			must(t, tx.InsertRun(ctx, run, event(id, domain.EventRunQueued, domain.EntityRun, id)))
		}
		add("worker", domain.RunWorker, new(domain.RunSucceeded), new(int64(9)), parts)
		add("queued", domain.RunWorker, nil, nil, domain.TokenParts{})
		add("cancelled", domain.RunWorker, new(domain.RunCancelled), nil, domain.TokenParts{})
		add("review", domain.RunReviewer, new(domain.RunSucceeded), new(int64(9)), parts)
		add("old-review", domain.RunReviewer, new(domain.RunSucceeded), new(int64(8)), domain.TokenParts{})
		e := event("hosted", domain.EventHostedTokenUsage, domain.EntityMember, "alice")
		e.At = testTime
		e.Detail.HostedTokenUsage = &domain.HostedTokenUsage{Session: "alice-session", Unavailable: "transcript_unavailable"}
		e.Detail.TokenIncrease = &domain.HostedTokenUsage{Session: "alice-session"}
		must(t, tx.AppendEvent(ctx, e))
		baseline := event("adopted", domain.EventHostedTokenUsage, domain.EntityMember, "alice")
		baseline.At = testTime
		baseline.Detail.HostedTokenUsage = &domain.HostedTokenUsage{Session: "adopted-session", Tokens: new(int64(100)), StartedWhileHosted: new(false)}
		baseline.Detail.TokenIncrease = &domain.HostedTokenUsage{Session: "adopted-session"}
		return tx.AppendEvent(ctx, baseline)
	}))
	report := readValue(t, db, func(r Reader) (domain.TokenReport, error) {
		w := domain.TimeRange{From: testTime, To: testTime.Add(time.Second)}
		return readTokenReport(ctx, r, w)
	})
	groups := map[string]domain.TokenGroup{}
	for _, group := range append(report.Stages, report.Waste...) {
		groups[group.Name] = group
	}
	writing, review, supervisor := groups["first_writing"], groups["review"], groups["supervisor"]
	equal(t, writing.Runs, 3)
	equal(t, *writing.Tokens, int64(9))
	equal(t, *writing.Input, *parts.Input)
	equal(t, *writing.CacheWrite, *parts.CacheWrite)
	equal(t, *writing.CacheRead, *parts.CacheRead)
	equal(t, *writing.Output, *parts.Output)
	equal(t, writing.Unavailable, "")
	equal(t, *writing.Coverage, domain.Coverage{Counted: 1, Of: 3})
	// The total adds both reviews, the parts the one that has them.
	equal(t, *review.Tokens, int64(17))
	equal(t, review.TokenParts, parts)
	equal(t, review.Unavailable, "")
	equal(t, *review.Coverage, domain.Coverage{Counted: 1, Of: 2})
	equal(t, supervisor.Runs, 1)
	equal(t, supervisor.Tokens, nil)
	equal(t, supervisor.TokenParts, domain.TokenParts{})
	equal(t, supervisor.Unavailable, "transcript_unavailable")
	equal(t, *report.Total, int64(26))
	for _, name := range []string{"other", "failed"} {
		g := groups[name]
		equal(t, g.Runs, 0)
		equal(t, g.Unavailable, "")
		for _, value := range []*int64{g.Tokens, g.Input, g.CacheWrite, g.CacheRead, g.Output} {
			if value == nil || *value != 0 {
				t.Errorf("empty %s group = %+v, want zero usage", name, g)
			}
		}
	}
}

func TestTokenReportFurtherRoundsAndFirstWrite(t *testing.T) {
	onBothStores(t, testTokenReportFurtherRoundsAndFirstWrite)
}

func testTokenReportFurtherRoundsAndFirstWrite(t *testing.T, open func() *ledgerDB) {
	db := open()
	ctx := t.Context()
	d := makeDossier("alice-rounds")
	insertDossiers(t, db, d)
	must(t, db.Update(ctx, func(tx Tx) error {
		add := func(id domain.ID, cause domain.RunCause, tokens int64, beforeWrite *int64) {
			run := domain.Run{
				ID: id, DossierID: &d.ID, IntentRev: 1, Role: domain.RunWorker, Runtime: "claude",
				Cause: cause, QueuedAt: testTime, EndedAt: &testTime, LeaseEpoch: 1,
				Outcome: new(domain.RunSucceeded), Tokens: new(tokens), TokensBeforeFirstWrite: beforeWrite,
			}
			if id == "r-rej" {
				run.Runtime = "codex"
				run.Turns = new(int64(1))
			}
			if id == "r-first" {
				run.Runtime = "codex"
				run.Turns = new(int64(3))
				run.StepUsage = domain.StepUsage{MedianStepTokens: new(int64(150)), PeakStepTokens: new(int64(200)), WaitingTokens: new(int64(150))}
			}
			must(t, tx.InsertRun(ctx, run, event(id, domain.EventRunQueued, domain.EntityRun, id)))
		}
		add("r-first", domain.RunCauseFirst, 500, new(int64(200)))
		add("r-rej", domain.RunCauseRejected, 250, nil)
		add("r-conf", domain.RunCauseConflict, 100, new(int64(40)))
		add("r-chk", domain.RunCauseFailedCheck, 150, nil)
		recheck := domain.Run{ID: "r-recheck", DossierID: &d.ID, IntentRev: 1, Role: domain.RunReviewer, Runtime: "claude",
			TriggerKind: string(domain.TriggerRandomSample), QueuedAt: testTime, EndedAt: &testTime, LeaseEpoch: 1,
			Outcome: new(domain.RunSucceeded), Tokens: new(int64(0))}
		must(t, tx.InsertRun(ctx, recheck, event(recheck.ID, domain.EventRunQueued, domain.EntityRun, recheck.ID)))
		return nil
	}))
	report := readValue(t, db, func(r Reader) (domain.TokenReport, error) {
		w := domain.TimeRange{From: testTime, To: testTime.Add(time.Second)}
		return readTokenReport(ctx, r, w)
	})
	equal(t, *report.Total, int64(1000))
	causes := map[string]domain.TokenGroup{}
	for _, g := range report.FurtherRounds {
		causes[g.Name] = g
	}
	equal(t, *causes["rejected"].Tokens, int64(250))
	equal(t, *causes["rejected"].Share, 0.25)
	equal(t, *causes["conflict"].Tokens, int64(100))
	equal(t, *causes["conflict"].Share, 0.10)
	equal(t, *causes["failed_check"].Tokens, int64(150))
	equal(t, *causes["failed_check"].Share, 0.15)
	equal(t, *causes["goal_changed"].Tokens, int64(0))
	equal(t, *causes["interrupted"].Tokens, int64(0))
	for _, g := range report.Stages {
		if g.Name == "recheck" || g.Name == "review" {
			equal(t, g.Runs, map[string]int{"recheck": 1}[g.Name])
		}
	}

	if len(report.Expensive) < 2 {
		t.Fatalf("expensive runs = %d, want >= 2", len(report.Expensive))
	}
	// r-first (500 tokens, 200 before write -> 300 after write)
	equal(t, report.Expensive[0].ID, domain.ID("r-first"))
	equal(t, *report.Expensive[0].BeforeFirstWrite, int64(200))
	equal(t, *report.Expensive[0].AfterFirstWrite, int64(300))
	equal(t, *report.Expensive[0].Turns, int64(3))
	equal(t, *report.Expensive[0].MedianStepTokens, int64(150))
	equal(t, *report.Expensive[0].PeakStepTokens, int64(200))
	equal(t, *report.Expensive[0].WaitingTokens, int64(150))
	equal(t, report.Expensive[1].StepUsage, domain.StepUsage{})
	if report.Expensive[1].Turns != nil {
		t.Fatal("the historical Codex CLI turn was rendered as a model call")
	}
	// r-rej (250 tokens, no write data -> nil/nil)
	equal(t, report.Expensive[1].ID, domain.ID("r-rej"))
	if report.Expensive[1].BeforeFirstWrite != nil || report.Expensive[1].AfterFirstWrite != nil {
		t.Fatalf("r-rej write split = %v/%v, want nil/nil", report.Expensive[1].BeforeFirstWrite, report.Expensive[1].AfterFirstWrite)
	}
}

func TestTokenReportConfirmedByTaskType(t *testing.T) {
	onBothStores(t, testTokenReportConfirmedByTaskType)
}

func testTokenReportConfirmedByTaskType(t *testing.T, open func() *ledgerDB) {
	db := open()
	ctx := t.Context()
	at := testTime.Add(time.Minute)
	hash := domain.Hash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	must(t, db.Update(ctx, func(tx Tx) error {
		artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash), Size: 1, RetentionClass: "evidence", SecretScan: domain.ScanClean}
		return tx.InsertArtifact(ctx, artifact, event("artifact", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash)))
	}))
	items := []struct {
		id       domain.ID
		taskType string
		tokens   int64
	}{
		{"b1", "bugfix", 100},
		{"b2", "bugfix", 200},
		{"b3", "bugfix", 600},
		{"f1", "feature", 1000},
		{"f2", " Feature ", 2000},
		{"u1", "", 300},
	}
	for _, it := range items {
		d := makeDossier(it.id)
		d.TaskType = it.taskType
		d.State = domain.DossierConfirmed
		d.ConfirmBasis = new(domain.ConfirmHuman)
		d.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: 1, DeliveredAt: at}
		d.ConfirmedAt = &at
		d.LastEventAt = at
		insertDossiers(t, db, d)
		must(t, db.Update(ctx, func(tx Tx) error {
			ended := at.Add(-time.Second)
			run := domain.Run{
				ID: it.id + "-run", DossierID: &d.ID, IntentRev: 1, Role: domain.RunWorker,
				Runtime: "claude", QueuedAt: testTime, EndedAt: &ended, LeaseEpoch: 1,
				Outcome: new(domain.RunSucceeded), Tokens: new(it.tokens),
			}
			return tx.InsertRun(ctx, run, event(run.ID, domain.EventRunQueued, domain.EntityRun, run.ID))
		}))
	}

	report := readValue(t, db, func(r Reader) (domain.TokenReport, error) {
		w := domain.TimeRange{From: testTime, To: at.Add(time.Second)}
		return readTokenReport(ctx, r, w)
	})

	equal(t, report.Confirmed.Count, 6)
	equal(t, *report.Confirmed.Mean, 700.0)
	equal(t, *report.Confirmed.Median, 450.0)
	equal(t, *report.Confirmed.TopTenthMean, 2000.0)

	want := []struct {
		taskType string
		count    int
		mean     float64
		median   float64
	}{
		{"bugfix", 3, 300.0, 200.0},
		{"feature", 2, 1500.0, 1500.0},
		{domain.NoTaskType, 1, 300.0, 300.0},
	}
	equal(t, len(report.Confirmed.ByTaskType), len(want))
	var sum int
	for i, w := range want {
		got := report.Confirmed.ByTaskType[i]
		equal(t, got.TaskType, w.taskType)
		equal(t, got.Count, w.count)
		equal(t, *got.Mean, w.mean)
		equal(t, *got.Median, w.median)
		sum += got.Count
	}
	equal(t, sum, report.Confirmed.Count)
}

func TestTokenReportMixesKnownAndUnknownCacheWrites(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		ctx := t.Context()
		must(t, db.Update(ctx, func(tx Tx) error {
			for id, parts := range map[domain.ID]domain.TokenParts{
				"new": {Input: new(int64(1)), CacheWrite: new(int64(6)), CacheRead: new(int64(2)), Output: new(int64(1)), Turns: new(int64(2))},
				"old": {Input: new(int64(7)), CacheRead: new(int64(2)), Output: new(int64(1))},
			} {
				must(t, tx.InsertRun(ctx, domain.Run{ID: id, Role: domain.RunAuditor, Runtime: "claude", QueuedAt: testTime, EndedAt: &testTime,
					LeaseEpoch: 1, NodeID: "node", Outcome: new(domain.RunSucceeded), Tokens: new(int64(10)), TokenParts: parts},
					event(id, domain.EventRunQueued, domain.EntityRun, id)))
			}
			e := event("hosted", domain.EventHostedTokenUsage, domain.EntityMember, "alice")
			e.At = testTime
			usage := domain.HostedTokenUsage{Session: "session", Tokens: new(int64(10)),
				TokenParts: domain.TokenParts{Input: new(int64(1)), CacheWrite: new(int64(6)), CacheRead: new(int64(2)), Output: new(int64(1))}}
			e.Detail.HostedTokenUsage, e.Detail.TokenIncrease = &usage, &usage
			return tx.AppendEvent(ctx, e)
		}))
		report := readValue(t, db, func(r Reader) (domain.TokenReport, error) {
			w := domain.TimeRange{From: testTime, To: testTime.Add(time.Second)}
			return readTokenReport(ctx, r, w)
		})
		for _, g := range report.Stages {
			switch g.Name {
			case "audit":
				equal(t, *g.Tokens, int64(20))
				equal(t, *g.Input, int64(8))
				equal(t, *g.CacheWrite, int64(6))
				equal(t, *g.CacheWriteCoverage, domain.Coverage{Counted: 1, Of: 2})
				equal(t, g.Unavailable, "")
				equal(t, g.Coverage, nil)
			case "supervisor":
				equal(t, *g.Input, int64(1))
				equal(t, *g.CacheWrite, int64(6))
			}
		}
		for _, run := range report.Expensive {
			if run.ID == "new" {
				equal(t, *run.CacheWrite, int64(6))
				equal(t, *run.InputPerTurn, 3.5)
			} else {
				equal(t, run.CacheWrite, nil)
			}
		}
	})
}

// A run that reports only a total is counted with the mix of its runtime and model, as estimated.
func TestTokenReportCountsEstimatedParts(t *testing.T) {
	run := func(id domain.ID, model string, tokens int64, parts domain.TokenParts) domain.Run {
		return domain.Run{ID: id, Role: domain.RunAuditor, Runtime: "local", Model: &model, QueuedAt: testTime, EndedAt: &testTime, Tokens: &tokens, TokenParts: parts}
	}
	runs := domain.EstimateTokenParts([]domain.Run{
		run("counted", "example-model", 4, domain.TokenParts{Input: new(int64(1)), CacheRead: new(int64(2)), Output: new(int64(1))}),
		run("total-only", "example-model", 8, domain.TokenParts{}),
		run("alone", "other-model", 5, domain.TokenParts{}),
	})
	report := TokenReport(domain.TimeRange{}, nil, runs, nil, nil)
	for _, g := range report.Stages {
		if g.Name != "audit" {
			continue
		}
		equal(t, *g.Tokens, int64(17))
		equal(t, g.TokenParts, domain.TokenParts{Input: new(int64(3)), CacheRead: new(int64(6)), Output: new(int64(3))})
		equal(t, *g.Coverage, domain.Coverage{Counted: 2, Estimated: 1, Of: 3})
		equal(t, *g.CacheWriteCoverage, domain.Coverage{Of: 2})
		equal(t, g.Unavailable, "")
	}
	for _, r := range report.Expensive {
		equal(t, r.Coverage != nil, r.ID == "total-only")
	}
}
