package kernel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

func canPlan(actor domain.Principal) bool {
	return actor.Kind == domain.PrincipalHuman || actor.Kind == domain.PrincipalL3
}

func makeIntent(draft domain.IntentDraft, rev domain.Revision, targets []domain.RepoTarget) (domain.Intent, error) {
	if strings.TrimSpace(draft.Goal) == "" {
		return domain.Intent{}, invalid("intent requires a goal")
	}
	title, err := validTitle(draft.Title)
	if err != nil {
		return domain.Intent{}, err
	}
	draft.Title = title
	seen := make(map[domain.ID]bool)
	oneRepository := len(targets) == 1 && targets[0].Place == ""
	for _, item := range draft.Acceptance {
		if strings.TrimSpace(string(item.ID)) == "" || strings.TrimSpace(item.Spec) == "" || seen[item.ID] {
			return domain.Intent{}, invalid("acceptance requires unique check IDs and a specification")
		}
		if err := item.Validate(); err != nil {
			return domain.Intent{}, invalid(err.Error())
		}
		if item.BeforeLanding && len(targets) == 0 {
			return domain.Intent{}, invalid("before_landing requires a repository target")
		}
		switch item.Kind {
		case domain.CheckProbe:
			if !item.Required {
				return domain.Intent{}, invalid("probe checks must be required: the verifier runs only required probes")
			}
			// fail_on_base compares the delivery against a single base commit (SPEC
			// §2.1), which only an item with exactly one repository has.
			if item.FailOnBase && !oneRepository {
				return domain.Intent{}, invalid("fail_on_base checks require a single repository")
			}
		case domain.CheckHuman, domain.CheckReview:
		case domain.CheckMutation:
			if !oneRepository {
				return domain.Intent{}, invalid("mutation checks require a single repository")
			}
			if _, err := plugin.ParseMutationSpec(item.Spec); err != nil {
				return domain.Intent{}, invalid(err.Error())
			}
		default:
			return domain.Intent{}, invalid("unknown acceptance check kind")
		}
		seen[item.ID] = true
	}
	hash, err := draft.ContentHash()
	if err != nil {
		return domain.Intent{}, err
	}
	draft.Acceptance = append([]domain.Check{}, draft.Acceptance...)
	return domain.Intent{IntentDraft: draft, Rev: rev, SHA256: hash}, nil
}

func (c command) validateReferences(targets []domain.RepoTarget, deps []domain.ID) error {
	var missing []string
	for _, target := range targets {
		_, err := c.tx.Repository(c.ctx, target.RepoID)
		if errors.Is(err, store.ErrNotFound) {
			missing = append(missing, fmt.Sprintf("repo_id %q is not registered", target.RepoID))
		} else if err != nil {
			return err
		}
	}
	for _, id := range domain.OrderedIDs(deps) {
		_, err := c.tx.Dossier(c.ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			missing = append(missing, fmt.Sprintf("depends_on %q names no item", id))
		} else if err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		return invalid(strings.Join(missing, ", "))
	}
	return nil
}

// dependencyDepth finds the longest upstream chain and rejects a cycle with its path.
func (c command) dependencyDepth(id domain.ID, deps []domain.ID) (int, error) {
	depths := make(map[domain.ID]int)
	var path []domain.ID
	var visit func(domain.ID) (int, error)
	visit = func(current domain.ID) (int, error) {
		if at := slices.Index(path, current); at >= 0 {
			return 0, c.cycle(append(path[at:], current))
		}
		if depth, ok := depths[current]; ok {
			return depth, nil
		}
		upstream := deps
		if current != id {
			if strings.TrimSpace(string(current)) == "" {
				return 0, invalid("empty dependency ID")
			}
			d, err := c.tx.Dossier(c.ctx, current)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return 0, err
			}
			upstream = d.DependsOn
		}
		path = append(path, current)
		longest := 0
		for _, dep := range upstream {
			depth, err := visit(dep)
			if err != nil {
				return 0, err
			}
			longest = max(longest, depth+1)
		}
		path = path[:len(path)-1]
		depths[current] = longest
		return longest, nil
	}
	return visit(id)
}

func (c command) cycle(path []domain.ID) error {
	names := make([]string, len(path))
	for i, id := range path {
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		names[i] = cmp.Or(d.Handle.Handle, string(id))
	}
	return invalid("dependency cycle: " + strings.Join(names, " after "))
}

