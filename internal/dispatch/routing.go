package dispatch

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
)

var modelTiers = domain.RoutingTiers()

func tierRank(tier domain.ModelTier) int {
	return slices.Index(modelTiers[:], tier)
}

func isDeterministicRole(role domain.RunRole) bool {
	return role == domain.RunVerifier || role == domain.RunMerge
}

func validRunRole(role domain.RunRole) bool {
	switch role {
	case domain.RunWorker, domain.RunReviewer, domain.RunCoordinator,
		domain.RunAuditor, domain.RunProposer, domain.RunVerifier, domain.RunMerge:
		return true
	default:
		return false
	}
}

func effortRank(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 0
	case "medium", "mid":
		return 1
	case "high":
		return 2
	case "xhigh", "max":
		return 3
	default:
		return -1
	}
}

// pickProfile uses the shared target, or the highest tier below it if necessary.
func pickProfile(cap domain.ModelCapability, floor, target int) (domain.EffortProfile, bool) {
	var choices []domain.EffortProfile
	bestBand := -1
	priced := true
	for _, profile := range cap.Efforts {
		profile.Tier, profile.Cost = cap.EffortTierCost(profile)
		rank := tierRank(profile.Tier)
		band := min(rank, target)
		if rank < floor || band < bestBand {
			continue
		}
		if band > bestBand {
			choices, bestBand, priced = choices[:0], band, true
		}
		choices = append(choices, profile)
		priced = priced && profile.Cost != nil
	}
	if len(choices) == 0 {
		return domain.EffortProfile{}, false
	}
	best := slices.MinFunc(choices, func(a, b domain.EffortProfile) int {
		if priced {
			if order := cmp.Compare(*a.Cost, *b.Cost); order != 0 {
				return order
			}
		}
		return cmp.Or(cmp.Compare(tierRank(a.Tier), tierRank(b.Tier)),
			cmp.Compare(effortRank(a.Name), effortRank(b.Name)), strings.Compare(a.Name, b.Name))
	})
	return best, true
}

func desiredTags(dossier *domain.Dossier, role domain.RunRole, rebase bool) []string {
	var tags []string
	add := func(raw string) {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t != "" && !slices.Contains(tags, t) {
			tags = append(tags, t)
		}
	}
	if dossier != nil {
		for _, t := range dossier.Tags {
			add(t)
		}
		add(string(dossier.TaskType))
	}
	if rebase {
		add("rebase")
	}
	if role != "" {
		add(string(role))
		switch role {
		case domain.RunReviewer:
			add("review")
		case domain.RunAuditor:
			add("audit")
		}
	}
	return tags
}

func countTagMatches(modelTags, desired []string) int {
	if len(modelTags) == 0 || len(desired) == 0 {
		return 0
	}
	n := 0
	for _, t := range modelTags {
		if slices.Contains(desired, strings.ToLower(strings.TrimSpace(t))) {
			n++
		}
	}
	return n
}

func modelArms(arm armCandidate, floor, target int, desired, workTags []string, rebase bool) []armCandidate {
	caps := make(map[string]domain.ModelCapability, len(arm.pool.ModelCapabilities))
	models := slices.Clone(arm.pool.Models)
	for _, cap := range arm.pool.ModelCapabilities {
		name := strings.TrimSpace(cap.Name)
		caps[name] = cap
		models = append(models, name)
	}
	seen := make(map[string]bool, len(models))
	var out []armCandidate
	for _, raw := range models {
		model := strings.TrimSpace(raw)
		if model == "" || seen[model] {
			continue
		}
		seen[model] = true
		cap := caps[model]
		rebaseOnly := len(cap.Tags) == 1 && strings.EqualFold(strings.TrimSpace(cap.Tags[0]), "rebase")
		if rebaseOnly && !rebase {
			continue
		}
		choice := arm
		choice.model, choice.tier, choice.cost = &model, cmp.Or(cap.Tier, domain.TierMid), cap.Cost
		if len(cap.Efforts) > 0 {
			profile, ok := pickProfile(cap, floor, target)
			if !ok {
				continue
			}
			choice.effort, choice.tier, choice.cost = profile.Name, profile.Tier, profile.Cost
		}
		if tierRank(choice.tier) >= floor {
			choice.workTagMatch = countTagMatches(cap.Tags, workTags) > 0
			choice.tagMatches = countTagMatches(cap.Tags, desired)
			out = append(out, choice)
		}
	}
	return out
}

