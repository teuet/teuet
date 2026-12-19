package dispatch

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
)

// The table is ordered from lowest to highest. Aliases are matched in model-name
// token order, so the first recognized token selects the tier.
var modelTiers = [...]struct {
	tier    domain.ModelTier
	aliases []string
	reserve float64
	scale   float64
}{
	{domain.TierLow, []string{"low", "mini", "haiku", "flash", "nano", "small", "lite"}, 0.05, 0.5},
	{domain.TierMid, []string{"mid", "sonnet", "medium", "standard"}, 0.10, 1.0},
	{domain.TierHigh, []string{"high", "large", "reasoning"}, 0.25, 2.0},
	{domain.TierStrong, []string{"strong", "opus", "o1", "o3", "pro", "max"}, 0.50, 3.0},
}

func tierRank(tier domain.ModelTier) int {
	for rank, row := range modelTiers {
		if tier == row.tier {
			return rank
		}
	}
	return -1
}

func minTierRank(tier *domain.ModelTier) int {
	if tier == nil {
		return -1
	}
	return tierRank(*tier)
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

func modelRank(model string) int {
	tokens := strings.FieldsFunc(strings.ToLower(model), func(r rune) bool {
		return strings.ContainsRune("-_:/ .", r)
	})
	for _, token := range tokens {
		for rank, row := range modelTiers {
			if slices.Contains(row.aliases, token) {
				return rank
			}
		}
	}
	return -1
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

// effortProfileCandidate is one (model, effort) profile considered during escalation, carrying
// the tier and cost it actually resolves to (the profile's own override, else the capability's)
// and its name-ladder strength, so candidates can be compared the same way regardless of which
// pool or model declared them (SPEC §4.3 requirement 1).
type effortProfileCandidate struct {
	profile  domain.EffortProfile
	tier     domain.ModelTier
	rank     int
	cost     *float64
	strength int
}

func effortProfileCandidates(cap domain.ModelCapability) []effortProfileCandidate {
	if len(cap.Efforts) == 0 {
		return nil
	}
	out := make([]effortProfileCandidate, len(cap.Efforts))
	for i, p := range cap.Efforts {
		tier, cost := cap.EffortTierCost(p)
		strength := effortRank(p.Name)
		rank := strength
		if tier != "" {
			rank = tierRank(tier)
		}
		out[i] = effortProfileCandidate{profile: p, tier: tier, rank: rank, cost: cost, strength: strength}
	}
	return out
}

// orderEffortProfiles sorts (model, effort) profiles by tier floor ascending, then declared
// cost ascending (a profile with no resolved cost sorts after every costed one, since it can't
// be compared), then by strength (the effort's own name-ladder rank) ascending, then by name for
// a deterministic tie-break (K2). This is the cross-pool ordering escalation steps over (SPEC
// §4.3 requirement 1), on top of the existing cross-pool cost ordering among whole models.
func orderEffortProfiles(cands []effortProfileCandidate) []effortProfileCandidate {
	out := slices.Clone(cands)
	slices.SortStableFunc(out, func(a, b effortProfileCandidate) int {
		if a.rank != b.rank {
			return cmp.Compare(a.rank, b.rank)
		}
		switch {
		case a.cost == nil && b.cost == nil:
		case a.cost == nil:
			return 1
		case b.cost == nil:
			return -1
		case *a.cost != *b.cost:
			return cmp.Compare(*a.cost, *b.cost)
		}
		if a.strength != b.strength {
			return cmp.Compare(a.strength, b.strength)
		}
		return strings.Compare(a.profile.Name, b.profile.Name)
	})
	return out
}

func desiredTags(dossier *domain.Dossier, role domain.RunRole) []string {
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

// suitabilityTags returns the dossier's own declared tags, with no role pseudo-tag folded in.
// This is the set the hard eligibility filter (tagsIntersect) compares against (SPEC §4.3
// requirement 2): a role name (worker/reviewer/auditor) is not a work tag, so a model declaring
// a real specialty tag (e.g. "code") must not be ruled ineligible for an ordinary dossier just
// because that dossier declares no tags of its own. desiredTags still folds the role in for
// soft scoring (countTagMatches), which reviewer/auditor ranking relies on.
func suitabilityTags(dossier *domain.Dossier) []string {
	if dossier == nil {
		return nil
	}
	var tags []string
	add := func(raw string) {
		tag := strings.ToLower(strings.TrimSpace(raw))
		if tag != "" && !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
	}
	for _, t := range dossier.Tags {
		add(t)
	}
	// The task type (code, docs, design, …) is the work's own kind, the axis model specialty
	// tags are declared on: without it a dossier tagged only by language ("go") would intersect
	// no model tagged "code" and nothing would route.
	add(string(dossier.TaskType))
	return tags
}

// tagsIntersect reports whether modelTags makes its model eligible for work tagged desired
// (SPEC §4.3 requirement 2): an untagged model stays eligible for everything, and a dossier
// that declares no tags of its own carries no suitability signal to filter on, so it too
// leaves every model eligible. Only when both sides declare tags must one of the model's
// intersect the work's own (e.g. a vision/computer-use model tagged "ui" never takes work
// tagged only "code").
func tagsIntersect(modelTags, desired []string) bool {
	if len(modelTags) == 0 || len(desired) == 0 {
		return true
	}
	for _, t := range modelTags {
		if slices.Contains(desired, strings.ToLower(strings.TrimSpace(t))) {
			return true
		}
	}
	return false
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

type modelChoice struct {
	name       string
	tier       domain.ModelTier
	targetTier domain.ModelTier
	effort     string
	exact      bool
	classified bool
	tagMatches int
	// cost is the owner's declared relative cost for this model (SPEC §4.3), carried through
	// from domain.ModelCapability.Cost unchanged. Nil means the owner declared none.
	cost *float64
	// coversEscalation is set when capability failures were absorbed by this model's
	// declared effort ladder. A model with no ladder matches the escalated tier with an
	// empty effort; cost order must not prefer that over a real effort step (SPEC §4.3).
	coversEscalation bool
}

// selectModels applies declared model capabilities (falling back to name-token inference),
// tier floors, effort selection/escalation, and soft tag matching.
// For a model with declared efforts, default effort is the lowest effort meeting the role's
// base tier floor, and capability failures raise effort before escalating to a stronger model.
func selectModels(
	pool domain.PoolSnapshot,
	effectiveTier domain.ModelTier,
	baseTier domain.ModelTier,
	minTier *domain.ModelTier,
	role domain.RunRole,
	capFailures int,
	desired []string,
	suitable []string,
	expand bool,
	lowestEffort bool,
	retainAll bool,
) []modelChoice {
	if baseTier == "" {
		baseTier = effectiveTier
	}
	floorRank := tierRank(baseTier)
	effectiveRank := tierRank(effectiveTier)
	minRank := max(0, minTierRank(minTier))
	if effectiveRank < minRank {
		return nil
	}
	maxRank := len(modelTiers) - 1

	capByName := make(map[string]domain.ModelCapability, len(pool.ModelCapabilities))
	for _, c := range pool.ModelCapabilities {
		if name := strings.TrimSpace(c.Name); name != "" {
			capByName[name] = c
		}
	}

	rawModels := make([]string, 0, len(pool.Models)+len(pool.ModelCapabilities))
	rawModels = append(rawModels, pool.Models...)
	for _, c := range pool.ModelCapabilities {
		rawModels = append(rawModels, c.Name)
	}

	seen := make(map[string]struct{}, len(rawModels))
	var out []modelChoice
	var unclassified string
	hasClassified := false
	for _, raw := range rawModels {
		model := strings.TrimSpace(raw)
		if model == "" {
			continue
		}
		if _, dup := seen[model]; dup {
			continue
		}
		seen[model] = struct{}{}

		cap, hasCap := capByName[model]
		// Suitability (SPEC §4.3 requirement 2): a model that declares tags is eligible only for
		// work whose tags intersect them; an untagged model stays eligible for everything.
		if hasCap && !tagsIntersect(cap.Tags, suitable) {
			continue
		}
		rank := -1
		if hasCap && cap.Tier != "" {
			rank = tierRank(cap.Tier)
		} else {
			rank = modelRank(model)
		}
		if rank < 0 {
			if unclassified == "" {
				unclassified = model
			}
			continue
		}
		hasClassified = true

		profiles := orderEffortProfiles(effortProfileCandidates(cap))
		targetRank := effectiveRank
		effort := ""
		effortCost := cap.Cost
		if len(profiles) > 0 {
			baseIdx := len(profiles) - 1
			for i, p := range profiles {
				if p.rank >= floorRank {
					baseIdx = i
					break
				}
			}
			extraSteps := (len(profiles) - 1) - baseIdx
			if capFailures <= extraSteps {
				// Absorbed by this model's own ladder: the model still sits at the role's
				// floor tier (it only raised its declared effort), so the hard reqMin check
				// below must not demand the stronger tier the chosen profile's rank implies,
				// or a model whose own ladder covers the failure would be excluded outright
				// before ever reaching tier-order ranking (the escalate-before-switch rule
				// 6148918 fixed).
				chosen := profiles[baseIdx+capFailures]
				effort, effortCost = chosen.profile.Name, chosen.cost
				targetRank = floorRank
			} else {
				chosen := profiles[len(profiles)-1]
				effort, effortCost = chosen.profile.Name, chosen.cost
				targetRank = min(floorRank+(capFailures-extraSteps), maxRank)
			}
		} else if lowestEffort {
			// A rebase-only rework wants the fleet's lowest declared tier, not just the
			// lowest effort step of whichever model already met the role's usual floor. A
			// model with no declared effort ladder (e.g. a plain {"name":"haiku","tier":
			// "low"}) has no per-model steps to pick from, but it still belongs at the
			// rebase's floor tier when it has no capability failures to escalate past.
			targetRank = min(floorRank+capFailures, maxRank)
		}

		reqMin := minRank
		if !expand || domain.MetaRole(role) || capFailures > 0 {
			reqMin = max(reqMin, targetRank)
		}
		if rank >= reqMin && rank <= maxRank {
			out = append(out, modelChoice{
				name:             model,
				tier:             modelTiers[rank].tier,
				targetTier:       modelTiers[targetRank].tier,
				effort:           effort,
				exact:            rank == targetRank,
				classified:       true,
				tagMatches:       countTagMatches(cap.Tags, desired),
				cost:             effortCost,
				coversEscalation: capFailures > 0 && effort != "",
			})
		}
	}
	if !hasClassified && unclassified != "" {
		cap := capByName[unclassified]
		out = append(out, modelChoice{
			name:       unclassified,
			tier:       effectiveTier,
			targetTier: effectiveTier,
			exact:      false,
			classified: false,
			tagMatches: countTagMatches(cap.Tags, desired),
		})
	}
	if !expand && !retainAll && len(out) > 1 {
		better := betterStaticModelChoice
		if everyChoiceDeclaresCost(out) {
			better = betterCostModelChoice
		}
		best := out[0]
		for _, choice := range out[1:] {
			if better(choice, best) {
				best = choice
			}
		}
		out[0] = best
		out = out[:1]
	}
	return out
}

func everyChoiceDeclaresCost(choices []modelChoice) bool {
	for _, c := range choices {
		if c.cost == nil {
			return false
		}
	}
	return true
}

func betterStaticModelChoice(a, b modelChoice) bool {
	if a.coversEscalation != b.coversEscalation {
		return a.coversEscalation
	}
	if a.exact != b.exact {
		return a.exact
	}
	if ra, rb := tierRank(a.tier), tierRank(b.tier); ra != rb {
		return ra < rb
	}
	return a.tagMatches > b.tagMatches
}

// betterCostModelChoice orders candidates whose tier already meets the role's floor by the
// owner's own declared relative cost (SPEC §4.3): cheapest first, the stronger tier breaking a
// tie on equal cost, and declaration order (the stable iteration a already preserves) breaking
// any further tie. A model that is both costlier and weaker than another candidate never wins:
// it loses on the cost key when strictly costlier, or on the tier key when tied on cost.
func betterCostModelChoice(a, b modelChoice) bool {
	if a.coversEscalation != b.coversEscalation {
		return a.coversEscalation
	}
	if *a.cost != *b.cost {
		return *a.cost < *b.cost
	}
	return tierRank(a.tier) > tierRank(b.tier)
}

type armCandidate struct {
	node             domain.Node
	pool             domain.PoolSnapshot
	model            *string
	tier             domain.ModelTier
	targetTier       domain.ModelTier
	effort           string
	exactModel       bool
	classifiedModel  bool
	tagMatches       int
	cost             *float64
	coversEscalation bool
	score            *genome.ScoredArm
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

func nodeHasCapabilities(node domain.Node, required []string) bool {
	for _, cap := range required {
		if !slices.Contains(node.Capabilities, cap) {
			return false
		}
	}
	return true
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
// capReason is non-empty when the dossier's own cap holds the run back.
func filterArms(
	nodes []domain.Node,
	pools []domain.PoolSnapshot,
	dossier *domain.Dossier,
	role domain.RunRole,
	effectiveTier domain.ModelTier,
	capReason string,
	inFlightByPool map[domain.ID]int,
	expandBandit bool,
	now time.Time,
	lowestEffort bool,
) filterOutcome {
	nodeByID := make(map[domain.ID]domain.Node, len(nodes))
	for _, n := range nodes {
		if n.LostAt != nil {
			continue
		}
		nodeByID[n.ID] = n
	}

	candidates := make([]armCandidate, 0, len(pools))
	for _, p := range pools {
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
	for _, stage := range []struct {
		rejection Rejection
		wait      domain.WaitingOn
		allow     func(armCandidate) bool
	}{
		{RejectDataPolicy, domain.WaitNode, func(c armCandidate) bool { return poolAllowsRepos(c.pool, targets) }},
		{RejectDeclaration, domain.WaitNode, func(c armCandidate) bool { return nodeAcceptsDossier(c.node, dossier, c.pool.Runtime) }},
		{RejectCapabilities, domain.WaitNode, func(c armCandidate) bool { return nodeHasCapabilities(c.node, capabilities) }},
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
	var minTier *domain.ModelTier
	capFailures := 0
	if dossier != nil {
		minTier = dossier.MinModelTier
		capFailures = genome.CapabilityFailuresOnIntent(*dossier, role)
	}
	baseTier := domain.BaseTier(dossier, role, lowestEffort)
	desired := desiredTags(dossier, role)
	suitable := suitabilityTags(dossier)
	allPriced := true
	for _, c := range candidates {
		choices := selectModels(c.pool, effectiveTier, baseTier, minTier, role, capFailures, desired, suitable, false, lowestEffort, true)
		if !everyChoiceDeclaresCost(choices) {
			allPriced = false
		}
	}
	step5 := make([]armCandidate, 0, len(candidates))
	for _, c := range candidates {
		for _, ch := range selectModels(c.pool, effectiveTier, baseTier, minTier, role, capFailures, desired, suitable, expandBandit, lowestEffort, allPriced) {
			name := ch.name
			c.model, c.tier, c.targetTier, c.effort = &name, ch.tier, ch.targetTier, ch.effort
			c.exactModel, c.classifiedModel, c.tagMatches = ch.exact, ch.classified, ch.tagMatches
			c.coversEscalation = ch.coversEscalation
			if allPriced {
				c.cost = ch.cost
			}
			step5 = append(step5, c)
		}
	}
	if len(step5) == 0 {
		return filterOutcome{waitReason: domain.WaitBudget, rejection: RejectBudget, cause: string(RejectBudget)}
	}

	return filterOutcome{survivors: step5, waitReason: domain.WaitNone}
}

// WorkerEligibility explains enqueue-time eligibility from the same snapshot used for admission.
func WorkerEligibility(d domain.Dossier, nodes []domain.Node, pools []domain.PoolSnapshot, budget BudgetFacts, now time.Time) Rejection {
	const role = domain.RunWorker
	return filterArms(nodes, pools, &d, role, genome.RequestedTier(d, role), budget.capReached(d, role, false), nil, true, now, false).rejection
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
		tier := domain.BaseTier(nil, domain.RunCoordinator, false)
		if len(selectModels(pool, tier, tier, nil, domain.RunCoordinator, 0, desiredTags(nil, domain.RunCoordinator), suitabilityTags(nil), false, false, false)) > 0 {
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
// classify one (deterministic roles, unclassified models).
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
	effectiveTier domain.ModelTier,
) []armCandidate {
	pool := survivors
	if staticMode && effectiveTier != "" {
		defaultTarget := tierRank(effectiveTier)
		filtered := make([]armCandidate, 0, len(survivors))
		for _, c := range survivors {
			target := defaultTarget
			if c.targetTier != "" {
				target = tierRank(c.targetTier)
			}
			if !c.classifiedModel || tierRank(c.tier) >= target {
				filtered = append(filtered, c)
			}
		}
		pool = filtered
	}
	byCost := staticMode
	for _, c := range pool {
		if c.cost == nil {
			byCost = false
			break
		}
	}
	sorted := slices.Clone(pool)
	slices.SortFunc(sorted, func(a, b armCandidate) int {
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
		// 4. A capability failure raises a declared effort before cost order may move
		// to a stronger model that has no effort ladder (SPEC §4.3). At zero failures
		// every candidate has coversEscalation false, so cheapest-meeting-floor is unchanged.
		if a.coversEscalation != b.coversEscalation {
			if a.coversEscalation {
				return -1
			}
			return 1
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
			// 4a. Static fallback: exact tier match over higher-tier fallback, then nearest higher tier.
			if a.exactModel != b.exactModel {
				if a.exactModel {
					return -1
				}
				return 1
			}
			if a.classifiedModel != b.classifiedModel {
				if a.classifiedModel {
					return -1
				}
				return 1
			}
			if a.classifiedModel && b.classifiedModel {
				if ra, rb := tierRank(a.tier), tierRank(b.tier); ra != rb {
					if ra < rb {
						return -1
					}
					return 1
				}
			}
		}
		// 3b. Proactive health: a pool near its quota floor or recovering loses to a healthy one.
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
		return strings.Compare(modelName(a.model), modelName(b.model))
	})
	return sorted
}
