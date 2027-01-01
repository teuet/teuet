package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// RoutingBlockPrefix identifies waits that the registered fleet cannot resolve by itself.
const RoutingBlockPrefix = "No registered candidate to "

// VendorBlockPrefix is the structural form of a review held for another vendor.
const VendorBlockPrefix = RoutingBlockPrefix + "review while " + VendorWaitPrefix

const (
	noRegisteredRuntime = "no node or runtime is registered for this step"
	noOfferedModels     = "offered models: none"
	registerNode        = "teuet node register"
)

// RoutingRuleBlock distinguishes candidates excluded by rules from a fleet
// without a runtime or model inventory, which the ordinary detector handles.
func RoutingRuleBlock(reason string) bool {
	return strings.HasPrefix(reason, RoutingBlockPrefix) &&
		!strings.Contains(reason, noRegisteredRuntime) &&
		!strings.Contains(reason, noOfferedModels+". Change it with `"+registerNode+"`")
}

// RoutingRuleBlocksRole reports whether this run is the step named by the rule block.
func RoutingRuleBlocksRole(reason string, role domain.RunRole) bool {
	return RoutingRuleBlock(reason) && strings.HasPrefix(reason, RoutingBlockPrefix+routingStep(role)+" ")
}

// RoutingBlocks applies dispatch's hard filters to the registered fleet, leaving out
// availability, capacity and budget. A node may be offline, and a pool may recover.
func RoutingBlocks(ctx context.Context, r store.Reader, d domain.Dossier, nodes []domain.Node, pools []domain.PoolSnapshot, now time.Time) (map[domain.RunRole]string, error) {
	blocks := make(map[domain.RunRole]string)
	registered := slices.Clone(nodes)
	for i := range registered {
		registered[i].LostAt = nil
	}
	returning := make(map[domain.ID]bool, len(pools))
	possiblePools := slices.Clone(pools)
	for i := range possiblePools {
		p := &possiblePools[i]
		returning[p.ID] = true
		if p.Unavailable == domain.PoolUnavailableRepeatedLeaseLoss || p.Unavailable == domain.PoolUnavailableAwaitingProbe {
			p.Unavailable = ""
		}
	}
	roles := []domain.RunRole{domain.RunWorker, domain.RunReviewer}
	if NeedsVerifier(d) || hasGatingCheck(d) {
		roles = append(roles, domain.RunVerifier)
	}
	var workers []armCandidate
	for _, role := range roles {
		filtered := filterArms(registered, possiblePools, &d, role, tierFacts{}, "", nil, now, nil, returning)
		if role == domain.RunWorker {
			workers = filtered.survivors
		}
		if len(filtered.survivors) == 0 {
			if !isDeterministicRole(role) && awaitsDeclaration(d, role, registered, possiblePools) {
				continue
			}
			blocks[role] = routingBlock(d, role, filtered, fleetRuntimes(registered, possiblePools))
			continue
		}
		if role != domain.RunReviewer {
			continue
		}
		_, autonomy, err := genome.ReadAutonomyPolicy(ctx, r, "")
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if autonomy.OtherVendorWaitMinutes >= 0 {
			continue
		}
		design, err := DesignState(ctx, r, d)
		if err != nil {
			return nil, err
		}
		vendor := vendorRule{minutes: autonomy.OtherVendorWaitMinutes}
		if design.Delivered || design.AwaitingReview() {
			vendor.avoid, err = reviewAuthorPool(ctx, r, d, role)
			if err != nil {
				return nil, err
			}
		} else if len(workers) > 0 && !awaitsDeclaration(d, domain.RunWorker, registered, possiblePools) {
			// Before delivery, any eligible author may make another vendor possible.
			if slices.ContainsFunc(workers, func(a armCandidate) bool {
				other, _ := (vendorRule{avoid: a.pool, minutes: vendor.minutes}).hold(filtered.survivors, 0)
				return len(other) > 0
			}) {
				continue
			}
			vendor.avoid = workers[0].pool
		}
		if arms, _ := vendor.hold(filtered.survivors, 0); len(arms) == 0 {
			blocks[role] = VendorBlockPrefix + domain.PoolVendor(vendor.avoid) +
				". The vendor rule excludes the author's vendor and pools without a declared vendor. Change it with `teuet autonomy set --other-vendor-wait 0`"
		}
	}
	return blocks, nil
}