type armCandidate struct {
	node         domain.Node
	pool         domain.PoolSnapshot
	model        *string
	tier         domain.ModelTier
	effort       string
	workTagMatch bool
	tagMatches   int
	cost         *float64
	score        *genome.ScoredArm
}

func (c armCandidate) scoringInput() genome.ArmCandidate {
	return genome.ArmCandidate{
		NodeID: c.node.ID, PoolID: c.pool.ID, Runtime: c.pool.Runtime, Model: modelName(c.model), Effort: c.effort, Tier: c.tier,
	}
}

func (c armCandidate) routerVersion() string {
	if c.score != nil && c.score.RouterVer != "" {
		return c.score.RouterVer
	}
	return RouterStateVer
}

func (c armCandidate) routingExposure() []domain.FieldChange {
	if c.score == nil {
		return nil
	}
	raw, _ := json.Marshal(c.routerVersion())
	return []domain.FieldChange{
		{Field: "router_state_ver", After: raw},
		{Field: "router_explored", After: json.RawMessage(strconv.FormatBool(c.score.Explored))},
	}
}

// Rejection identifies the first hard filter that eliminates all candidates.
type Rejection string

const (
	RejectNoPool       Rejection = "no eligible node or pool"
	RejectDataPolicy   Rejection = "filter_data_policy"
	RejectDeclaration  Rejection = "filter_node_declaration"
	RejectCapabilities Rejection = "filter_required_capabilities"
	RejectQuota        Rejection = "filter_quota_circuit"
	RejectBudget       Rejection = "filter_budget_tier"
	RejectModelTier    Rejection = "filter_model_tier"
)

type filterOutcome struct {
	rejection  Rejection
	survivors  []armCandidate
	waitReason domain.WaitingOn
	cause      string
}

func poolAllowsRepos(pool domain.PoolSnapshot, targets []domain.RepoTarget) bool {
	if len(targets) == 0 {
		return true
	}
	if len(pool.AllowedRepos) == 0 {
		return false
	}
	if slices.Contains(pool.AllowedRepos, domain.ID("*")) {
		return true
	}
	for _, t := range targets {
		if !slices.Contains(pool.AllowedRepos, t.RepoID) {
			return false
		}
	}
	return true
}

func nodeAcceptsDossier(node domain.Node, dossier *domain.Dossier, runtime string) bool {
	if !slices.Contains(node.Runtimes, runtime) {
		return false
	}
	if dossier == nil {
		return true
	}
	// Quota sharing defaults to own_only (SPEC §9.3).
	sharing := node.QuotaSharing
	if sharing == "" {
		sharing = domain.QuotaOwnOnly
	}
	if dossier.Owner != node.Owner && sharing != domain.QuotaTeamPool {
		return false
	}
	ownerAccepted := slices.Contains(node.AcceptFrom, dossier.Owner) ||
		slices.Contains(node.AcceptFrom, domain.ID("team")) ||
		slices.Contains(node.AcceptFrom, domain.ID("*")) ||
		(len(node.AcceptFrom) == 0 && dossier.Owner == node.Owner)
	if !ownerAccepted {
		return false
	}
	if len(dossier.RepoTargets) > 0 {
		if !slices.Contains(node.Repos, domain.ID("*")) {
			for _, t := range dossier.RepoTargets {
				if !slices.Contains(node.Repos, t.RepoID) {
					return false
				}
			}
		}
	}
	return true
}

// routingEntries parses a dossier's required_capabilities. A list that no longer parses
// cannot have been stored; its entries then count as plain names.
func routingEntries(required []string) []domain.RoutingEntry {
	entries, err := domain.RoutingEntries(required)
	if err != nil {
		entries = entries[:0]
		for _, name := range required {
			entries = append(entries, domain.RoutingEntry{Runtime: name})
		}
	}
	return entries
}