func checkDossierBudget(b domain.Budget) error {
	switch {
	case b.TokensCap != nil && *b.TokensCap <= 0:
		return invalid(fmt.Sprintf("tokens_cap must be greater than 0, got %d", *b.TokensCap))
	case b.WallCap != nil && *b.WallCap <= 0:
		return invalid(fmt.Sprintf("wall_cap must be greater than 0, got %s", *b.WallCap))
	case b.CostCap != nil && !validCost(*b.CostCap):
		return invalid("invalid dossier budget")
	}
	return nil
}

// repoTargets copies explicit targets, or defaults the only registered repository with a
// checkout. The branch each names, else the one item selects (zero for a new one), has to be
// listed; item keeps the branch of a repository it already has.
// The result is never nil: an empty slice is a dossier with no merge target.
func (c command) repoTargets(draft []domain.RepoTarget, item domain.Dossier) ([]domain.RepoTarget, error) {
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return nil, err
	}
	targets := append([]domain.RepoTarget{}, draft...)
	if draft == nil {
		checkouts := slices.DeleteFunc(slices.Clone(repos), domain.Repository.External)
		if len(checkouts) > 1 {
			return nil, invalid("several repositories are registered: name the target with --repo-target, or pass --no-repo (an empty repo_targets list) for an item without an outside target")
		}
		for _, repo := range checkouts {
			targets = append(targets, domain.RepoTarget{RepoID: repo.ID})
		}
	}
	for i := range targets {
		t := &targets[i]
		t.Place, t.Publishes = "", false // only L0 names a place
		if t.Branch != "" && !strings.HasPrefix(t.Branch, "refs/") {
			t.Branch = "refs/heads/" + t.Branch
		}
		if t.Branch != "" && (!branchPattern.MatchString(t.Branch) || domain.IsFleetBranch(t.Branch)) {
			return nil, invalid(fmt.Sprintf("an item cannot land on %q: name a working branch such as integration that is no fleet branch", t.Branch))
		}
	}
	for _, repo := range repos {
		i := slices.IndexFunc(targets, func(t domain.RepoTarget) bool { return t.RepoID == repo.ID })
		if i < 0 {
			continue
		}
		had := slices.IndexFunc(item.RepoTargets, func(t domain.RepoTarget) bool { return t.RepoID == repo.ID })
		if had >= 0 {
			if targets[i].PathsHint == nil {
				targets[i].PathsHint = item.RepoTargets[had].PathsHint
			}
			targets[i].PreserveDirtyCheckout = targets[i].PreserveDirtyCheckout || item.RepoTargets[had].PreserveDirtyCheckout
		}
		if repo.External() {
			if targets[i].Branch != "" {
				_, err := repo.Target(targets[i].Branch)
				return nil, invalid(err.Error())
			}
			if len(targets) > 1 {
				return nil, invalid(repo.Root + " is an external place without a checkout: its item names no other repository, because several repositories publish commits only")
			}
			targets[i].Publishes = len(repo.Targets) > 0
			targets[i].Place = strings.TrimPrefix(repo.Root, domain.ExternalRootPrefix)
			continue
		}
		if had >= 0 {
			keeps, _ := dispatch.ItemBranch(repo, item)
			if named := targets[i].Branch; named != "" && named != keeps {
				return nil, invalid(fmt.Sprintf("the item lands on %s and keeps that branch; create another item for %s", keeps, named))
			}
			targets[i].Branch = item.RepoTargets[had].Branch
		} else if named := targets[i].Branch; named != "" && len(repo.Targets) == 0 && repo.Lacks(named) {
			return nil, invalid(fmt.Sprintf("repository %s has no branch %s", repo.ID, named))
		}
		branch, _ := dispatch.ItemBranch(repo, domain.Dossier{ID: item.ID, RepoTargets: targets})
		if _, err := repo.Target(branch); err != nil {
			return nil, invalid(err.Error())
		}
	}
	seen := make(map[domain.ID]bool, len(targets))
	for i := range targets {
		if seen[targets[i].RepoID] {
			return nil, invalid("repository targets must be distinct")
		}
		seen[targets[i].RepoID] = true
		targets[i].PathsHint = append([]string{}, targets[i].PathsHint...)
	}
	return targets, nil
}

