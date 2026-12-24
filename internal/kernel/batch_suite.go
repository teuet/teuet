package kernel

import (
	"cmp"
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
	target, _, _ := strings.Cut(se.Target, "@")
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
	if c.s.cfg.Dispatch == nil {
		return nil
	}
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

// maxNamedMerges bounds the merges a red batch run names.
const maxNamedMerges = 20

// notifyBatchSuiteResult tells the team's notifier which checks failed on which branch, and the
// merges since its last green run. A green result stays quiet.
func (c command) notifyBatchSuiteResult(run domain.Run, probes []ProbeEvidence) error {
	failed := failedChecks(probes)
	branch := run.BatchSuite()
	if c.s.cfg.Notifier == nil || len(failed) == 0 || branch.RepoID == "" {
		return nil
	}
	repo, err := c.tx.Repository(c.ctx, branch.RepoID)
	if err != nil {
		return err
	}
	green, err := c.lastGreenBatch(branch)
	if err != nil {
		return err
	}
	merges, err := c.branchMerges()
	if err != nil {
		return err
	}
	var named []string
	for _, se := range slices.Backward(merges[branch]) {
		if !se.UpdatedAt.After(green) {
			break
		}
		d, err := c.tx.Dossier(c.ctx, se.DossierID)
		if err != nil {
			return err
		}
		name := cmp.Or(d.Handle.Handle, string(d.ID))
		if domain.ValidOID(se.ResultRef) {
			name += " (" + se.ResultRef[:12] + ")"
		}
		named = append(named, name)
	}
	if more := len(named) - maxNamedMerges; more > 0 {
		named = append(named[:maxNamedMerges], fmt.Sprintf("%d older", more))
	}
	head := branch.Branch
	if oid := probes[0].TestedCommit; domain.ValidOID(oid) {
		head += " at " + oid[:12]
	}
	_, _, _ = c.s.cfg.Notifier(c.ctx, domain.InboxP1, fmt.Sprintf("batch suite is red on %s (%s) %s: %s failed; merges since its last green run: %s",
		path.Base(repo.Root), repo.ID, head, strings.Join(failed, ", "), cmp.Or(strings.Join(named, ", "), "none")))
	return nil
}

// lastGreenBatch returns when the last batch run of branch that passed was leased, or zero.
func (c command) lastGreenBatch(branch domain.RepoBranch) (time.Time, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return time.Time{}, err
	}
	red := map[domain.ID]bool{}
	for _, row := range rows {
		red[row.EntityID] = slices.ContainsFunc(row.Detail.Changes, func(ch domain.FieldChange) bool { return ch.Field == failedChecksField })
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	var green time.Time
	for _, run := range runs {
		if run.BatchSuite() == branch && run.Outcome != nil && *run.Outcome == domain.RunSucceeded && !red[run.ID] &&
			run.LeasedAt != nil && run.LeasedAt.After(green) {
			green = *run.LeasedAt
		}
	}
	return green, nil
}