// runtimeAllowed applies the runtime part of the routing entries (SPEC §4.3): a runtime
// name restricts worker runs, a leading not: keeps every model run off the runtime.
func runtimeAllowed(entries []domain.RoutingEntry, role domain.RunRole, runtime string, fleetRuntimes map[string]bool) bool {
	for _, e := range entries {
		switch {
		case e.Not:
			if e.Model == "" && e.Runtime == runtime && !isDeterministicRole(role) {
				return false
			}
		case e.Plain() && !fleetRuntimes[e.Runtime]:
		case role == domain.RunWorker && e.Runtime != runtime:
			return false
		}
	}
	return true
}

// modelAllowed applies the model part of the routing entries to one model of a pool.
func modelAllowed(entries []domain.RoutingEntry, role domain.RunRole, runtime, model string) bool {
	if isDeterministicRole(role) {
		return true
	}
	for _, e := range entries {
		switch {
		case e.Model == "":
		case e.Not && e.Covers(runtime, model):
			return false
		case !e.Not && role == domain.RunWorker && e.Runtime == runtime && e.Model != model:
			return false
		}
	}
	return true
}

func armHasCapabilities(arm armCandidate, required []string, role domain.RunRole, fleetRuntimes map[string]bool) bool {
	entries := routingEntries(required)
	for _, e := range entries {
		if e.Plain() && !fleetRuntimes[e.Runtime] && !slices.Contains(arm.node.Capabilities, e.Runtime) {
			return false
		}
	}
	if !runtimeAllowed(entries, role, arm.pool.Runtime, fleetRuntimes) {
		return false
	}
	// A model-scoped entry must leave the pool at least one model to run.
	if isDeterministicRole(role) || !slices.ContainsFunc(entries, func(e domain.RoutingEntry) bool { return e.Model != "" }) {
		return true
	}
	choices := modelArms(arm, 0, len(modelTiers)-1, nil, nil, false)
	return len(choices) == 0 || slices.ContainsFunc(choices, func(c armCandidate) bool {
		return modelAllowed(entries, role, arm.pool.Runtime, modelName(c.model))
	})
}

// RunForbidden reports whether the dossier's routing entries no longer allow a model run
// that is queued or running, so a routing steer can replace it.
func RunForbidden(d domain.Dossier, run domain.Run, pools []domain.PoolSnapshot) bool {
	fleet := map[string]bool{}
	for _, p := range pools {
		fleet[p.Runtime] = true
	}
	entries := routingEntries(d.RequiredCapabilities)
	if !runtimeAllowed(entries, run.Role, run.Runtime, fleet) ||
		!modelAllowed(entries, run.Role, run.Runtime, modelName(run.Model)) {
		return true
	}
	return !isDeterministicRole(run.Role) && d.MinModelTier != nil && run.ModelTier != nil &&
		tierRank(domain.ModelTier(*run.ModelTier)) < tierRank(*d.MinModelTier)
}

func poolCircuitEligible(pool domain.PoolSnapshot, inFlight int, now time.Time) bool {
	if broker.CircuitBlocked(pool, now) {
		return false
	}
	if pool.Circuit == domain.CircuitOpen {
		return inFlight < broker.RecoveryCapacity(pool, now)
	}
	capacity, known := remainingCapacity(pool, inFlight)
	return !known || capacity > 0
}

