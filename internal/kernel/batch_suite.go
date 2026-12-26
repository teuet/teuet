package kernel

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// BatchSuitePolicy bounds how often the full suite runs on the head of a branch instead of once
// per merge (SPEC §4.11).
type BatchSuitePolicy struct {
	// MergeThreshold triggers a run once this many merges have landed since the last one.
	MergeThreshold int
	// IdleWindow triggers a run once this long has passed since the last merge without one.
	IdleWindow time.Duration
}

// DefaultBatchSuitePolicy is 5 merges, or 15 minutes after the last merge.
var DefaultBatchSuitePolicy = BatchSuitePolicy{MergeThreshold: 5, IdleWindow: 15 * time.Minute}

// BatchSuiteDue reports whether merges, the times of those since the last run, make another one due.
func BatchSuiteDue(merges []time.Time, now time.Time, policy BatchSuitePolicy) bool {
	if len(merges) == 0 {
		return false
	}
	return len(merges) >= policy.MergeThreshold || !now.Before(slices.MaxFunc(merges, time.Time.Compare).Add(policy.IdleWindow))
}

// branchMerges returns the merges that landed on each branch of each repository, oldest first.
func (c command) branchMerges() (map[domain.RepoBranch][]domain.SideEffect, error) {
	effects, err := c.tx.SideEffects(c.ctx, nil)
	if err != nil {
		return nil, err
	}
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return nil, err
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return nil, err
	}
	targets := make(map[domain.ID][]domain.RepoTarget, len(dossiers))
	for _, d := range dossiers {
		targets[d.ID] = d.RepoTargets
	}
	merges := map[domain.RepoBranch][]domain.SideEffect{}
	for _, se := range effects {
		if se.Action != domain.ActionMerge || se.State != domain.SideEffectCommitted {
			continue
		}
		repo, ref, ok := effectBranch(repos, targets[se.DossierID], se)
		if ok && !repo.Lacks(ref) {
			key := domain.RepoBranch{RepoID: repo.ID, Branch: ref}
			merges[key] = append(merges[key], se)
		}
	}
	for _, landed := range merges {
		slices.SortFunc(landed, func(a, b domain.SideEffect) int {
			return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.OpID, b.OpID))
		})
	}
	return merges, nil
}

// effectBranch returns the repository and branch a merge landed on, for the targets of its item.
func effectBranch(repos []domain.Repository, targets []domain.RepoTarget, se domain.SideEffect) (domain.Repository, string, bool) {
	target := se.Target
	if at := strings.LastIndexByte(target, '@'); at >= 0 && domain.ValidDigest(domain.Hash(target[at+1:])) {
		target = target[:at]
	}
	id, ref, named := strings.Cut(target, ":")
	named = named && strings.HasPrefix(ref, "refs/heads/")
	for _, repo := range repos {
		if named && repo.ID == domain.ID(id) {
			return repo, ref, true
		}
		if named || !slices.ContainsFunc(targets, func(t domain.RepoTarget) bool { return t.RepoID == repo.ID }) {
			continue
		}
		if entry, external := repo.ExternalTarget(se.Target); external {
			return repo, entry.Branch, entry.Branch != ""
		}
		if len(targets) == 1 && strings.HasPrefix(target, "refs/heads/") {
			return repo, target, true
		}
	}
	return domain.Repository{}, "", false
}

