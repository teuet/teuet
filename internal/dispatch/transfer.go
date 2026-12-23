package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

const worktreeEnvFailureLimit = 2

type runEnd struct {
	kind       domain.EventKind
	reasonCode string
	errMsg     string
}

// workerContinuation applies SPEC §8.7: every non-shadow worker run continues from the
// last leased worker run in its worktree on its node, unless a delivery has landed since
// then or two environment failures in a row hit the same worktree.
func workerContinuation(ctx context.Context, tx store.Reader, d domain.Dossier, runs []domain.Run, req EnqueueRequest, priorEnd *runEnd) (sessionID string, nodeID, runID domain.ID, delta string, err error) {
	prev := lastLeasedWorker(runs)
	if prev == nil {
		return "", "", "", "", nil
	}
	design, err := DesignState(ctx, tx, d)
	if err != nil {
		return "", "", "", "", err
	}
	if design.AwaitingDesign() {
		// A design-only run starts with the full design brief, never a delta that hides it.
		return "", "", "", "", nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID})
	if err != nil {
		return "", "", "", "", err
	}
	if prev.IntentRev < latestRoundFinding(rows).rev {
		return "", "", "", "", nil
	}
	if landed, err := deliveryLanded(ctx, tx, d, rows, func(se domain.SideEffect) bool { return !se.UpdatedAt.Before(prev.QueuedAt) }); err != nil || landed {
		return "", "", "", "", err
	}
	if hasRuleForRun(rows, string(domain.WakeWorkerStopped)+":restarted", prev.ID) ||
		worktreeEnvFailures(*prev, runs, rows, priorEnd) >= worktreeEnvFailureLimit {
		return "", "", "", "", nil
	}
	nodeID, runID = prev.NodeID, prev.ID

	ending := runEnding(*prev, rows)
	if priorEnd != nil && ending.kind == "" {
		ending = *priorEnd
	}
	if prev.SessionID == "" || ending.reasonCode == "refused" || endedForSilence(prev.ID, ending, rows) {
		return "", nodeID, runID, "", nil
	}
	if design.ReadyForCode() && prev.ID == design.WorkerRunID {
		// The design session writes the code after its one review.
		return prev.SessionID, nodeID, runID, DesignContinueDelta(d.Intent.Rev, design.Verdict.Decision, design.Verdict.Reason), nil
	}
	if prev.Outcome != nil && *prev.Outcome == domain.RunSucceeded {
		keep, err := onlyCheckOrConflict(ctx, tx, d, *prev, rows)
		if err != nil || !keep {
			return "", nodeID, runID, "", err
		}
	}
	delta, err = buildResumeDelta(ctx, tx, d, *prev, req, rows, ending)
	if err != nil {
		return "", "", "", "", err
	}
	return prev.SessionID, nodeID, runID, delta, nil
}

func lastLeasedWorker(runs []domain.Run) *domain.Run {
	var last *domain.Run
	for i := range runs {
		r := runs[i]
		if r.Role != domain.RunWorker || r.ShadowProposalID != nil || r.NodeID == "" {
			continue
		}
		if last == nil || r.QueuedAt.After(last.QueuedAt) || (r.QueuedAt.Equal(last.QueuedAt) && r.ID > last.ID) {
			last = &runs[i]
		}
	}
	return last
}