// filterArms applies the five SPEC §4.3 hard filters strictly in order:
// (1) data policy, (2) node acceptance declarations, (3) required capabilities,
// (4) quota circuit / remaining units, (5) the dossier's token/wall caps and model tier.
// capReason is non-empty when the dossier's own cap holds the run back. exclude adds not:
// entries from items the run reads without belonging to one (a coordinator run).
func filterArms(
	nodes []domain.Node,
	pools []domain.PoolSnapshot,
	dossier *domain.Dossier,
	role domain.RunRole,
	effectiveTier domain.ModelTier,
	capReason string,
	inFlightByPool map[domain.ID]int,
	now time.Time,
	lowestEffort bool,
	exclude []string,
) filterOutcome {
	fleetRuntimes := make(map[string]bool)
	nodeByID := make(map[domain.ID]domain.Node, len(nodes))
	for _, n := range nodes {
		for _, rt := range n.Runtimes {
			if rt != "" {
				fleetRuntimes[rt] = true
			}
		}
		if n.LostAt != nil {
			continue
		}
		nodeByID[n.ID] = n
	}

	candidates := make([]armCandidate, 0, len(pools))
	for _, p := range pools {
		if p.Runtime != "" {
			fleetRuntimes[p.Runtime] = true
		}
		n, ok := nodeByID[p.NodeID]
		if !ok || p.Unavailable != "" {
			continue
		}
		candidates = append(candidates, armCandidate{node: n, pool: p})
	}
	if len(candidates) == 0 {
		return filterOutcome{waitReason: domain.WaitNode, rejection: RejectNoPool, cause: string(RejectNoPool)}
	}

	// Deterministic input order before filtering (K2).
	slices.SortFunc(candidates, func(a, b armCandidate) int {
		if c := strings.Compare(string(a.pool.ID), string(b.pool.ID)); c != 0 {
			return c
		}
		return strings.Compare(string(a.node.ID), string(b.node.ID))
	})

	var targets []domain.RepoTarget
	var capabilities []string
	if dossier != nil {
		targets, capabilities = dossier.RepoTargets, dossier.RequiredCapabilities
	}
	capabilities = slices.Concat(capabilities, exclude)
	for _, stage := range []struct {
		rejection Rejection
		wait      domain.WaitingOn
		allow     func(armCandidate) bool
	}{
		{RejectDataPolicy, domain.WaitNode, func(c armCandidate) bool { return poolAllowsRepos(c.pool, targets) }},
		{RejectDeclaration, domain.WaitNode, func(c armCandidate) bool { return nodeAcceptsDossier(c.node, dossier, c.pool.Runtime) }},
		{RejectCapabilities, domain.WaitNode, func(c armCandidate) bool { return armHasCapabilities(c, capabilities, role, fleetRuntimes) }},
		{RejectQuota, domain.WaitQuota, func(c armCandidate) bool { return poolCircuitEligible(c.pool, inFlightByPool[c.pool.ID], now) }},
	} {
		candidates = slices.DeleteFunc(candidates, func(c armCandidate) bool { return !stage.allow(c) })
		if len(candidates) == 0 {
			return filterOutcome{waitReason: stage.wait, rejection: stage.rejection, cause: string(stage.rejection)}
		}
	}

	// Filter (5): the dossier's token/wall caps, then its model-tier constraint (§10.1, §10.3).
	if capReason != "" {
		return filterOutcome{waitReason: domain.WaitBudget, rejection: RejectBudget, cause: capReason}
	}
	if isDeterministicRole(role) {
		return filterOutcome{survivors: candidates, waitReason: domain.WaitNone}
	}
	rebase := role == domain.RunWorker && lowestEffort
	target := tierRank(effectiveTier)
	floor := tierRank(domain.BaseTier(dossier, role, rebase))
	if dossier == nil || genome.CapabilityFailuresOnIntent(*dossier, role) == 0 {
		floor = max(floor, target)
	}
	desired, workTags := desiredTags(dossier, role, rebase), desiredTags(dossier, "", rebase)

	routing := routingEntries(capabilities)
	var step5 []armCandidate
	bestBand := -1
	for _, arm := range candidates {
		for _, choice := range modelArms(arm, floor, target, desired, workTags, rebase) {
			if !modelAllowed(routing, role, arm.pool.Runtime, modelName(choice.model)) {
				continue
			}
			band := min(tierRank(choice.tier), target)
			if band < bestBand {
				continue
			}
			if band > bestBand {
				step5, bestBand = step5[:0], band
			}
			step5 = append(step5, choice)
		}
	}
	if len(step5) == 0 {
		var offered []string
		excluded := false
		for _, arm := range candidates {
			for _, choice := range modelArms(arm, 0, len(modelTiers)-1, nil, nil, rebase) {
				if !modelAllowed(routing, role, arm.pool.Runtime, modelName(choice.model)) {
					excluded = true
					continue
				}
				offered = append(offered, fmt.Sprintf("%s (%s)", modelName(choice.model), choice.tier))
			}
		}
		if excluded && len(offered) == 0 {
			return filterOutcome{waitReason: domain.WaitNode, rejection: RejectCapabilities, cause: string(RejectCapabilities)}
		}
		slices.Sort(offered)
		models := cmp.Or(strings.Join(slices.Compact(offered), ", "), "none")
		cause := fmt.Sprintf("%s: required tier %s, offered models: %s", RejectModelTier, modelTiers[floor], models)
		return filterOutcome{waitReason: domain.WaitNode, rejection: RejectModelTier, cause: cause}
	}

	return filterOutcome{survivors: step5, waitReason: domain.WaitNone}
}