// sweepBatchSuite enqueues a verifier run without an item for each branch whose merges since its
// last run make one due (SPEC §4.11). Both are read from the ledger, so a restart changes nothing.
func (c command) sweepBatchSuite() error {
	// Without verifier scripts there is nothing to run.
	_, policy, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if len(policy.VerifierScripts) == 0 {
		return nil
	}
	merges, err := c.branchMerges()
	if err != nil || len(merges) == 0 {
		return err
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	open, last := map[domain.RepoBranch]bool{}, map[domain.RepoBranch]time.Time{}
	for _, run := range runs {
		branch := run.BatchSuite()
		switch {
		case run.EndedAt == nil:
			open[branch] = true
		case *run.Outcome == domain.RunLeaseLost || *run.Outcome == domain.RunCancelled:
			// It tested nothing, so its merges are still due.
		case run.QueuedAt.After(last[branch]):
			last[branch] = run.QueuedAt
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	branches := slices.SortedFunc(maps.Keys(merges), func(a, b domain.RepoBranch) int {
		return cmp.Or(cmp.Compare(a.RepoID, b.RepoID), cmp.Compare(a.Branch, b.Branch))
	})
	for _, branch := range branches {
		var since []time.Time
		for _, se := range merges[branch] {
			if se.UpdatedAt.After(last[branch]) {
				since = append(since, se.UpdatedAt)
			}
		}
		if open[branch] || !BatchSuiteDue(since, c.at, DefaultBatchSuitePolicy) {
			continue
		}
		if _, err := c.s.cfg.Dispatch.Enqueue(c.ctx, c.tx, dispatch.EnqueueRequest{
			Role: domain.RunVerifier, Pools: pools, Now: c.at,
			Provenance: domain.RunFromScheduled, TriggerKind: domain.BatchSuiteKind(branch),
		}); err != nil {
			return err
		}
	}
	return nil
}

// failedChecksField names the run.completed change that lists the checks a batch run did not pass.
const failedChecksField = "failed_checks"

func failedChecks(probes []ProbeEvidence) []string {
	var failed []string
	for _, p := range probes {
		if p.Result != domain.VerificationPass {
			failed = append(failed, string(p.CheckID))
		}
	}
	slices.Sort(failed)
	return failed
}

const (
	batchHeadField     = "batch_head"
	batchFailuresField = "batch_failures"
	maxNamedMerges     = 20
)

// batchFailureRecord ties a node's evidence to a committed merge in the ledger.
type batchFailureRecord struct {
	CheckID   domain.ID `json:"check_id"`
	DossierID domain.ID `json:"dossier_id,omitempty"`
	BatchFailure
}

func (c command) batchSuiteResult(run domain.Run, req RunReceipt, evidence *receiptEvidence) (string, error) {
	failed := failedChecks(req.Probes)
	if len(failed) == 0 && req.Outcome != domain.RunFailed {
		return "", nil
	}
	branch := run.BatchSuite()
	repo, err := c.tx.Repository(c.ctx, branch.RepoID)
	if err != nil {
		return "", err
	}
	greenAt, green, err := c.lastGreenBatch(branch)
	if err != nil {
		return "", err
	}
	all, err := c.branchMerges()
	if err != nil {
		return "", err
	}
	merges := all[branch]
	byCommit := map[string]domain.ID{}
	for _, se := range merges {
		if id, seen := byCommit[se.ResultRef]; seen && id != se.DossierID {
			byCommit[se.ResultRef] = "" // several items claim the same commit
		} else {
			byCommit[se.ResultRef] = se.DossierID
		}
	}
	headCommit := batchHead(req.Probes)
	if i := slices.IndexFunc(merges, func(se domain.SideEffect) bool { return headCommit != "" && se.ResultRef == headCommit }); i >= 0 {
		merges = merges[:i+1]
	}
	if i := slices.IndexFunc(merges, func(se domain.SideEffect) bool { return green != "" && se.ResultRef == green }); i >= 0 {
		merges = merges[i+1:]
	} else {
		merges = slices.DeleteFunc(slices.Clone(merges), func(se domain.SideEffect) bool { return !se.UpdatedAt.After(greenAt) })
	}
	var named []string
	for _, se := range slices.Backward(merges[max(0, len(merges)-maxNamedMerges):]) {
		d, err := c.tx.Dossier(c.ctx, se.DossierID)
		if err != nil {
			return "", err
		}
		name := cmp.Or(d.Handle.Handle, string(d.ID))
		if domain.ValidOID(se.ResultRef) {
			name += " (" + se.ResultRef[:12] + ")"
		}
		named = append(named, name)
	}
	if more := len(merges) - len(named); more > 0 {
		named = append(named, fmt.Sprintf("%d older", more))
	}

	var details []string
	byItem := map[domain.ID][]string{}
	for _, probe := range req.Probes {
		if probe.Result == domain.VerificationPass {
			continue
		}
		record := batchFailureRecord{CheckID: probe.CheckID, BatchFailure: BatchFailure{Reason: BatchCannotRun}}
		if probe.Result == domain.VerificationFail {
			record.Reason = "the node did not report a search result"
		}
		if trace := probe.BatchFailure; trace != nil {
			record.BatchFailure = *trace
			if trace.Culprit != "" {
				if id := byCommit[trace.Culprit]; id != "" && verifiedBatchCulprit(probe, green) {
					record.DossierID = id
				} else {
					record.Culprit = ""
					record.Reason = "the search did not verify a recorded merge"
				}
			}
		}
		evidence.batchFailures = append(evidence.batchFailures, record)
		if record.DossierID == "" {
			details = append(details, fmt.Sprintf("%s: no merge identified because %s", probe.CheckID, record.Reason))
			continue
		}
		d, err := c.tx.Dossier(c.ctx, record.DossierID)
		if err != nil {
			return "", err
		}
		line := fmt.Sprintf("%s failed at %s (%s)", probe.CheckID, cmp.Or(d.Handle.Handle, string(d.ID)), record.Culprit)
		details = append(details, line)
		byItem[record.DossierID] = append(byItem[record.DossierID], line)
	}
	for _, id := range slices.Sorted(maps.Keys(byItem)) {
		ev := c.event(domain.EventBatchCulprit, domain.EntityRun, run.ID, &id)
		ev.Detail.ReasonCode = strings.Join(byItem[id], "; ")
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return "", err
		}
	}

	head := branch.Branch
	if headCommit != "" {
		head += " at " + headCommit[:12]
	}
	result := "the checks could not run; no merge identified"
	if len(failed) > 0 {
		result = strings.Join(failed, ", ") + " failed"
	}
	notice := fmt.Sprintf("batch suite is red on %s (%s) %s: %s; merges since its last green run: %s",
		path.Base(repo.Root), repo.ID, head, result, cmp.Or(strings.Join(named, ", "), "none"))
	if len(details) > 0 {
		notice += ". " + strings.Join(details, "; ")
	}
	return notice, nil
}

func batchHead(probes []ProbeEvidence) string {
	if len(probes) > 0 && domain.ValidOID(probes[0].TestedCommit) {
		return probes[0].TestedCommit
	}
	return ""
}

// verifiedBatchCulprit checks that the node reproduced the failure, tested the
// recorded green commit, and observed a passing parent after confirming the boundary.
func verifiedBatchCulprit(probe ProbeEvidence, green string) bool {
	trace := probe.BatchFailure
	trials := trace.Trials
	if green == "" || probe.Result != domain.VerificationFail || probe.ReusedFrom != "" ||
		len(trials) < 3 || trials[0].Commit != probe.TestedCommit || trials[0].Result != domain.VerificationFail ||
		trials[1].Commit != green || trials[1].Result != domain.VerificationPass {
		return false
	}
	last := trials[len(trials)-1]
	if last.Commit == trace.Culprit || last.Result != domain.VerificationPass || last.Evidence == "" {
		return false
	}
	failures := 0
	if probe.TestedCommit == trace.Culprit && probe.EvidenceSHA256 != "" {
		failures++
	}
	for _, t := range trials[:len(trials)-1] {
		if t.Commit == trace.Culprit {
			if t.Result != domain.VerificationFail || t.Evidence == "" {
				return false
			}
			failures++
		}
	}
	return failures >= 2
}

func validateBatchEvidence(run domain.Run, probes []ProbeEvidence, artifacts map[domain.Hash]domain.Artifact) error {
	for _, probe := range probes {
		trace := probe.BatchFailure
		if trace == nil {
			continue
		}
		if run.Kind != domain.KindBatchSuite || !domain.ValidOID(probe.TestedCommit) ||
			probe.Result == domain.VerificationPass {
			return invalid("invalid batch check evidence")
		}
		switch trace.Reason {
		case "":
			if !domain.ValidOID(trace.Culprit) {
				return invalid("invalid batch culprit commit")
			}
		case BatchNoGreen, BatchHistoryLost, BatchAlreadyRed, BatchFlaky, BatchCannotRun, BatchParentRed:
			if trace.Culprit != "" {
				return invalid("inconclusive batch evidence names a culprit")
			}
		default:
			return invalid("unknown batch trace reason")
		}
		for _, trial := range trace.Trials {
			if !domain.ValidOID(trial.Commit) || trial.Evidence != "" && artifacts[trial.Evidence].Type != domain.ArtifactAcceptanceReceipt {
				return invalid("invalid batch trial evidence")
			}
			switch trial.Result {
			case domain.VerificationPass, domain.VerificationFail, domain.VerificationInconclusive:
			default:
				return invalid("invalid batch trial result")
			}
		}
	}
	return nil
}

func (c command) addBatchBaseline(run domain.Run, brief string) (string, error) {
	branch := run.BatchSuite()
	at, green, err := c.lastGreenBatch(branch)
	if err != nil || !domain.ValidOID(green) {
		return brief, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(brief), &fields); err != nil {
		return "", err
	}
	merges, err := c.branchMerges()
	if err != nil {
		return "", err
	}
	var commits []string
	for _, se := range merges[branch] {
		if !se.UpdatedAt.Before(at) && domain.ValidOID(se.ResultRef) {
			commits = append(commits, se.ResultRef)
		}
	}
	fields["batch_green_commit"], _ = json.Marshal(green)
	fields["batch_merge_commits"], _ = json.Marshal(commits)
	raw, err := json.Marshal(fields)
	return string(raw), err
}

// lastGreenBatch returns the lease time and tested commit of the most recent green batch.
// Older receipts still give a time for the notice but cannot supply a search baseline.
func (c command) lastGreenBatch(branch domain.RepoBranch) (time.Time, string, error) {
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return time.Time{}, "", err
	}
	successes := map[domain.ID]time.Time{}
	for _, run := range runs {
		if run.BatchSuite() == branch && run.Outcome != nil && *run.Outcome == domain.RunSucceeded && run.LeasedAt != nil {
			successes[run.ID] = *run.LeasedAt
		}
	}
	if len(successes) == 0 {
		return time.Time{}, "", nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return time.Time{}, "", err
	}
	for _, row := range slices.Backward(rows) {
		at, ok := successes[row.EntityID]
		if !ok || slices.ContainsFunc(row.Detail.Changes, func(ch domain.FieldChange) bool { return ch.Field == failedChecksField }) {
			continue
		}
		var head string
		for _, ch := range row.Detail.Changes {
			if ch.Field == batchHeadField {
				_ = json.Unmarshal(ch.After, &head)
				break
			}
		}
		return at, head, nil
	}
	return time.Time{}, "", nil
}