func (s *service) CreateDossier(ctx context.Context, actor domain.Principal, draft domain.DossierDraft) (domain.Dossier, error) {
	if !canPlan(actor) {
		return domain.Dossier{}, ErrForbidden
	}
	token := draft.ActionToken
	draft.ActionToken = ""
	mark, err := actionMark(token, draft)
	if err != nil {
		return domain.Dossier{}, err
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Dossier, error) {
		prior, err := c.priorAction(mark)
		if err != nil {
			return domain.Dossier{}, err
		}
		if prior != nil {
			return c.tx.Dossier(ctx, prior.EntityID)
		}
		if actor.Kind == domain.PrincipalHuman && draft.Owner != "" {
			if err := c.requireMayChangeItem(draft.Owner, ""); err != nil {
				return domain.Dossier{}, err
			}
		}
		return c.createDossierMarked(draft, mark)
	})
}

func (c command) createDossier(draft domain.DossierDraft) (domain.Dossier, error) {
	return c.createDossierMarked(draft, nil)
}

func (c command) createDossierMarked(draft domain.DossierDraft, mark *domain.ActionMark) (domain.Dossier, error) {
	if draft.Priority != nil && *draft.Priority < 0 {
		return domain.Dossier{}, invalid("priority must be nonnegative")
	}
	if draft.DueOn != "" && c.actor.Kind != domain.PrincipalHuman {
		return domain.Dossier{}, ErrForbidden
	}
	if err := validateDate("due_on", draft.DueOn); err != nil {
		return domain.Dossier{}, err
	}
	if c.actor.Kind == domain.PrincipalL3 {
		draft.Owner = c.actor.ID
	}
	if strings.TrimSpace(string(draft.Owner)) == "" || draft.Owner == l0.ID {
		return domain.Dossier{}, invalid("dossier requires a human owner")
	}
	if draft.KRID == "" {
		var err error
		draft.KRID, err = c.unfiled()
		if err != nil {
			return domain.Dossier{}, err
		}
	}
	if err := c.requireOpenKR(draft.KRID); err != nil {
		return domain.Dossier{}, err
	}
	if draft.Weight != "" {
		return domain.Dossier{}, invalid(domain.WeightRemoved)
	}
	if draft.ComplexityTier != nil {
		switch *draft.ComplexityTier {
		case domain.ComplexityS, domain.ComplexityM, domain.ComplexityL:
		default:
			return domain.Dossier{}, invalid("unknown complexity tier")
		}
	}
	var minTier *domain.ModelTier
	if draft.MinModelTier != nil {
		if !validModelTier(*draft.MinModelTier) {
			return domain.Dossier{}, invalid("unknown minimum model tier")
		}
		t := *draft.MinModelTier
		minTier = &t
	}
	var reqCaps []string
	if len(draft.RequiredCapabilities) > 0 {
		var err error
		reqCaps, err = c.validateRouting(draft.RequiredCapabilities)
		if err != nil {
			return domain.Dossier{}, err
		}
	}
	if err := checkDossierBudget(draft.Budget); err != nil {
		return domain.Dossier{}, err
	}
	if err := c.validateReferences(draft.RepoTargets, draft.DependsOn); err != nil {
		return domain.Dossier{}, err
	}
	// Resolve targets before the intent so a mutation check sees the defaulted
	// repository.
	targets, err := c.repoTargets(draft.RepoTargets, domain.Dossier{})
	if err != nil {
		return domain.Dossier{}, err
	}
	requirements := 0
	for _, line := range strings.Split(draft.Intent.Goal, "\n") {
		i := 0
		for i < len(line) && line[i] >= '0' && line[i] <= '9' {
			i++
		}
		if i > 0 && i < len(line) && line[i] == '.' {
			requirements++
		}
	}
	required := 0
	for _, item := range draft.Intent.Acceptance {
		if item.Required && item.Kind != domain.CheckReview {
			required++
		}
	}
	if requirements > required {
		return domain.Dossier{}, invalid(fmt.Sprintf("goal has %d numbered requirements but %d required checks", requirements, required))
	}
	id, policyVer := c.s.ids.NewID(), c.s.cfg.PolicyPackVer
	if err := c.ensureGenome(); err != nil {
		return domain.Dossier{}, err
	}
	if err := c.sweepComparingChanges(); err != nil {
		return domain.Dossier{}, err
	}
	active, err := c.s.cfg.Genome.Active(c.ctx, c.tx, domain.TrackPolicyPack)
	if err != nil {
		return domain.Dossier{}, err
	}
	policyVer = active.Label
	if err := c.addRuleChecks(&draft.Intent, nil, policyVer, draft.Tags); err != nil {
		return domain.Dossier{}, err
	}
	intent, err := makeIntent(draft.Intent, 1, targets)
	if err != nil {
		return domain.Dossier{}, err
	}
	kr, err := c.tx.KeyResult(c.ctx, draft.KRID)
	if err != nil {
		return domain.Dossier{}, err
	}
	ordinal, err := c.tx.NextOrdinal(c.ctx, domain.EntityDossier, draft.KRID)
	if err != nil {
		return domain.Dossier{}, err
	}
	d := domain.Dossier{
		Handle: domain.NewHandle(kr.Handle.Handle, "W", ordinal),
		ID:     id, KRID: draft.KRID, Owner: draft.Owner, DueOn: draft.DueOn, Rev: 1, Intent: intent,
		ComplexityTier: draft.ComplexityTier, DependsOn: domain.OrderedIDs(draft.DependsOn),
		RepoTargets: targets, State: domain.DossierOpen, Attempts: []domain.Attempt{},
		PolicyPackVer: policyVer, Budget: draft.Budget,
		TaskType: strings.TrimSpace(draft.TaskType), Tags: draft.Tags, Priority: draft.Priority,
		MinModelTier: minTier, RequiredCapabilities: reqCaps,
		CreatedBy: c.actor, CreatedAt: c.at, LastEventAt: c.at,
	}
	depth, err := c.dependencyDepth(d.ID, d.DependsOn)
	if err != nil {
		return domain.Dossier{}, err
	}
	basis := "declared"
	if d.ComplexityTier == nil {
		d.ComplexityTier = new(dispatch.DeriveComplexity(targets, depth, intent.IntentDraft))
		basis = "derived"
	}
	wait, err := c.waiting(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	d.WaitingOn = wait.WaitingOn
	ev := c.event(domain.EventDossierCreated, domain.EntityDossier, d.ID, &d.ID)
	ev.DossierRev = &d.Rev
	ev.Detail.Action = mark
	ev.Detail.RelatedIDs = append([]domain.ID{d.KRID}, d.DependsOn...)
	ev.Detail.Changes, err = fieldChange[any](nil, "complexity_basis", nil, basis)
	if err != nil {
		return domain.Dossier{}, err
	}
	ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, "due_on", "", d.DueOn)
	if err != nil {
		return domain.Dossier{}, err
	}
	if err := c.tx.InsertDossier(c.ctx, d, ev); err != nil {
		return domain.Dossier{}, err
	}
	return d, nil
}

