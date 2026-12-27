package merge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// BatchAttempt records the members, commit and results of one checked candidate.
type BatchAttempt struct {
	Members []domain.ID
	Commit  string
	Tree    string
	Checks  []BatchCheck
}

type BatchCheck struct {
	Check        domain.Check
	Result       domain.VerificationResult
	Execution    *domain.CheckExecution `json:",omitempty"`
	Evidence     domain.Hash            `json:",omitempty"`
	BrokenOnBase []string               `json:",omitempty"`
}

// FailureReason names the command outcome and its acceptance receipt.
func (c BatchCheck) FailureReason() string {
	end := "outcome unavailable"
	if e := c.Execution; e != nil {
		end = fmt.Sprintf("exit code %d", e.ExitCode)
		if e.TimeLimit > 0 {
			end = "time limit " + e.TimeLimit.Round(time.Millisecond).String()
		}
		end += " after " + e.Duration.Round(time.Millisecond).String()
	}
	ref := "output could not be stored"
	if c.Evidence != "" {
		ref = "cas:sha256:" + string(c.Evidence)
	}
	return fmt.Sprintf("%s: %s (%s)", c.Check.ID, end, ref)
}

// FailedAttempt returns the isolated attempt that sent member back.
func (r BatchResult) FailedAttempt(member domain.ID) *BatchAttempt {
	if r.Unavailable || r.MovedTo != "" || !slices.Contains(r.Failed, member) {
		return nil
	}
	for i := len(r.Attempts) - 1; i >= 0; i-- {
		attempt := &r.Attempts[i]
		if len(attempt.Members) > 0 && attempt.Members[len(attempt.Members)-1] == member {
			return attempt
		}
	}
	return nil
}

// BatchReplay records the publication built after the checked base advanced.
type BatchReplay struct {
	BaseOID string
	Commit  string
	Tree    string
	Commits []string
	Reason  string
}

type BatchResult struct {
	TargetRef   string `json:",omitempty"`
	Members     []domain.ID
	BaseOID     string
	MovedTo     string `json:",omitempty"`
	Commit      string
	Tree        string
	Accepted    []domain.ID
	Conflicts   []domain.ID
	Failed      []domain.ID
	Unavailable bool
	Attempts    []BatchAttempt
	Replay      *BatchReplay `json:",omitempty"`
}

// Publication returns the ref update covered by the checked result.
func (r BatchResult) Publication() (base, commit, tree string) {
	if r.Replay != nil {
		return r.Replay.BaseOID, r.Replay.Commit, r.Replay.Tree
	}
	return r.BaseOID, r.Commit, r.Tree
}

