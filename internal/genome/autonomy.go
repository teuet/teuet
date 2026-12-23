package genome

import (
	"context"
	"errors"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ReadAutonomyPolicy returns the autonomy policy and its policy_pack version label for the active
// pack (empty label) or a recorded version. The kernel's policy function reads this as input.
func ReadAutonomyPolicy(ctx context.Context, r store.Reader, label string) (string, domain.AutonomyPolicy, error) {
	gv, p, err := ReadPolicyPack(ctx, r, label)
	return gv.Label, p.Autonomy, err
}

// LearnedRoutingEnabled reports whether the active policy_pack enables learned routing.
// Absent policy or false records observations only and keeps the static order.
func LearnedRoutingEnabled(ctx context.Context, r store.Reader) (bool, error) {
	_, autonomy, err := ReadAutonomyPolicy(ctx, r, "")
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return autonomy.LearnedRoutingEnabled(), nil
}

// learnedRoutingSince reports whether learned routing is active and when the latest switch to on happened.
func learnedRoutingSince(ctx context.Context, r store.Reader) (bool, time.Time, error) {
	versions, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
	if err != nil {
		return false, time.Time{}, err
	}
	activeIdx := -1
	for i := len(versions) - 1; i >= 0; i-- {
		if versions[i].Active {
			activeIdx = i
			break
		}
	}
	if activeIdx < 0 {
		return false, time.Time{}, nil
	}
	_, p, err := decodePolicyPack(versions[activeIdx], nil)
	if err != nil {
		return false, time.Time{}, err
	}
	if !p.Autonomy.LearnedRoutingEnabled() {
		return false, time.Time{}, nil
	}
	since := versions[activeIdx].CreatedAt
	for i := activeIdx - 1; i >= 0; i-- {
		_, prev, err := decodePolicyPack(versions[i], nil)
		if err != nil {
			return false, time.Time{}, err
		}
		if !prev.Autonomy.LearnedRoutingEnabled() {
			break
		}
		since = versions[i].CreatedAt
	}
	return true, since, nil
}
