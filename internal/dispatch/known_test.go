package dispatch

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
)

func putKnownVersion(tx *fakeTx, version int, text string, at time.Time) {
	snap := domain.KnownSnapshot{
		NextID: version,
		Entries: []domain.KnownEntry{{
			ID: "k1", Text: text, Source: domain.KnownSourcePerson, Whose: "alice", Date: at.UTC().Format("2006-01-02"),
		}},
		Action: "add", EntryID: "k1",
	}
	raw, _ := json.Marshal(snap)
	if tx.l3Journals == nil {
		tx.l3Journals = map[domain.ID][]domain.L3Journal{}
	}
	tx.l3Journals[domain.KnownMemberID] = append(tx.l3Journals[domain.KnownMemberID], domain.L3Journal{
		MemberID: domain.KnownMemberID, Version: version, Content: string(raw), Ready: true,
		CreatedAt: at, CreatedBy: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
	})
}

func TestKnownDeliveredToWorkerReviewerL2AndOldItem(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	tx, oldDossier, node, pool := seedBasicFixture(now)
	sched := New(&seqIDs{prefix: "k"})
	pools := []domain.PoolSnapshot{pool}

	// 1. Empty page adds nothing and records KnownVersion=0.
	emptyDossier := oldDossier
	emptyDossier.ID = "dos-empty"
	tx.dossiers[emptyDossier.ID] = emptyDossier
	emptyEnq, err := sched.Enqueue(ctx, tx, EnqueueRequest{DossierID: emptyDossier.ID, Role: domain.RunWorker, Pools: pools, Now: now})
	if err != nil || !emptyEnq.Queued {
		t.Fatalf("Enqueue empty worker: %+v err=%v", emptyEnq, err)
	}
	pullEmpty, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now})
	if err != nil || !pullEmpty.Leased || pullEmpty.Run.ID != emptyEnq.Run.ID {
		t.Fatalf("Pull empty: %+v err=%v", pullEmpty, err)
	}
	if pullEmpty.Run.KnownVersion != 0 || strings.Contains(pullEmpty.Brief, "Space context") {
		t.Fatalf("empty page should add nothing: ver=%d brief=%q", pullEmpty.Run.KnownVersion, pullEmpty.Brief)
	}

	// 2. Old item was created & queued BEFORE any known page; adding v1 before lease gives it v1 before Dossier:.
	oldEnq, err := sched.Enqueue(ctx, tx, EnqueueRequest{DossierID: oldDossier.ID, Role: domain.RunWorker, Pools: pools, Now: now})
	if err != nil || !oldEnq.Queued {
		t.Fatalf("Enqueue old worker: %+v err=%v", oldEnq, err)
	}
	putKnownVersion(tx, 1, "Do not drop v1 columns during rollout", now.Add(time.Minute))
	pullWorker, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now.Add(2 * time.Minute)})
	if err != nil || !pullWorker.Leased || pullWorker.Run.ID != oldEnq.Run.ID {
		t.Fatalf("Pull old worker: %+v err=%v", pullWorker, err)
	}
	if pullWorker.Run.KnownVersion != 1 {
		t.Fatalf("worker KnownVersion = %d, want 1", pullWorker.Run.KnownVersion)
	}
	ctxIdx := strings.Index(pullWorker.Brief, "Space context (what holds now, v1):")
	dosIdx := strings.Index(pullWorker.Brief, "Dossier: "+string(oldDossier.ID))
	if ctxIdx < 0 || dosIdx < 0 || ctxIdx > dosIdx || !strings.Contains(pullWorker.Brief, "Do not drop v1 columns during rollout") {
		t.Fatalf("worker brief missing space context before item:\n%s", pullWorker.Brief)
	}

	// 3. Reviewer started after known v2 sees v2 BEFORE Dossier: and records KnownVersion=2.
	putKnownVersion(tx, 2, "Require migration rollback notes", now.Add(3*time.Minute))
	revHash := domain.SHA256Hex([]byte("rev-commit"))
	tx.artifacts[revHash] = domain.Artifact{SHA256: revHash, Type: domain.ArtifactCommit, SchemaVer: 1}
	revDossier := oldDossier
	revDossier.ID = "dos-rev"
	revDossier.State = domain.DossierDelivered
	revDossier.Delivery = &domain.Delivery{ArtifactSHA256: revHash, IntentRev: revDossier.Intent.Rev}
	tx.dossiers[revDossier.ID] = revDossier
	revEnq, err := sched.Enqueue(ctx, tx, EnqueueRequest{DossierID: revDossier.ID, Role: domain.RunReviewer, Pools: pools, Now: now.Add(3 * time.Minute)})
	if err != nil || !revEnq.Queued {
		t.Fatalf("Enqueue reviewer: %+v err=%v", revEnq, err)
	}
	pullRev, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now.Add(4 * time.Minute)})
	if err != nil || !pullRev.Leased || pullRev.Run.ID != revEnq.Run.ID {
		t.Fatalf("Pull reviewer: %+v err=%v", pullRev, err)
	}
	if pullRev.Run.KnownVersion != 2 {
		t.Fatalf("reviewer KnownVersion = %d, want 2", pullRev.Run.KnownVersion)
	}
	ctxIdx = strings.Index(pullRev.Brief, "Space context (what holds now, v2):")
	dosIdx = strings.Index(pullRev.Brief, "Dossier: dos-rev")
	if ctxIdx < 0 || dosIdx < 0 || ctxIdx > dosIdx || !strings.Contains(pullRev.Brief, "Require migration rollback notes") {
		t.Fatalf("reviewer brief missing space context before item:\n%s", pullRev.Brief)
	}

	// 4. L2 coordinator queued before v3 sees v3 when leased and records KnownVersion=3.
	shardKey := "repo:" + string(oldDossier.RepoTargets[0].RepoID)
	packJSON, _ := json.Marshal(coord.ContextPack{ShardKey: shardKey, ShardEpoch: 1})
	l2RunID := domain.ID("run-l2-1")
	tx.runs[l2RunID] = domain.Run{
		ID: l2RunID, Role: domain.RunCoordinator, ShardKey: shardKey, PolicyPackVer: "policy-v1", StartedAt: now.Add(4 * time.Minute),
	}
	encodedBrief, _ := json.Marshal(string(packJSON))
	tx.audit = append(tx.audit, domain.AuditRow{
		EventID: "ev-l2-q", Kind: domain.EventRunStarted, EntityKind: domain.EntityRun, EntityID: l2RunID,
		At:     now.Add(4 * time.Minute),
		Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "brief", After: encodedBrief}}},
	})
	putKnownVersion(tx, 3, "Pause deploys during database maintenance", now.Add(5*time.Minute))
	pullL2, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now.Add(6 * time.Minute)})
	if err != nil || !pullL2.Leased || pullL2.Run.ID != l2RunID {
		t.Fatalf("Pull L2: %+v err=%v", pullL2, err)
	}
	if pullL2.Run.KnownVersion != 3 {
		t.Fatalf("L2 KnownVersion = %d, want 3", pullL2.Run.KnownVersion)
	}
	if !strings.Contains(pullL2.SpaceContext, "Space context (what holds now, v3):") ||
		!strings.Contains(pullL2.SpaceContext, "Pause deploys during database maintenance") {
		t.Fatalf("L2 pull.SpaceContext = %q", pullL2.SpaceContext)
	}
	if strings.Contains(pullL2.Brief, "Space context") || strings.Contains(pullL2.Brief, "Pause deploys during database maintenance") {
		t.Fatalf("L2 JSON pack must not contain space context: %q", pullL2.Brief)
	}
	var gotPack coord.ContextPack
	if err := json.Unmarshal([]byte(pullL2.Brief), &gotPack); err != nil {
		t.Fatalf("unmarshal L2 brief: %v", err)
	}
}

