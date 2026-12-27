package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

const (
	worktreeEnvFailureLimit = 2
	// A larger session costs more to go on in than a new one, and the vendor's cache lasts an hour.
	sessionMaxTokens = 200_000
	sessionMaxAge    = time.Hour
)

type runEnd struct {
	kind       domain.EventKind
	reasonCode string
	errMsg     string
	context    *int64 // tokens the session held, nil when unknown
}

// predecessor returns the run whose directory the next one of role gets, or nil for a fresh one (SPEC §8.7).
func predecessor(ctx context.Context, tx store.Reader, d domain.Dossier, role domain.RunRole, runs []domain.Run, priorEnd *runEnd) (*domain.Run, error) {
	prev := lastLeased(runs, role)
	if prev == nil || role == domain.RunReviewer && prev.IntentRev != d.Intent.Rev {
		return nil, nil
	}
	if role == domain.RunWorker {
		// A design run leaves its directory untouched, so it needs one without earlier work.
		if design, err := DesignState(ctx, tx, d); err != nil || design.AwaitingDesign() {
			return nil, err
		}
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID})
	if err != nil || prev.IntentRev < latestRoundFinding(rows).rev {
		return nil, err
	}
	if landed, err := deliveryLanded(ctx, tx, d, rows, func(se domain.SideEffect) bool { return !se.UpdatedAt.Before(prev.QueuedAt) }); err != nil || landed {
		return nil, err
	}
	if hasRuleForRun(rows, string(domain.WakeWorkerStopped)+":restarted", prev.ID) ||
		worktreeEnvFailures(*prev, runs, rows, priorEnd) >= worktreeEnvFailureLimit {
		return nil, nil
	}
	return prev, nil
}

func lastLeased(runs []domain.Run, role domain.RunRole) *domain.Run {
	var last *domain.Run
	for i := range runs {
		r := runs[i]
		if r.Role != role || r.Kind.In(domain.KindShadow, domain.KindSample) || r.NodeID == "" {
			continue
		}
		if last == nil || r.QueuedAt.After(last.QueuedAt) || (r.QueuedAt.Equal(last.QueuedAt) && r.ID > last.ID) {
			last = &runs[i]
		}
	}
	return last
}

