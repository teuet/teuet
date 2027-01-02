package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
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
	namedModel   bool
	tier         domain.ModelTier
	effort       string
	workTagMatch bool
	tagMatches   int
	cost         *float64
	score        *genome.ScoredArm
	preferred    bool
	units        *int // remaining units less the leased runs, nil when unmeasured

	returning       bool // its pool is closed for a quota that returns soon
	band            int  // tier rank, up to the wanted one
	otherVendor     bool // reviews or audits the work of another vendor
	reviewPreferred bool
	previous        bool
	resume          int // 1 on the node with the worktree, 2 with the runtime of its session too
	failed          int // 1 on the node of the run it replaces, 2 on its pool
}

func (c armCandidate) scoringInput() genome.ArmCandidate {
	return genome.ArmCandidate{
		NodeID: c.node.ID, PoolID: c.pool.ID, Runtime: c.pool.Runtime, Vendor: c.pool.Vendor, Model: modelName(c.model), Effort: c.effort, Tier: c.tier,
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
	RejectNoPool       Rejection = domain.NoPoolReason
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
	blocked    []armCandidate
	quotaPools []armCandidate
	waitReason domain.WaitingOn
	resource   string
	cause      string
	missing    []missingRepo
}

// missingRepo is a repository of an item with several that a node does not serve.
type missingRepo struct{ node, repo domain.ID }

// missingRepos names what each candidate lacks, or nothing when one of them serves every target.
func missingRepos(candidates []armCandidate, targets []domain.RepoTarget) []missingRepo {
	if len(targets) < 2 {
		return nil
	}
	var out []missingRepo
	for _, c := range candidates {
		serves := true
		for i, t := range targets {
			one := targets[i : i+1]
			if allowsRepos(c.pool.AllowedRepos, one) && allowsRepos(c.node.Repos, one) {
				continue
			}
			serves = false
			if m := (missingRepo{c.node.ID, t.RepoID}); !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
		if serves {
			return nil
		}
	}
	return out
}

// servingNodes returns the nodes that may take a run without an item: a batch run needs one with
// its repository, a coordinator run one that accepts the owner of each item in its pack.
func servingNodes(nodes []domain.Node, run domain.Run, items []domain.Dossier) []domain.Node {
	branch := run.BatchSuite()
	if branch.RepoID == "" && len(items) == 0 {
		return nodes
	}
	return slices.DeleteFunc(slices.Clone(nodes), func(n domain.Node) bool {
		return branch.RepoID != "" && !allowsRepos(n.Repos, []domain.RepoTarget{{RepoID: branch.RepoID}}) ||
			!acceptsOwners(n, items)
	})
}

func acceptsOwners(node domain.Node, items []domain.Dossier) bool {
	return !slices.ContainsFunc(items, func(d domain.Dossier) bool {
		return !AcceptsOwner(node.Owner, node.QuotaSharing, node.AcceptFrom, d.Owner)
	})
}

// AllowsRepo matches a repository against an explicit declaration or a wildcard.
func AllowsRepo(allowed []domain.ID, repo domain.ID) bool {
	return slices.Contains(allowed, repo) || slices.Contains(allowed, "*")
}

func allowsRepos(allowed []domain.ID, targets []domain.RepoTarget) bool {
	return !slices.ContainsFunc(targets, func(t domain.RepoTarget) bool {
		return !AllowsRepo(allowed, t.RepoID)
	})
}

func nodeAcceptsDossier(node domain.Node, dossier *domain.Dossier, runtime string) bool {
	if runtime != "" && !slices.Contains(node.Runtimes, runtime) {
		return false
	}
	return dossier == nil || AcceptsOwner(node.Owner, node.QuotaSharing, node.AcceptFrom, dossier.Owner) && allowsRepos(node.Repos, dossier.RepoTargets)
}

// AcceptsOwner reports whether a node takes the items of owner. Without team sharing it serves only
// its own owner (SPEC §9.3).
func AcceptsOwner(node domain.ID, sharing domain.QuotaSharing, acceptFrom []domain.ID, owner domain.ID) bool {
	if owner != node && sharing != domain.QuotaTeamPool {
		return false
	}
	return slices.Contains(acceptFrom, owner) || slices.Contains(acceptFrom, "team") || slices.Contains(acceptFrom, "*") ||
		len(acceptFrom) == 0 && owner == node
}

// ServesOthers reports whether a node takes items of anyone but its own owner.
func ServesOthers(node domain.ID, sharing domain.QuotaSharing, acceptFrom []domain.ID) bool {
	return sharing == domain.QuotaTeamPool && slices.ContainsFunc(acceptFrom, func(id domain.ID) bool { return id != node || id == "team" || id == "*" })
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

// entriesAllow applies the routing entries (SPEC §4.3) to one runtime and model: a name
// restricts worker runs, a leading not: keeps every model run away. An empty model leaves
// the model open.
func entriesAllow(entries []domain.RoutingEntry, role domain.RunRole, runtime, model string, fleetRuntimes map[string]bool) bool {
	if isDeterministicRole(role) {
		return true
	}
	for _, e := range entries {
		switch {
		case e.Prefer || e.Machine != "":
		case e.Not:
			if e.Covers(runtime, model) {
				return false
			}
		case role != domain.RunWorker || e.Plain() && !fleetRuntimes[e.Runtime]:
		case e.Runtime != runtime || model != "" && !e.Covers(runtime, model):
			return false
		}
	}
	return true
}

// fleetRuntimes is the set of names that are runtimes, not node capabilities. A node declares
// its runtimes before their first check opens a pool.
func fleetRuntimes(nodes []domain.Node, pools []domain.PoolSnapshot) map[string]bool {
	names := map[string]bool{}
	for _, n := range nodes {
		for _, rt := range n.Runtimes {
			names[rt] = true
		}
	}
	for _, p := range pools {
		names[p.Runtime] = true
	}
	delete(names, "")
	delete(names, domain.WindowsCapability)
	return names
}

func namedWorkerModel(entries []domain.RoutingEntry, role domain.RunRole) (runtime, model string) {
	if role != domain.RunWorker {
		return "", ""
	}
	return domain.NamedModel(entries)
}

func poolListsModel(pool domain.PoolSnapshot, model string) bool {
	return len(pool.Models) == 0 && len(pool.ModelCapabilities) == 0 ||
		slices.ContainsFunc(pool.Models, func(name string) bool { return strings.TrimSpace(name) == model }) ||
		slices.ContainsFunc(pool.ModelCapabilities, func(cap domain.ModelCapability) bool { return strings.TrimSpace(cap.Name) == model })
}

func poolAllowsModel(pool domain.PoolSnapshot, model string) bool {
	pf, mf := domain.PoolModelFamily(pool), domain.ModelFamily(model)
	return (pf == "" || mf == "" || pf == mf) && poolListsModel(pool, model)
}

func namedModelBlock(d domain.Dossier, runtime, model string, nodes []domain.Node, pools []domain.PoolSnapshot) string {
	if reason := domain.FamilyRefusal(runtime, model, pools); reason != "" {
		return reason
	}
	if slices.ContainsFunc(pools, func(p domain.PoolSnapshot) bool {
		return p.Runtime == runtime && poolListsModel(p, model)
	}) {
		return string(RejectCapabilities)
	}
	_, rest := workerPin(d, nodes, pools)
	item := cmp.Or(d.Handle.Handle, string(d.ID))
	return fmt.Sprintf("%swrite because no node lists %s/%s. Add it to a node's runtime config or change the item's route with `teuet route %s %s`",
		RoutingBlockPrefix, runtime, model, item, cmp.Or(strings.Join(rest, " "), "none"))
}

func namedModelArm(arm armCandidate, model string, target int, desired, workTags []string) armCandidate {
	choice := arm
	m := model
	choice.model = &m
	choice.namedModel = true
	for _, cap := range arm.pool.ModelCapabilities {
		if strings.TrimSpace(cap.Name) != model {
			continue
		}
		choice.tier, choice.cost = cmp.Or(cap.Tier, domain.TierMid), cap.Cost
		// Adapters that encode effort in the model name pass named models verbatim without
		// mutating them; leave effort empty so no unapplied effort is recorded on the run.
		if !arm.pool.EffortInModel && len(cap.Efforts) > 0 {
			if profile, ok := pickProfile(cap, 0, target); ok {
				choice.effort, choice.tier, choice.cost = profile.Name, profile.Tier, profile.Cost
			}
		}
		choice.workTagMatch = countTagMatches(cap.Tags, workTags) > 0
		choice.tagMatches = countTagMatches(cap.Tags, desired)
		return choice
	}
	if len(arm.pool.Models) > 0 {
		choice.tier = domain.TierMid
	}
	return choice
}

func armHasCapabilities(arm armCandidate, entries []domain.RoutingEntry, role domain.RunRole, rebase bool, fleetRuntimes map[string]bool) bool {
	if !matchesWindows(arm.node, entries, role) || !machineAllows(entries, role, arm.node.ID) {
		return false
	}
	for _, e := range entries {
		if e.Plain() && e.Runtime != domain.WindowsCapability && !fleetRuntimes[e.Runtime] && !slices.Contains(arm.node.Capabilities, e.Runtime) {
			return false
		}
	}
	if _, model := namedWorkerModel(entries, role); model != "" {
		return entriesAllow(entries, role, arm.pool.Runtime, model, fleetRuntimes) && poolAllowsModel(arm.pool, model)
	}
	// A model-scoped entry must leave the pool at least one model to run.
	choices := modelArms(arm, 0, len(modelTiers)-1, nil, nil, rebase)
	return len(choices) == 0 && entriesAllow(entries, role, arm.pool.Runtime, "", fleetRuntimes) ||
		slices.ContainsFunc(choices, func(c armCandidate) bool {
			return entriesAllow(entries, role, c.pool.Runtime, modelName(c.model), fleetRuntimes)
		})
}

func matchesWindows(node domain.Node, entries []domain.RoutingEntry, role domain.RunRole) bool {
	if !role.UsesWindowsCapability() {
		return true
	}
	required := slices.ContainsFunc(entries, func(e domain.RoutingEntry) bool {
		return e.Plain() && e.Runtime == domain.WindowsCapability
	})
	return required == slices.Contains(node.Capabilities, domain.WindowsCapability)
}

func machineAllows(entries []domain.RoutingEntry, role domain.RunRole, nodeID domain.ID) bool {
	return role != domain.RunWorker || nodeID == "" || !slices.ContainsFunc(entries, func(e domain.RoutingEntry) bool {
		return e.Machine != "" && e.Machine != nodeID
	})
}

// RunForbidden reports whether the dossier's routing entries no longer allow a leased
// run, so a routing steer can replace it. A queued run is routed when a node asks for it.
func RunForbidden(d domain.Dossier, run domain.Run, nodes []domain.Node, pools []domain.PoolSnapshot) bool {
	fleet := fleetRuntimes(nodes, pools)
	entries := routingEntries(d.RequiredCapabilities)
	_, named := namedWorkerModel(entries, run.Role)
	if run.LeaseEpoch > 0 && run.NodeID != "" && run.Role.UsesWindowsCapability() {
		if i := slices.IndexFunc(nodes, func(node domain.Node) bool { return node.ID == run.NodeID }); i >= 0 &&
			!matchesWindows(nodes[i], entries, run.Role) {
			return true
		}
	}
	return run.LeaseEpoch > 0 &&
		(!machineAllows(entries, run.Role, run.NodeID) ||
			!entriesAllow(entries, run.Role, run.Runtime, modelName(run.Model), fleet) ||
			named == "" && run.Role == domain.RunWorker && d.MinModelTier != nil && run.ModelTier != nil &&
				tierRank(domain.ModelTier(*run.ModelTier)) < tierRank(*d.MinModelTier))
}

func poolCircuitEligible(pool domain.PoolSnapshot, inFlight int, now time.Time) bool {
	if broker.CircuitBlocked(pool, now) {
		return false
	}
	if pool.Circuit == domain.CircuitOpen {
		return inFlight < broker.RecoveryCapacity(pool, now)
	}
	units := remainingUnits(pool, inFlight)
	return units == nil || *units > 0
}

// filterArms applies the five SPEC §4.3 hard filters strictly in order:
// (1) data policy, (2) node acceptance declarations, (3) required capabilities,
// (4) quota circuit / remaining units, (5) the dossier's token/wall caps and model tier.
// Verifier and merge runs use no model, so they get one arm for each live node, without a
// pool. tiers holds the facts read from the ledger. capReason is non-empty when the dossier's own cap
// holds the run back. exclude adds not: entries from items the run reads without belonging to
// one (a coordinator run). returning names closed pools to keep, marked, for Pull to wait for.
func filterArms(
	nodes []domain.Node,
	pools []domain.PoolSnapshot,
	dossier *domain.Dossier,
	role domain.RunRole,
	tiers tierFacts,
	capReason string,
	inFlightByPool map[domain.ID]int,
	now time.Time,
	exclude []string,
	returning map[domain.ID]bool,
) filterOutcome {
	var candidates []armCandidate
	runtimes := fleetRuntimes(nodes, pools)
	nodeByID := make(map[domain.ID]domain.Node, len(nodes))
	for _, n := range nodes {
		if n.LostAt != nil {
			continue
		}
		nodeByID[n.ID] = n
		if isDeterministicRole(role) {
			candidates = append(candidates, armCandidate{node: n, pool: domain.PoolSnapshot{AllowedRepos: n.Repos}})
		}
	}

	for _, p := range pools {
		n, ok := nodeByID[p.NodeID]
		if !ok || p.Unavailable != "" || isDeterministicRole(role) {
			continue
		}
		candidates = append(candidates, armCandidate{
			node: n, pool: p, returning: returning[p.ID], units: remainingUnits(p, inFlightByPool[p.ID]),
		})
	}
	if len(candidates) == 0 {
		cause, resource := string(RejectNoPool), domain.WaitPool
		if len(nodeByID) == 0 {
			cause, resource = "no machine online", ""
		}
		return filterOutcome{waitReason: domain.WaitNode, rejection: RejectNoPool, cause: cause, resource: resource}
	}

	// Deterministic input order before filtering (K2).
	slices.SortFunc(candidates, func(a, b armCandidate) int {
		return cmp.Or(cmp.Compare(a.pool.ID, b.pool.ID), cmp.Compare(a.node.ID, b.node.ID))
	})

	var targets []domain.RepoTarget
	var capabilities []string
	if dossier != nil {
		targets, capabilities = dossier.RepoTargets, dossier.RequiredCapabilities
	}
	// Parsed apart: an exclusion may contradict the runtime an item names for its worker.
	entries := slices.Concat(routingEntries(capabilities), routingEntries(exclude))
	runtime, model := namedWorkerModel(entries, role)
	rebase := tiers.rebase
	missing := missingRepos(candidates, targets)
	for _, stage := range []struct {
		rejection Rejection
		wait      domain.WaitingOn
		allow     func(armCandidate) bool
	}{
		{RejectDataPolicy, domain.WaitNode, func(c armCandidate) bool { return allowsRepos(c.pool.AllowedRepos, targets) }},
		{RejectDeclaration, domain.WaitNode, func(c armCandidate) bool { return nodeAcceptsDossier(c.node, dossier, c.pool.Runtime) }},
		{RejectCapabilities, domain.WaitNode, func(c armCandidate) bool { return armHasCapabilities(c, entries, role, rebase, runtimes) }},
		{RejectQuota, domain.WaitQuota, func(c armCandidate) bool {
			return c.returning || poolCircuitEligible(c.pool, inFlightByPool[c.pool.ID], now)
		}},
	} {
		first := slices.IndexFunc(candidates, stage.allow)
		if first < 0 {
			if stage.rejection == RejectQuota {
				return filterOutcome{waitReason: stage.wait, rejection: stage.rejection, cause: quotaReason(candidates[0].pool), missing: missing, quotaPools: candidates}
			}
			cause := string(stage.rejection)
			if stage.rejection == RejectCapabilities && model != "" && dossier != nil {
				cause = namedModelBlock(*dossier, runtime, model, nodes, pools)
			}
			return filterOutcome{waitReason: stage.wait, rejection: stage.rejection, cause: cause, missing: missing, blocked: candidates}
		}
		candidates = slices.DeleteFunc(candidates[first:], func(c armCandidate) bool { return !stage.allow(c) })
	}

	// Filter (5): the dossier's token/wall caps, then its model-tier constraint (§10.1, §10.3).
	if capReason != "" {
		return filterOutcome{waitReason: domain.WaitBudget, rejection: RejectBudget, cause: capReason}
	}
	if isDeterministicRole(role) {
		return filterOutcome{survivors: candidates, waitReason: domain.WaitNone}
	}
	floor := tierRank(domain.BaseTier(dossier, role, rebase, tiers.irreversible))
	target := floor
	if dossier != nil {
		target = tierRank(tiers.target(*dossier, role))
	}
	desired, workTags := desiredTags(dossier, role, rebase), desiredTags(dossier, "", rebase)
	if model != "" {
		for i, arm := range candidates {
			choice := namedModelArm(arm, model, target, desired, workTags)
			choice.band = max(min(tierRank(choice.tier), target), 0)
			candidates[i] = choice
		}
		return filterOutcome{survivors: candidates, waitReason: domain.WaitNone}
	}
	choices := func(floor, target int) (out []armCandidate) {
		for _, arm := range candidates {
			for _, choice := range modelArms(arm, floor, target, desired, workTags, rebase) {
				if entriesAllow(entries, role, arm.pool.Runtime, modelName(choice.model), runtimes) {
					choice.band = min(tierRank(choice.tier), target)
					choice.reviewPreferred = tiers.preferHigh && choice.band == target
					choice.preferred = slices.ContainsFunc(entries, func(e domain.RoutingEntry) bool {
						return e.Prefer && e.Covers(choice.pool.Runtime, modelName(choice.model))
					})
					out = append(out, choice)
				}
			}
		}
		return out
	}
	if arms := choices(floor, target); len(arms) > 0 {
		return filterOutcome{survivors: arms, waitReason: domain.WaitNone}
	}
	var offered []string
	for _, c := range choices(0, len(modelTiers)-1) {
		offered = append(offered, fmt.Sprintf("%s (%s)", modelName(c.model), c.tier))
	}
	slices.Sort(offered)
	return filterOutcome{waitReason: domain.WaitNode, rejection: RejectModelTier, cause: fmt.Sprintf(
		"%s: required tier %s, offered models: %s", RejectModelTier, modelTiers[floor],
		cmp.Or(strings.Join(slices.Compact(offered), ", "), "none"))}
}

// WorkerEligibility explains enqueue-time eligibility from the same snapshot used for admission.
// An item that only waits for a quota with a known reset is eligible. When only a pool without
// a known reset meets the model tier, the quota is the cause.
func WorkerEligibility(d domain.Dossier, nodes []domain.Node, pools []domain.PoolSnapshot, budget BudgetFacts, now time.Time) Rejection {
	const role = domain.RunWorker
	eligible := func(returns func(domain.PoolSnapshot) bool) Rejection {
		returning := map[domain.ID]bool{}
		for _, p := range pools {
			returning[p.ID] = returns(p)
		}
		return filterArms(nodes, pools, &d, role, tierFacts{}, budget.Dossier(d).capReached(d.Budget, role, false), nil, now, nil, returning).rejection
	}
	rejection := eligible(func(p domain.PoolSnapshot) bool { return resetKnown(p, now) })
	if rejection == RejectModelTier && eligible(func(domain.PoolSnapshot) bool { return true }) == "" {
		return RejectQuota
	}
	return rejection
}

// workerPin finds the hard runtime or model and the entries to keep if it becomes a preference.
func workerPin(d domain.Dossier, nodes []domain.Node, pools []domain.PoolSnapshot) (pin domain.RoutingEntry, rest []string) {
	fleet := fleetRuntimes(nodes, pools)
	for i, e := range routingEntries(d.RequiredCapabilities) {
		if e.Not || e.Prefer || e.Machine != "" || e.Plain() && !fleet[e.Runtime] {
			rest = append(rest, d.RequiredCapabilities[i])
		} else {
			pin = e
		}
	}
	return pin, rest
}

// StuckRuntime names the runtime that d is restricted to when none of its pools has quota for d now
// and a pool of another runtime with quota meets the tier once rest replaces the routing entries.
// Otherwise runtime is empty.
func StuckRuntime(d domain.Dossier, nodes []domain.Node, pools []domain.PoolSnapshot, runs []domain.Run, quotaFailures map[domain.ID]bool, now time.Time) (runtime string, rest []string) {
	pin, rest := workerPin(d, nodes, pools)
	runtime = pin.Runtime
	if runtime == "" {
		return "", nil
	}
	inFlight := countInFlight(runs)
	filter := func() filterOutcome {
		return filterArms(nodes, pools, &d, domain.RunWorker, tierFacts{}, "", inFlight, now, nil, nil)
	}
	blocked := filter()
	if blocked.rejection != RejectQuota || slices.ContainsFunc(blocked.quotaPools, func(c armCandidate) bool {
		fraction := c.pool.RemainingFraction
		units := remainingUnits(c.pool, 0)
		measuredEmpty := units != nil && *units == 0 || fraction.Unavailable == "" && fraction.Value != nil && *fraction.Value == 0
		return broker.CircuitBlocked(c.pool, now) && !quotaFailures[c.pool.ID] && !measuredEmpty
	}) {
		return "", nil
	}
	d.RequiredCapabilities = rest
	if !slices.ContainsFunc(filter().survivors, func(c armCandidate) bool { return c.pool.Runtime != runtime }) {
		return "", nil
	}
	return runtime, rest
}

// resetKnown reports whether the pool's quota has a reset ahead or just due. A retry within
// BackoffCap is only the broker's own backoff.
func resetKnown(p domain.PoolSnapshot, now time.Time) bool {
	if p.ResetsAt != nil {
		return now.Before(p.ResetsAt.Add(QuotaWaitOverdueGrace))
	}
	return p.RetryAt != nil && p.RetryAt.After(now.Add(broker.BackoffCap))
}

// WorkerStateReady reports whether an item in the state of d can get a worker.
func WorkerStateReady(d domain.Dossier) bool {
	return roleEligibleForState(domain.RunWorker, d.State)
}

// AttachRuntimeRoles projects the configured model roles for Fleet. Item-specific routing
// and transient quota or capacity can narrow the choices when an item actually runs.
func AttachRuntimeRoles(nodes []domain.NodeStatus, pools []domain.PoolSnapshot) {
	byNode := make(map[domain.ID][]domain.PoolSnapshot)
	for _, pool := range pools {
		if pool.Runtime != "" && configuredModelPool(pool) {
			byNode[pool.NodeID] = append(byNode[pool.NodeID], pool)
		}
	}
	for i := range nodes {
		node := &nodes[i]
		if node.SupervisorOnly || node.RetiredAt != nil {
			continue
		}
		takesItems := AcceptsOwner(node.Owner, node.QuotaSharing, node.AcceptFrom, node.Owner) ||
			ServesOthers(node.Owner, node.QuotaSharing, node.AcceptFrom)
		roles := make(map[domain.RunRole][]string)
		for _, pool := range byNode[node.ID] {
			if !slices.Contains(node.Runtimes, pool.Runtime) {
				continue
			}
			for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunCoordinator} {
				if takesItems && len(configuredModelArms(pool, role)) > 0 {
					roles[role] = append(roles[role], pool.Runtime)
				}
			}
		}
		for role, names := range roles {
			slices.Sort(names)
			roles[role] = slices.Compact(names)
		}
		node.RuntimeRoles = roles
	}
}

func configuredModelPool(pool domain.PoolSnapshot) bool {
	return pool.Unavailable == "" && (pool.ReservePercent == nil || *pool.ReservePercent < 100)
}

func configuredModelArms(pool domain.PoolSnapshot, role domain.RunRole) []armCandidate {
	rebase := role == domain.RunWorker
	floor := tierRank(domain.BaseTier(nil, role, rebase))
	return modelArms(armCandidate{pool: pool}, floor, floor, nil, nil, rebase)
}

// CoordinatorPoolConfigured checks the static requirements for the lease of a coordinator
// run about items, including their owners and exclusions. A pool
// reserved at 100% needs a configuration change before it can serve a wake.
// Transient quota and node outages can recover on their own.
func CoordinatorPoolConfigured(nodes []domain.Node, pools []domain.PoolSnapshot, items ...domain.Dossier) bool {
	entries := routingEntries(itemExclusions(items))
	for _, pool := range pools {
		if !configuredModelPool(pool) {
			continue
		}
		if !slices.ContainsFunc(nodes, func(node domain.Node) bool {
			return node.ID == pool.NodeID && nodeAcceptsDossier(node, nil, pool.Runtime) && acceptsOwners(node, items)
		}) {
			continue
		}
		if slices.ContainsFunc(configuredModelArms(pool, domain.RunCoordinator), func(arm armCandidate) bool {
			return entriesAllow(entries, domain.RunCoordinator, pool.Runtime, modelName(arm.model), nil)
		}) {
			return true
		}
	}
	return false
}

func remainingUnits(p domain.PoolSnapshot, inFlight int) *int {
	if p.RemainingUnits.Value == nil || p.RemainingUnits.Unavailable != "" {
		return nil
	}
	return new(*p.RemainingUnits.Value - inFlight)
}

func modelName(m *string) string {
	if m == nil {
		return ""
	}
	return *m
}

// trueFirst orders a before b when only a holds.
func trueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// rankArms orders hard-filter survivors deterministically by the ranking of SPEC §4.3.
// static applies the tier and cost rules of a routing bucket without enough runs instead of
// exploration.
func rankArms(arms []armCandidate, static bool) []armCandidate {
	unpriced := make(map[int]bool)
	for _, c := range arms {
		unpriced[c.band] = unpriced[c.band] || c.cost == nil
	}
	sorted := slices.Clone(arms)
	slices.SortStableFunc(sorted, func(a, b armCandidate) int {
		order := cmp.Or(
			trueFirst(!a.returning, !b.returning),
			trueFirst(a.otherVendor, b.otherVendor),
			trueFirst(a.reviewPreferred, b.reviewPreferred),
			trueFirst(a.preferred, b.preferred),
			trueFirst(a.previous, b.previous),
			cmp.Compare(b.band, a.band),
			trueFirst(a.workTagMatch, b.workTagMatch),
			cmp.Compare(b.resume, a.resume),
			cmp.Compare(a.failed, b.failed),
		)
		if order != 0 {
			return order
		}
		byCost := static && !unpriced[a.band]
		nearest := cmp.Compare(tierRank(a.tier), tierRank(b.tier))
		if byCost {
			order = cmp.Or(cmp.Compare(*a.cost, *b.cost), -nearest)
		} else if static {
			order = nearest
		}
		order = cmp.Or(order, trueFirst(!broker.Degraded(a.pool), !broker.Degraded(b.pool)), cmp.Compare(b.tagMatches, a.tagMatches))
		if order == 0 && a.score != nil && b.score != nil {
			if !static {
				order = trueFirst(a.score.Explored, b.score.Explored)
			}
			order = cmp.Or(order, cmp.Compare(b.score.Score, a.score.Score))
		}
		if order == 0 && a.units != nil && b.units != nil {
			order = cmp.Compare(*b.units, *a.units)
		}
		order = cmp.Or(order, cmp.Compare(a.pool.ID, b.pool.ID), cmp.Compare(a.node.ID, b.node.ID))
		if order != 0 || static && !byCost {
			return order // models without complete costs keep their declared order
		}
		return cmp.Compare(modelName(a.model), modelName(b.model))
	})
	return sorted
}

// choose walks the fleet ranking and uses a returning pool to explain a wait
// when no other candidate has room.
func (u usage) choose(run domain.Run, ranked []armCandidate, room map[domain.ID]domain.NodeCapacity, hold func(armCandidate) (string, string), repo domain.ID, queue *leaseQueue) (armCandidate, domain.DossierWait) {
	var wait domain.DossierWait
	for _, a := range ranked {
		id := a.node.ID
		c, known := room[id]
		if scoped, ok := c.ByRepo[repo]; ok {
			c = scoped
		}
		more := c.ModelRoom(run.Role)
		modelReason, checkReason, _ := strings.Cut(c.Reason, domain.CheckCapacitySeparator)
		modelReason, reviewReason, _ := strings.Cut(modelReason, domain.ReviewCapacitySeparator)
		var reason, resource, cause string
		live := queue != nil && queue.runningNodes[id]
		place := false
		switch {
		case run.Role == domain.RunMerge:
			return a, domain.DossierWait{}
		case run.Role == domain.RunVerifier:
			if !known || c.Verifiers > 0 && u.busy["verify/"+id] < c.Verifying+c.Verifiers {
				return a, domain.DossierWait{}
			}
			place = true
			reason = fmt.Sprintf("waiting for verification on %s", id)
			resource = domain.WaitCheckPlace
			if queue != nil && c.Verifiers > 0 && queue.liveUsage.busy["verify/"+id] < c.Verifying+c.Verifiers {
				cause = domain.WaitQueueTurn
			}
			if checkReason != "" {
				resource = capacityResource(checkReason)
				cause = cmp.Or(cause, resource, domain.WaitCheckPlace)
				reason = fmt.Sprintf("waiting for %s on %s (verification)", checkReason, id)
			}
			if checkReason == "" && c.CheckMemoryLimited {
				resource = domain.WaitMemory
			}
		case a.returning:
			if wait.WaitingOn != domain.WaitQuota {
				wait = quotaWait(a.pool)
			}
		case u.reached["node/"+id].Scope != "":
			if wait.Detail == nil {
				wait = limitWait(u.reached["node/"+id])
				wait.BehindLiveRun = live
				if queue != nil && queue.liveUsage.reached["node/"+id].Scope == "" {
					wait.LeaseCause = domain.WaitQueueTurn
				}
			}
		case known && (more <= 0 || u.busy["node/"+id] >= c.Active+more):
			place = true
			limit := modelReason
			if run.Role != domain.RunWorker && run.Role != "" {
				if more == 0 && c.More > 0 {
					limit = "memory"
				}
				limit = cmp.Or(reviewReason, limit)
			}
			resource = capacityResource(limit)
			if queue != nil {
				switch {
				case more > 0 && queue.liveUsage.busy["node/"+id] < c.Active+more:
					cause = domain.WaitQueueTurn
				case run.Role == domain.RunAuditor && run.DossierID != nil && slices.ContainsFunc(queue.holders, func(prior domain.Run) bool {
					return prior.NodeID == id && prior.Role == domain.RunReviewer &&
						prior.DossierID != nil && *prior.DossierID == *run.DossierID && prior.IntentRev == run.IntentRev
				}):
					cause = domain.WaitEarlierRun
				}
			}
			reason = fmt.Sprintf("waiting for %s on %s (%s/%s)", cmp.Or(limit, "capacity"), id, a.pool.Runtime, modelName(a.model))
		case slices.Contains(c.Checking, a.pool.Runtime): // its pool can still be open from before a restart
			reason = "waiting for the first check of " + a.pool.Runtime
			resource = domain.WaitCheckPlace
		default:
			if hold != nil {
				reason, cause = hold(a)
				if reason != "" {
					place = true
					break
				}
			}
			return a, domain.DossierWait{}
		}
		if wait.Detail == nil {
			if c.Memory != "" && (resource == domain.WaitMemory || strings.HasPrefix(reason, "waiting for memory pressure")) {
				reason += " · " + c.Memory
			}
			wait = domain.DossierWait{WaitingOn: domain.WaitNode, LeaseCause: cmp.Or(cause, resource, domain.WaitCapacity),
				BehindLiveRun: live && place && resource != domain.WaitPool,
				Detail:        &domain.WaitDetail{Token: reason, Resource: resource, Shared: "node:" + string(id)}}
		}
	}
	return armCandidate{}, wait
}

// Capacity reasons arrive in the heartbeat's role-specific text, including from older nodes.
func capacityResource(reason string) string {
	switch {
	case strings.HasPrefix(reason, "CPU pressure"), strings.HasPrefix(reason, "memory pressure"):
		return domain.WaitPressure
	case strings.HasPrefix(reason, "memory"):
		return domain.WaitMemory
	case strings.HasPrefix(reason, "given limit"), strings.HasPrefix(reason, "automatic"):
		return domain.WaitLimit
	case strings.HasPrefix(reason, "pool"):
		return domain.WaitPool
	}
	return ""
}

func quotaWait(p domain.PoolSnapshot) domain.DossierWait {
	return domain.DossierWait{WaitingOn: domain.WaitQuota, Until: cmp.Or(p.ResetsAt, p.RetryAt),
		Detail: &domain.WaitDetail{Token: quotaReason(p), Ref: p.ID}}
}

func quotaReason(p domain.PoolSnapshot) string {
	reason := "waiting for quota of " + string(p.ID) + " (" + p.Runtime + ")"
	if at := cmp.Or(p.ResetsAt, p.RetryAt); at != nil {
		reason += " until " + domain.UTC(*at).Format(time.RFC3339)
	}
	return reason
}

func limitWait(l domain.RunLimit) domain.DossierWait {
	token := fmt.Sprintf("limit:%s:%d", l.Scope, l.Max)
	return domain.DossierWait{WaitingOn: domain.WaitNone, Detail: &domain.WaitDetail{Resource: domain.WaitLimit, Token: token, Ref: domain.ID(l.By.String()), Shared: token}}
}

// vendorRule is the vendor part of the waits in SPEC §4.3: how long a review or audit waits
// for a vendor other than avoid's. The zero value holds nothing.
type vendorRule struct {
	avoid   domain.PoolSnapshot
	minutes int // below 0 without end
}

// authorVendorRule reads the active policy, so a changed value also ends the wait of items
// pinned to an older one.
func authorVendorRule(ctx context.Context, r store.Reader, d domain.Dossier, role domain.RunRole) (vendorRule, error) {
	author, err := reviewAuthorPool(ctx, r, d, role)
	if err != nil || domain.PoolVendor(author) == "" {
		return vendorRule{}, err
	}
	_, autonomy, err := genome.ReadAutonomyPolicy(ctx, r, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return vendorRule{}, err
	}
	return vendorRule{author, cmp.Or(autonomy.OtherVendorWaitMinutes, defaultVendorWaitMinutes)}, nil
}

func reviewAuthorPool(ctx context.Context, r store.Reader, d domain.Dossier, role domain.RunRole) (domain.PoolSnapshot, error) {
	if role == domain.RunReviewer && (d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev) {
		// Design review has no code delivery yet; resolve the design worker's pool.
		d.Delivery, role = nil, domain.RunAuditor
	}
	return genome.AuthorPool(ctx, r, d, role)
}

// hold returns the arms a run queued for age may use and whether it holds others back. A
// limited wait needs an arm of another vendor to wait for; a wait without end does not, and
// only a declared vendor ends it.
func (v vendorRule) hold(arms []armCandidate, age time.Duration) ([]armCandidate, bool) {
	if domain.PoolVendor(v.avoid) == "" || v.minutes >= 0 && int(age/time.Minute) >= v.minutes {
		return arms, false
	}
	other := slices.DeleteFunc(slices.Clone(arms), func(c armCandidate) bool {
		return domain.SamePoolVendor(v.avoid, c.pool) || v.minutes < 0 && strings.TrimSpace(c.pool.Vendor) == ""
	})
	if v.minutes >= 0 && len(other) == 0 {
		return arms, false
	}
	return other, len(other) < len(arms)
}

// returningPools reports the pools closed for a quota that returns soon (SPEC §8.5). The
// circuit's opening bounds the wait, so a reset time that keeps moving cannot extend it.
func returningPools(ctx context.Context, r store.Reader, pools []domain.PoolSnapshot, inFlight map[domain.ID]int, now time.Time) (map[domain.ID]bool, error) {
	soon := make(map[domain.ID]bool)
	for _, p := range pools {
		if p.Unavailable == "" && p.Circuit == domain.CircuitOpen && p.ResetsAt != nil && !poolCircuitEligible(p, inFlight[p.ID], now) &&
			!p.ResetsAt.After(now.Add(QuotaWaitWindow)) && now.Before(p.ResetsAt.Add(QuotaWaitOverdueGrace)) {
			soon[p.ID] = false
		}
	}
	if len(soon) == 0 {
		return soon, nil
	}
	opened, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventPoolCircuitOpened}})
	for _, row := range opened {
		if _, ok := soon[row.EntityID]; ok {
			soon[row.EntityID] = now.Before(row.At.Add(QuotaWaitWindow + QuotaWaitOverdueGrace))
		}
	}
	return soon, err
}