// CheckBatch checks a snapshot in queue order. unaffected returns the reason a
// move preserves an attempt's checks, or an empty string when it cannot tell.
func CheckBatch(ctx context.Context, git Git, root string, batch Batch,
	verify func(context.Context, string, string, []Candidate, func() error) (string, []BatchCheck, error),
	unaffected func(context.Context, string, string, string, []Candidate) string,
	finish func(BatchResult) error,
) error {
	if !validRef(batch.TargetRef) || IsFleetBranch(batch.TargetRef) {
		return ErrInvalidRef
	}
	fetch := func() (string, error) { return git.FetchRef(ctx, root, batch.TargetRef) }
	base, err := fetch()
	if err != nil {
		return err
	}
	if base == "" {
		return errEmptyTip
	}
	result := BatchResult{BaseOID: base, Commit: base}
	tip, reason := base, ""
	var scopes []func(string) string
	judged := 0
	readTip := func() (string, error) {
		if shared, ok := SharedTargetFrom(ctx); ok {
			current, err := sharedBranchHead(ctx, root, shared)
			if err != nil || current == tip {
				return current, err
			}
		}
		return fetch()
	}
	checkBase := func() error {
		current, err := readTip()
		if err != nil {
			return err
		}
		if current != tip {
			tip, judged = current, 0
			if tip != base {
				if _, err := RunGit(ctx, root, "merge-base", "--is-ancestor", base, tip); err != nil {
					return ErrStaleBase
				}
			}
		}
		if tip != base {
			for ; judged < len(scopes); judged++ {
				reason = scopes[judged](tip)
				if reason == "" {
					return ErrStaleBase
				}
			}
		}
		return nil
	}
	for _, candidate := range batch.Candidates {
		result.Members = append(result.Members, candidate.DossierID)
	}
	var accepted []Candidate
	var refs []string
	defer func() {
		for _, ref := range refs {
			_ = git.DeleteTempRef(context.WithoutCancel(ctx), root, ref)
		}
	}()
	newRef := func(oid string) (string, error) {
		ref, err := createCandidateRef(ctx, git, root, batch.TargetRef, oid)
		if err == nil {
			refs = append(refs, ref)
		}
		return ref, err
	}
	var check func([]Candidate) error
	check = func(pending []Candidate) error {
		temp, err := newRef(result.Commit)
		if err != nil {
			return err
		}
		oid := result.Commit
		var applied []Candidate
		for _, candidate := range pending {
			if !acceptableSource(candidate) || candidate.TargetRef != batch.TargetRef {
				return ErrInvalidRef
			}
			next, err := applyCandidate(ctx, git, root, temp, candidate)
			if errors.Is(err, ErrApplyFailed) {
				result.Conflicts = append(result.Conflicts, candidate.DossierID)
				continue
			}
			if errors.Is(err, ErrEnvironment) {
				// An unavailable checkout can use individual verifier routing.
				result.Unavailable = true
				return nil
			}
			if err != nil {
				return err
			}
			oid = next
			applied = append(applied, candidate)
		}
		if len(applied) == 0 {
			return nil
		}
		members := slices.Concat(accepted, applied)
		scopes = append(scopes, func(current string) string {
			return unaffected(ctx, temp, base, current, members)
		})
		if err := checkBase(); err != nil {
			return err
		}
		tree, checks, err := verify(ctx, temp, base, members, checkBase)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ids := make([]domain.ID, 0, len(members))
		for _, member := range members {
			ids = append(ids, member.DossierID)
		}
		result.Attempts = append(result.Attempts, BatchAttempt{Members: ids, Commit: oid, Tree: tree, Checks: checks})
		if errors.Is(err, ErrStaleBase) {
			return err
		}
		if err != nil || !domain.ValidOID(tree) || slices.ContainsFunc(checks, func(c BatchCheck) bool {
			return c.Result != domain.VerificationPass && c.Result != domain.VerificationFail
		}) {
			result.Unavailable = true
			return nil
		}
		if !slices.ContainsFunc(checks, func(c BatchCheck) bool { return c.Result == domain.VerificationFail }) {
			accepted = members
			result.Commit, result.Tree, result.Accepted = oid, tree, ids
			return nil
		}
		if len(applied) == 1 {
			result.Failed = append(result.Failed, applied[0].DossierID)
			return nil
		}
		// As in the original merge planner, search the prefix first. The suffix
		// is then checked together with the prefix that passed.
		mid := len(applied) / 2
		if err := check(applied[:mid]); err != nil {
			return err
		}
		if result.Unavailable {
			return nil
		}
		return check(applied[mid:])
	}
	stop := func(current string) error {
		stopped := BatchResult{Members: result.Members, BaseOID: base, Commit: base, MovedTo: current, Attempts: result.Attempts}
		return finish(stopped)
	}
	if err := check(batch.Candidates); err != nil {
		if errors.Is(err, ErrStaleBase) {
			return stop(tip)
		}
		return err
	}
	if result.Unavailable {
		result.Commit, result.Tree, result.Accepted = base, "", nil
	}
	for attempt := 0; ; attempt++ {
		if err := checkBase(); err != nil {
			if errors.Is(err, ErrStaleBase) {
				return stop(tip)
			}
			return err
		}
		publication := result
		if tip != base {
			if result.Unavailable || reason == "" {
				return stop(tip)
			}
			replayed, err := replayBatch(ctx, git, root, tip, base, reason, accepted, newRef)
			if errors.Is(err, ErrApplyFailed) {
				return stop(tip)
			}
			if err != nil {
				return err
			}
			publication.Replay = replayed
		}
		err := finish(publication)
		if !errors.Is(err, ErrStaleBase) {
			return err
		}
		publishedBase := tip
		moveErr := checkBase()
		if tip == publishedBase || tip == base {
			return errors.Join(err, moveErr)
		}
		// Release the stale grant before another guarded update can be authorized.
		if err := stop(tip); !errors.Is(err, ErrStaleBase) || moveErr != nil || attempt == maxAutoRebase {
			return err
		}
	}
}

func replayBatch(ctx context.Context, git Git, root, tip, base, reason string, accepted []Candidate,
	newRef func(string) (string, error),
) (*BatchReplay, error) {
	commits, err := RunGit(ctx, root, "rev-list", "--reverse", "--topo-order", base+".."+tip)
	if err != nil {
		return nil, err
	}
	result := &BatchReplay{BaseOID: tip, Commit: tip, Commits: strings.Fields(commits), Reason: reason}
	if len(accepted) == 0 {
		return result, nil
	}
	temp, err := newRef(tip)
	if err != nil {
		return nil, err
	}
	for _, candidate := range accepted {
		result.Commit, err = applyCandidate(ctx, git, root, temp, candidate)
		if err != nil {
			return nil, err
		}
	}
	result.Tree, err = resolveRef(ctx, root, temp+"^{tree}")
	return result, err
}
