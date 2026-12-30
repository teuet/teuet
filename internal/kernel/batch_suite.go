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
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// fullSuiteInterval is the least time between queueing two full suites of one branch (SPEC §4.11).
const fullSuiteInterval = 24 * time.Hour

type batchMerge struct {
	domain.SideEffect
	goBase string
	order  int
}

// branchMerges returns the recorded landings of each branch, oldest first.
func (c command) branchMerges() (map[domain.RepoBranch][]batchMerge, error) {
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{})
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
	merges := map[domain.RepoBranch][]batchMerge{}
	for _, se := range effects {
		if se.Action != domain.ActionMerge || se.State != domain.SideEffectCommitted || se.Reason == domain.SideEffectAlreadyPresent {
			continue
		}
		repo, ref, ok := effectBranch(repos, targets[se.DossierID], se)
		if ok && !repo.Lacks(ref) {
			key := domain.RepoBranch{RepoID: repo.ID, Branch: ref}
			merges[key] = append(merges[key], batchMerge{SideEffect: se})
		}
	}
	return merges, nil
}

// batchLandings reads commit events for the pending landings and restores their
// ledger order when two merges landed at the same time.
func (c command) batchLandings(merges []batchMerge, from time.Time) ([]batchMerge, error) {
	filter := store.AuditFilter{Kinds: []domain.EventKind{domain.EventSideEffectCommitted}}
	exact := true
	var pending []batchMerge
	for _, se := range merges {
		if se.UpdatedAt.Before(from) {
			continue
		}
		pending = append(pending, se)
		filter.EntityIDs = append(filter.EntityIDs, domain.ID(se.OpID))
		filter.At = append(filter.At, se.UpdatedAt.UnixMicro())
		exact = exact && !se.RequestedAt.IsZero() && se.UpdatedAt.After(se.RequestedAt)
	}
	if len(pending) == 0 {
		return nil, nil
	}
	if !exact {
		// Committing with a clock earlier than RequestedAt clamps UpdatedAt.
		filter.At = nil
	}
	rows, err := c.tx.Audit(c.ctx, filter)
	if err != nil {
		return nil, err
	}
	recorded := make(map[domain.ID]batchMerge, len(rows))
	for i, row := range rows {
		landing := batchMerge{order: i + 1}
		for _, ch := range row.Detail.Changes {
			if ch.Field == batchGoLandingField {
				_ = json.Unmarshal(ch.After, &landing.goBase)
			}
		}
		recorded[row.EntityID] = landing
	}
	for i, se := range pending {
		landing := recorded[domain.ID(se.OpID)]
		pending[i].order, pending[i].goBase = landing.order, landing.goBase
	}
	slices.SortFunc(pending, func(a, b batchMerge) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.order, b.order), cmp.Compare(a.OpID, b.OpID))
	})
	return pending, nil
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

// sweepBatchSuite enqueues the batch run each branch is due (SPEC §4.11). Everything is read from
// the ledger, so a restart changes nothing.
func (c command) sweepBatchSuite() error {
	return c.scheduleBatchSuites(domain.RepoBranch{})
}

