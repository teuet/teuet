package merge

import (
	"context"
	"errors"
	"slices"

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
	Check    domain.Check
	Result   domain.VerificationResult
	Evidence domain.Hash `json:",omitempty"`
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
}

// CheckBatch checks the candidates in queue order on a snapshot of the target.
// finish runs while the checked commit is still reachable. It can publish that
// commit using BaseOID as the expected old value.
func CheckBatch(ctx context.Context, git Git, root string, batch Batch,
	verify func(context.Context, string, string, []Candidate, func() error) (string, []BatchCheck, error),
	finish func(BatchResult) error,
) error {
	if !validRef(batch.TargetRef) || IsFleetBranch(batch.TargetRef) {
		return ErrInvalidRef
	}
	base, err := git.FetchRef(ctx, root, batch.TargetRef)
	if err != nil {
		return err
	}
	if base == "" {
		return errEmptyTip
	}
	result := BatchResult{BaseOID: base, Commit: base}
	checkBase := func() error {
		var current string
		var err error
		if shared, ok := SharedTargetFrom(ctx); ok {
			current, err = sharedBranchHead(ctx, root, shared)
		} else {
			current, err = git.FetchRef(ctx, root, batch.TargetRef)
		}
		if err != nil {
			return err
		}
		if current != base {
			result.MovedTo = current
			return ErrStaleBase
		}
		return nil
	}
	for _, candidate := range batch.Candidates {
		result.Members = append(result.Members, candidate.DossierID)
	}
	var accepted []Candidate
	var kept string
	defer func() {
		if kept != "" {
			_ = git.DeleteTempRef(ctx, root, kept)
		}
	}()
	var check func([]Candidate) error
	check = func(pending []Candidate) error {
		if err := checkBase(); err != nil {
			return err
		}
		temp, err := createCandidateRef(ctx, git, root, batch.TargetRef, result.Commit)
		if err != nil {
			return err
		}
		defer func() {
			if temp != kept {
				_ = git.DeleteTempRef(ctx, root, temp)
			}
		}()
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
		if err != nil || len(checks) == 0 || !domain.ValidOID(tree) || slices.ContainsFunc(checks, func(c BatchCheck) bool {
			return c.Result != domain.VerificationPass && c.Result != domain.VerificationFail
		}) {
			result.Unavailable = true
			return nil
		}
		if !slices.ContainsFunc(checks, func(c BatchCheck) bool { return c.Result == domain.VerificationFail }) {
			if kept != "" {
				_ = git.DeleteTempRef(ctx, root, kept)
			}
			kept, accepted = temp, members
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
	err = check(batch.Candidates)
	if err == nil {
		err = checkBase()
	}
	if err != nil && !errors.Is(err, ErrStaleBase) {
		return err
	}
	if result.MovedTo == "" {
		if result.Unavailable {
			result.Commit, result.Tree, result.Accepted = base, "", nil
		}
		err = finish(result)
		if !errors.Is(err, ErrStaleBase) || !errors.Is(checkBase(), ErrStaleBase) {
			return err
		}
	}
	result.Commit, result.Tree = base, ""
	result.Accepted, result.Conflicts, result.Failed = nil, nil, nil
	return finish(result)
}