// addRuleChecks adds to a goal the checks that the item's policy version and the active one both
// hold for rules, so new checks reach new items and a check that was taken back leaves with a
// revision. What the caller copied from those or from the saved rule checks is replaced; every
// other check is the item's own and keeps its ID.
func (c command) addRuleChecks(intent *domain.IntentDraft, saved []domain.Check, version string, tags []string) error {
	_, pinned, err := genome.ReadPolicyPack(c.ctx, c.tx, version)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, active, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	theirs := genome.RuleChecks(pinned, tags)
	checks := slices.DeleteFunc(genome.RuleChecks(active, tags), func(check domain.Check) bool {
		return !slices.ContainsFunc(theirs, func(their domain.Check) bool { return their.ID == check.ID })
	})
	known := slices.Concat(checks, saved)
	var own []domain.Check
	for _, check := range intent.Acceptance {
		copied := slices.ContainsFunc(known, func(rule domain.Check) bool { return rule.RuleID != "" && copyOf(check, rule) })
		check.RuleID = "" // only L0 says that a check is a rule's
		if !copied || slices.Contains(saved, check) {
			own = append(own, check)
		}
	}
	intent.Acceptance = own
	for _, check := range checks {
		id := check.ID
		for n := 2; slices.ContainsFunc(intent.Acceptance, func(other domain.Check) bool { return other.ID == check.ID }); n++ {
			check.ID = domain.ID(fmt.Sprintf("%s-%d", id, n))
		}
		intent.Acceptance = append(intent.Acceptance, check)
	}
	return nil
}

// copyOf reports whether check is an unchanged copy of a rule's check, known by its ID or its rule.
func copyOf(check, rule domain.Check) bool {
	if check.ID != rule.ID && check.RuleID != rule.RuleID {
		return false
	}
	check.ID, check.RuleID = rule.ID, rule.RuleID
	return check == rule
}