func putEmptyKnownVersion(tx *fakeTx, version int, at time.Time) {
	snap := domain.KnownSnapshot{NextID: version, Entries: []domain.KnownEntry{}, Action: "remove", EntryID: "k1"}
	raw, _ := json.Marshal(snap)
	tx.l3Journals[domain.KnownMemberID] = append(tx.l3Journals[domain.KnownMemberID], domain.L3Journal{
		MemberID: domain.KnownMemberID, Version: version, Content: string(raw), Ready: true,
		CreatedAt: at, CreatedBy: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
	})
}

func TestKnownResumeCarriesUpdatedOrClearedContext(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	tx, dossier, node, pool := seedBasicFixture(now)
	sched := New(&seqIDs{prefix: "kr"})
	pools := []domain.PoolSnapshot{pool}

	// Start worker on v1.
	putKnownVersion(tx, 1, "Freeze migrations", now)
	enq1, err := sched.Enqueue(ctx, tx, EnqueueRequest{DossierID: dossier.ID, Role: domain.RunWorker, Pools: pools, Now: now})
	if err != nil || !enq1.Queued {
		t.Fatalf("Enqueue v1: %+v err=%v", enq1, err)
	}
	pull1, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now})
	if err != nil || !pull1.Leased || pull1.Run.KnownVersion != 1 {
		t.Fatalf("Pull v1: %+v err=%v", pull1, err)
	}
	run1 := *pull1.Run
	run1.SessionID = "sess-1"
	ended1 := now.Add(time.Minute)
	run1.EndedAt = &ended1
	tx.runs[run1.ID] = run1

	// Alice updates page to v2, then worker resumes (v1 -> v2).
	putKnownVersion(tx, 2, "Resume migrations with rollback note", now.Add(time.Minute))
	enq2, err := sched.Enqueue(ctx, tx, EnqueueRequest{
		DossierID: dossier.ID, Role: domain.RunWorker, Pools: pools, Now: now.Add(2 * time.Minute),
		ResumeSessionID: run1.SessionID, ResumeNodeID: node.ID, ResumeRunID: run1.ID,
		ResumeBriefDelta: "Intent rev 1\nYour lease expired before you finished; resume where you left off.",
	})
	if err != nil || !enq2.Queued {
		t.Fatalf("Enqueue v2 resume: %+v err=%v", enq2, err)
	}
	pull2, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now.Add(2 * time.Minute)})
	if err != nil || !pull2.Leased {
		t.Fatalf("Pull v2 resume: %+v err=%v", pull2, err)
	}
	if pull2.Run.KnownVersion != 2 {
		t.Fatalf("resumed run KnownVersion = %d, want 2", pull2.Run.KnownVersion)
	}
	if !strings.HasPrefix(pull2.SpaceContext, "Space context (what holds now, v2):") ||
		!strings.Contains(pull2.SpaceContext, "Resume migrations with rollback note") {
		t.Fatalf("resumed SpaceContext missing v2 space context:\n%s", pull2.SpaceContext)
	}
	if strings.Contains(pull2.Run.ResumeBriefDelta, "Space context") {
		t.Fatalf("ResumeBriefDelta must not store space context:\n%s", pull2.Run.ResumeBriefDelta)
	}

	// Alice clears the page (v3 empty), then worker resumes (v2 -> empty).
	putEmptyKnownVersion(tx, 3, now.Add(3*time.Minute))
	run2 := *pull2.Run
	ended2 := now.Add(3 * time.Minute)
	run2.EndedAt = &ended2
	tx.runs[run2.ID] = run2
	enq3, err := sched.Enqueue(ctx, tx, EnqueueRequest{
		DossierID: dossier.ID, Role: domain.RunWorker, Pools: pools, Now: now.Add(4 * time.Minute),
		ResumeSessionID: "sess-1", ResumeNodeID: node.ID, ResumeRunID: pull2.Run.ID,
		ResumeBriefDelta: "Intent rev 2\nFollow up on review.",
	})
	if err != nil || !enq3.Queued {
		t.Fatalf("Enqueue v3 empty resume: %+v err=%v", enq3, err)
	}
	pull3, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now.Add(4 * time.Minute)})
	if err != nil || !pull3.Leased {
		t.Fatalf("Pull v3 empty resume: %+v err=%v", pull3, err)
	}
	if pull3.Run.KnownVersion != 3 {
		t.Fatalf("resumed run KnownVersion = %d, want 3", pull3.Run.KnownVersion)
	}
	if !strings.Contains(pull3.SpaceContext, "Space context (what holds now, v3): empty; earlier entries no longer hold.") {
		t.Fatalf("resumed SpaceContext missing cleared-context notice:\n%s", pull3.SpaceContext)
	}
	if strings.Contains(pull3.Run.ResumeBriefDelta, "Space context") {
		t.Fatalf("ResumeBriefDelta must not store cleared-context notice:\n%s", pull3.Run.ResumeBriefDelta)
	}
}
