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
	"sync"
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
	return c.scheduleBatchSuites(domain.RepoBranch{})
}

// A batch receipt checks its branch again in the same transaction that ends the run.
func (c command) scheduleBatchSuites(only domain.RepoBranch) error {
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
	open := map[domain.RepoBranch]bool{}
	counted := map[domain.RepoBranch]domain.Run{}
	ended := map[domain.RepoBranch]time.Time{}
	byRun := map[domain.ID]domain.RepoBranch{}
	for _, run := range runs {
		branch := run.BatchSuite()
		if branch.RepoID == "" {
			continue
		}
		byRun[run.ID] = branch
		if run.EndedAt == nil {
			open[branch] = true
			continue
		}
		ended[branch] = later(ended[branch], *run.EndedAt)
		if *run.Outcome != domain.RunLeaseLost && *run.Outcome != domain.RunCancelled &&
			!run.QueuedAt.Before(counted[branch].QueuedAt) {
			counted[branch] = run
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	branches := slices.SortedFunc(maps.Keys(merges), func(a, b domain.RepoBranch) int {
		return cmp.Or(cmp.Compare(a.RepoID, b.RepoID), cmp.Compare(a.Branch, b.Branch))
	})
	reopens := sync.OnceValues(c.batchReopens)
	for _, branch := range branches {
		if open[branch] || only.RepoID != "" && branch != only {
			continue
		}
		last := counted[branch]
		pending := merges[branch]
		repairLanded := false
		if last.ID != "" && !pending[len(pending)-1].UpdatedAt.Before(last.QueuedAt) {
			head, err := c.batchRunHead(last.ID)
			if err != nil {
				return err
			}
			leasedAt := last.QueuedAt
			if last.LeasedAt != nil {
				leasedAt = *last.LeasedAt
			}
			for _, se := range pending {
				if se.IntentRev <= 1 || !se.UpdatedAt.After(leasedAt) {
					continue
				}
				byItem, err := reopens()
				if err != nil {
					return err
				}
				if reopen, ok := byItem[se.DossierID]; ok && se.IntentRev >= reopen.rev && byRun[reopen.run] == branch {
					repairLanded = true
					break
				}
			}
			// A batch queued before a merge can already have tested that merge.
			if i := slices.IndexFunc(pending, func(se domain.SideEffect) bool { return head != "" && se.ResultRef == head }); i >= 0 {
				pending = pending[i+1:]
			}
		}
		var since []time.Time
		for _, se := range pending {
			if se.UpdatedAt.After(last.QueuedAt) {
				since = append(since, se.UpdatedAt)
			}
		}
		catchUp := len(since) > 0 && !since[0].After(ended[branch])
		if !repairLanded && !catchUp && !BatchSuiteDue(since, c.at, DefaultBatchSuitePolicy) {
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
	batchReopenedCode  = "batch_reopened"
)

// batchFailureRecord ties a node's evidence to a committed merge in the ledger.
type batchFailureRecord struct {
	CheckID   domain.ID `json:"check_id"`
	DossierID domain.ID `json:"dossier_id,omitempty"`
	BatchFailure
}

type batchReopen struct {
	run domain.ID
	rev domain.Revision
}

// batchReopens finds the latest reopening of each item, when it came from a batch.
func (c command) batchReopens() (map[domain.ID]batchReopen, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDossierReopened}})
	if err != nil {
		return nil, err
	}
	reopens := map[domain.ID]batchReopen{}
	for _, row := range rows {
		if row.DossierID == nil {
			continue
		}
		id := *row.DossierID
		delete(reopens, id)
		if row.Detail.ReasonCode != batchReopenedCode {
			continue
		}
		var refs []string
		var intent domain.Intent
		for _, ch := range row.Detail.Changes {
			switch ch.Field {
			case "evidence":
				_ = json.Unmarshal(ch.After, &refs)
			case "intent":
				_ = json.Unmarshal(ch.After, &intent)
			}
		}
		for _, ref := range refs {
			if run, ok := strings.CutPrefix(ref, "run:"); ok {
				reopens[id] = batchReopen{run: domain.ID(run), rev: intent.Rev}
				break
			}
		}
	}
	return reopens, nil
}

func (c command) batchRunHead(id domain.ID) (string, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &id, Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	head, _ := batchResult(rows[len(rows)-1])
	return head, nil
}

func batchResult(row domain.AuditRow) (string, []batchFailureRecord) {
	var head string
	var failures []batchFailureRecord
	for _, ch := range row.Detail.Changes {
		switch ch.Field {
		case batchHeadField:
			_ = json.Unmarshal(ch.After, &head)
		case batchFailuresField:
			_ = json.Unmarshal(ch.After, &failures)
		}
	}
	return head, failures
}

func (c command) waveringChecks(probes []ProbeEvidence, evidence *receiptEvidence) string {
	var wavering []string
	for _, probe := range probes {
		if probe.Result != domain.VerificationPass || probe.ReusedFrom != "" ||
			probe.BatchFailure == nil && probe.CheckID != domain.ScopedCheckID {
			continue
		}
		out, _, _ := readEvidence(c.checkBody(evidence.artifacts[probe.EvidenceSHA256]))
		if probe.BatchFailure != nil {
			evidence.batchFailures = append(evidence.batchFailures, batchFailureRecord{CheckID: probe.CheckID, BatchFailure: *probe.BatchFailure})
		} else if out.ExitCode == 0 {
			continue
		}
		name := string(probe.CheckID)
		tests, _ := failedTests(out.Stdout + "\n" + out.Stderr)
		if names := testFailures(tests); names != "" {
			name += " (" + names + ")"
		}
		wavering = append(wavering, name)
	}
	if len(wavering) == 0 {
		return ""
	}
	slices.Sort(wavering)
	return "wavering checks passed on retry: " + strings.Join(wavering, ", ")
}

func (c command) batchSuiteResult(run domain.Run, req RunReceipt, evidence *receiptEvidence) (string, error) {
	if len(req.Probes) == 0 && req.Outcome != domain.RunFailed {
		return "", nil
	}
	branch := run.BatchSuite()
	greenAt, green, known, err := c.batchHistory(branch)
	if err != nil {
		return "", err
	}
	waves := c.waveringChecks(req.Probes, evidence)
	allGreen := req.Outcome == domain.RunSucceeded && len(failedChecks(req.Probes)) == 0
	headCommit := batchHead(req.Probes)
	if allGreen && headCommit != "" {
		if err := c.tellBatchGreen(run, headCommit, known); err != nil {
			return "", err
		}
	}
	probes := slices.DeleteFunc(slices.Clone(req.Probes), func(probe ProbeEvidence) bool {
		return probe.Result == domain.VerificationFail && probe.BatchFailure != nil &&
			probe.BatchFailure.Reason == BatchKnown && slices.ContainsFunc(known, func(prior batchFailureRecord) bool {
			return prior.CheckID == probe.CheckID
		})
	})
	failed := failedChecks(probes)
	if len(failed) == 0 && req.Outcome != domain.RunFailed && waves == "" {
		return "", nil
	}
	repo, err := c.tx.Repository(c.ctx, branch.RepoID)
	if err != nil {
		return "", err
	}
	if len(failed) == 0 && req.Outcome != domain.RunFailed {
		status := "batch suite on"
		if allGreen {
			status = "batch suite is green on"
		}
		return fmt.Sprintf("%s %s (%s) %s at %s: %s",
			status, path.Base(repo.Root), repo.ID, branch.Branch, headCommit, waves), nil
	}
	all, err := c.branchMerges()
	if err != nil {
		return "", err
	}
	merges := all[branch]
	byCommit := map[string]domain.SideEffect{}
	for _, se := range merges {
		if prior, seen := byCommit[se.ResultRef]; seen && prior.DossierID != se.DossierID {
			byCommit[se.ResultRef] = domain.SideEffect{} // several items claim the same commit
		} else {
			byCommit[se.ResultRef] = se
		}
	}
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
	repairs := map[domain.ID][]string{}
	for _, probe := range probes {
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
				if byCommit[trace.Culprit].DossierID != "" && verifiedBatchCulprit(probe, green) {
					record.DossierID = byCommit[trace.Culprit].DossierID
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
		byItem[d.ID] = append(byItem[d.ID], line)
		if d.State == domain.DossierConfirmed && d.Intent.Rev == byCommit[record.Culprit].IntentRev {
			hash := probe.EvidenceSHA256
			for _, trial := range record.Trials {
				if trial.Commit == record.Culprit && trial.Result == domain.VerificationFail {
					hash = trial.Evidence
					break
				}
			}
			repairs[d.ID] = append(repairs[d.ID], line, "artifact:"+string(hash))
			if body := c.checkBody(evidence.artifacts[hash]); len(body) > 0 {
				repairs[d.ID] = append(repairs[d.ID], failedOutput(body))
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(byItem)) {
		ev := c.event(domain.EventBatchCulprit, domain.EntityRun, run.ID, &id)
		ev.Detail.ReasonCode = strings.Join(byItem[id], "; ")
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return "", err
		}
		if refs := repairs[id]; len(refs) > 0 {
			d, err := c.tx.Dossier(c.ctx, id)
			if err != nil {
				return "", err
			}
			system := c
			system.actor = l0
			if _, err := system.reopenWithCode(d, "Batch suite found a regression. Repair it on the current "+branch.Branch+".",
				append([]string{"run:" + string(run.ID)}, refs...), nil, batchReopenedCode); err != nil {
				return "", err
			}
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
	if waves != "" {
		notice += ". " + waves
	}
	return notice, nil
}

// The receipt keeps the artifact reference even when its output is unavailable.
func (c command) checkBody(artifact domain.Artifact) []byte {
	if c.s.cfg.CAS == nil || artifact.SHA256 == "" {
		return nil
	}
	body, _ := storedBody(c.ctx, c.s.cfg.CAS, artifact)
	return body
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
		if run.Kind != domain.KindBatchSuite || !domain.ValidOID(probe.TestedCommit) {
			return invalid("invalid batch check evidence")
		}
		if probe.Result == domain.VerificationPass &&
			(trace.Reason != BatchFlaky || len(trace.Trials) != 1 || trace.Trials[0].Commit != probe.TestedCommit ||
				trace.Trials[0].Result != domain.VerificationPass) {
			return invalid("a passing batch check must record its passing head retry")
		}
		switch trace.Reason {
		case "":
			if !domain.ValidOID(trace.Culprit) {
				return invalid("invalid batch culprit commit")
			}
		case BatchKnown:
			if trace.Culprit != "" || probe.Result != domain.VerificationFail || len(trace.Trials) != 1 ||
				trace.Trials[0].Commit != probe.TestedCommit || trace.Trials[0].Result != domain.VerificationFail {
				return invalid("a known batch failure must record its failing head retry")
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
	at, green, known, err := c.batchHistory(branch)
	if err != nil {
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
	if len(known) > 0 {
		tests := map[domain.ID][]string{}
		for _, failure := range known {
			tests[failure.CheckID] = append(tests[failure.CheckID], c.batchFailureTests(failure)...)
		}
		for check, names := range tests {
			slices.Sort(names)
			tests[check] = slices.Compact(names)
		}
		fields["batch_known_tests"], _ = json.Marshal(tests)
	}
	if domain.ValidOID(green) {
		var commits []string
		for _, se := range merges[branch] {
			if !se.UpdatedAt.Before(at) && domain.ValidOID(se.ResultRef) {
				commits = append(commits, se.ResultRef)
			}
		}
		fields["batch_green_commit"], _ = json.Marshal(green)
		fields["batch_merge_commits"], _ = json.Marshal(commits)
	}
	raw, err := json.Marshal(fields)
	return string(raw), err
}

// Older receipts can still identify repeated tests from their head retry.
func (c command) batchFailureTests(failure batchFailureRecord) []string {
	if len(failure.Tests) > 0 {
		return failure.Tests
	}
	if len(failure.Trials) == 0 || failure.Trials[0].Evidence == "" {
		return nil
	}
	artifact, err := c.tx.Artifact(c.ctx, failure.Trials[0].Evidence)
	if err != nil {
		return nil
	}
	body := c.checkBody(artifact)
	if len(body) == 0 {
		return nil
	}
	out, _, _ := readEvidence(body)
	tests, _ := failedTests(out.Stdout + "\n" + out.Stderr)
	var names []string
	for _, test := range tests {
		if hasFailLine(test) && test.pkg != "" {
			names = append(names, test.pkg+" "+test.name)
		}
	}
	if len(tests) == 0 {
		return []string{""}
	}
	return names
}

// batchHistory reads the latest green run and the named failures reported since it.
func (c command) batchHistory(branch domain.RepoBranch) (time.Time, string, []batchFailureRecord, error) {
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return time.Time{}, "", nil, err
	}
	batches := map[domain.ID]domain.Run{}
	for _, run := range runs {
		if run.BatchSuite() == branch && run.Outcome != nil && run.LeasedAt != nil &&
			(*run.Outcome == domain.RunSucceeded || *run.Outcome == domain.RunFailed) {
			batches[run.ID] = run
		}
	}
	if len(batches) == 0 {
		return time.Time{}, "", nil, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return time.Time{}, "", nil, err
	}
	var known []batchFailureRecord
	for _, row := range slices.Backward(rows) {
		run, ok := batches[row.EntityID]
		if !ok {
			continue
		}
		head, failures := batchResult(row)
		if *run.Outcome == domain.RunSucceeded && head != "" &&
			!slices.ContainsFunc(row.Detail.Changes, func(ch domain.FieldChange) bool { return ch.Field == failedChecksField }) {
			return *run.LeasedAt, head, known, nil
		}
		for _, failure := range failures {
			if failure.DossierID != "" {
				known = append(known, failure)
			}
		}
	}
	return time.Time{}, "", known, nil
}

func (c command) tellBatchGreen(run domain.Run, head string, known []batchFailureRecord) error {
	items := map[domain.ID]bool{}
	for _, failure := range known {
		items[failure.DossierID] = true
	}
	for _, id := range slices.Sorted(maps.Keys(items)) {
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		message := fmt.Sprintf("The batch suite is green on %s at %s. The failure reported on this item has cleared.",
			run.BatchSuite().Branch, head)
		if err := c.tell("batch_green:"+string(run.ID)+":"+string(id), d.Owner, message, id); err != nil {
			return err
		}
	}
	return nil
}
