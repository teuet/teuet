package dispatch

import (
	"context"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// RuleJudges returns the pools that may judge a rule for reviewers: any for the rule of a person,
// otherwise those of another vendor than its author's, and none while that is unknown (SPEC §6.5).
func RuleJudges(rule domain.GlobalRule, pools []domain.PoolSnapshot) []domain.PoolSnapshot {
	if rule.Author.Kind == domain.PrincipalHuman {
		return pools
	}
	vendors := AuthorVendors(rule, pools)
	if len(vendors) == 0 {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(pools), func(p domain.PoolSnapshot) bool {
		return slices.Contains(vendors, domain.PoolVendor(p))
	})
}

// AuthorVendors names the vendors of the runtime that wrote a rule, or none when no pool serves that runtime.
func AuthorVendors(rule domain.GlobalRule, pools []domain.PoolSnapshot) []string {
	var vendors []string
	for _, p := range pools {
		if p.Runtime == rule.AuthorRuntime {
			vendors = append(vendors, domain.PoolVendor(p))
		}
	}
	return vendors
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
			judges = RuleJudges(rule, pools)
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