// setting returns what the actor sets in place of held, on an item or key result of kr (empty for
// a runtime). A coordinator run sets defaults in the key result of its shard only (SPEC §7.3).
func (c command) setting(held *domain.Setting, kr domain.ID, set domain.Setting) (*domain.Setting, error) {
	if !canPlan(c.actor) {
		if c.actor.Kind != domain.PrincipalRun {
			return nil, ErrForbidden
		}
		run, err := c.tx.Run(c.ctx, c.actor.ID)
		if err != nil {
			return nil, err
		}
		shard, _, _ := strings.Cut(run.ShardKey, "#")
		if set.Pin || kr == "" || run.Role != domain.RunCoordinator || shard != "KR:"+string(kr) ||
			run.LeaseEpoch == 0 || run.EndedAt != nil || c.leaseExpired(run) {
			return nil, ErrForbidden
		}
	}
	refusal, err := dispatch.RefuseSetting(c.ctx, c.tx, held, c.actor)
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		return nil, invalid(refusal)
	}
	reason, _ := domain.RedactText(strings.TrimSpace(set.Reason))
	return &domain.Setting{By: c.actor, At: c.at, Reason: reason, Pin: set.Pin}, nil
}

func (s *service) SetDependencies(ctx context.Context, actor domain.Principal, id domain.ID, base domain.Revision, order domain.Order) (domain.OrderResult, error) {
	return plannerWrite(ctx, s, actor, func(c command) (domain.OrderResult, error) { return c.setDependencies(id, base, order) })
}

func (c command) setDependencies(id domain.ID, base domain.Revision, order domain.Order) (domain.OrderResult, error) {
	d, err := c.openDossier(id)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
		return domain.OrderResult{}, err
	}
	if d.Rev != base {
		return domain.OrderResult{}, store.StaleRevision(d.ID, d.Rev)
	}
	next := d
	next.DependsOn, next.MergeAfter = domain.OrderedIDs(order.After), nil
	if err := c.validateReferences(nil, next.DependsOn); err != nil {
		return domain.OrderResult{}, err
	}
	by, err := c.setting(d.Order, d.KRID, order.Setting)
	if err != nil {
		return domain.OrderResult{}, err
	}
	next.Order = by
	upstreams := make([]domain.Dossier, 0, len(next.DependsOn))
	for _, dep := range next.DependsOn {
		upstream, err := c.tx.Dossier(c.ctx, dep)
		if err != nil {
			return domain.OrderResult{}, err
		}
		if !canPlan(c.actor) && upstream.KRID != d.KRID {
			return domain.OrderResult{}, ErrForbidden
		}
		upstreams = append(upstreams, upstream)
	}
	switch {
	case len(next.DependsOn) == 0:
		next.Order = nil
	case order.AtMerge && !d.HasMerge():
		return domain.OrderResult{}, invalid("the item has no merge to hold: order its start")
	case order.AtMerge:
		next.MergeAfter = next.DependsOn
	}
	if len(next.After(domain.RunWorker)) > 0 {
		runs, err := c.tx.Runs(c.ctx, &id)
		if err != nil {
			return domain.OrderResult{}, err
		}
		if slices.ContainsFunc(runs, func(r domain.Run) bool {
			return r.Role == domain.RunWorker && r.Kind != domain.KindShadow && r.LeaseEpoch > 0 && r.EndedAt == nil
		}) {
			return domain.OrderResult{}, invalid("a worker is already running: order the merge instead (--at merge)")
		}
	}
	if _, err := c.dependencyDepth(id, next.DependsOn); err != nil {
		return domain.OrderResult{}, err
	}
	result := domain.OrderResult{}
	for _, upstream := range upstreams {
		reason, err := dispatch.DependencyRelease(c.ctx, c.tx, upstream, order.AtMerge)
		if err != nil {
			return domain.OrderResult{}, err
		}
		if reason != "" {
			if result.Released == nil {
				result.Released = make(map[domain.ID]string)
			}
			result.Released[upstream.ID] = reason
		}
	}
	var detail domain.EventDetail
	if detail.Changes, err = fieldChange(nil, "reason", "", by.Reason); err != nil {
		return domain.OrderResult{}, err
	}
	next, err = c.save(d, next, domain.EventDependencyChanged, detail)
	if err != nil {
		return domain.OrderResult{}, err
	}
	result.Dossier, err = c.reconcile(next, false)
	return result, err
}

func (c command) openDossier(id domain.ID) (domain.Dossier, error) {
	d, err := c.tx.Dossier(c.ctx, id)
	if err == nil && domain.TerminalState(d.State) {
		err = invalid("terminal dossier")
	}
	return d, err
}