// CapacityWait returns until when a queued run waits for provider capacity: every pool that
// could take it has a scheduled retry, or one of them returns soon and none has quota now.
func CapacityWait(ctx context.Context, r store.Reader, d *domain.Dossier, run domain.Run, nodes []domain.Node, pools []domain.PoolSnapshot, now time.Time) (time.Time, error) {
	tiers, err := readTierFacts(ctx, r, d, run, nil)
	if err != nil {
		return time.Time{}, err
	}
	returning, err := returningPools(ctx, r, pools, nil, now)
	if err != nil {
		return time.Time{}, err
	}
	items, err := CoordinatorItems(ctx, r, run)
	if err != nil {
		return time.Time{}, err
	}
	exclude, err := runExclusions(ctx, r, run, pools, items...)
	if err != nil {
		return time.Time{}, err
	}
	all := make(map[domain.ID]bool, len(pools))
	for _, p := range pools {
		all[p.ID] = true
	}
	var until, reset time.Time
	unscheduled := false
	for _, arm := range filterArms(servingNodes(nodes, run, items), pools, d, run.Role, tiers, "", nil, now, exclude, all).survivors {
		if poolCircuitEligible(arm.pool, 0, now) {
			return time.Time{}, nil
		}
		if returning[arm.pool.ID] && !tiers.preferHigh && (reset.IsZero() || arm.pool.ResetsAt.Before(reset)) {
			reset = domain.UTC(*arm.pool.ResetsAt)
		}
		if !broker.ProviderWait(arm.pool, now) {
			unscheduled = true
		} else if until.IsZero() || arm.pool.RetryAt.Before(until) {
			until = domain.UTC(*arm.pool.RetryAt)
		}
	}
	if !reset.IsZero() {
		return reset, nil
	}
	if unscheduled {
		return time.Time{}, nil
	}
	return until, nil
}