// deliveryLanded reports whether a merge that counts belongs to a delivery that landed completely.
func deliveryLanded(ctx context.Context, tx store.Reader, d domain.Dossier, rows []domain.AuditRow, counts func(domain.SideEffect) bool) (bool, error) {
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return false, err
	}
	var committed []domain.SideEffect
	for _, se := range effects {
		if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted {
			committed = append(committed, se)
		}
	}
	for _, recent := range committed {
		if !counts(recent) {
			continue
		}
		var repos []domain.RepositoryDelivery
		if art := mergeDeliveryArtifact(recent.RunID, rows); art != "" {
			repos = manifestFromHistory(rows, art)
		}
		if len(repos) == 0 {
			return true, nil
		}
		allLanded := true
		for _, rd := range repos {
			repo, err := tx.Repository(ctx, rd.RepoID)
			if err != nil {
				return false, err
			}
			if !slices.ContainsFunc(committed, func(se domain.SideEffect) bool {
				if se.IntentRev != recent.IntentRev {
					return false
				}
				_, external := repo.ExternalTarget(se.Target)
				return external || strings.HasPrefix(se.Target, merge.RepositoryTarget(repo.ID, ""))
			}) {
				allLanded = false
				break
			}
		}
		if allLanded {
			return true, nil
		}
	}
	return false, nil
}

func mergeDeliveryArtifact(runID domain.ID, rows []domain.AuditRow) domain.Hash {
	if runID == "" {
		return ""
	}
	var current domain.Hash
	for _, row := range rows {
		if DeliveryEvent(row) {
			current = row.Detail.ArtifactHashes[0]
		}
		if row.Kind == domain.EventRunLeased && row.EntityID == runID {
			if len(row.Detail.ArtifactHashes) > 0 {
				return row.Detail.ArtifactHashes[0]
			}
			return current
		}
	}
	return ""
}

func endedForSilence(runID domain.ID, ending runEnd, rows []domain.AuditRow) bool {
	if strings.HasPrefix(ending.errMsg, domain.RunSilentPrefix) {
		return true
	}
	switch ending.kind {
	case domain.EventRunLeaseLost:
		return hasRuleForRun(rows, string(domain.WakeRunSilent)+":requeued", runID)
	case domain.EventRunRevoked:
		if ending.reasonCode != "coordinator_patch" && ending.reasonCode != "coordinator_redesign" {
			return false
		}
		return hasRuleForRun(rows, string(domain.WakeRunSilent)+":woke_l2", runID)
	default:
		return false
	}
}

func hasRuleForRun(rows []domain.AuditRow, reasonCode string, runID domain.ID) bool {
	for _, row := range slices.Backward(rows) {
		if row.Kind == domain.EventRuleApplied && row.Detail.ReasonCode == reasonCode && slices.Contains(row.Detail.RelatedIDs, runID) {
			return true
		}
	}
	return false
}

func runEnding(run domain.Run, rows []domain.AuditRow) runEnd {
	for _, row := range slices.Backward(rows) {
		if row.EntityID != run.ID {
			continue
		}
		switch row.Kind {
		case domain.EventRunCompleted, domain.EventRunLeaseLost, domain.EventRunRevoked:
			end := runEnd{kind: row.Kind, reasonCode: row.Detail.ReasonCode}
			for _, ch := range row.Detail.Changes {
				if ch.Field == domain.ReceiptErrorMessageField {
					_ = json.Unmarshal(ch.After, &end.errMsg)
				}
			}
			return end
		}
	}
	if run.ErrorClass != "" || run.ErrorMessage != "" {
		return runEnd{kind: domain.EventRunCompleted, reasonCode: run.ErrorClass, errMsg: run.ErrorMessage}
	}
	return runEnd{}
}

func worktreeChain(start domain.Run, runs []domain.Run) []domain.Run {
	byID := make(map[domain.ID]domain.Run, len(runs))
	for _, r := range runs {
		byID[r.ID] = r
	}
	var chain []domain.Run
	seen := make(map[domain.ID]bool)
	for cur, ok := start, start.ID != ""; ok && !seen[cur.ID] && cur.NodeID == start.NodeID; cur, ok = byID[cur.ResumeRunID] {
		seen[cur.ID] = true
		chain = append(chain, cur)
	}
	return chain
}

func worktreeEnvFailures(prev domain.Run, runs []domain.Run, rows []domain.AuditRow, priorEnd *runEnd) int {
	count := 0
	for _, cur := range worktreeChain(prev, runs) {
		end := runEnding(cur, rows)
		if cur.ID == prev.ID && priorEnd != nil && end.kind == "" {
			end = *priorEnd
		}
		if end.kind != domain.EventRunCompleted || end.reasonCode != "environment" || endedForSilence(cur.ID, end, rows) {
			break
		}
		count++
	}
	return count
}