// WorkerEligibility explains enqueue-time eligibility from the same snapshot used for admission.
func WorkerEligibility(d domain.Dossier, nodes []domain.Node, pools []domain.PoolSnapshot, budget BudgetFacts, now time.Time) Rejection {
	const role = domain.RunWorker
	return filterArms(nodes, pools, &d, role, genome.RequestedTier(d, role), budget.capReached(d, role, false), nil, now, false, nil).rejection
}

// WorkerStateReady is the state and coordination check shared by the sweep and detector.
func WorkerStateReady(d domain.Dossier) bool {
	return roleEligibleForState(domain.RunWorker, d.State) && d.WaitingOn != domain.WaitL2 && d.WaitingOn != domain.WaitL3
}

// CoordinatorPoolConfigured checks the static requirements for the system-scoped
// coordinator lease. Transient quota and node outages can recover on their own.
func CoordinatorPoolConfigured(nodes []domain.Node, pools []domain.PoolSnapshot) bool {
	for _, pool := range pools {
		if !slices.ContainsFunc(nodes, func(node domain.Node) bool {
			return node.ID == pool.NodeID && nodeAcceptsDossier(node, nil, pool.Runtime)
		}) {
			continue
		}
		mid := tierRank(domain.TierMid)
		if len(modelArms(armCandidate{pool: pool}, mid, mid, nil, nil, false)) > 0 {
			return true
		}
	}
	return false
}

type armPreferences struct {
	avoidPoolID       domain.ID
	avoidNodeID       domain.ID
	preferDiffRuntime string
	inFlightByPool    map[domain.ID]int
	// preferNodeID softly prefers an arm on this node over all others when ranking survivors
	// (SPEC §8.7): a resume hint's node, so the queued run's own pool belongs to
	// it when that node is still eligible. It is only ever a preference, never a filter: an
	// unavailable node simply falls through to ordinary ranking.
	preferNodeID domain.ID
}

func remainingCapacity(p domain.PoolSnapshot, inFlight int) (int, bool) {
	if p.RemainingUnits.Value == nil || p.RemainingUnits.Unavailable != "" {
		return 0, false
	}
	return *p.RemainingUnits.Value - inFlight, true
}

func modelName(m *string) string {
	if m == nil {
		return ""
	}
	return *m
}

func preserveQueuedArm(candidates []armCandidate, run domain.Run) (armCandidate, bool) {
	for _, c := range candidates {
		if c.pool.ID == run.PoolID && c.pool.Runtime == run.Runtime &&
			modelName(c.model) == modelName(run.Model) && c.effort == run.Effort {
			return c, true
		}
	}
	return armCandidate{}, false
}

// tierOr is the model tier the arm actually runs at, or fallback when the arm does not
// classify one (deterministic roles).
func (c armCandidate) tierOr(fallback domain.ModelTier) domain.ModelTier {
	if c.tier != "" {
		return c.tier
	}
	return fallback
}