// A batch receipt checks its branch again in the same transaction that ends the run.
func (c command) scheduleBatchSuites(only domain.RepoBranch) error {
	// The policy scripts belong to the full suite.
	_, policy, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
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
	latest := map[string]domain.Run{} // by trigger kind, which names the pass and the branch
	byRun := map[domain.ID]domain.RepoBranch{}
	for _, run := range runs {
		branch := run.BatchSuite()
		if branch.RepoID == "" {
			continue
		}
		byRun[run.ID] = branch
		if run.EndedAt == nil {
			open[branch] = true
		} else if *run.Outcome != domain.RunLeaseLost && *run.Outcome != domain.RunCancelled &&
			!run.QueuedAt.Before(latest[run.TriggerKind].QueuedAt) {
			latest[run.TriggerKind] = run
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
		if open[branch] || only.RepoID != "" && branch != only {
			continue
		}
		last := latest[domain.BatchSuiteKind(branch)]
		priorShort := latest[domain.ShortBatchSuiteKind(branch)]
		fullAt := last.QueuedAt.Add(fullSuiteInterval)
		fullDue := len(policy.VerifierScripts) > 0 && !c.at.Before(fullAt)
		shortHead, err := c.batchRunHead(priorShort)
		if err != nil {
			return err
		}
		fullHead, err := c.batchRunHead(last)
		if err != nil {
			return err
		}
		var from time.Time
		if priorShort.ID != "" {
			if shortHead == "" {
				from = priorShort.QueuedAt
			} else {
				from = earliestLanding(merges[branch], shortHead)
			}
		}
		if fullDue && last.ID == "" {
			from = time.Time{}
		} else if last.ID != "" && (fullDue || priorShort.ID == "") {
			fullFrom := last.QueuedAt
			if headAt := earliestLanding(merges[branch], fullHead); !headAt.IsZero() && headAt.Before(fullFrom) {
				fullFrom = headAt
			}
			if priorShort.ID == "" || fullFrom.Before(from) {
				from = fullFrom
			}
		}
		pending, err := c.batchLandings(merges[branch], from)
		if err != nil {
			return err
		}
		shortDue := slices.ContainsFunc(afterShortBatch(priorShort, shortHead, pending), func(se batchMerge) bool {
			return se.goBase != ""
		})
		// A due short pass goes first, but only once ahead of a run that is due since then.
		hasTurn := func(since time.Time) bool { return !shortDue || !priorShort.QueuedAt.Before(since) }
		kind := ""
		if shortDue {
			kind = domain.ShortBatchSuiteKind(branch)
		}
		// Use the tested head when it matches a landing, and queue time otherwise.
		tested := slices.IndexFunc(pending, func(se batchMerge) bool { return fullHead != "" && se.ResultRef == fullHead })
		landed := slices.ContainsFunc(pending[tested+1:], func(se batchMerge) bool {
			return tested >= 0 || se.UpdatedAt.After(last.QueuedAt)
		})
		if fullDue && landed && hasTurn(fullAt) {
			kind = domain.BatchSuiteKind(branch)
		} else {
			// Either run may have tested the repair already.
			if repair := latest[domain.RepairBatchSuiteKind(branch)]; repair.QueuedAt.After(last.QueuedAt) {
				last = repair
			}
			after := last.QueuedAt
			if last.LeasedAt != nil {
				after = *last.LeasedAt
			}
			repairedAt, err := c.batchRepairLanded(branch, merges[branch], after, byRun)
			if err != nil {
				return err
			}
			if !repairedAt.IsZero() && hasTurn(repairedAt) {
				_, _, known, _, err := c.batchHistory(branch, false)
				if err != nil {
					return err
				}
				if len(batchRepairChecks(policy.VerifierScripts, known)) > 0 {
					kind = domain.RepairBatchSuiteKind(branch)
				}
			}
		}
		if kind == "" {
			continue
		}
		if _, err := c.s.cfg.Dispatch.Enqueue(c.ctx, c.tx, dispatch.EnqueueRequest{
			Role: domain.RunVerifier, Pools: pools, Now: c.at,
			Provenance: domain.RunFromScheduled, TriggerKind: kind,
		}); err != nil {
			return err
		}
	}
	return nil
}

// batchRepairLanded returns when an item that a batch run of branch reopened first landed again
// after the given time, or zero.
func (c command) batchRepairLanded(branch domain.RepoBranch, merges []batchMerge, after time.Time, byRun map[domain.ID]domain.RepoBranch) (time.Time, error) {
	for _, se := range merges {
		if se.IntentRev <= 1 || !se.UpdatedAt.After(after) {
			continue
		}
		reopen, err := c.batchReopen(se.DossierID)
		if err != nil {
			return time.Time{}, err
		}
		if reopen.run != "" && se.IntentRev >= reopen.rev && byRun[reopen.run] == branch {
			return se.UpdatedAt, nil
		}
	}
	return time.Time{}, nil
}

// batchRepairChecks returns the checks with known failures, narrowed to the failed tests when all
// of them have names and the command allows it.
func batchRepairChecks(scripts []domain.VerifierScript, known map[domain.ID][]string) []domain.Check {
	var checks []domain.Check
	for _, script := range append(slices.Clone(scripts),
		domain.VerifierScript{ID: BatchGoBuild, Spec: BatchGoBuildSpec},
		domain.VerifierScript{ID: BatchGoTests, Spec: "go test ./..."}) {
		keys := known[script.ID]
		if len(keys) == 0 {
			continue
		}
		tests := map[string][]string{}
		for _, key := range keys {
			pkg, name, named := strings.Cut(key, " ")
			if !named || pkg == "#" {
				tests = nil
				break
			}
			tests[pkg] = append(tests[pkg], name)
		}
		spec := plugin.NarrowGoTest(script.Spec, tests, false, "-v")
		if spec == "" && script.ID == BatchGoTests {
			continue // its whole command would be a full suite
		}
		checks = append(checks, domain.Check{ID: script.ID, Kind: domain.CheckProbe, Required: true, Spec: cmp.Or(spec, script.Spec)})
	}
	return checks
}

const batchGoLandingField = "batch_go_landing"

func earliestLanding(merges []batchMerge, head string) time.Time {
	var at time.Time
	for _, se := range merges {
		if head != "" && se.ResultRef == head && (at.IsZero() || se.UpdatedAt.Before(at)) {
			at = se.UpdatedAt
		}
	}
	return at
}

func afterShortBatch(run domain.Run, head string, merges []batchMerge) []batchMerge {
	if run.ID == "" {
		return merges
	}
	for i, se := range slices.Backward(merges) {
		if head != "" && se.ResultRef == head || head == "" && !se.UpdatedAt.After(run.QueuedAt) {
			return merges[i+1:]
		}
	}
	return merges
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
	batchPassesField   = "batch_passes"
	maxNamedMerges     = 20
	batchReopenedCode  = "batch_reopened"
	BatchGoBuild       = "batch-go-build"
	BatchGoTests       = "batch-go-tests"
	// Go still links every test binary when an executor is supplied. The
	// executor exits successfully without starting the binaries.
	BatchGoBuildSpec = "go test -exec=true ./..."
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

// batchReopen returns the latest reopening of one item, if a batch caused it.
func (c command) batchReopen(id domain.ID) (batchReopen, error) {
	row, err := c.tx.LatestAudit(c.ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{domain.EventDossierReopened}})
	if errors.Is(err, store.ErrNotFound) {
		return batchReopen{}, nil
	}
	if err != nil || row.Detail.ReasonCode != batchReopenedCode {
		return batchReopen{}, err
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
			return batchReopen{run: domain.ID(run), rev: intent.Rev}, nil
		}
	}
	return batchReopen{}, nil
}