// SetFirst puts an item before the others of its rank (SPEC §4.3).
func (s *service) SetFirst(ctx context.Context, actor domain.Principal, id domain.ID, set domain.Setting) (domain.Dossier, error) {
	return plannerWrite(ctx, s, actor, func(c command) (domain.Dossier, error) {
		d, err := c.openDossier(id)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
			return domain.Dossier{}, err
		}
		next := d
		if next.First, err = c.setting(d.First, d.KRID, set); err != nil {
			return domain.Dossier{}, err
		}
		return c.save(d, next, domain.EventDossierFirstSet, domain.EventDetail{})
	})
}

// SetRunLimit limits model runs on a node or workers of a key result or runtime, or removes the limit when most is nil.
func (s *service) SetRunLimit(ctx context.Context, actor domain.Principal, scope domain.ID, most *int, set domain.Setting) error {
	return s.plannerUpdate(ctx, actor, func(c command) error { return c.setRunLimit(scope, most, set) })
}

func (c command) setRunLimit(scope domain.ID, most *int, set domain.Setting) error {
	if most != nil && *most < 0 {
		return invalid("a limit is 0 or more")
	}
	kr := scope
	// passes says that the actor has authority over a held limit now; refused is why it may not set a new one.
	passes := true
	var refused error
	if id, ok := strings.CutPrefix(string(scope), "node/"); ok {
		node, err := c.tx.Node(c.ctx, domain.ID(id))
		if err != nil {
			return err
		}
		if err := c.requireMayChangeMachine(node); err != nil {
			return err
		}
		kr = ""
	} else if krObj, err := c.tx.KeyResult(c.ctx, scope); errors.Is(err, store.ErrNotFound) {
		pools, err := c.tx.Pools(c.ctx, nil)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(pools, func(p domain.PoolSnapshot) bool { return p.Runtime == string(scope) }) {
			return invalid(fmt.Sprintf("%q is neither a key result nor a runtime with a pool", scope))
		}
		nodes, err := c.tx.Nodes(c.ctx)
		if err != nil {
			return err
		}
		retired, err := c.retiredNodes()
		if err != nil {
			return err
		}
		// A new limit needs every machine that offers the runtime, a held one only one of them:
		// a machine that joins later must not fix what is already set.
		passes = false
		for _, node := range nodes {
			if retired[node.ID] == nil && slices.Contains(node.Runtimes, string(scope)) {
				switch err := c.requireMayChangeMachine(node); {
				case err == nil:
					passes = true
				case errors.Is(err, ErrForbidden):
					refused = err
				default:
					return err
				}
			}
		}
		kr = ""
	} else if err != nil {
		return err
	} else if err := c.requireMayChangeGoal(krObj.Owner, krObj.ID); err != nil {
		return err
	}
	limits, err := c.tx.RunLimits(c.ctx)
	if err != nil {
		return err
	}
	var before, after *domain.RunLimit
	var held *domain.Setting
	if i := slices.IndexFunc(limits, func(l domain.RunLimit) bool { return l.Scope == scope }); i >= 0 {
		before, held = &limits[i], &limits[i].Setting
	}
	if refused != nil && (held == nil || !passes) {
		return refused
	}
	// What another member set, a pin too, does not bind a member who has authority now.
	if held != nil && passes && canPlan(c.actor) {
		byMember, err := store.ByMember(c.ctx, c.tx)
		if err != nil {
			return err
		}
		if byMember(held.By).ID != byMember(c.actor).ID {
			held = nil
		}
	}
	by, err := c.setting(held, kr, set)
	if err != nil {
		return err
	}
	if most != nil {
		after = &domain.RunLimit{Scope: scope, Max: *most, Setting: *by}
	} else if before == nil {
		return nil
	}
	ev := c.event(domain.EventLimitSet, domain.EntityLimit, scope, nil)
	if ev.Detail.Changes, err = fieldChange(nil, "reason", "", by.Reason); err != nil {
		return err
	}
	if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, "limit", before, after); err != nil {
		return err
	}
	return c.tx.SetRunLimit(c.ctx, scope, after, ev)
}