func onlyCheckOrConflict(ctx context.Context, tx store.Reader, d domain.Dossier, prev domain.Run, rows []domain.AuditRow) (bool, error) {
	verdicts, err := tx.Verdicts(ctx, d.ID)
	if err != nil {
		return false, err
	}
	for _, v := range verdicts {
		if v.Decision == domain.DecisionReject && !v.CreatedAt.Before(prev.QueuedAt) {
			return false, nil
		}
	}
	hasConflict := false
	for _, row := range rows {
		if row.At.Before(prev.QueuedAt) {
			continue
		}
		switch row.Kind {
		case domain.EventIntentRevised:
			return false, nil
		case domain.EventReworkDecided:
			if row.Detail.ReasonCode == "audit_finding" {
				return false, nil
			}
		case domain.EventSideEffectFenceRejected:
			hasConflict = true
		}
	}
	if hasConflict {
		return true, nil
	}
	if pending, err := tx.PendingLiveMessages(ctx, d.ID); err != nil || len(pending) > 0 {
		return err == nil, err // the session goes on with a message it has not read (SPEC §2.7)
	}
	if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		probes, err := tx.ProbeResults(ctx, d.ID)
		if err != nil {
			return false, err
		}
		for _, p := range probes {
			if p.DeliverySHA256 == d.Delivery.ArtifactSHA256 && p.IntentRev == d.Intent.Rev && p.Result == domain.VerificationFail {
				return true, nil
			}
		}
	}
	return false, nil
}

func buildResumeDelta(ctx context.Context, tx store.Reader, d domain.Dossier, prev domain.Run, req EnqueueRequest, rows []domain.AuditRow, ending runEnd) (string, error) {
	var parts []string
	if prev.IntentRev != d.Intent.Rev {
		if diff := intentDelta(d, prev.IntentRev, rows); diff != "" {
			parts = append(parts, diff)
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("Intent rev %d", d.Intent.Rev))
	}
	hasTask := prev.IntentRev != d.Intent.Rev
	if req.BriefOverride != "" {
		parts = append(parts, req.BriefOverride)
		hasTask = true
	} else if d.Approach != "" && (req.Provenance == domain.RunFromSteer || req.Provenance == domain.RunFromRework) {
		parts = append(parts, d.Approach)
		hasTask = true
	}
	if asks, err := answeredAsksDelta(ctx, tx, d.ID, prev.QueuedAt); err != nil {
		return "", err
	} else if asks != "" {
		parts = append(parts, asks)
		hasTask = true
	}
	if checks, err := failingChecksDelta(ctx, tx, d); err != nil {
		return "", err
	} else if checks != "" {
		parts = append(parts, checks)
		hasTask = true
	}
	if !hasTask {
		switch {
		case ending.kind == domain.EventRunLeaseLost:
			parts = append(parts, "Your lease expired before you finished; continue where you left off.")
		case ending.reasonCode == "quota":
			parts = append(parts, "The previous run stopped for quota; continue where you left off.")
		case ending.errMsg != "":
			parts = append(parts, "Previous run stopped: "+ending.errMsg+"\nContinue where you left off and commit the result.")
		default:
			parts = append(parts, "Continue where the previous run stopped and commit the result.")
		}
	}
	return strings.Join(parts, "\n"), nil
}

