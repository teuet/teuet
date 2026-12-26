package observer

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

func (g *gitObserver) Scan(ctx context.Context, repo domain.Repository) (Scan, error) {
	root, err := g.registeredRoot(ctx, repo.Root)
	if err != nil {
		return Scan{}, err
	}
	refs, err := branchTips(ctx, root)
	if err != nil {
		return Scan{}, err
	}
	head, detached, err := primaryHead(ctx, root, refs)
	if err != nil {
		return Scan{}, err
	}
	if head != "" {
		refs["HEAD"] = head
	}

	tips := make([]domain.GitTip, 0, len(refs))
	for ref, oid := range refs {
		tips = append(tips, domain.GitTip{Ref: ref, OID: oid})
	}
	slices.SortFunc(tips, func(a, b domain.GitTip) int { return strings.Compare(a.Ref, b.Ref) })

	current := make([]string, 0, len(tips))
	for _, tip := range tips {
		current = append(current, tip.OID)
	}
	previous := make([]string, 0, len(repo.RefTips))
	for _, tip := range repo.RefTips {
		if !domain.ValidOID(tip.OID) {
			return Scan{}, errors.New("Git checkpoint contains an invalid commit ID")
		}
		previous = append(previous, tip.OID)
	}
	previous = sortedUnique(previous)
	current = sortedUnique(current)
	if len(current) > 0 && slices.ContainsFunc(previous, func(oid string) bool { return len(oid) != len(current[0]) }) {
		// A checkpoint from another object format cannot be used as revision input.
		previous = nil
	}

	oids, err := revList(ctx, root, current, previous)
	if err != nil && len(previous) > 0 && ctx.Err() == nil {
		// The checkpoint can reference objects pruned since the previous scan.
		// A full walk lets L0 deduplicate sightings against its durable ledger.
		previous = nil
		oids, err = revList(ctx, root, current, previous)
	}
	if err != nil {
		return Scan{}, err
	}
	ancestry, candidates, err := evaluateBindings(ctx, root, refs, repo.Bindings, previous, len(oids) > 0)
	if err != nil {
		return Scan{}, err
	}
	result := Scan{
		RepoID:   repo.ID,
		BaseRev:  repo.Rev,
		Tips:     tips,
		Commits:  make([]Commit, 0, len(oids)),
		Bindings: ancestry,
	}
	if len(oids) == 0 {
		return result, nil
	}

	commitRefs, err := observedRefs(ctx, root, tips, oids, previous, detached)
	if err != nil {
		return Scan{}, err
	}
	var commitTimes map[string]time.Time
	if repo.LastScanAt == nil && repo.RetroSince != nil {
		commitTimes, err = commitTimestamps(ctx, root, current, previous)
		if err != nil {
			return Scan{}, err
		}
	}
	if err := os.MkdirAll(g.casRoot, 0o700); err != nil {
		return Scan{}, err
	}
	for _, oid := range oids {
		if err := ctx.Err(); err != nil {
			return Scan{}, err
		}
		artifact, err := g.writeEnvelope(oid)
		if err != nil {
			return Scan{}, err
		}
		candidateRefs := candidates[oid]
		if candidateRefs == nil {
			candidateRefs = []string{}
		}
		committedAt, known := commitTimes[oid]
		result.Commits = append(result.Commits, Commit{
			OID:           oid,
			Ref:           commitRefs[oid],
			Artifact:      artifact,
			CandidateRefs: candidateRefs,
			Baseline:      repo.RetroSince != nil && known && committedAt.Before(*repo.RetroSince),
		})
	}
	if err := cas.SyncDir(g.casRoot); err != nil {
		return Scan{}, err
	}
	if err := ctx.Err(); err != nil {
		return Scan{}, err
	}
	return result, nil
}

func observedRefs(ctx context.Context, root string, tips []domain.GitTip, oids, previous []string, detached bool) (map[string]string, error) {
	ordinary := make([]domain.GitTip, 0, len(tips))
	var fleet []domain.GitTip
	var head *domain.GitTip
	for i := range tips {
		tip := &tips[i]
		switch {
		case tip.Ref == "HEAD":
			// A symbolic HEAD is an alias of a branch we already have.
			if detached {
				head = tip
			}
		case domain.IsFleetBranch(tip.Ref):
			fleet = append(fleet, *tip)
		default:
			ordinary = append(ordinary, *tip)
		}
	}
	if head != nil {
		ordinary = append(ordinary, *head)
	}

	refs := make(map[string]string, len(oids))
	unassigned := make(map[string]struct{}, len(oids))
	for _, oid := range oids {
		unassigned[oid] = struct{}{}
	}
	// Exhaust ordinary reachability before attributing any commit to a fleet ref.
	for _, group := range [][]domain.GitTip{ordinary, fleet} {
		for _, tip := range group {
			if _, ok := unassigned[tip.OID]; ok {
				refs[tip.OID] = tip.Ref
				delete(unassigned, tip.OID)
			}
		}
		for _, tip := range group {
			if len(unassigned) == 0 {
				return refs, nil
			}
			if _, scanned := slices.BinarySearch(previous, tip.OID); scanned {
				continue
			}
			reachable, err := revList(ctx, root, []string{tip.OID}, previous)
			if err != nil {
				return nil, err
			}
			for _, oid := range reachable {
				if _, ok := unassigned[oid]; ok {
					refs[oid] = tip.Ref
					delete(unassigned, oid)
				}
			}
		}
	}
	return refs, nil
}