// rankArms orders hard-filter survivors deterministically (SPEC §1.3 K2, §4.3).
// When staticMode is false, bandit scores and exploration from router_state drive selection
// after operational preferences (pre-routed pool, cross-vendor preference, failover avoidance).
// Static tier rules apply without a genome or before the routing bucket has enough runs.
func rankArms(
	survivors []armCandidate,
	pref armPreferences,
	staticMode bool,
) []armCandidate {
	byCost := staticMode
	for _, c := range survivors {
		if c.cost == nil {
			byCost = false
			break
		}
	}
	sorted := slices.Clone(survivors)
	slices.SortStableFunc(sorted, func(a, b armCandidate) int {
		// Prefer models matching the item's work tags within the selected tier band.
		if a.workTagMatch != b.workTagMatch {
			if a.workTagMatch {
				return -1
			}
			return 1
		}
		// 1. Resume hint: prefer the predecessor run's node (SPEC §8.7).
		if pref.preferNodeID != "" {
			aPref := a.node.ID == pref.preferNodeID
			bPref := b.node.ID == pref.preferNodeID
			if aPref != bPref {
				if aPref {
					return -1
				}
				return 1
			}
		}
		// 2. Reviewer / auditor cross-vendor preference (SPEC §4.3–§4.4, §5.2) -- a fixed
		// fallback only. Once the routing bucket has enough measured runs (non-static mode,
		// staticMode false below), each candidate's bandit score already reflects that same
		// cross-vendor weighting applied on top of the arm's own measured outcomes (decayed
		// success/cost posteriors, genome/bandit.go's crossVendorMultiplier), so a fixed
		// vendor rule no longer needs to pre-empt it: the fastest/best qualified model by
		// measured stats wins instead of a hardcoded runtime (dossier goal: reviewer routing
		// should prefer measured performance, not a fixed runtime). During cold start, before
		// enough runs exist for a measured score, the fixed rule below still applies.
		if staticMode && pref.preferDiffRuntime != "" {
			aDiff := a.pool.Runtime != pref.preferDiffRuntime
			bDiff := b.pool.Runtime != pref.preferDiffRuntime
			if aDiff != bDiff {
				if aDiff {
					return -1
				}
				return 1
			}
		}
		// 3. Avoid failed pool/node during failover or environment re-dispatch.
		if pref.avoidPoolID != "" {
			aAvoid := a.pool.ID == pref.avoidPoolID
			bAvoid := b.pool.ID == pref.avoidPoolID
			if aAvoid != bAvoid {
				if aAvoid {
					return 1
				}
				return -1
			}
		}
		if pref.avoidNodeID != "" {
			aAvoid := a.node.ID == pref.avoidNodeID
			bAvoid := b.node.ID == pref.avoidNodeID
			if aAvoid != bAvoid {
				if aAvoid {
					return 1
				}
				return -1
			}
		}
		if byCost {
			// 4a. Cost order (KR goal): among models meeting the tier floor, cheapest
			// first, then by tier descending, instead of the usual nearest-tier
			// preference -- across every eligible pool/runtime, not just one.
			if ca, cb := *a.cost, *b.cost; ca != cb {
				return cmp.Compare(ca, cb)
			}
			if ra, rb := tierRank(a.tier), tierRank(b.tier); ra != rb {
				return cmp.Compare(rb, ra)
			}
		} else if staticMode {
			if ra, rb := tierRank(a.tier), tierRank(b.tier); ra != rb {
				return cmp.Compare(ra, rb)
			}
		}
		// 3b. Pool health: prefer pools without an open circuit or a failed probe.
		if da, db := broker.Degraded(a.pool), broker.Degraded(b.pool); da != db {
			if da {
				return 1
			}
			return -1
		}
		// 3c. Soft preference for models whose declared tags match dossier/role tags (SPEC §4.3).
		if a.tagMatches != b.tagMatches {
			if a.tagMatches > b.tagMatches {
				return -1
			}
			return 1
		}
		sa, sb := a.score, b.score
		if !staticMode && (sa == nil) != (sb == nil) {
			if sa != nil {
				return -1
			}
			return 1
		}
		if sa != nil && sb != nil {
			if !staticMode && sa.Explored != sb.Explored {
				if sa.Explored {
					return -1
				}
				return 1
			}
			if sa.Score != sb.Score {
				if sa.Score > sb.Score {
					return -1
				}
				return 1
			}
		}
		// 5. Higher remaining unit capacity when both pools report it.
		aCap, aOK := remainingCapacity(a.pool, pref.inFlightByPool[a.pool.ID])
		bCap, bOK := remainingCapacity(b.pool, pref.inFlightByPool[b.pool.ID])
		if aOK && bOK && aCap != bCap {
			if aCap > bCap {
				return -1
			}
			return 1
		}
		// 6. Deterministic ID/model tie-breaker (K2).
		if c := strings.Compare(string(a.pool.ID), string(b.pool.ID)); c != 0 {
			return c
		}
		if c := strings.Compare(string(a.node.ID), string(b.node.ID)); c != 0 {
			return c
		}
		if staticMode && !byCost {
			return 0 // preserve model declaration order with incomplete costs
		}
		return strings.Compare(modelName(a.model), modelName(b.model))
	})
	return sorted
}
