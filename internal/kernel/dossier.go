package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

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
	type check struct {
		ID         domain.ID        `json:"id"`
		Kind       domain.CheckKind `json:"kind"`
		Spec       string           `json:"spec"`
		Required   bool             `json:"required"`
		FailOnBase bool             `json:"fail_on_base,omitempty"`
		RuleID     domain.ID        `json:"rule_id,omitempty"`
	}
	canonical := struct {
		Goal        string  `json:"goal"`
		Acceptance  []check `json:"acceptance"`
		DesignFirst bool    `json:"design_first,omitempty"`
	}{Goal: draft.Goal, Acceptance: make([]check, 0, len(draft.Acceptance)), DesignFirst: draft.DesignFirst}
	seen := make(map[domain.ID]bool)
	oneRepository := len(targets) == 1 && targets[0].Place == ""
	for _, item := range draft.Acceptance {
		if strings.TrimSpace(string(item.ID)) == "" || strings.TrimSpace(item.Spec) == "" || seen[item.ID] {
			return domain.Intent{}, invalid("acceptance requires unique check IDs and a specification")
		}
		if err := item.Validate(); err != nil {
			return domain.Intent{}, invalid(err.Error())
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
		canonical.Acceptance = append(canonical.Acceptance, check(item))
	}
	data, err := json.Marshal(canonical)
	if err != nil {
		return domain.Intent{}, err
	}
	draft.Acceptance = append([]domain.Check{}, draft.Acceptance...)
	return domain.Intent{IntentDraft: draft, Rev: rev, SHA256: domain.SHA256Hex(data)}, nil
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

// dependencyStatus distinguishes a blocked dossier from one waiting on active upstream work.
func (c command) dependencyStatus(deps []domain.ID) (blocked, active bool, err error) {
	wait, active, err := c.dependencyWait(deps)
	return wait != domain.WaitNone, active, err
}

func (c command) dependencyWait(deps []domain.ID) (wait domain.WaitingOn, active bool, err error) {
	wait = domain.WaitNone
	for _, id := range deps {
		dep, err := c.tx.Dossier(c.ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			if wait == domain.WaitNone {
				wait = domain.WaitExternal
			}
			continue
		}
		if err != nil {
			return domain.WaitNone, false, err
		}
		released, err := dispatch.DependencyReleased(c.ctx, c.tx, dep)
		if err != nil {
			return domain.WaitNone, false, err
		}
		if released {
			continue
		}
		switch dep.State {
		case domain.DossierParked, domain.DossierCancelled:
			wait = domain.WaitDeps
		default:
			wait, active = domain.WaitDeps, true
		}
	}
	return wait, active, nil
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
			return nil, invalid(fmt.Sprintf("an item cannot land on %q: name a branch such as release/1 that is no fleet branch", t.Branch))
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
	return plannerWrite(ctx, s, actor, func(c command) (domain.Dossier, error) {
		return c.createDossier(draft)
	})
}

func (c command) l3TokenOwner(fallback domain.ID) (domain.ID, error) {
	if c.actor.Kind != domain.PrincipalL3 {
		return fallback, nil
	}
	tokens, err := c.tx.Tokens(c.ctx, nil)
	if err != nil {
		return "", err
	}
	for _, token := range tokens {
		if token.Principal == c.actor {
			return token.Owner, nil
		}
	}
	return fallback, nil
}

func (c command) createDossier(draft domain.DossierDraft) (domain.Dossier, error) {
	if draft.Priority < 0 {
		return domain.Dossier{}, invalid("priority must be nonnegative")
	}
	if draft.DueOn != "" && c.actor.Kind != domain.PrincipalHuman {
		return domain.Dossier{}, ErrForbidden
	}
	if err := validateDueOn(draft.DueOn); err != nil {
		return domain.Dossier{}, err
	}
	if c.actor.Kind == domain.PrincipalL3 {
		owner, err := c.l3TokenOwner(draft.Owner)
		if err != nil {
			return domain.Dossier{}, err
		}
		draft.Owner = owner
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
	if c.s.cfg.Genome != nil {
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
	}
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
		TaskType: strings.TrimSpace(draft.TaskType), Tags: draft.Tags,
		MinModelTier: minTier, RequiredCapabilities: reqCaps,
		CreatedBy: c.actor, CreatedAt: c.at, LastEventAt: c.at,
	}
	if draft.Priority != 0 {
		d.Priority = &draft.Priority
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
	d.WaitingOn, err = c.waiting(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	ev := c.event(domain.EventDossierCreated, domain.EntityDossier, d.ID, &d.ID)
	ev.DossierRev = &d.Rev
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
			run.LeaseEpoch == 0 || run.EndedAt != nil || leaseExpired(run, c.at) {
			return nil, ErrForbidden
		}
	}
	if !held.Yields(c.actor) {
		return nil, invalid(fmt.Sprintf("%s set this at %s and it stays: %s", held.By.ID, held.At.Format(time.RFC3339), cmp.Or(held.Reason, "no reason given")))
	}
	reason, _ := domain.RedactText(strings.TrimSpace(set.Reason))
	return &domain.Setting{By: c.actor, At: c.at, Reason: reason, Pin: set.Pin}, nil
}

func (s *service) SetDependencies(ctx context.Context, actor domain.Principal, id domain.ID, base domain.Revision, order domain.Order) (domain.Dossier, error) {
	return plannerWrite(ctx, s, actor, func(c command) (domain.Dossier, error) { return c.setDependencies(id, base, order) })
}

func (c command) setDependencies(id domain.ID, base domain.Revision, order domain.Order) (domain.Dossier, error) {
	d, err := c.openDossier(id)
	if err != nil {
		return domain.Dossier{}, err
	}
	if err := c.requireMayChangeItem(d.Owner); err != nil {
		return domain.Dossier{}, err
	}
	if d.Rev != base {
		return domain.Dossier{}, store.StaleRevision(d.ID, d.Rev)
	}
	next := d
	next.DependsOn, next.MergeAfter = domain.OrderedIDs(order.After), nil
	if err := c.validateReferences(nil, next.DependsOn); err != nil {
		return domain.Dossier{}, err
	}
	by, err := c.setting(d.Order, d.KRID, order.Setting)
	if err != nil {
		return domain.Dossier{}, err
	}
	next.Order = by
	for _, dep := range next.DependsOn {
		if upstream, err := c.tx.Dossier(c.ctx, dep); err != nil {
			return domain.Dossier{}, err
		} else if !canPlan(c.actor) && upstream.KRID != d.KRID {
			return domain.Dossier{}, ErrForbidden
		}
	}
	switch {
	case len(next.DependsOn) == 0:
		next.Order = nil
	case order.AtMerge && !d.HasMerge():
		return domain.Dossier{}, invalid("the item has no merge to hold: order its start")
	case order.AtMerge:
		next.MergeAfter = next.DependsOn
	}
	if len(next.After(domain.RunWorker)) > 0 {
		runs, err := c.tx.Runs(c.ctx, &id)
		if err != nil {
			return domain.Dossier{}, err
		}
		if slices.ContainsFunc(runs, func(r domain.Run) bool {
			return r.Role == domain.RunWorker && r.ShadowProposalID == nil && r.LeaseEpoch > 0 && r.EndedAt == nil
		}) {
			return domain.Dossier{}, invalid("a worker is already running: order the merge instead (--at merge)")
		}
	}
	if _, err := c.dependencyDepth(id, next.DependsOn); err != nil {
		return domain.Dossier{}, err
	}
	var detail domain.EventDetail
	if detail.Changes, err = fieldChange(nil, "reason", "", by.Reason); err != nil {
		return domain.Dossier{}, err
	}
	next, err = c.save(d, next, domain.EventDependencyChanged, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.reconcile(next, false)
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
		if err := c.requireMayChangeItem(d.Owner); err != nil {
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
	if id, ok := strings.CutPrefix(string(scope), "node/"); ok {
		if _, err := c.tx.Node(c.ctx, domain.ID(id)); err != nil {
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
		kr = ""
	} else if err != nil {
		return err
	} else {
		if krObj.Owner != "" {
			if err := c.requireMayChangeItem(krObj.Owner); err != nil {
				return err
			}
		}
		dossiers, err := c.tx.Dossiers(c.ctx)
		if err != nil {
			return err
		}
		for _, d := range dossiers {
			if d.KRID == kr && !domain.TerminalState(d.State) {
				if err := c.requireMayChangeItem(d.Owner); err != nil {
					return err
				}
			}
		}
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

func parkWait(d domain.Dossier) (domain.WaitingOn, *domain.WaitDetail) {
	if d.State == domain.DossierParked && d.ParkReason != nil {
		r := d.ParkReason
		if r.ReactivateWhen != nil {
			return domain.WaitTime, &domain.WaitDetail{Token: r.Text + " until " + r.ReactivateWhen.UTC().Format(time.RFC3339Nano)}
		}
		if r.Kind == domain.ParkExternal {
			return domain.WaitExternal, &domain.WaitDetail{Token: r.Text}
		}
	}
	return domain.WaitNone, nil
}

func (c command) waiting(d domain.Dossier) (domain.WaitingOn, error) {
	parkedWait, _ := parkWait(d)
	if domain.TerminalState(d.State) || (d.State == domain.DossierParked && parkedWait == domain.WaitNone) {
		return domain.WaitNone, nil
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return "", err
	}
	if waitingForAsk(asks) {
		return domain.WaitHuman, nil
	}
	depWait, _, err := c.dependencyWait(d.After(domain.RunWorker))
	if err != nil {
		return "", err
	}
	if depWait == domain.WaitDeps {
		return depWait, nil
	}
	kr, err := c.tx.KeyResult(c.ctx, d.KRID)
	if err != nil {
		return "", err
	}
	if kr.Paused {
		return domain.WaitL3, nil
	}
	if d.State == domain.DossierOpen || d.State == domain.DossierRunning || d.State == domain.DossierDelivered && !isFleetWait(d.WaitingOn) {
		reached, err := c.budgetBlocked(d)
		if err != nil {
			return "", err
		}
		held := reached != ""
		if held && d.State == domain.DossierDelivered {
			if held, err = c.reviewToStart(d); err != nil {
				return "", err
			}
		}
		if held {
			return domain.WaitBudget, nil
		}
	}
	approvalOwed := false
	if (d.State == domain.DossierDelivered || parkedWait != domain.WaitNone) &&
		!isFleetWait(d.WaitingOn) && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		// A missing command check holds confirmation until a person adds it.
		res, err := c.acceptance(d)
		if err != nil {
			return "", err
		}
		if res.missing == missingCommandCheck {
			return domain.WaitHuman, nil
		}
		approvalOwed = res.missing == missingApproval
	}
	if parkedWait != domain.WaitNone {
		return parkedWait, nil
	}
	if d.State == domain.DossierDelivered && !isFleetWait(d.WaitingOn) {
		effects, err := c.tx.SideEffects(c.ctx, &d.ID)
		if err != nil || submittedChange(effects, d.ID) != nil {
			return domain.WaitExternal, err
		}
		if mergeWait, _, err := c.dependencyWait(d.Holding()); err != nil || mergeWait == domain.WaitDeps {
			return mergeWait, err
		}
		if approvalOwed {
			// Nothing but a person's approval is left once it alone would confirm the delivery.
			ready, err := c.confirmationReady(d, domain.ConfirmHuman)
			if err != nil {
				return "", err
			}
			if ready {
				return domain.WaitHuman, nil
			}
		}
	}
	return depWait, nil
}

// reviewToStart reports whether the delivery still owes a review that no node has taken.
func (c command) reviewToStart(d domain.Dossier) (bool, error) {
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil || review.Cleared || review.Failed || review.SmallPending {
		return false, err
	}
	if slices.ContainsFunc(review.Runs, func(r domain.Run) bool {
		return r.EndedAt == nil && r.LeaseEpoch > 0 && r.IntentRev == d.Intent.Rev && r.ShadowProposalID == nil &&
			(r.Role == domain.RunReviewer || r.Role == domain.RunWorker)
	}) {
		return false, nil
	}
	trial, err := dispatch.OnTrial(c.ctx, c.tx, d)
	return trial == nil, err
}

func isFleetWait(w domain.WaitingOn) bool {
	return w == domain.WaitNode || w == domain.WaitQuota || w == domain.WaitL2 || w == domain.WaitL3
}

// save writes one business revision, including the wait derived from the proposed state.
func (c command) save(before, after domain.Dossier, kind domain.EventKind, detail domain.EventDetail) (domain.Dossier, error) {
	if before.State != after.State && !transitionAllowed(before.State, after.State) {
		return domain.Dossier{}, invalid("illegal dossier state transition")
	}
	wait, err := c.waiting(after)
	if err != nil {
		return domain.Dossier{}, err
	}
	switch {
	case domain.TerminalState(after.State):
		after.WaitingOn = domain.WaitNone
	case (wait == domain.WaitExternal || wait == domain.WaitTime) &&
		(after.WaitingOn == domain.WaitQuota || after.WaitingOn == domain.WaitL3):
		// An outside wait is secondary to an existing quota or escalation hold.
	case after.State == domain.DossierParked && wait == domain.WaitNone:
		after.WaitingOn = domain.WaitNone
	case wait == domain.WaitBudget && after.State == domain.DossierDelivered && before.State != after.State:
		after.WaitingOn = domain.WaitNone // queueing the review sets the wait and names the cap
	case wait != domain.WaitNone:
		after.WaitingOn = wait
	case after.WaitingOn != before.WaitingOn:
		// Preserve caller-supplied wait transition (e.g. fleet WaitNode/WaitQuota/WaitL2/WaitL3 or explicit clear).
	case isFleetWait(before.WaitingOn) && before.State == after.State:
		// A fleet wait survives edits in place; a state transition (a reject sending a delivery back
		// to rework) answers it, so the wait is recomputed and clears.
		after.WaitingOn = before.WaitingOn
	default:
		after.WaitingOn = domain.WaitNone
	}
	if kind == domain.EventDossierWaitingChanged && detail.ReasonCode == "" && after.WaitingOn == domain.WaitBudget {
		if detail.ReasonCode, err = c.budgetBlocked(after); err != nil {
			return domain.Dossier{}, err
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
	if after.State == domain.DossierConfirmed && before.State != after.State && c.s.cfg.Audit != nil {
		if err := c.s.cfg.Audit.SampleAtClose(c.ctx, c.tx, after, c.at); err != nil {
			return domain.Dossier{}, err
		}
	}
	if change := upstreamChange(before, after, detail.ReasonCode); change != "" {
		return after, c.noteUpstream(after, change)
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
	return c.unblocked(d, d.After(domain.RunWorker))
}

func (c command) unblocked(d domain.Dossier, deps []domain.ID) (bool, error) {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return false, nil
	}
	blocked, _, err := c.dependencyStatus(deps)
	if blocked || err != nil {
		return false, err
	}
	kr, err := c.tx.KeyResult(c.ctx, d.KRID)
	return err == nil && !kr.Paused, err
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
