package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// At most one merge run per repository is leased at a time (SPEC §4.9): a second merge on the
// same repository waits even with disjoint paths until the first ends, a merge on another
// repository leases at once, and priority order decides who goes first.
func TestOneMergePerRepository(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	tx, dLow, node, pool, lowRun := queueDeliveredRun(t, now, domain.RunMerge)
	dLow.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/alice"}}}
	tx.dossiers[dLow.ID] = dLow
	// Replace the fixture's default priority with a lower priority (2) for dLow, and add a
	// higher-priority objective (priority 1) for dHigh.
	objLow := tx.objectives["obj-1"]
	objLow.Priority = 2
	tx.objectives[objLow.ID] = objLow
	tx.objectives["obj-high"] = domain.Objective{ID: "obj-high", Title: "high priority", Priority: 1, CreatedBy: objLow.CreatedBy, CreatedAt: now}
	tx.krs["kr-high"] = domain.KeyResult{ID: "kr-high", ObjectiveID: "obj-high", Title: "high priority work", CreatedBy: objLow.CreatedBy, CreatedAt: now}

	addDeliveredMerge := func(id, krID, repoID, pathHint, runID string, started time.Time) (domain.Dossier, domain.Run) {
		delivery := hashHex("delivery-" + id)
		d := dLow
		d.ID = domain.ID(id)
		d.KRID = domain.ID(krID)
		d.RepoTargets = []domain.RepoTarget{{RepoID: domain.ID(repoID), PathsHint: []string{pathHint}}}
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivery, IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.dossiers[d.ID] = d
		tx.artifacts[delivery] = domain.Artifact{SHA256: delivery, Type: domain.ArtifactCommit}
		if _, ok := tx.repos[domain.ID(repoID)]; !ok {
			tx.repos[domain.ID(repoID)] = domain.Repository{ID: domain.ID(repoID), Rev: 1}
		}
		succeeded := domain.RunSucceeded
		ended := now
		workerID := domain.ID("worker-" + id)
		tx.runs[workerID] = domain.Run{
			ID: workerID, DossierID: &d.ID, Role: domain.RunWorker, Outcome: &succeeded,
			IntentRev: d.Intent.Rev, LeaseEpoch: 1, NodeID: node.ID, StartedAt: now.Add(-time.Minute), EndedAt: &ended,
			RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
		}
		tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventDossierStateChanged, DossierID: &d.ID,
			Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{delivery}}})
		revID := domain.ID("done-rev-" + id)
		tx.runs[revID] = domain.Run{ID: revID, DossierID: &d.ID, Role: domain.RunReviewer, IntentRev: d.Intent.Rev, LeaseEpoch: 1, Outcome: &succeeded, EndedAt: &ended}
		tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventRunLeased, EntityID: revID, DossierID: &d.ID,
			Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{delivery}}})
		tx.verdicts = append(tx.verdicts, domain.Verdict{
			ID: domain.ID("approval-" + id), DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: delivery,
			Decision: domain.DecisionApprove, Provenance: domain.VerdictAgent,
			Principal: domain.Principal{Kind: domain.PrincipalRun, ID: revID}, IdempotencyKey: ReviewDispositionKey(tx.runs[revID]),
		})
		tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventVerdictRecorded, DossierID: &d.ID, EntityID: domain.ID("approval-" + id),
			Detail: domain.EventDetail{ReasonCode: ReviewDispositionCode, RelatedIDs: []domain.ID{revID},
				ArtifactHashes: []domain.Hash{delivery, hashHex("review-" + id)}}})
		tx.probes = append(tx.probes, domain.ProbeResult{ID: domain.ID("probe-" + id), DossierID: d.ID, IntentRev: d.Intent.Rev,
			DeliverySHA256: delivery, CheckID: "chk-1", Result: domain.VerificationPass})
		tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventProbeRecorded, EntityID: domain.ID("probe-" + id), DossierID: &d.ID})
		run := domain.Run{
			ID: domain.ID(runID), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge",
			IntentRev: d.Intent.Rev, StartedAt: started, RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
		}
		tx.runs[run.ID] = run
		return d, run
	}

	// dHigh is queued later than dLow on the same repo with a disjoint path, but has higher
	// priority so it must go first.
	dHigh, highRun := addDeliveredMerge("dos-high", "kr-high", "repo-1", "pkg/bob", "merge-high", now.Add(time.Second))
	// dOther targets a second repository.
	_, otherRun := addDeliveredMerge("dos-other", "obj-1", "repo-2", "pkg/other", "merge-other", now.Add(2*time.Second))
	dOther := tx.dossiers["dos-other"]
	dOther.KRID = dLow.KRID
	tx.dossiers[dOther.ID] = dOther

	node.Repos = []domain.ID{"repo-1", "repo-2"}
	tx.nodes[node.ID] = node
	pool.AllowedRepos = []domain.ID{"repo-1", "repo-2"}
	tx.pools[pool.ID] = pool

	s := New(&seqIDs{prefix: "turn"})
	pull := func() PullResult {
		t.Helper()
		res, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
		return res
	}

	// 1. Higher priority on repo-1 goes first.
	first := pull()
	if !first.Leased || first.Run == nil || first.Run.ID != highRun.ID {
		t.Fatalf("first pull = %+v, want higher-priority %s", first, highRun.ID)
	}

	// 2. While highRun is running on repo-1, the merge on repo-2 leases at once.
	second := pull()
	if !second.Leased || second.Run == nil || second.Run.ID != otherRun.ID {
		t.Fatalf("second pull = %+v, want other-repo %s", second, otherRun.ID)
	}

	// 3. The second merge on repo-1 (disjoint path) is NOT leased while highRun is still running.
	third := pull()
	if third.Leased {
		t.Fatalf("third pull leased %s while %s was still active on repo-1", third.Run.ID, highRun.ID)
	}
	// ActiveRepoMerge names the item whose merge is running.
	allRuns := make([]domain.Run, 0, len(tx.runs))
	for _, r := range tx.runs {
		allRuns = append(allRuns, r)
	}
	allClaims := make([]domain.PathClaim, 0, len(tx.claims))
	for _, c := range tx.claims {
		allClaims = append(allClaims, c)
	}
	hold := ActiveRepoMerge(dLow, lowRun.ID, allClaims, allRuns)
	if hold == nil || hold.DossierID != dHigh.ID || hold.RunID != highRun.ID || hold.RepoID != "repo-1" {
		t.Fatalf("ActiveRepoMerge = %+v, want dossier %s run %s repo-1", hold, dHigh.ID, highRun.ID)
	}

	// 4. Once highRun ends, the second merge on repo-1 is leased.
	ended := now.Add(time.Minute)
	succeeded := domain.RunSucceeded
	doneHigh := tx.runs[highRun.ID]
	doneHigh.EndedAt = &ended
	doneHigh.Outcome = &succeeded
	tx.runs[highRun.ID] = doneHigh
	for id, c := range tx.claims {
		if c.RunID == highRun.ID {
			c.ReleasedAt = &ended
			tx.claims[id] = c
		}
	}
	tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
		DossierID: dHigh.ID, RunID: highRun.ID, IntentRev: dHigh.Intent.Rev,
		OpID:      domain.SideEffectOpID(dHigh.ID, dHigh.Intent.Rev, domain.ActionMerge, "refs/heads/main"),
		ResultRef: strings.Repeat("b", 40), Action: domain.ActionMerge, State: domain.SideEffectCommitted,
	})

	fourth := pull()
	if !fourth.Leased || fourth.Run == nil || fourth.Run.ID != lowRun.ID {
		t.Fatalf("fourth pull = %+v, want %s after %s ended", fourth, lowRun.ID, highRun.ID)
	}
}
