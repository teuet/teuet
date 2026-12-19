package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// BatchSuitePolicy bounds how often the node runs the full suite on main's head
// instead of once per merge (SPEC §4, requirement 3: verification that scales).
type BatchSuitePolicy struct {
	// MergeThreshold triggers a batch-suite run once this many merges have landed
	// since the last one.
	MergeThreshold int
	// IdleWindow triggers a batch-suite run once this long has passed since the
	// last merge, provided at least one merge is still unverified by a batch run.
	IdleWindow time.Duration
}

// DefaultBatchSuitePolicy is the policy absent an override: 5 merges, or 15 minutes
// idle with at least one merge pending (SPEC §4, requirement 3).
var DefaultBatchSuitePolicy = BatchSuitePolicy{MergeThreshold: 5, IdleWindow: 15 * time.Minute}

// batchSuiteState is the node's own soft counters for the batch-suite decision: not
// ledger truth (K3 governs dossier mutations, not this throttle), restart-safe by
// degrading to the idle trigger, same class as service.retentionHour.
type batchSuiteState struct {
	mergesSinceLast int
	lastMergeAt     time.Time
}

// BatchSuiteDue reports whether a batch-suite run is due: the merge threshold has
// been reached, or at least one merge has landed and the idle window has elapsed
// since the last one (SPEC §4, requirement 3).
func BatchSuiteDue(state batchSuiteState, now time.Time, policy BatchSuitePolicy) bool {
	if state.mergesSinceLast <= 0 {
		return false
	}
	if policy.MergeThreshold > 0 && state.mergesSinceLast >= policy.MergeThreshold {
		return true
	}
	return policy.IdleWindow > 0 && !now.Before(state.lastMergeAt.Add(policy.IdleWindow))
}

// recordMergeCompletion bumps this node's batch-suite counters after a merge
// publishes successfully. It is called outside any store transaction (K3 does not
// apply: this is a throttle, never ledger state), so a crash between a merge
// publishing and this call only delays the next batch-suite run, it never loses one
// permanently -- the idle trigger still fires once the next merge lands.
func (s *service) recordMergeCompletion(now time.Time) {
	s.batchSuiteMu.Lock()
	defer s.batchSuiteMu.Unlock()
	s.batchSuite.mergesSinceLast++
	s.batchSuite.lastMergeAt = now
}

// resetBatchSuiteCounters clears the counters once a batch-suite run has been
// dispatched for the current batch, so the same batch does not re-trigger another
// one while its run is still outstanding.
func (s *service) resetBatchSuiteCounters() {
	s.batchSuiteMu.Lock()
	defer s.batchSuiteMu.Unlock()
	s.batchSuite = batchSuiteState{}
}

func (s *service) batchSuiteSnapshot() batchSuiteState {
	s.batchSuiteMu.Lock()
	defer s.batchSuiteMu.Unlock()
	return s.batchSuite
}

// sweepBatchSuite enqueues one batch-suite run (an ordinary verifier run targeting
// main instead of a dossier delivery -- no new run kind) once BatchSuiteDue reports
// the batch is due, and resets the counters so the same batch does not re-trigger a
// second one while this run is outstanding (SPEC §4, requirement 3).
func (c command) sweepBatchSuite() error {
	if c.s.cfg.Dispatch == nil {
		return nil
	}
	if !BatchSuiteDue(c.s.batchSuiteSnapshot(), c.at, DefaultBatchSuitePolicy) {
		return nil
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.DossierID == nil && r.Role == domain.RunVerifier && r.EndedAt == nil {
			return nil // a batch-suite run is already outstanding
		}
	}
	// The batch suite runs the team's verifier scripts; with none there is nothing to
	// run, and an empty-check verifier run would only fail on the node.
	_, policy, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if len(policy.VerifierScripts) == 0 {
		c.s.resetBatchSuiteCounters()
		return nil
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	if _, err := c.s.cfg.Dispatch.Enqueue(c.ctx, c.tx, dispatch.EnqueueRequest{
		Role: domain.RunVerifier, Pools: pools, Now: c.at,
		Provenance: domain.RunFromScheduled, TriggerKind: "batch_suite",
	}); err != nil {
		return err
	}
	c.s.resetBatchSuiteCounters()
	return nil
}

// notifyBatchSuiteResult pushes a secondary-channel notice when a batch-suite run's
// probes show a failing check (SPEC §4, requirement 3: main never stays red
// silently). A batch-suite run is not tied to any one dossier, so there is no owner
// to address an inbox Ask or alert to; the team-wide notifier is the channel that
// fits without inventing one. A green result (or no notifier configured) stays quiet.
func (s *service) notifyBatchSuiteResult(ctx context.Context, probes []ProbeEvidence) {
	if s.cfg.Notifier == nil {
		return
	}
	var failed []string
	for _, p := range probes {
		if p.Result != domain.VerificationPass {
			failed = append(failed, string(p.CheckID))
		}
	}
	if len(failed) == 0 {
		return
	}
	slices.Sort(failed)
	text := fmt.Sprintf("batch suite is red on main: %s failed", strings.Join(failed, ", "))
	_, _, _ = s.cfg.Notifier(ctx, domain.InboxP1, text)
}

// BisectCulprit finds the earliest commit, among commits ordered oldest to newest,
// where probe switches from green to red (SPEC §4, requirement 3). It assumes the
// run is monotonic (every commit before the culprit is green, the culprit and every
// commit after it are red), the shape a single-culprit regression has; it does not
// detect or recover from a non-monotonic run. probe is called O(log n) times via
// binary search, never once per commit, so finding the culprit in a batch of n merges
// costs O(log n) suite runs instead of n. K2: the search itself makes no decision
// beyond interpreting probe's deterministic answers -- probe is where the node
// actually builds and tests a commit; this function never does so itself.
func BisectCulprit(commits []string, probe func(commit string) (green bool, err error)) (string, error) {
	if len(commits) == 0 {
		return "", fmt.Errorf("bisect requires at least one commit")
	}
	lo, hi := 0, len(commits)-1
	// Invariant: commits[lo-1] (if any) is known green, commits[hi] is red (or still
	// unconfirmed on the first iteration, where lo==hi==len-1).
	for lo < hi {
		mid := lo + (hi-lo)/2
		green, err := probe(commits[mid])
		if err != nil {
			return "", fmt.Errorf("probe commit %s: %w", commits[mid], err)
		}
		if green {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	green, err := probe(commits[lo])
	if err != nil {
		return "", fmt.Errorf("probe commit %s: %w", commits[lo], err)
	}
	if green {
		return "", fmt.Errorf("no culprit: commit %s is green", commits[lo])
	}
	return commits[lo], nil
}