// CoordinatorRetries maps current coordinator runs, including shards, to the
// items enrolled in their provider retry window.
func CoordinatorRetries(ctx context.Context, r store.Reader, dossiers map[domain.ID]domain.Dossier, runs []domain.Run, nodes []domain.Node, pools []domain.PoolSnapshot, at time.Time) (map[domain.ID]time.Time, error) {
	retries := make(map[domain.ID]time.Time)
	shards := make(map[domain.ID]time.Time)
	byPool := make(map[domain.ID]domain.PoolSnapshot)
	for _, pool := range pools {
		byPool[pool.ID] = pool
	}
	for _, run := range runs {
		if run.Role != domain.RunCoordinator || run.EndedAt != nil || run.Kind.In(domain.KindShadow, domain.KindAudit) {
			continue
		}
		var d domain.Dossier
		var exists bool
		if run.DossierID != nil {
			d, exists = dossiers[*run.DossierID]
		}
		if run.DossierID != nil && (!exists || d.Intent.Rev != run.IntentRev || d.WaitingOn != domain.WaitL2) {
			continue
		}
		var until time.Time
		if run.LeaseEpoch == 0 {
			var item *domain.Dossier
			if exists {
				item = &d
			}
			var err error
			until, err = CapacityWait(ctx, r, item, run, nodes, pools, at)
			if err != nil {
				return nil, err
			}
		} else if pool := byPool[run.PoolID]; run.LeaseExpiresAt != nil && at.Before(*run.LeaseExpiresAt) && broker.ProviderWait(pool, at) {
			until = *pool.RetryAt
		}
		if until.IsZero() {
			continue
		}
		if run.DossierID == nil {
			shards[run.ID] = until
		} else {
			retries[d.ID] = until
		}
	}
	if len(shards) > 0 {
		wakes, err := r.WakeTriggers(ctx, "", false)
		if err != nil {
			return nil, err
		}
		for _, wake := range wakes {
			if d, ok := dossiers[wake.DossierID]; ok && d.WaitingOn == domain.WaitL2 && wake.IntentRev == d.Intent.Rev && wake.ConsumedByRunID != nil {
				if until := shards[*wake.ConsumedByRunID]; !until.IsZero() {
					retries[d.ID] = until
				}
			}
		}
	}
	return retries, nil
}
