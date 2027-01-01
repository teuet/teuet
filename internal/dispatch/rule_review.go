package dispatch

import (
	"context"
	"errors"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// RuleJudges returns the pools that may judge a rule and whether the author's vendor is
// known or the author is a person (SPEC §6.5).
func RuleJudges(ctx context.Context, r store.Reader, rule domain.GlobalRule, pools []domain.PoolSnapshot) ([]domain.PoolSnapshot, bool, error) {
	if rule.Author.Kind == domain.PrincipalHuman {
		return pools, true, nil
	}
	vendors, err := authorVendors(ctx, r, rule, pools)
	if err != nil || len(vendors) == 0 {
		return nil, false, err
	}
	return slices.DeleteFunc(slices.Clone(pools), func(p domain.PoolSnapshot) bool {
		return slices.Contains(vendors, domain.PoolVendor(p))
	}), true, nil
}

// authorVendors uses the runtime first. For a private launcher every reported model
// must be accounted for, including models declared by more than one vendor.
func authorVendors(ctx context.Context, r store.Reader, rule domain.GlobalRule, pools []domain.PoolSnapshot) ([]string, error) {
	if rule.AuthorRuntime == "" {
		return nil, nil
	}
	var vendors []string
	for _, p := range pools {
		if p.Runtime == rule.AuthorRuntime {
			vendors = append(vendors, domain.PoolVendor(p))
		}
	}
	if len(vendors) > 0 || rule.Author.Kind != domain.PrincipalL3 {
		return vendors, nil
	}
	lease, err := r.HostedL3Lease(ctx, rule.Author.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil || lease.Mode != domain.L3Hosted || lease.Runtime != rule.AuthorRuntime {
		return nil, err
	}
	hb, err := r.HostedL3Heartbeat(ctx, rule.Author.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil || hb.Epoch != lease.Epoch {
		return nil, err
	}
	for _, usage := range hb.Usage {
		before := len(vendors)
		for _, p := range pools {
			if usage.Model != "" && slices.Contains(p.Models, usage.Model) {
				vendors = append(vendors, domain.PoolVendor(p))
			}
		}
		if len(vendors) == before {
			return nil, nil
		}
	}
	return vendors, nil
}

// ruleReviewExclusions keeps the review of a rule off every runtime that may not judge it, and
// off all of them once the rule no longer waits.
func ruleReviewExclusions(ctx context.Context, r store.Reader, id domain.ID, pools []domain.PoolSnapshot) ([]string, error) {
	_, policy, err := genome.ReadPolicyPack(ctx, r, "")
	if err != nil {
		return nil, err
	}
	var judges []domain.PoolSnapshot
	for _, rule := range policy.GlobalRules {
		if rule.ID == id && rule.State == domain.RulePendingApproval {
			judges, _, err = RuleJudges(ctx, r, rule, pools)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	var out []string
	for _, p := range pools {
		if !slices.ContainsFunc(judges, func(j domain.PoolSnapshot) bool { return j.ID == p.ID }) {
			out = append(out, domain.RoutingEntry{Not: true, Runtime: p.Runtime}.String())
		}
	}
	return out, nil
}