// continueSession is the one rule for going on in the session of the round before (SPEC §8.7). It
// decides at the lease, when runtime, model and the age of the session are known.
func continueSession(ctx context.Context, tx store.Reader, d domain.Dossier, prev domain.Run, leased *domain.Run, now time.Time) error {
	leased.SessionID, leased.ResumeBriefDelta = "", ""
	if prev.SessionID == "" || prev.EndedAt == nil || now.Sub(*prev.EndedAt) >= sessionMaxAge ||
		prev.NodeID != leased.NodeID || prev.Runtime != leased.Runtime || modelName(prev.Model) != modelName(leased.Model) {
		return nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID})
	if err != nil {
		return err
	}
	ending := runEnding(prev, rows)
	if ending.context == nil || *ending.context > sessionMaxTokens || ending.reasonCode == "refused" || endedForSilence(prev.ID, ending, rows) {
		return nil
	}
	if leased.Role == domain.RunWorker { // a reviewer's brief says itself what is new
		if leased.ResumeBriefDelta, err = buildResumeDelta(ctx, tx, d, prev, *leased, rows, ending); err != nil {
			return err
		}
	}
	leased.SessionID, leased.WorktreePath = prev.SessionID, prev.WorktreePath
	return nil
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
		if art := leasedDelivery(recent.RunID, rows); art != "" {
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

// leasedDelivery returns the delivery a run was leased for.
func leasedDelivery(runID domain.ID, rows []domain.AuditRow) domain.Hash {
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
	var end runEnd
	for _, row := range slices.Backward(rows) {
		if row.EntityID != run.ID {
			continue
		}
		switch row.Kind {
		case domain.EventRunCompleted, domain.EventRunLeaseLost, domain.EventRunRevoked:
			for _, ch := range row.Detail.Changes {
				switch ch.Field {
				case domain.ReceiptErrorMessageField:
					_ = json.Unmarshal(ch.After, &end.errMsg)
				case domain.ReceiptContextField:
					_ = json.Unmarshal(ch.After, &end.context)
				}
			}
			if row.Detail.ReasonCode == domain.InterruptedUsageCode {
				continue // a late receipt adds its numbers to how the run ended
			}
			end.kind, end.reasonCode = row.Kind, row.Detail.ReasonCode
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

func buildResumeDelta(ctx context.Context, tx store.Reader, d domain.Dossier, prev, run domain.Run, rows []domain.AuditRow, ending runEnd) (string, error) {
	design, err := DesignState(ctx, tx, d)
	if err != nil {
		return "", err
	}
	if design.ReadyForCode() && prev.ID == design.WorkerRunID {
		return DesignContinueDelta(d.Intent.Rev, design.Verdict.Decision, design.Verdict.Reason), nil
	}
	queued, _, _, err := queuedBrief(ctx, tx, run)
	if err != nil {
		return "", err
	}
	parts := []string{cmp.Or(intentDelta(d, prev.IntentRev, rows), fmt.Sprintf("Intent rev %d", d.Intent.Rev))}
	if queued != "" {
		parts = append(parts, queued)
	} else if d.Approach != "" && run.Provenance != nil && (*run.Provenance == domain.RunFromSteer || *run.Provenance == domain.RunFromRework) {
		parts = append(parts, d.Approach)
	}
	if asks, err := answeredAsksDelta(ctx, tx, d.ID, prev.QueuedAt); err != nil {
		return "", err
	} else if asks != "" {
		parts = append(parts, asks)
	}
	if checks, err := workerFailedChecks(ctx, tx, d); err != nil {
		return "", err
	} else if checks != "" {
		parts = append(parts, checks)
	}
	if len(parts) == 1 && prev.IntentRev == d.Intent.Rev {
		if ending.errMsg != "" {
			parts = append(parts, "Previous run stopped: "+ending.errMsg)
		}
		parts = append(parts, "Continue where the previous run stopped and commit the result.")
	}
	return strings.Join(parts, "\n"), nil
}

// A post-merge failure can open a new revision before the worker reads the receipt.
func workerFailedChecks(ctx context.Context, tx store.Reader, d domain.Dossier) (string, error) {
	var evidence []string
	if d.Delivery != nil && d.Delivery.IntentRev != d.Intent.Rev {
		finding, err := openRoundFinding(ctx, tx, d)
		if err != nil || finding.said || len(finding.evidence) == 0 {
			return "", err
		}
		evidence = finding.evidence
	}
	failed, err := coord.FailedChecks(ctx, tx, d, evidence...)
	if err != nil || failed == "" {
		return failed, err
	}
	note, err := knownBrokenTestNote(ctx, tx, d, evidence...)
	if err != nil || note == "" {
		return failed, err
	}
	return failed + "\n" + note, nil
}

// knownBrokenTestNote returns a brief note when every failed check on d failed only by a single
// named Go test that has an open base_broken alert for d's repository (SPEC §5.1).
func knownBrokenTestNote(ctx context.Context, tx store.Reader, d domain.Dossier, evidence ...string) (string, error) {
	if d.Delivery == nil || len(d.RepoTargets) != 1 {
		return "", nil
	}
	repo := d.RepoTargets[0].RepoID
	open := domain.AlertOpen
	alerts, err := tx.Alerts(ctx, &open)
	if err != nil {
		return "", err
	}
	byTest := make(map[string]domain.Alert)
	for _, a := range alerts {
		if test, ok := domain.ParseBaseBrokenSubject(a, repo); ok {
			byTest[test] = a
		}
	}
	if len(byTest) == 0 {
		return "", nil
	}
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return "", err
	}
	slices.SortStableFunc(probes, func(a, b domain.ProbeResult) int {
		return cmp.Or(a.RecordedAt.Compare(b.RecordedAt), cmp.Compare(a.ID, b.ID))
	})
	failedProbes := make(map[domain.ID]domain.ID)
	for _, p := range probes {
		if p.DeliverySHA256 != d.Delivery.ArtifactSHA256 || p.IntentRev != d.Delivery.IntentRev {
			continue
		}
		if len(evidence) > 0 && !slices.Contains(evidence, "probe:"+string(p.ID)) {
			continue
		}
		delete(failedProbes, p.CheckID)
		if p.Result == domain.VerificationFail {
			failedProbes[p.CheckID] = p.ID
		}
	}
	if len(failedProbes) == 0 {
		return "", nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
	if err != nil {
		return "", err
	}
	failureText := make(map[domain.ID]string)
	for _, row := range rows {
		for _, ch := range row.Detail.Changes {
			if ch.Field == domain.ProbeFailureField {
				var text string
				if json.Unmarshal(ch.After, &text) == nil {
					failureText[row.EntityID] = text
				}
			}
		}
	}
	var soleTest string
	var soleAlert domain.Alert
	for _, probeID := range failedProbes {
		tests, otherFailure, timeoutOrKill := domain.ParseProbeFailure(failureText[probeID])
		if otherFailure || timeoutOrKill || len(tests) != 1 {
			return "", nil
		}
		alert, ok := byTest[tests[0]]
		if !ok {
			return "", nil
		}
		if soleTest != "" && soleTest != tests[0] {
			return "", nil
		}
		soleTest, soleAlert = tests[0], alert
	}
	if soleTest == "" {
		return "", nil
	}
	return fmt.Sprintf("Note: %s fails in other items too (alert %s); repair it here only when the change of this item causes it.", soleTest, soleAlert.ID), nil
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
		if ask.State != domain.AskAnswered || ask.ClosedAt == nil || ask.ClosedAt.Before(since) || ask.AnswerOption == nil ||
			ask.Is(domain.AboutExternalComments) { // its question quotes outside text
			continue
		}
		lines = append(lines, fmt.Sprintf("Answered question (%s): %s", ask.Question, *ask.AnswerOption))
	}
	return strings.Join(lines, "\n"), nil
}

func buildTransfer(ctx context.Context, tx store.Reader, dossierID domain.ID, leased, resumed domain.Run, runs []domain.Run) (Transfer, error) {
	var ids []domain.ID
	for _, r := range worktreeChain(resumed, runs) {
		ids = append(ids, r.ID)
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
	case ending.reasonCode == "refused":
		return "platform refusal"
	case endedForSilence(resumed.ID, ending, rows):
		return "previous run ended for silence"
	case ending.reasonCode != "":
		return ending.reasonCode
	case resumed.Runtime != "" && leased.Runtime != resumed.Runtime:
		return "runtime changed"
	case modelName(resumed.Model) != "" && modelName(leased.Model) != "" && modelName(resumed.Model) != modelName(leased.Model):
		return "model changed"
	default:
		return "previous round ended"
	}
}

// failedMergedTargets maps each repository whose pre-merge check failed on the current
// delivery joined with the target branch (a combined merge test or a replayed verifier)
// to that target branch commit OID. Other send-backs return nil.
func failedMergedTargets(ctx context.Context, tx store.Reader, d domain.Dossier, run domain.Run) (map[domain.ID]string, error) {
	if run.Role != domain.RunWorker || run.Provenance == nil || *run.Provenance != domain.RunFromRework ||
		d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil, nil
	}
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{
		domain.EventDossierStateChanged, domain.EventRunLeased, domain.EventProbeRecorded,
	}})
	if err != nil {
		return nil, err
	}
	var latestMerge *domain.SideEffect
	for i := range effects {
		se := &effects[i]
		if se.Action != domain.ActionMerge || se.IntentRev != d.Intent.Rev {
			continue
		}
		if del := leasedDelivery(se.RunID, rows); del != "" && del != d.Delivery.ArtifactSHA256 {
			continue
		} else if del == "" && se.UpdatedAt.Before(d.Delivery.DeliveredAt) {
			continue
		}
		if latestMerge == nil || se.UpdatedAt.After(latestMerge.UpdatedAt) {
			latestMerge = se
		}
	}
	if latestMerge != nil && latestMerge.State == domain.SideEffectFenceRejected {
		if tip, _, ok := merge.ParseCombinedFailure(latestMerge.Reason); ok && domain.ValidOID(tip) {
			repoID, err := mergeEffectRepo(ctx, tx, d, *latestMerge)
			if err != nil {
				return nil, err
			}
			if repoID != "" {
				return map[domain.ID]string{repoID: tip}, nil
			}
		}
	}
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(probes, func(a, b domain.ProbeResult) int {
		return cmp.Or(a.RecordedAt.Compare(b.RecordedAt), cmp.Compare(a.ID, b.ID))
	})
	failed := map[domain.ID]domain.ID{}
	for _, p := range probes {
		if p.DeliverySHA256 != d.Delivery.ArtifactSHA256 || p.IntentRev != d.Delivery.IntentRev {
			continue
		}
		delete(failed, p.CheckID)
		if p.Result == domain.VerificationFail {
			failed[p.CheckID] = p.ID
		}
	}
	if len(failed) == 0 || len(d.RepoTargets) != 1 {
		return nil, nil
	}
	targets := map[domain.ID]string{}
	for _, row := range rows {
		if row.Kind != domain.EventProbeRecorded {
			continue
		}
		for _, ch := range row.Detail.Changes {
			var oid string
			if ch.Field == domain.TargetCommitField && json.Unmarshal(ch.After, &oid) == nil && domain.ValidOID(oid) {
				targets[row.EntityID] = oid
			}
		}
	}
	for _, p := range slices.Backward(probes) {
		if failed[p.CheckID] == p.ID && targets[p.ID] != "" {
			return map[domain.ID]string{d.RepoTargets[0].RepoID: targets[p.ID]}, nil
		}
	}
	return nil, nil
}

func mergeEffectRepo(ctx context.Context, tx store.Reader, d domain.Dossier, se domain.SideEffect) (domain.ID, error) {
	if len(d.RepoTargets) == 1 {
		return d.RepoTargets[0].RepoID, nil
	}
	for _, target := range d.RepoTargets {
		repo, err := tx.Repository(ctx, target.RepoID)
		if err != nil {
			return "", err
		}
		if PublishesRepository(d, repo, se) {
			return repo.ID, nil
		}
	}
	return "", nil
}