func (c command) batchRunHead(run domain.Run) (string, error) {
	rows, err := c.runReceipts([]domain.Run{run})
	if err != nil || len(rows) == 0 {
		return "", err
	}
	head, _ := batchResult(rows[len(rows)-1])
	return head, nil
}

func batchPassed(run domain.Run, row domain.AuditRow, head string) bool {
	return *run.Outcome == domain.RunSucceeded && head != "" &&
		!slices.ContainsFunc(row.Detail.Changes, func(ch domain.FieldChange) bool { return ch.Field == failedChecksField })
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
	allPassed := true
	for _, probe := range probes {
		if probe.ReusedFrom != "" || probe.BatchFailure == nil && probe.CheckID != domain.ScopedCheckID ||
			probe.BatchFailure != nil && probe.Result != domain.VerificationPass {
			continue
		}
		out, _, _ := readEvidence(c.checkBody(evidence.artifacts[probe.EvidenceSHA256]))
		if probe.BatchFailure != nil {
			evidence.batchFailures = append(evidence.batchFailures, batchFailureRecord{CheckID: probe.CheckID, BatchFailure: *probe.BatchFailure})
			wavering = append(wavering, batchCheckLabel(probe, out))
			continue
		}
		if out.Scoped != nil && len(out.Scoped.WaveringTests) > 0 {
			allPassed = allPassed && probe.Result == domain.VerificationPass
			wavering = append(wavering, string(probe.CheckID)+" ("+summarizeTestNames(out.Scoped.WaveringTests)+")")
			continue
		}
		if probe.Result == domain.VerificationPass && out.ExitCode != 0 && (out.Scoped == nil || len(out.Scoped.SkippedBrokenBase) == 0) {
			name := string(probe.CheckID)
			tests, _ := failedTests(out.Stdout + "\n" + out.Stderr)
			if names := testFailures(tests); names != "" {
				name += " (" + names + ")"
			}
			wavering = append(wavering, name)
		}
	}
	if len(wavering) == 0 {
		return ""
	}
	slices.Sort(wavering)
	if !allPassed {
		return "wavering tests passed on retry: " + strings.Join(wavering, ", ")
	}
	return "wavering checks passed on retry: " + strings.Join(wavering, ", ")
}