// waiting reads the facts of d and says what it waits for. d.WaitingOn holds the recorded answer.
func (c command) waiting(d domain.Dossier) (domain.DossierWait, error) {
	if domain.TerminalState(d.State) {
		return d.Wait(domain.WaitFacts{}), nil
	}
	f, err := dispatch.WaitFacts(c.ctx, c.tx, d)
	if err != nil {
		return domain.DossierWait{}, err
	}
	judged := d.State == domain.DossierDelivered && !d.WaitingOn.Fleet()
	if judged || d.State == domain.DossierOpen || d.State == domain.DossierRunning {
		if f.Budget, err = c.budgetBlocked(d); err != nil {
			return domain.DossierWait{}, err
		}
		if f.Budget != "" && judged {
			if start, err := c.reviewToStart(d); err != nil {
				return domain.DossierWait{}, err
			} else if !start {
				f.Budget = ""
			}
		}
	}
	if judged || d.Intent.Rev > 1 && (d.State == domain.DossierOpen || d.State == domain.DossierRunning) {
		effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
		if err != nil {
			return domain.DossierWait{}, err
		}
		f.Submitted = submittedRef(d, effects)
	}
	if (judged || d.State == domain.DossierParked && !d.WaitingOn.Fleet()) && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		res, err := c.acceptance(d)
		if err != nil {
			return domain.DossierWait{}, err
		}
		// A missing command check holds confirmation until a person adds it.
		f.Owed = res.missing == missingCommandCheck
		if judged && res.missing == missingApproval && f.Submitted == "" {
			// Nothing but a person's approval is left once it alone would confirm the delivery.
			if f.Owed, err = c.confirmationReady(d, domain.ConfirmHuman); err != nil {
				return domain.DossierWait{}, err
			}
		}
	}
	return d.Wait(f), nil
}

// reviewToStart reports whether the delivery still owes a review that no node has taken.
func (c command) reviewToStart(d domain.Dossier) (bool, error) {
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil || review.Cleared || review.Failed || review.SmallPending {
		return false, err
	}
	if slices.ContainsFunc(review.Runs, func(r domain.Run) bool {
		return r.EndedAt == nil && r.LeaseEpoch > 0 && r.IntentRev == d.Intent.Rev && r.Kind != domain.KindShadow &&
			(r.Role == domain.RunReviewer || r.Role == domain.RunWorker)
	}) {
		return false, nil
	}
	trial, err := dispatch.OnTrial(c.ctx, c.tx, d)
	return trial == nil, err
}

// save writes one business revision, including the wait derived from the proposed state.
func (c command) save(before, after domain.Dossier, kind domain.EventKind, detail domain.EventDetail) (domain.Dossier, error) {
	if before.State != after.State && !transitionAllowed(before.State, after.State) {
		return domain.Dossier{}, invalid("illegal dossier state transition")
	}
	// A fleet wait survives edits in place and a park; another state change (a reject sending a
	// delivery back to rework) answers it. A wait the caller changed is its new record.
	if after.WaitingOn == before.WaitingOn && !(before.WaitingOn.Fleet() && (before.State == after.State || after.State == domain.DossierParked)) {
		after.WaitingOn = domain.WaitNone
	}
	wait, err := c.waiting(after)
	if err != nil {
		return domain.Dossier{}, err
	}
	after.WaitingOn = wait.WaitingOn
	if wait.WaitingOn == domain.WaitBudget {
		if after.State == domain.DossierDelivered && before.State != after.State {
			after.WaitingOn = domain.WaitNone // queueing the review sets the wait and names the cap
		} else if kind == domain.EventDossierWaitingChanged && detail.ReasonCode == "" && wait.Detail != nil {
			detail.ReasonCode = wait.Detail.Token
		}
	}
	type field struct {
		name          string
		before, after any
	}
	intent := field{"intent", before.Intent, after.Intent}
	if kind == domain.EventDossierRetitled {
		intent = field{"title", before.Intent.Title, after.Intent.Title}
	}
	fields := []field{
		{"state", before.State, after.State},
		{"owner", before.Owner, after.Owner},
		{"due_on", before.DueOn, after.DueOn},
		{"kr_id", before.KRID, after.KRID},
		{"handle", before.Handle.Handle, after.Handle.Handle},
		{"waiting_on", before.WaitingOn, after.WaitingOn},
		{"depends_on", append([]domain.ID{}, before.DependsOn...), append([]domain.ID{}, after.DependsOn...)},
		{"merge_after", before.MergeAfter, after.MergeAfter},
		{"order", before.Order, after.Order},
		{"first", before.First, after.First},
		{"repo_targets", append([]domain.RepoTarget{}, before.RepoTargets...), append([]domain.RepoTarget{}, after.RepoTargets...)},
		intent,
		{"approach", before.Approach, after.Approach},
		{"priority", before.Priority, after.Priority},
		{"budget", before.Budget, after.Budget},
		{"park_reason", before.ParkReason, after.ParkReason},
		{"delivery", before.Delivery, after.Delivery},
		{"confirmed_at", before.ConfirmedAt, after.ConfirmedAt},
		{"confirm_basis", before.ConfirmBasis, after.ConfirmBasis},
		{"attempts", nil, changedAttempts(before.Attempts, after.Attempts)},
		{"rework_count", before.ReworkCount, after.ReworkCount},
		{"policy_pack_ver", before.PolicyPackVer, after.PolicyPackVer},
		{"folded_into", before.FoldedInto, after.FoldedInto},
	}
	for _, field := range fields {
		detail.Changes, err = fieldChange(detail.Changes, field.name, field.before, field.after)
		if err != nil {
			return domain.Dossier{}, err
		}
	}
	if len(detail.Changes) == 0 {
		return before, nil
	}
	after.Rev = before.Rev + 1
	if c.at.After(after.LastEventAt) {
		after.LastEventAt = c.at
	}
	ev := c.event(kind, domain.EntityDossier, after.ID, &after.ID)
	ev.DossierRev = &after.Rev
	detail.BySupervisor = ev.Detail.BySupervisor
	ev.Detail = detail
	if err := c.tx.UpdateDossier(c.ctx, before.Rev, after, ev); err != nil {
		return domain.Dossier{}, err
	}
	if before.DueOn != after.DueOn || (!domain.TerminalState(before.State) && domain.TerminalState(after.State)) {
		if err := c.resolveDeadline(after.ID, before.DueOn); err != nil {
			return domain.Dossier{}, err
		}
	}
	if !dossierClosed(before) && dossierClosed(after) {
		if err := c.reconcileClosedItemAlerts(); err != nil {
			return domain.Dossier{}, err
		}
	}
	if after.State == domain.DossierConfirmed && before.State != after.State {
		if err := c.s.cfg.Audit.SampleAtClose(c.ctx, c.tx, after, c.at); err != nil {
			return domain.Dossier{}, err
		}
	}
	if change := upstreamChange(before, after, detail.ReasonCode); change != "" {
		return after, c.noteUpstream(after, before.Delivery, change)
	}
	return after, nil
}