// A declared runtime without a first pool reading can still offer a model.
// Apply the known restrictions now and leave its unreported model and tier open.
func awaitsDeclaration(d domain.Dossier, role domain.RunRole, nodes []domain.Node, pools []domain.PoolSnapshot) bool {
	entries := routingEntries(d.RequiredCapabilities)
	runtimes := fleetRuntimes(nodes, pools)
	for _, n := range nodes {
		for _, rt := range n.Runtimes {
			if slices.ContainsFunc(pools, func(p domain.PoolSnapshot) bool { return p.NodeID == n.ID && p.Runtime == rt }) {
				continue
			}
			arm := armCandidate{node: n, pool: domain.PoolSnapshot{Runtime: rt}}
			if nodeAcceptsDossier(n, &d, rt) && armHasCapabilities(arm, entries, role, false, runtimes) {
				return true
			}
		}
	}
	return false
}

func routingStep(role domain.RunRole) string {
	switch role {
	case domain.RunWorker:
		return "write"
	case domain.RunReviewer:
		return "review"
	case domain.RunVerifier:
		return "check"
	}
	return ""
}

func routingBlock(d domain.Dossier, role domain.RunRole, filtered filterOutcome, runtimes map[string]bool) string {
	command := fmt.Sprintf("teuet steer %s --scope goal_acceptance", d.ID)
	var names []string
	for _, a := range filtered.blocked {
		name := string(a.node.ID)
		if a.pool.Runtime != "" {
			name = a.pool.Runtime + " on " + name
		}
		names = append(names, name)
	}
	slices.Sort(names)
	who := strings.Join(slices.Compact(names), ", ")
	reason, fix := filtered.cause, registerNode
	switch filtered.rejection {
	case RejectNoPool:
		reason = noRegisteredRuntime
	case RejectDataPolicy:
		var repos []string
		for _, target := range d.RepoTargets {
			repos = append(repos, string(target.RepoID))
		}
		reason = fmt.Sprintf("repository access excludes %s (needs %s)", who, strings.Join(repos, ", "))
	case RejectDeclaration:
		reason = fmt.Sprintf("node acceptance excludes %s for owner %s or the item's repositories", who, d.Owner)
	case RejectCapabilities:
		if RoutingRuleBlock(reason) {
			return reason
		}
		if reason == string(RejectCapabilities) {
			var rules []string
			entries := routingEntries(d.RequiredCapabilities)
			_, named := namedWorkerModel(entries, role)
			for _, e := range entries {
				if slices.ContainsFunc(filtered.blocked, func(a armCandidate) bool {
					if e.Not && !isDeterministicRole(role) && named == "" {
						return e.Covers(a.pool.Runtime, "") || slices.ContainsFunc(modelArms(a, 0, len(modelTiers)-1, nil, nil, false), func(model armCandidate) bool {
							return e.Covers(a.pool.Runtime, modelName(model.model))
						})
					}
					return !armHasCapabilities(a, []domain.RoutingEntry{e}, role, false, runtimes) ||
						named != "" && !entriesAllow([]domain.RoutingEntry{e}, role, a.pool.Runtime, named, runtimes)
				}) {
					rules = append(rules, e.String())
				}
			}
			reason = fmt.Sprintf("routing rules %s exclude %s", strings.Join(rules, ", "), who)
		}
		fix = command + " --capability none"
	case RejectModelTier:
		reason = strings.TrimPrefix(reason, string(RejectModelTier)+": ")
		if role == domain.RunWorker && d.MinModelTier != nil && !strings.HasSuffix(reason, noOfferedModels) {
			fix = command + " --min-model-tier none"
		}
	}
	return fmt.Sprintf("%s%s because %s. Change it with `%s`", RoutingBlockPrefix, routingStep(role), reason, fix)
}