// The short Go checks share named tests and compiler diagnostics with the full
// scripts. Unnamed failures and separate full scripts retain their own check IDs.
func batchCheckMatches(a, b domain.ID, key string) bool {
	if a == b {
		return true
	}
	if key == "" {
		return false
	}
	short := BatchGoTests
	if strings.HasPrefix(key, "# ") {
		short = BatchGoBuild
	}
	return string(a) == short || string(b) == short
}

func BatchFailureKnown(known map[domain.ID][]string, check domain.ID, key string) bool {
	for id, keys := range known {
		if batchCheckMatches(check, id, key) && slices.Contains(keys, key) {
			return true
		}
	}
	return false
}

func (c command) batchPasses(run domain.Run, probes []ProbeEvidence, evidence *receiptEvidence, known map[domain.ID][]string) map[domain.ID][]string {
	if len(known) == 0 {
		return nil
	}
	passes := make(map[domain.ID][]string)
	for _, probe := range probes {
		if probe.ReusedFrom != "" {
			continue
		}
		if probe.Result == domain.VerificationPass && run.RepairBatch() {
			passes[probe.CheckID] = slices.Clone(known[probe.CheckID]) // it repeated all of them
		} else if probe.Result == domain.VerificationPass && slices.Contains(known[probe.CheckID], "") {
			passes[probe.CheckID] = append(passes[probe.CheckID], "")
		}
		hashes := []domain.Hash{probe.EvidenceSHA256}
		if trace := probe.BatchFailure; trace != nil && len(trace.Trials) > 0 &&
			trace.Trials[0].Result != domain.VerificationInconclusive {
			hashes = append(hashes, trace.Trials[0].Evidence)
		}
		for _, hash := range hashes {
			out, _, _ := readEvidence(c.checkBody(evidence.artifacts[hash]))
			for pkg, names := range plugin.GoTestPasses(out.Stdout + "\n" + out.Stderr) {
				for _, name := range names {
					key := pkg + " " + name
					if BatchFailureKnown(known, probe.CheckID, key) {
						passes[probe.CheckID] = append(passes[probe.CheckID], key)
					}
				}
			}
		}
	}
	for check, keys := range passes {
		slices.Sort(keys)
		passes[check] = slices.Compact(keys)
	}
	return passes
}