// changedAttempts returns the attempts of after that are new or differ from before. The earlier text
// of a changed attempt stands in the event that recorded it.
func changedAttempts(before, after []domain.Attempt) []domain.Attempt {
	var out []domain.Attempt
	for _, a := range after {
		if !slices.ContainsFunc(before, func(b domain.Attempt) bool { return reflect.DeepEqual(a, b) }) {
			out = append(out, a)
		}
	}
	return out
}

func transitionAllowed(from, to domain.DossierState) bool {
	switch from {
	case domain.DossierOpen:
		return to == domain.DossierRunning || to == domain.DossierParked || to == domain.DossierCancelled
	case domain.DossierRunning:
		return to == domain.DossierDelivered || to == domain.DossierConfirmed || to == domain.DossierParked || to == domain.DossierCancelled
	case domain.DossierDelivered:
		return to == domain.DossierConfirmed || to == domain.DossierRunning || to == domain.DossierParked || to == domain.DossierCancelled
	case domain.DossierConfirmed:
		return to == domain.DossierRunning
	case domain.DossierParked:
		return to == domain.DossierOpen || to == domain.DossierCancelled
	default:
		return false
	}
}

func (c command) readyForDelivery(d domain.Dossier) (bool, error) {
	return c.unblocked(d, domain.RunWorker)
}

// unblocked reports whether nothing but a question can hold a run of role on d.
func (c command) unblocked(d domain.Dossier, role domain.RunRole) (bool, error) {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return false, nil
	}
	f, err := dispatch.WaitFacts(c.ctx, c.tx, d)
	f.Asks = nil
	return err == nil && d.Hold(role, f).WaitingOn == domain.WaitNone, err
}

func (c command) setState(d domain.Dossier, state domain.DossierState, reason string) (domain.Dossier, error) {
	next := d
	next.State = state
	return c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: reason})
}

func (c command) setWaiting(d domain.Dossier, wait domain.WaitingOn, reason string) (domain.Dossier, error) {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return d, nil
	}
	next := d
	next.WaitingOn = wait
	return c.save(d, next, domain.EventDossierWaitingChanged, domain.EventDetail{ReasonCode: reason})
}

func (c command) reconcileDependents(id domain.ID) error {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	for _, d := range dossiers {
		if slices.Contains(d.DependsOn, id) {
			// A prior confirmation in this transaction may already have reconciled this row.
			d, err = c.tx.Dossier(c.ctx, d.ID)
			if err != nil {
				return err
			}
			if _, err := c.reconcile(d, false); err != nil {
				return fmt.Errorf("reconcile dependent: %w", err)
			}
		}
	}
	return nil
}