func intentDelta(d domain.Dossier, prevRev domain.Revision, rows []domain.AuditRow) string {
	for i, row := range rows {
		if row.Kind != domain.EventIntentRevised {
			continue
		}
		for _, ch := range row.Detail.Changes {
			if ch.Field != "intent" {
				continue
			}
			var before domain.Intent
			if json.Unmarshal(ch.Before, &before) != nil || before.Rev != prevRev {
				continue
			}
			out := fmt.Sprintf("Intent rev %d → %d\nPrevious goal: %s\nCurrent goal: %s\nPrevious checks: %v\nCurrent checks: %v",
				prevRev, d.Intent.Rev, before.Goal, d.Intent.Goal, before.Acceptance, d.Intent.Acceptance)
			if before.Title != d.Intent.Title {
				out += fmt.Sprintf("\nTitle: %q → %q", before.Title, d.Intent.Title)
			}
			for _, later := range rows[i:] {
				if later.Kind != domain.EventIntentRevised {
					continue
				}
				for _, change := range later.Detail.Changes {
					switch change.Field {
					case "repo_targets", "depends_on", "required_capabilities", "min_model_tier":
						out += fmt.Sprintf("\n%s: %s → %s", change.Field, change.Before, change.After)
					}
				}
			}
			return out
		}
	}
	return ""
}

func answeredAsksDelta(ctx context.Context, tx store.Reader, dossierID domain.ID, since time.Time) (string, error) {
	asks, err := tx.Asks(ctx, &dossierID)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, ask := range asks {
		if ask.State != domain.AskAnswered || ask.ClosedAt == nil || ask.ClosedAt.Before(since) || ask.AnswerOption == nil {
			continue
		}
		lines = append(lines, fmt.Sprintf("Answered question (%s): %s", ask.Question, *ask.AnswerOption))
	}
	return strings.Join(lines, "\n"), nil
}

func failingChecksDelta(ctx context.Context, tx store.Reader, d domain.Dossier) (string, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return "", nil
	}
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, p := range probes {
		if p.DeliverySHA256 != d.Delivery.ArtifactSHA256 || p.IntentRev != d.Intent.Rev || p.Result != domain.VerificationFail {
			continue
		}
		spec := "the tests of the affected packages"
		if i := slices.IndexFunc(d.Intent.Acceptance, func(c domain.Check) bool { return c.ID == p.CheckID }); i >= 0 {
			spec = d.Intent.Acceptance[i].Spec
		}
		lines = append(lines, fmt.Sprintf("Failed check %s: %s", p.CheckID, spec))
	}
	return strings.Join(lines, "\n"), nil
}

func buildTransfer(ctx context.Context, tx store.Reader, dossierID domain.ID, leased, resumed domain.Run, runs []domain.Run) (Transfer, error) {
	if leased.Role != domain.RunWorker || leased.ShadowProposalID != nil || leased.ResumeRunID == "" {
		return Transfer{}, nil
	}
	var ids []domain.ID
	if resumed.NodeID == leased.ResumeNodeID {
		for _, r := range worktreeChain(resumed, runs) {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		ids = []domain.ID{leased.ResumeRunID}
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &dossierID})
	if err != nil {
		return Transfer{}, err
	}
	ending := runEnding(resumed, rows)
	return Transfer{
		PriorRuntime:   resumed.Runtime,
		PriorModel:     modelName(resumed.Model),
		Reason:         transferReason(leased, resumed, ending, rows),
		WorktreeRunIDs: ids,
	}, nil
}

func transferReason(leased, resumed domain.Run, ending runEnd, rows []domain.AuditRow) string {
	switch {
	case ending.kind == domain.EventRunRevoked && ending.reasonCode == "routing_revised":
		return "route changed"
	case ending.reasonCode == "quota":
		return "quota"
	case ending.reasonCode == "refused":
		return "platform refusal"
	case endedForSilence(resumed.ID, ending, rows):
		return "previous run ended for silence"
	case resumed.Outcome != nil && *resumed.Outcome == domain.RunSucceeded:
		return "previous round ended"
	case resumed.Runtime != "" && leased.Runtime != resumed.Runtime:
		return "runtime changed"
	case modelName(resumed.Model) != "" && modelName(leased.Model) != "" && modelName(resumed.Model) != modelName(leased.Model):
		return "model changed"
	default:
		return cmp.Or(ending.reasonCode, "new session")
	}
}