func (c command) batchSuiteResult(run domain.Run, req RunReceipt, evidence *receiptEvidence) (string, error) {
	if len(req.Probes) == 0 && req.Outcome != domain.RunFailed {
		return "", nil
	}
	branch := run.BatchSuite()
	greenAt, green, known, items, err := c.batchHistory(branch, run.ShortBatch())
	if err != nil {
		return "", err
	}
	waves := c.waveringChecks(req.Probes, evidence)
	allGreen := req.Outcome == domain.RunSucceeded && len(failedChecks(req.Probes)) == 0
	headCommit := batchHead(req.Probes)
	if !run.ShortBatch() && !run.RepairBatch() && allGreen && headCommit != "" {
		if err := c.tellBatchGreen(run, headCommit, items); err != nil {
			return "", err
		}
	}
	evidence.batchPasses = c.batchPasses(run, req.Probes, evidence, known)
	if req.Outcome == domain.RunSucceeded && (allGreen && !run.ShortBatch() || allPassed(known, evidence.batchPasses)) {
		if err := c.endNotices(func(topic, rest string, _ domain.Alert) bool {
			return topic == noticeBatchRed && strings.HasPrefix(rest, batchRedBranch(branch))
		}); err != nil {
			return "", err
		}
	}
	probes := slices.DeleteFunc(slices.Clone(req.Probes), func(probe ProbeEvidence) bool {
		return probe.Result == domain.VerificationFail && probe.BatchFailure != nil &&
			probe.BatchFailure.Reason == BatchKnown
	})
	failed := failedChecks(probes)
	if len(failed) == 0 && req.Outcome != domain.RunFailed && (!allGreen || waves == "") {
		return "", nil
	}
	repo, err := c.tx.Repository(c.ctx, branch.RepoID)
	if err != nil {
		return "", err
	}
	if len(failed) == 0 && req.Outcome != domain.RunFailed {
		return fmt.Sprintf("batch suite is green on %s (%s) %s at %s: %s",
			path.Base(repo.Root), repo.ID, branch.Branch, headCommit, waves), nil
	}
	all, err := c.branchMerges()
	if err != nil {
		return "", err
	}
	merges, err := c.batchLandings(all[branch], time.Time{})
	if err != nil {
		return "", err
	}
	byCommit := map[string]batchMerge{}
	for _, se := range merges {
		if prior, seen := byCommit[se.ResultRef]; seen && prior.DossierID != se.DossierID {
			byCommit[se.ResultRef] = batchMerge{} // several items claim the same commit
		} else {
			byCommit[se.ResultRef] = se
		}
	}
	if i := slices.IndexFunc(merges, func(se batchMerge) bool { return headCommit != "" && se.ResultRef == headCommit }); i >= 0 {
		merges = merges[:i+1]
	}
	if i := slices.IndexFunc(merges, func(se batchMerge) bool { return green != "" && se.ResultRef == green }); i >= 0 {
		merges = merges[i+1:]
	} else {
		merges = slices.DeleteFunc(slices.Clone(merges), func(se batchMerge) bool { return !se.UpdatedAt.After(greenAt) })
	}
	var named []string
	recent := merges[max(0, len(merges)-maxNamedMerges):]
	for _, se := range slices.Backward(recent) {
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
	var reported []string
	byItem := map[domain.ID][]string{}
	repairs := map[domain.ID][]string{}
	combined := false
	for _, probe := range probes {
		if probe.Result == domain.VerificationPass {
			continue
		}
		record := batchFailureRecord{CheckID: probe.CheckID, BatchFailure: BatchFailure{Reason: BatchUnconfirmed}}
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
		reported = append(reported, string(probe.CheckID))
		evidence.batchFailures = append(evidence.batchFailures, record)
		label := string(probe.CheckID)
		if len(record.Tests) > 0 {
			names := make([]string, 0, len(record.Tests))
			for _, test := range record.Tests {
				_, name, _ := strings.Cut(test, " ")
				names = append(names, name)
			}
			label += " (" + summarizeTestNames(names) + ")"
		}
		if record.DossierID == "" {
			line := fmt.Sprintf("%s: no merge identified because %s", label, record.Reason)
			if len(record.Diagnostics) > 0 {
				diagnostic, _ := capBytes(briefLines(record.Diagnostics[0]), failedTestMin)
				line += ": " + diagnostic
			} else if len(record.Tests) > 0 && len(record.Trials) > 0 {
				out, _, _ := readEvidence(c.checkBody(evidence.artifacts[record.Trials[0].Evidence]))
				tests, _ := failedTests(out.Stdout + "\n" + out.Stderr)
				for _, test := range tests {
					if slices.Contains(record.Tests, test.pkg+" "+test.name) && len(test.lines) > 0 {
						diagnostic, _ := capBytes(briefLines(test.lines[0]), failedTestMin)
						if diagnostic != "" {
							line += ": " + diagnostic
							break
						}
					}
				}
			}
			details = append(details, line)
			combined = true
			continue
		}
		d, err := c.tx.Dossier(c.ctx, record.DossierID)
		if err != nil {
			return "", err
		}
		line := fmt.Sprintf("%s failed at %s (%s)", label, cmp.Or(d.Handle.Handle, string(d.ID)), record.Culprit)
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

	if len(reported) == 0 && req.Outcome != domain.RunFailed {
		return "", nil
	}
	head := branch.Branch
	if headCommit != "" {
		head += " at " + headCommit[:12]
	}
	result := "no check result was reported"
	if len(reported) > 0 {
		slices.Sort(reported)
		result = strings.Join(reported, ", ") + " failed"
	}
	notice := fmt.Sprintf("batch suite is red on %s (%s) %s: %s; merges since its last green run: %s",
		path.Base(repo.Root), repo.ID, head, result, cmp.Or(strings.Join(named, ", "), "none"))
	if len(details) > 0 {
		notice += ". " + strings.Join(details, "; ")
	}
	if waves != "" {
		notice += ". " + waves
	}
	if combined {
		if err := c.tellBatchRed(run, recent, notice); err != nil {
			return "", err
		}
	}
	if run.ShortBatch() && combined {
		if err := c.wakeBatchFinding(run, recent, notice); err != nil {
			return "", err
		}
	}
	return notice, nil
}

// Anchor the combined finding to the newest confirmed item so one coordinator decides the repair.
func (c command) wakeBatchFinding(run domain.Run, merges []batchMerge, notice string) error {
	for _, se := range slices.Backward(merges) {
		d, err := c.tx.Dossier(c.ctx, se.DossierID)
		if err != nil {
			return err
		}
		if d.State != domain.DossierConfirmed {
			continue
		}
		refs := []string{"run:" + string(run.ID)}
		hash := domain.EvidenceSetHash(refs)
		f := domain.AuditFinding{
			ID: c.s.ids.NewID(), DossierID: d.ID, AuditorRunID: run.ID, State: domain.FindingOpen,
			Category: domain.AuditIntentDeviation, Severity: domain.SeverityP1, Addressee: d.Owner,
			ShardKey: "KR:" + string(d.KRID), PolicyPackVer: run.PolicyPackVer,
			EvidenceRefs: refs, EvidenceHash: hash, DedupeKey: domain.FindingDedupeKey(d.ID, domain.AuditIntentDeviation, hash),
			RecommendedAction: notice, CreatedAt: c.at,
		}
		ev := c.event(domain.EventFindingOpened, domain.EntityFinding, f.ID, &d.ID)
		if err := c.tx.InsertAuditFinding(c.ctx, f, ev); err != nil {
			return err
		}
		able, err := c.l2TakesFindings()
		if err != nil {
			return err
		}
		if ok, err := able(d); err != nil {
			return err
		} else if ok {
			return c.noteWakeTrigger(d, domain.WakeClosedFindings, f.Text())
		}
		return c.passOn(f, "L2 does not take it")
	}
	return nil
}

// batchCheckLabel names the tests from the original failure, even when the retry passed
// or had to run the entire command.
func batchCheckLabel(probe ProbeEvidence, out checkOutput) string {
	tests, _ := failedTests(out.Stdout + "\n" + out.Stderr)
	var names []string
	for _, test := range tests {
		if hasFailLine(test) {
			names = append(names, test.name)
		}
	}
	if len(names) == 0 {
		byPackage := plugin.GoTestFailures(plugin.RunCommandResult{Stdout: out.Stdout, Stderr: out.Stderr, ExitCode: out.ExitCode})
		for _, pkg := range slices.Sorted(maps.Keys(byPackage)) {
			names = append(names, byPackage[pkg]...)
		}
	}
	if len(names) == 0 && probe.BatchFailure != nil {
		for _, test := range probe.BatchFailure.Tests {
			if test != "" {
				names = append(names, test)
			}
		}
	}
	label := string(probe.CheckID)
	if len(names) > 0 {
		label += " (" + summarizeTestNames(names) + ")"
	}
	return label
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
		case BatchNoGreen, BatchHistoryLost, BatchAlreadyRed, BatchFlaky, BatchCannotRun, BatchUnconfirmed, BatchParentRed:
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
	at, green, known, _, err := c.batchHistory(branch, run.ShortBatch())
	if err != nil {
		return brief, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(brief), &fields); err != nil {
		return "", err
	}
	if run.ShortBatch() {
		merges, err := c.branchMerges()
		if err != nil {
			return "", err
		}
		landed, err := c.batchLandings(merges[branch], time.Time{})
		if err != nil {
			return "", err
		}
		landed = slices.DeleteFunc(landed, func(se batchMerge) bool { return !domain.ValidOID(se.ResultRef) })
		if len(landed) == 0 {
			return brief, nil
		}
		var bases []string
		if domain.ValidOID(green) {
			bases = append(bases, green)
		}
		i := slices.IndexFunc(landed, func(se batchMerge) bool { return green != "" && se.ResultRef == green })
		if i == len(landed)-1 {
			for j, se := range slices.Backward(landed) {
				if se.goBase != "" {
					i = j - 1
					break
				}
			}
		}
		for _, se := range landed[i+1:] {
			if se.goBase != "" {
				bases = append(bases, se.goBase)
			}
		}
		fields["batch_head"], _ = json.Marshal(landed[len(landed)-1].ResultRef)
		fields["batch_bases"], _ = json.Marshal(bases)
	}
	if run.RepairBatch() {
		_, policy, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		fields["checks"], _ = json.Marshal(batchRepairChecks(policy.VerifierScripts, known))
	}
	if len(known) > 0 {
		fields["batch_known_tests"], _ = json.Marshal(known)
	}
	if domain.ValidOID(green) {
		merges, err := c.branchMerges()
		if err != nil {
			return "", err
		}
		pending, err := c.batchLandings(merges[branch], at)
		if err != nil {
			return "", err
		}
		var commits []string
		for _, se := range pending {
			if domain.ValidOID(se.ResultRef) {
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
func (c command) batchFailureKeys(failure batchFailureRecord) []string {
	if len(failure.Tests) > 0 {
		return failure.Tests
	}
	diagnostics := failure.Diagnostics
	if len(diagnostics) == 0 && len(failure.Trials) > 0 && failure.Trials[0].Evidence != "" {
		artifact, _ := c.tx.Artifact(c.ctx, failure.Trials[0].Evidence)
		out, _, _ := readEvidence(c.checkBody(artifact))
		var names []string
		for pkg, tests := range plugin.GoTestFailures(plugin.RunCommandResult{Stdout: out.Stdout, Stderr: out.Stderr, ExitCode: out.ExitCode}) {
			for _, test := range tests {
				names = append(names, pkg+" "+test)
			}
		}
		if len(names) > 0 {
			return names
		}
		if len(diagnostics) == 0 {
			diagnostics = plugin.GoCompilerDiagnostics(out.Stderr + "\n" + out.Stdout)
		}
	}
	var keys []string
	for _, line := range diagnostics {
		if plugin.GoSourceErrorLine.MatchString(line) || strings.HasPrefix(line, "go: ") {
			keys = append(keys, "# "+line)
		} else if test, rest, ok := strings.Cut(line, " ("); ok {
			if pkg, _, ok := strings.Cut(rest, ")"); ok {
				keys = append(keys, pkg+" "+test)
			}
		}
	}
	if len(keys) == 0 {
		return []string{""}
	}
	return keys
}

// batchHistory replays failure reports and observations since the last green full suite.
// With includeShort, a green short pass also moves the baseline but clears no failures.
func (c command) batchHistory(branch domain.RepoBranch, includeShort bool) (time.Time, string, map[domain.ID][]string, map[domain.ID]bool, error) {
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return time.Time{}, "", nil, nil, err
	}
	batches := map[domain.ID]domain.Run{}
	var completed []domain.Run
	for _, run := range runs {
		if run.BatchSuite() == branch && run.Outcome != nil && run.LeasedAt != nil &&
			(*run.Outcome == domain.RunSucceeded || *run.Outcome == domain.RunFailed) {
			batches[run.ID] = run
			completed = append(completed, run)
		}
	}
	rows, err := c.runReceipts(completed)
	if err != nil {
		return time.Time{}, "", nil, nil, err
	}
	var at time.Time
	var green string
	known := make(map[domain.ID][]string)
	items := make(map[domain.ID]bool)
	for _, row := range rows {
		run, ok := batches[row.EntityID]
		if !ok {
			continue
		}
		head, failures := batchResult(row)
		if (includeShort || !run.ShortBatch()) && !run.RepairBatch() && batchPassed(run, row, head) {
			at, green = *run.LeasedAt, head
			if !run.ShortBatch() {
				clear(known)
				clear(items)
				continue
			}
		}
		for _, change := range row.Detail.Changes {
			if change.Field != batchPassesField {
				continue
			}
			var passes map[domain.ID][]string
			_ = json.Unmarshal(change.After, &passes)
			for check, keys := range known {
				known[check] = slices.DeleteFunc(keys, func(key string) bool {
					return BatchFailureKnown(passes, check, key)
				})
				if len(known[check]) == 0 {
					delete(known, check)
				}
			}
		}
		for _, failure := range failures {
			if failure.DossierID != "" {
				items[failure.DossierID] = true
			}
			if len(failure.Trials) > 0 && failure.Trials[0].Result == domain.VerificationFail {
				for _, key := range c.batchFailureKeys(failure) {
					if !slices.Contains(known[failure.CheckID], key) {
						known[failure.CheckID] = append(known[failure.CheckID], key)
					}
				}
			}
		}
	}
	return at, green, known, items, nil
}

// allPassed reports whether passes covers every known failure.
func allPassed(known, passes map[domain.ID][]string) bool {
	for check, keys := range known {
		if slices.ContainsFunc(keys, func(key string) bool { return !BatchFailureKnown(passes, check, key) }) {
			return false
		}
	}
	return true
}

func batchRedBranch(branch domain.RepoBranch) string {
	return string(branch.RepoID) + ":" + branch.Branch + ":"
}

// tellBatchRed tells each owner of the merges in question once about a failure without a named item.
// It asks nobody for a repair: the finding or the report about the branch does.
func (c command) tellBatchRed(run domain.Run, merges []batchMerge, notice string) error {
	items := map[domain.ID][]domain.ID{}
	for _, se := range merges {
		d, err := c.tx.Dossier(c.ctx, se.DossierID)
		if err != nil {
			return err
		}
		items[d.Owner] = append(items[d.Owner], d.ID)
	}
	for _, owner := range slices.Sorted(maps.Keys(items)) {
		if err := c.tell(noticeBatchRed+":"+batchRedBranch(run.BatchSuite())+string(run.ID)+":"+string(owner), owner,
			"One of your merges may have broken the branch. This is for your information, the repair is assigned separately: "+notice,
			domain.OrderedIDs(items[owner])...); err != nil {
			return err
		}
	}
	return nil
}

func (c command) tellBatchGreen(run domain.Run, head string, items map[domain.ID]bool) error {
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