func evaluateBindings(ctx context.Context, root string, tips map[string]string, bindings []domain.RefBinding, previous []string, collectCandidates bool) ([]BindingAncestry, map[string][]string, error) {
	sorted := slices.Clone(bindings)
	slices.SortFunc(sorted, func(a, b domain.RefBinding) int { return strings.Compare(a.Ref, b.Ref) })
	ancestry := make([]BindingAncestry, 0, len(sorted))
	candidates := make(map[string][]string)
	for _, binding := range sorted {
		tip := tips[binding.Ref]
		if binding.BaseOID != "" && !domain.ValidOID(binding.BaseOID) {
			return nil, nil, errors.New("Git binding contains an invalid anchor ID")
		}
		valid := true
		if binding.BaseOID != "" {
			if tip == "" {
				valid = false
			} else if tip != binding.BaseOID {
				var err error
				valid, err = ancestor(ctx, root, binding.BaseOID, tip)
				if err != nil {
					return nil, nil, err
				}
			}
		}
		ancestry = append(ancestry, BindingAncestry{
			Ref:              binding.Ref,
			BaseOID:          binding.BaseOID,
			TipOID:           tip,
			AnchorIsAncestor: valid,
		})
		if !collectCandidates || !valid || binding.Suspended() || tip == "" || tip == binding.BaseOID {
			continue
		}
		excluded := previous
		if binding.BaseOID != "" {
			excluded = append(slices.Clone(previous), binding.BaseOID)
		}
		oids, err := revList(ctx, root, []string{tip}, excluded)
		if err != nil {
			return nil, nil, err
		}
		for _, oid := range oids {
			candidates[oid] = append(candidates[oid], binding.Ref)
		}
	}
	for oid, refs := range candidates {
		candidates[oid] = sortedUnique(refs)
	}
	return ancestry, candidates, nil
}

func ancestor(ctx context.Context, root, base, tip string) (bool, error) {
	if len(base) != len(tip) {
		return false, nil
	}
	_, err := runGit(ctx, root, "", "merge-base", "--is-ancestor", base, tip)
	if err == nil {
		return true, nil
	}
	if gitExited(err, 1) {
		return false, nil
	}
	// A pruned anchor also makes the binding ineligible. Propagate other
	// failures instead of reporting an unknown ancestry result as false.
	oid, lookupErr := resolveCommit(ctx, root, base)
	if gitExited(lookupErr, 1) || (lookupErr == nil && oid != base) {
		return false, nil
	}
	if lookupErr != nil {
		return false, lookupErr
	}
	return false, err
}

func revList(ctx context.Context, root string, include, exclude []string) ([]string, error) {
	out, err := runRevList(ctx, root, include, exclude)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return []string{}, nil
	}
	oids := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for _, oid := range oids {
		if !domain.ValidOID(oid) {
			return nil, errors.New("Git returned an invalid commit ID")
		}
	}
	return sortedUnique(oids), nil
}

func commitTimestamps(ctx context.Context, root string, include, exclude []string) (map[string]time.Time, error) {
	out, err := runRevList(ctx, root, include, exclude, "--format=%ct")
	if err != nil {
		return nil, err
	}
	times := make(map[string]time.Time)
	if out == "" {
		return times, nil
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines)%2 != 0 {
		return nil, errors.New("Git returned unexpected commit timestamp output")
	}
	for i := 0; i < len(lines); i += 2 {
		oid, ok := strings.CutPrefix(lines[i], "commit ")
		if !ok || !domain.ValidOID(oid) {
			return nil, errors.New("Git returned an invalid commit header")
		}
		sec, err := strconv.ParseInt(lines[i+1], 10, 64)
		if err != nil {
			return nil, errors.New("Git returned an invalid commit timestamp")
		}
		times[oid] = time.Unix(sec, 0).UTC()
	}
	return times, nil
}

func runRevList(ctx context.Context, root string, include, exclude []string, options ...string) (string, error) {
	if len(include) == 0 {
		return "", ctx.Err()
	}
	var input strings.Builder
	for _, oid := range include {
		input.WriteString(oid)
		input.WriteByte('\n')
	}
	for _, oid := range exclude {
		input.WriteByte('^')
		input.WriteString(oid)
		input.WriteByte('\n')
	}
	args := append([]string{"rev-list"}, options...)
	return runGit(ctx, root, input.String(), append(args, "--stdin")...)
}

func sortedUnique(values []string) []string {
	slices.Sort(values)
	return slices.Compact(values)
}
