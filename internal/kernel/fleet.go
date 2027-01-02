package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := utc(*t)
	return &cp
}

func orderedStrings(items []string) ([]string, error) {
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			return nil, invalid("list contains an empty entry")
		}
		out = append(out, trimmed)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// validateRouting orders required_capabilities, rejects malformed/contradictory entries,
// and refuses unknown runtimes or cross-family models when pools are registered.
func (c command) validateRouting(items []string) ([]string, error) {
	out, err := orderedRouting(items)
	if err != nil {
		return nil, err
	}
	entries, _ := domain.RoutingEntries(out)
	if !slices.ContainsFunc(entries, func(e domain.RoutingEntry) bool { return !e.Not && e.Model != "" }) {
		return out, nil
	}
	pools, err := c.activeNodePools()
	if err != nil {
		return nil, err
	}
	nodes, err := c.registeredNodes()
	if err != nil {
		return nil, err
	}
	var runtimes []string
	for _, p := range pools {
		if p.Unavailable == "" && p.Runtime != "" {
			runtimes = append(runtimes, p.Runtime)
		}
	}
	for _, n := range nodes {
		if n.LostAt == nil {
			for _, rt := range n.Runtimes {
				if rt != "" {
					runtimes = append(runtimes, rt)
				}
			}
		}
	}
	slices.Sort(runtimes)
	runtimes = slices.Compact(runtimes)
	for _, e := range entries {
		if e.Not || e.Model == "" {
			continue
		}
		if len(runtimes) == 0 {
			return nil, invalid(fmt.Sprintf("unknown runtime %q (no runtime is registered yet)", e.Runtime))
		}
		if !slices.Contains(runtimes, e.Runtime) {
			return nil, invalid(fmt.Sprintf("unknown runtime %q (available runtimes: %s)", e.Runtime, strings.Join(runtimes, ", ")))
		}
		if msg := domain.FamilyRefusal(e.Runtime, e.Model, pools); msg != "" {
			return nil, invalid(msg)
		}
	}
	return out, nil
}

// orderedRouting orders required_capabilities and refuses an empty part or a list that
// contradicts itself.
func orderedRouting(items []string) ([]string, error) {
	out, err := orderedStrings(items)
	if err != nil {
		return nil, err
	}
	if _, err := domain.RoutingEntries(out); err != nil {
		return nil, invalid(err.Error())
	}
	return out, nil
}

func validateNonEmptyIDs(ids []domain.ID) ([]domain.ID, error) {
	for _, id := range ids {
		if !hasText(string(id)) {
			return nil, invalid("list contains an empty ID")
		}
	}
	return domain.OrderedIDs(ids), nil
}

func validModelTier(t domain.ModelTier) bool {
	return t.Valid()
}

func normalizePoolModelCapabilities(raw []domain.ModelCapability, models []string) ([]domain.ModelCapability, []string, error) {
	if len(raw) == 0 {
		return nil, models, nil
	}
	byName := make(map[string]domain.ModelCapability, len(raw))
	for _, cap := range raw {
		norm, err := domain.NormalizeModelCapability(cap)
		if err != nil {
			return nil, nil, invalid(err.Error())
		}
		byName[norm.Name] = norm
		if !slices.Contains(models, norm.Name) {
			models = append(models, norm.Name)
		}
	}
	slices.Sort(models)
	models = slices.Compact(models)
	caps := make([]domain.ModelCapability, 0, len(byName))
	for _, cap := range byName {
		caps = append(caps, cap)
	}
	slices.SortFunc(caps, func(a, b domain.ModelCapability) int {
		return strings.Compare(a.Name, b.Name)
	})
	return caps, models, nil
}

func validQuotaSharing(qs domain.QuotaSharing) bool {
	return qs == domain.QuotaOwnOnly || qs == domain.QuotaTeamPool
}

// requireSpaceOwner is for a space-wide setting (SPEC §6.10): the space owner, in person.
// On an empty ledger the first person to write becomes that owner.
func (c command) requireSpaceOwner() error {
	owner, err := c.teamOwnerID()
	if err != nil {
		return err
	}
	if c.bySupervisor() || (owner != "" && c.actor.ID != owner) {
		return ownedBy(owner, fmt.Sprintf("--to %s --goal \"...\"", owner))
	}
	return nil
}

func (s *service) SetRollingCap(ctx context.Context, actor domain.Principal, req SetRollingCapRequest) (domain.BudgetPolicy, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.BudgetPolicy{}, ErrForbidden
	}
	scope := strings.TrimSpace(req.Scope)
	if scope == "" {
		scope = "team"
	}
	var krID domain.ID
	if scope != "team" {
		if !strings.HasPrefix(scope, "kr:") || !hasText(strings.TrimPrefix(scope, "kr:")) {
			return domain.BudgetPolicy{}, invalid("budget scope must be \"team\" or \"kr:<id>\"")
		}
		krID = domain.ID(strings.TrimPrefix(scope, "kr:"))
	}
	if req.DailyCapUSD <= 0 || math.IsNaN(req.DailyCapUSD) || math.IsInf(req.DailyCapUSD, 0) {
		return domain.BudgetPolicy{}, invalid("daily rolling cap must be positive")
	}
	if req.DefaultRunCap != nil && !validCost(*req.DefaultRunCap) {
		return domain.BudgetPolicy{}, invalid("default run cap must be nonnegative")
	}
	if req.DefaultDossierCap != nil && !validCost(*req.DefaultDossierCap) {
		return domain.BudgetPolicy{}, invalid("default dossier cap must be nonnegative")
	}
	return write(ctx, s, actor, func(c command) (domain.BudgetPolicy, error) {
		if krID == "" {
			if err := c.requireSpaceOwner(); err != nil {
				return domain.BudgetPolicy{}, err
			}
		} else {
			kr, err := c.tx.KeyResult(ctx, krID)
			if err != nil {
				return domain.BudgetPolicy{}, err
			}
			if err := c.requireMayChangeGoal(kr.Owner, kr.ID); err != nil {
				return domain.BudgetPolicy{}, err
			}
		}
		var prior *domain.BudgetPolicy
		if existing, err := c.tx.BudgetPolicy(ctx, scope); err == nil {
			prior = &existing
		} else if !errors.Is(err, store.ErrNotFound) {
			return domain.BudgetPolicy{}, err
		}
		policy := domain.BudgetPolicy{
			Scope:             scope,
			DailyCapUSD:       req.DailyCapUSD,
			DefaultRunCap:     cloneFloatPtr(req.DefaultRunCap),
			DefaultDossierCap: cloneFloatPtr(req.DefaultDossierCap),
			UpdatedBy:         actor,
			UpdatedAt:         c.at,
		}
		var changes []domain.FieldChange
		var err error
		if prior != nil {
			changes, err = fieldChange(changes, "daily_cap_usd", prior.DailyCapUSD, policy.DailyCapUSD)
			if err != nil {
				return domain.BudgetPolicy{}, err
			}
			changes, err = fieldChange(changes, "default_run_cap", prior.DefaultRunCap, policy.DefaultRunCap)
			if err != nil {
				return domain.BudgetPolicy{}, err
			}
			changes, err = fieldChange(changes, "default_dossier_cap", prior.DefaultDossierCap, policy.DefaultDossierCap)
			if err != nil {
				return domain.BudgetPolicy{}, err
			}
		} else {
			changes, err = fieldChange(changes, "daily_cap_usd", (*float64)(nil), &policy.DailyCapUSD)
			if err != nil {
				return domain.BudgetPolicy{}, err
			}
		}
		ev := c.event(domain.EventBudgetSet, domain.EntityBudget, domain.ID(scope), nil)
		ev.Detail.Changes = changes
		if krID != "" {
			ev.Detail.RelatedIDs = []domain.ID{krID}
		}
		if err := c.tx.UpsertBudgetPolicy(ctx, policy, ev); err != nil {
			return domain.BudgetPolicy{}, err
		}
		return policy, nil
	})
}

func normalizeNodeDeclaration(acceptFrom, repos []domain.ID, runtimes, capabilities []string) (node domain.Node, err error) {
	node.AcceptFrom, err = validateNonEmptyIDs(acceptFrom)
	if err != nil {
		return domain.Node{}, err
	}
	node.Repos, err = validateNonEmptyIDs(repos)
	if err != nil {
		return domain.Node{}, err
	}
	node.Runtimes, err = orderedStrings(runtimes)
	if err != nil {
		return domain.Node{}, err
	}
	node.Capabilities, err = orderedStrings(capabilities)
	return node, err
}

func (s *service) RegisterNode(ctx context.Context, actor domain.Principal, req RegisterNodeRequest) (domain.Node, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Node{}, ErrForbidden
	}
	return write(ctx, s, actor, func(c command) (domain.Node, error) {
		if err := c.requireOwnName(cmp.Or(req.Owner, actor.ID), "make node credentials of"); err != nil {
			return domain.Node{}, err
		}
		return c.registerNode(req)
	})
}

func (c command) registerNode(req RegisterNodeRequest) (domain.Node, error) {
	if !validHash(req.TokenHash) {
		return domain.Node{}, invalid("node registration requires a SHA-256 token hash")
	}
	ownerID := req.Owner
	if ownerID == "" {
		ownerID = c.actor.ID
	}
	if !hasText(string(ownerID)) || ownerID == l0.ID {
		return domain.Node{}, invalid("node requires a human owner")
	}
	if req.ID != "" && (!hasText(string(req.ID)) || req.ID == l0.ID) {
		return domain.Node{}, invalid("invalid node ID")
	}
	qs := req.QuotaSharing
	if qs == "" {
		qs = domain.QuotaOwnOnly
	}
	if !validQuotaSharing(qs) {
		return domain.Node{}, invalid("unknown quota sharing mode")
	}
	declaration, err := normalizeNodeDeclaration(req.AcceptFrom, req.Repos, req.Runtimes, req.Capabilities)
	if err != nil {
		return domain.Node{}, err
	}
	nodeID := req.ID
	if nodeID == "" {
		nodeID = c.s.ids.NewID()
	}
	node := declaration
	node.ID, node.Rev = nodeID, 1
	node.Owner, node.TokenHash = ownerID, req.TokenHash
	node.QuotaSharing, node.RegisteredAt = qs, c.at
	ev := c.event(domain.EventNodeRegistered, domain.EntityNode, node.ID, nil)
	if err := c.tx.InsertNode(c.ctx, node, ev); err != nil {
		return domain.Node{}, err
	}
	return node, nil
}

// SyncNodeDeclaration replaces the runtimes and repositories a node declares with those of its
// running configuration (SPEC §9.3). A node can change only its own record, and never whose work
// it takes (accept_from, quota_sharing) or its capabilities. The same lists again write nothing.
func (s *service) SyncNodeDeclaration(ctx context.Context, actor domain.Principal, req SyncNodeDeclarationRequest) (domain.Node, error) {
	if actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID {
		return domain.Node{}, ErrForbidden
	}
	if req.Repos == nil {
		// A node from before this field would otherwise withdraw every repository.
		return domain.Node{}, invalid("the report names no repository list; upgrade the node")
	}
	runtimes, err := orderedStrings(req.Runtimes)
	if err != nil {
		return domain.Node{}, err
	}
	repos, err := validateNonEmptyIDs(req.Repos)
	if err != nil {
		return domain.Node{}, err
	}
	return write(ctx, s, actor, func(c command) (domain.Node, error) {
		before, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return domain.Node{}, err
		}
		for _, id := range repos {
			if _, err := c.tx.Repository(ctx, id); errors.Is(err, store.ErrNotFound) {
				return domain.Node{}, invalid(fmt.Sprintf("repository %q is not registered", id))
			} else if err != nil {
				return domain.Node{}, err
			}
		}
		after := before
		after.Runtimes, after.Repos = runtimes, repos
		return c.changeDeclaration(before, after)
	})
}

// ServeTeam sets whose work a node takes (accept_from, quota_sharing) to the whole team or to its
// owner alone (SPEC §9.3). Only the owner in person may, and leased runs finish.
func (s *service) ServeTeam(ctx context.Context, actor domain.Principal, req ServeTeamRequest) (domain.Node, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Node{}, ErrForbidden
	}
	return write(ctx, s, actor, func(c command) (domain.Node, error) {
		if c.bySupervisor() {
			return domain.Node{}, forbidden("only the person who owns the machine can change whose items it runs, not their supervisor")
		}
		before, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return domain.Node{}, err
		}
		if actor.ID != before.Owner {
			return domain.Node{}, ErrForbidden
		}
		after := before
		after.AcceptFrom, after.QuotaSharing = []domain.ID{before.Owner}, domain.QuotaOwnOnly
		if req.On {
			after.AcceptFrom, after.QuotaSharing = []domain.ID{"team"}, domain.QuotaTeamPool
		}
		return c.changeDeclaration(before, after)
	})
}

// changeDeclaration stores after with an event that names the changed fields, or nothing if none did.
func (c command) changeDeclaration(before, after domain.Node) (domain.Node, error) {
	changes, err := fieldChange(nil, "repos", append([]domain.ID{}, before.Repos...), append([]domain.ID{}, after.Repos...))
	if err == nil {
		changes, err = fieldChange(changes, "runtimes", append([]string{}, before.Runtimes...), append([]string{}, after.Runtimes...))
	}
	if err == nil {
		changes, err = fieldChange(changes, "accept_from", append([]domain.ID{}, before.AcceptFrom...), append([]domain.ID{}, after.AcceptFrom...))
	}
	if err == nil {
		changes, err = fieldChange(changes, "quota_sharing", before.QuotaSharing, after.QuotaSharing)
	}
	if err != nil {
		return domain.Node{}, err
	}
	if len(changes) == 0 {
		return before, nil
	}
	after.Rev = before.Rev + 1
	ev := c.event(domain.EventNodeDeclarationChanged, domain.EntityNode, after.ID, nil)
	ev.Detail.Changes = changes
	if err := c.tx.UpdateNode(c.ctx, before.Rev, after, ev); err != nil {
		return domain.Node{}, err
	}
	return after, nil
}

func (s *service) ReportProbe(ctx context.Context, actor domain.Principal, req ReportProbeRequest) (domain.PoolSnapshot, error) {
	if actor != l0 && actor.Kind != domain.PrincipalHuman &&
		(actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID) {
		return domain.PoolSnapshot{}, ErrForbidden
	}
	if !hasText(string(req.PoolID)) || !hasText(string(req.NodeID)) || !hasText(req.Runtime) {
		return domain.PoolSnapshot{}, invalid("probe report requires pool ID, node ID, and runtime")
	}
	if req.RemainingUnits != nil && *req.RemainingUnits < 0 {
		return domain.PoolSnapshot{}, invalid("remaining units must be nonnegative")
	}
	if req.CapacityUnits != nil && *req.CapacityUnits <= 0 {
		return domain.PoolSnapshot{}, invalid("capacity units must be positive")
	}
	models, err := orderedStrings(req.Models)
	if err != nil {
		return domain.PoolSnapshot{}, err
	}
	modelCaps, models, err := normalizePoolModelCapabilities(req.ModelCapabilities, models)
	if err != nil {
		return domain.PoolSnapshot{}, err
	}
	allowedRepos, err := validateNonEmptyIDs(req.AllowedRepos)
	if err != nil {
		return domain.PoolSnapshot{}, err
	}
	return write(ctx, s, actor, func(c command) (domain.PoolSnapshot, error) {
		node, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return domain.PoolSnapshot{}, err
		}
		if actor.Kind == domain.PrincipalHuman && actor.ID != node.Owner {
			return domain.PoolSnapshot{}, ErrForbidden
		}
		current, err := c.tx.Pool(ctx, req.PoolID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			current = domain.PoolSnapshot{
				ID:      req.PoolID,
				NodeID:  req.NodeID,
				Runtime: req.Runtime,
				Circuit: domain.CircuitClosed,
			}
		case err != nil:
			return domain.PoolSnapshot{}, err
		case current.NodeID != req.NodeID:
			return domain.PoolSnapshot{}, fmt.Errorf("%w: pool %q belongs to another node; use another home or pool_id", ErrForbidden, req.PoolID)
		}
		// The pool's own node may probe a retired pool before the heartbeat that
		// returns it; that report is stored, and the heartbeat decides availability.
		if current.Unavailable == dispatch.PoolRetired && actor.Kind != domain.PrincipalNode {
			return current, nil
		}
		runtime := strings.TrimSpace(req.Runtime)
		vendor := strings.TrimSpace(req.Vendor)
		if current.DeclarationsAt == nil || runtime != current.Runtime || vendor != current.Vendor || !slices.Equal(current.Models, models) ||
			!reflect.DeepEqual(current.ModelCapabilities, modelCaps) {
			current.DeclarationsAt = &c.at
		}
		current.Runtime = runtime
		current.Vendor = vendor
		current.Models = models
		current.ModelCapabilities = modelCaps
		current.AllowedRepos = allowedRepos
		current.InstructionSurfaceDigest = strings.TrimSpace(req.InstructionSurfaceDigest)
		current.EffortInModel = req.EffortInModel
		// A fresh successful probe is the node's own evidence that the pool works
		// again, clearing a lease-loss mark (SPEC §4.5, §8.1). Runtime eligibility is
		// governed only by the node's heartbeated runtime set (syncPoolAvailability),
		// not by probes, so that mark is left alone here.
		if req.OK && current.Unavailable == domain.PoolUnavailableRepeatedLeaseLoss {
			current.Unavailable = ""
		}
		awaited := current.Unavailable == domain.PoolUnavailableAwaitingProbe
		if awaited {
			current.Unavailable = ""
		}

		req.QuotaWindow.QuotaFamily = strings.TrimSpace(req.QuotaWindow.QuotaFamily)
		input := broker.ProbeInput{
			PoolID:           req.PoolID,
			OK:               req.OK,
			ErrorClass:       req.ErrorClass,
			RetryAt:          cloneTimePtr(req.RetryAt),
			RemainingUnits:   req.RemainingUnits,
			CapacityUnits:    req.CapacityUnits,
			RemainingPercent: req.RemainingPercent,
			QuotaUnavailable: req.QuotaUnavailable,
			QuotaWindow:      req.QuotaWindow,
			At:               c.at,
		}
		decision := c.classifyProbe(current, input)
		snap := normalizePoolSnapshot(decision.Snapshot, current, c.at)

		probeEv := c.event(domain.EventPoolProbeRecorded, domain.EntityPool, snap.ID, nil)
		probeEv.Detail.RelatedIDs = []domain.ID{snap.NodeID}
		probeEv.Detail.ReasonCode = req.ErrorClass
		if reading, ok := quotaReading(snap); ok {
			raw, _ := json.Marshal(reading)
			probeEv.Detail.Changes = append(probeEv.Detail.Changes, domain.FieldChange{Field: quotaReadingField, After: raw})
		}
		if req.OK && decision.RaiseAlertKind != nil && *decision.RaiseAlertKind == domain.AlertFailover {
			probeEv.Detail.ReasonCode = "quota"
		}
		if err := c.tx.UpsertPool(ctx, snap, probeEv); err != nil {
			return domain.PoolSnapshot{}, err
		}
		if awaited {
			availableEv := c.event(domain.EventPoolAvailable, domain.EntityPool, snap.ID, nil)
			availableEv.Detail.RelatedIDs = []domain.ID{snap.NodeID}
			if err := c.tx.AppendEvent(ctx, availableEv); err != nil {
				return domain.PoolSnapshot{}, err
			}
		}
		if decision.CircuitOpened {
			openEv := c.event(domain.EventPoolCircuitOpened, domain.EntityPool, snap.ID, nil)
			openEv.Detail.ReasonCode = probeEv.Detail.ReasonCode
			openEv.Detail.RelatedIDs = []domain.ID{snap.NodeID}
			if snap.IncidentID != "" {
				openEv.Detail.RelatedIDs = append(openEv.Detail.RelatedIDs, snap.IncidentID)
			}
			if err := c.tx.AppendEvent(ctx, openEv); err != nil {
				return domain.PoolSnapshot{}, err
			}
		}
		if decision.CircuitClosed {
			closeEv := c.event(domain.EventPoolCircuitClosed, domain.EntityPool, snap.ID, nil)
			closeEv.Detail.RelatedIDs = []domain.ID{snap.NodeID}
			if err := c.tx.AppendEvent(ctx, closeEv); err != nil {
				return domain.PoolSnapshot{}, err
			}
		}
		if decision.RaiseAlertKind != nil {
			kind := *decision.RaiseAlertKind
			if kind == domain.AlertFailover && req.ReservePercent != nil && *req.ReservePercent == 100 {
				// The owner closed this pool on purpose, so nobody has to act (SPEC §8.5).
				err = c.resolvePoolAlerts(snap.ID, "pool_reserved")
			} else {
				var again bool
				if again, err = c.failedOverBefore(kind, current, decision.CircuitOpened); err == nil && !again {
					tier, key, msg := poolAlertSpec(kind, snap.ID)
					_, err = c.upsertOperationalAlert(kind, key, node.Owner, tier, msg, nil, &snap.ID)
				}
			}
			if err != nil {
				return domain.PoolSnapshot{}, err
			}
		}
		recovered := snap.Circuit != domain.CircuitOpen && snap.ProbeOK != nil && *snap.ProbeOK && current.ProbeOK != nil && !*current.ProbeOK
		if decision.ResolveAlert || recovered {
			if err := c.resolvePoolAlerts(snap.ID, "pool_recovered"); err != nil {
				return domain.PoolSnapshot{}, err
			}
		} else if req.OK || broker.IsQuotaClass(probeEv.Detail.ReasonCode) {
			if err := c.resolvePoolAlerts(snap.ID, "pool_credentials_confirmed"); err != nil {
				return domain.PoolSnapshot{}, err
			}
		}
		return snap, nil
	})
}

func (c command) classifyProbe(current domain.PoolSnapshot, input broker.ProbeInput) broker.ProbeDecision {
	decider := c.s.cfg.Broker
	if decider == nil {
		decider = broker.New(c.s.ids)
	}
	return decider.ClassifyProbe(current, input)
}

func normalizePoolSnapshot(snap, fallback domain.PoolSnapshot, at time.Time) domain.PoolSnapshot {
	if snap.ID == "" {
		snap.ID = fallback.ID
	}
	if snap.NodeID == "" {
		snap.NodeID = fallback.NodeID
	}
	if snap.Runtime == "" {
		snap.Runtime = fallback.Runtime
	}
	if snap.Vendor == "" {
		snap.Vendor = fallback.Vendor
	}
	if snap.Models == nil {
		snap.Models = fallback.Models
	}
	snap.Models = domain.NonNilSlice(snap.Models)
	if snap.ModelCapabilities == nil {
		snap.ModelCapabilities = fallback.ModelCapabilities
	}
	snap.ModelCapabilities = domain.CloneModelCapabilities(snap.ModelCapabilities)
	snap.DeclarationsAt = cloneTimePtr(fallback.DeclarationsAt)
	if snap.AllowedRepos == nil {
		snap.AllowedRepos = fallback.AllowedRepos
	}
	snap.AllowedRepos = domain.NonNilSlice(snap.AllowedRepos)
	if snap.Circuit == "" {
		snap.Circuit = domain.CircuitClosed
	}
	if snap.UpdatedAt.IsZero() {
		snap.UpdatedAt = at
	} else {
		snap.UpdatedAt = utc(snap.UpdatedAt)
	}
	snap.LastProbeAt = cloneTimePtr(snap.LastProbeAt)
	snap.RetryAt = cloneTimePtr(snap.RetryAt)
	return snap
}

func poolAlertSpec(kind domain.AlertKind, poolID domain.ID) (domain.InboxTier, string, string) {
	switch kind {
	case domain.AlertCredentialInvalid:
		alert := audit.CredentialAlert(poolID, "")
		return alert.Tier, alert.RootCauseKey, alert.Message
	case domain.AlertFailover:
		return domain.InboxP1, "quota_exhausted:" + string(poolID),
			fmt.Sprintf("Credential pool %s quota exhausted; failing over", poolID)
	default:
		return domain.InboxP1, string(kind) + ":" + string(poolID),
			fmt.Sprintf("Pool %s operational alert (%s)", poolID, kind)
	}
}

func (s *service) PullLease(ctx context.Context, actor domain.Principal, req PullLeaseRequest) (PullLeaseResult, error) {
	if actor != l0 && (actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID) {
		return PullLeaseResult{}, ErrForbidden
	}
	if req.Target != nil && !req.Target.Valid() {
		return PullLeaseResult{}, invalid("invalid acceptance target")
	}
	if !hasText(string(req.NodeID)) {
		return PullLeaseResult{}, invalid("lease pull requires a node ID")
	}
	if req.WantMemory {
		memory, err := read(ctx, s.db, func(r store.Reader) (map[domain.ID]map[domain.RunRole]uint64, error) {
			node, err := r.Node(ctx, req.NodeID)
			if err != nil {
				return nil, err
			}
			return nodeMemory(ctx, r, node)
		})
		return PullLeaseResult{Memory: memory}, err
	}
	var designArtifact domain.Hash
	result, err := write(ctx, s, actor, func(c command) (PullLeaseResult, error) {
		node, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return PullLeaseResult{}, err
		}
		retired, err := c.retiredNodes()
		if err != nil || retired[req.NodeID] != nil {
			return PullLeaseResult{}, err
		}
		if req.Target == nil && len(req.ScopedTips) != 0 {
			if _, err := c.scopedWatches(node, req.ScopedTips); err != nil {
				return PullLeaseResult{}, err
			}
		}
		pools, err := c.currentPools()
		if err != nil {
			return PullLeaseResult{}, err
		}
		pulled, err := s.cfg.Dispatch.Pull(ctx, c.tx, dispatch.PullRequest{
			Target:   req.Target,
			NodeID:   req.NodeID,
			Pools:    pools,
			Now:      c.at,
			Capacity: req.Capacity, Instance: req.Instance, Retired: retired,
			CAS: s.cfg.CAS,
		})
		if err != nil {
			return PullLeaseResult{}, err
		}
		if !pulled.Leased || pulled.Run == nil {
			if req.Target == nil && len(req.ScopedTips) == 0 {
				watches, err := c.scopedWatches(node, nil)
				return PullLeaseResult{ScopedWatches: watches}, err
			}
			return PullLeaseResult{}, nil
		}
		run := pulled.Run
		designArtifact = pulled.DesignArtifact
		switch {
		case run.Kind == domain.KindBatchSuite:
			pulled.Brief, err = c.addBatchBaseline(*run, pulled.Brief)
		case run.Kind == domain.KindItem && run.Role == domain.RunVerifier:
			pulled.Brief, err = c.refreshScopedBrief(*run, pulled.Brief)
		case run.Kind == domain.KindItem && run.Role == domain.RunWorker:
			// The node puts the reference before the prompt of a new and of a resumed session.
			var failures string
			failures, err = c.landedFailures(*run.DossierID, pulled.BaseRefs)
			pulled.Reference.Text = failures + pulled.Reference.Text
		}
		if err != nil {
			return PullLeaseResult{}, err
		}
		var title string
		// Transition ready dossier open -> running on first worker lease grant (T2).
		if run.DossierID != nil && !run.Kind.In(domain.KindShadow, domain.KindSample) {
			d, err := c.tx.Dossier(ctx, *run.DossierID)
			if err != nil {
				return PullLeaseResult{}, err
			}
			if run.Role == domain.RunWorker {
				title = d.DisplayTitle()
			}
			if d.State == domain.DossierOpen && run.Role == domain.RunWorker {
				d, err = c.setState(d, domain.DossierRunning, "lease_granted")
				if err != nil {
					return PullLeaseResult{}, err
				}
			}
			if err := c.touch(d); err != nil {
				return PullLeaseResult{}, err
			}
		}
		return PullLeaseResult{
			Leased:                  true,
			Run:                     run,
			LeaseNonce:              pulled.LeaseNonce,
			Brief:                   pulled.Brief,
			SpaceContext:            pulled.SpaceContext,
			Title:                   title,
			PathClaims:              append([]domain.PathClaim{}, pulled.PathClaims...),
			RepoIDs:                 pulled.RepoIDs,
			BaseRefs:                pulled.BaseRefs,
			SharedTargets:           pulled.SharedTargets,
			RepoDirs:                pulled.RepoDirs,
			Place:                   pulled.Place,
			DeliverySHA256s:         pulled.DeliverySHA256s,
			DeliveryPatchIdentities: pulled.DeliveryPatchIdentities,
			DeliveryBases:           pulled.DeliveryBases,
			LandedRepoIDs:           pulled.LandedRepoIDs,
			ReviewedSHA256s:         pulled.ReviewedSHA256s,
			ConflictReview:          pulled.ConflictReview,
			MayRepair:               pulled.MayRepair,
			ReviewArtifact:          pulled.ReviewArtifact,
			DeliveryFiles:           pulled.DeliveryFiles,
			EarlierCommits:          pulled.EarlierCommits,
			CommitBundles:           pulled.CommitBundles,
			ChangedPaths:            pulled.ChangedPaths,
			WallCap:                 pulled.WallCap,
			NamedModel:              pulled.NamedModel,
			Reference:               pulled.Reference,
			DesignRun:               pulled.DesignRun,
			DesignReview:            pulled.DesignReview,
			Transfer:                pulled.Transfer,
		}, nil
	})
	if err == nil && result.Leased && designArtifact != "" && s.cfg.CAS != nil {
		if _, body, berr := s.artifactBody(ctx, designArtifact); berr == nil {
			result.Brief = dispatch.InjectDesignText(result.Brief, redact(string(body)))
		}
	}
	return result, err
}

func (s *service) Heartbeat(ctx context.Context, actor domain.Principal, req HeartbeatRequest) (HeartbeatResult, error) {
	if !authenticated(actor) {
		return HeartbeatResult{}, ErrForbidden
	}
	if actor != l0 && (actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID) {
		return HeartbeatResult{}, ErrForbidden
	}
	if !hasText(string(req.NodeID)) {
		return HeartbeatResult{}, invalid("heartbeat requires a node ID")
	}
	for _, lease := range req.Leases {
		if !hasText(string(lease.RunID)) || lease.LeaseEpoch <= 0 {
			return HeartbeatResult{}, invalid("heartbeat lease requires a run ID and positive epoch")
		}
	}
	runtimes, err := orderedStrings(req.Runtimes)
	if err != nil {
		return HeartbeatResult{}, err
	}
	if req.Runtimes != nil {
		req.Runtimes = runtimes
	}
	if _, err := validateNonEmptyIDs(req.PoolIDs); err != nil {
		return HeartbeatResult{}, err
	}
	pending, previous := s.queueHeartbeat(req)
	if previous != nil {
		<-previous
	}
	var node domain.Node
	var skipDetails bool
	res := HeartbeatResult{TargetVersion: s.targetVersion()}
	// The node can stop waiting for its answer while the writer is busy. Keep
	// the authenticated report queued and commit it at its original arrival time.
	writeCtx := context.WithoutCancel(ctx)
	if err := s.checkLeases(writeCtx, false); err != nil {
		s.finishHeartbeat(pending)
		return HeartbeatResult{}, err
	}
	err = s.db.Update(writeCtx, func(tx store.Tx) error {
		c := command{s: s, ctx: writeCtx, tx: tx, actor: actor, at: utc(s.clock.Now()), retired: &retiredNodesCache{}}
		var err error
		node, err = tx.Node(writeCtx, req.NodeID)
		if err != nil {
			return err
		}
		prior, err := tx.NodeHeartbeat(writeCtx, req.NodeID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		observer := heartbeatObserver(req)
		drainingSuperseded := !observer && supersededDrain(req, prior)
		checkingReplacement := !observer && holdsForQualification(req, prior, pending.at)
		skipDetails = observer || drainingSuperseded || checkingReplacement
		res.Instance = prior.Instance
		if !skipDetails {
			res.Instance = req.Instance
			if req.Runtimes != nil || req.PoolIDs != nil {
				if err := c.syncPoolAvailability(req.NodeID, req.Runtimes, req.PoolIDs); err != nil {
					return err
				}
			}
		}
		if !drainingSuperseded && !checkingReplacement && (!observer || prior.Instance == "" || req.Upgrade != nil && prior.HostInstance == req.Instance) {
			open := domain.AlertOpen
			alerts, err := tx.Alerts(writeCtx, &open)
			if err != nil {
				return err
			}
			asks, err := tx.Asks(writeCtx, nil)
			if err != nil {
				return err
			}
			if !observer {
				if err := c.checkDuplicateNode(req, node, prior, pending.at, alerts); err != nil {
					return err
				}
			}
			if notices := nodeNotices(req, observer, observer && prior.Instance != "", res.TargetVersion, alerts, asks); len(notices) > 0 {
				if err := c.recordNodeNotices(node.Owner, notices); err != nil {
					return err
				}
			}
		}
		if !observer || prior.Instance == "" {
			hb := domain.NodeHeartbeat{NodeID: req.NodeID, Build: req.Build, Draining: req.Draining,
				LastSeenAt: pending.at, Instance: req.Instance, Capacity: req.Capacity}
			if observer {
				hb.Instance, hb.Capacity = "", nil
			}
			if req.Upgrade != nil {
				hb.Version, hb.UpgradePolicy = req.Upgrade.Version, req.Upgrade.Policy
			}
			leases := normalizeLeaseEvents(req.Leases, req.NodeNow, pending.at)
			if err := tx.RecordNodeHeartbeat(writeCtx, hb, pending.at.Add(dispatch.LeaseTTL), leases, observer || checkingReplacement); err != nil {
				return err
			}
		}
		if req.Hosting || req.HostedL3 != nil || req.HostRuntime != nil && req.Instance != "" && req.Instance == prior.HostInstance {
			res.L3Epoch, err = c.hostHeartbeat(req, node.Owner)
			return err
		}
		return nil
	})
	if err == nil {
		s.recordProcesses(req.NodeID, req.Leases)
	}
	s.finishHeartbeat(pending)
	if err != nil {
		return HeartbeatResult{}, err
	}
	s.flushNotifications(ctx)
	if skipDetails {
		return res, nil
	}
	res.External, err = read(ctx, s.db, func(r store.Reader) ([]ExternalChange, error) {
		if req.WantMemory && !req.Draining {
			var err error
			res.Memory, err = nodeMemory(ctx, r, node)
			if err != nil {
				return nil, err
			}
		}
		return externalChanges(ctx, r, req.NodeID)
	})
	return res, err
}

func heartbeatObserver(req HeartbeatRequest) bool {
	return (req.Hosting || req.HostedL3 != nil || req.HostRuntime != nil) &&
		req.Runtimes == nil && req.PoolIDs == nil && len(req.Leases) == 0
}

func supersededDrain(req HeartbeatRequest, prior domain.NodeHeartbeat) bool {
	return req.Draining && hasText(prior.Instance) && hasText(req.Instance) && req.Instance != prior.Instance
}

// A replacement still checking all its advertised runtimes cannot yet take
// over model work. Keep the live incumbent's instance, capacity and pools.
func holdsForQualification(req HeartbeatRequest, prior domain.NodeHeartbeat, at time.Time) bool {
	return req.Instance != "" && prior.Instance != "" && req.Instance != prior.Instance &&
		!prior.Draining && at.Sub(prior.LastSeenAt) < dispatch.LeaseTTL &&
		req.Capacity != nil && len(req.Runtimes) > 0 &&
		!slices.ContainsFunc(req.Runtimes, func(runtime string) bool {
			return !slices.Contains(req.Capacity.Checking, runtime)
		})
}

func (c command) checkDuplicateNode(req HeartbeatRequest, node domain.Node, prior domain.NodeHeartbeat, at time.Time, alerts []domain.Alert) error {
	if !hasText(req.Instance) || !hasText(prior.Instance) {
		return nil
	}
	key := "node_duplicate:" + string(req.NodeID)
	overlapStart := prior.SupersededSince
	if overlapStart.IsZero() {
		overlapStart = prior.InstanceChangedAt
	}
	switch {
	case !req.Draining && !prior.Draining && prior.Instance != req.Instance && req.Instance == prior.SupersededInstance &&
		at.Sub(prior.LastSeenAt) < dispatch.LeaseTTL && at.Sub(overlapStart) > audit.NodeDuplicateGrace:
		_, err := c.upsertOperationalAlert(domain.AlertNodeDuplicate, key, node.Owner, domain.InboxP0,
			fmt.Sprintf("Node %s has two live, non-draining instances heartbeating concurrently", req.NodeID), nil, nil)
		return err
	case req.Instance == prior.Instance && at.Sub(prior.InstanceChangedAt) >= dispatch.LeaseTTL &&
		(hasText(prior.SupersededInstance) || slices.ContainsFunc(alerts, func(a domain.Alert) bool {
			return a.Kind == domain.AlertNodeDuplicate && a.RootCauseKey == key
		})):
		return c.resolveOperationalAlert(domain.AlertNodeDuplicate, key, "single_instance")
	}
	return nil
}

// Only registration returns the selection epoch. A report can refresh its
// own live instance. A worker drain grants no authority over the supervisor.
func (c command) hostHeartbeat(req HeartbeatRequest, owner domain.ID) (int64, error) {
	if !hasText(req.Instance) {
		return 0, invalid("hosting requires a process instance")
	}
	hb, err := c.tx.NodeHeartbeat(c.ctx, req.NodeID)
	if err != nil {
		return 0, err
	}
	lease, err := l3Lease(c.ctx, c.tx, owner)
	if err != nil {
		return 0, err
	}
	// Selection can change while the heartbeat waits for this transaction.
	// An unselected service must leave both the binding and grant untouched. While no host is
	// selected, the registration shows that one waits.
	runtimeAllowed := req.HostRuntime == nil || hasText(*req.HostRuntime) && selectsHost(lease, *req.HostRuntime)
	if report := req.HostedL3; report != nil {
		live := runtimeAllowed && report.MemberID == owner && lease.Mode == domain.L3Hosted &&
			lease.NodeID == req.NodeID && lease.Instance == req.Instance && lease.Epoch == report.Epoch &&
			c.at.Before(lease.ExpiresAt) && c.hostLive(hb, req.Instance)
		if err := c.recordHostedL3Report(req, hb, lease, live && !req.Draining); err != nil || !req.Draining || !live {
			return 0, err
		}
	}
	if req.Hosting && !req.Draining && !runtimeAllowed && req.HostRuntime != nil && hasText(*req.HostRuntime) && !c.at.Before(lease.ExpiresAt) {
		// Record the refusal for this selection without binding the instance or reporting a live session.
		return 0, c.tx.RecordHostedL3Heartbeat(c.ctx, domain.HostedL3Heartbeat{
			MemberID: owner, NodeID: req.NodeID, Epoch: lease.Epoch, LastSeenAt: c.at,
			Problem: hostBlock(lease, *req.HostRuntime, c.at),
		})
	}
	if !runtimeAllowed || req.Draining {
		return 0, nil
	}
	if !req.Hosting {
		// A migrated lease has no runtime. While waiting for its expiry the
		// registered host can signal liveness but has no grant to report.
		if lease.Mode != domain.L3Hosted || lease.Runtime != "" || !c.hostLive(hb, req.Instance) {
			return 0, nil
		}
		hb.HostSeenAt = c.at
		return 0, c.tx.RecordHostInstance(c.ctx, hb)
	}

	// A registration cannot revoke a grant.
	if lease.NodeID == req.NodeID && lease.Instance != "" && c.at.Before(lease.ExpiresAt) {
		if lease.Instance != req.Instance {
			return 0, ErrHostL3LeaseHeld
		}
		if hb.HostInstance != req.Instance {
			return 0, ErrStaleEpoch
		}
	}
	hb.HostInstance, hb.HostSeenAt = req.Instance, c.at
	return lease.Epoch, c.tx.RecordHostInstance(c.ctx, hb)
}

// targetVersion is the release version L0 advertises to every node this heartbeat (SPEC
// requirement 1): the operator's TargetVersion override when set, else L0's own running
// BuildVersion. L0 only ever advertises it here; it never pushes an upgrade.
func (s *service) targetVersion() string {
	if s.cfg.TargetVersion != "" {
		return s.cfg.TargetVersion
	}
	return s.cfg.BuildVersion
}

// The hosted facts and their effects share the lease's writer transaction.
// A report without a live grant can only contribute final usage.
func (c command) recordHostedL3Report(req HeartbeatRequest, node domain.NodeHeartbeat, lease domain.HostedL3Lease, live bool) error {
	report := *req.HostedL3
	if !hasText(string(report.MemberID)) || report.Epoch <= 0 {
		return invalid("hosted L3 report requires a member ID and positive epoch")
	}
	if report.MemberID != lease.MemberID || report.Epoch > lease.Epoch {
		return nil
	}
	if !live {
		report.Usage = slices.DeleteFunc(slices.Clone(report.Usage), func(usage domain.HostedTokenUsage) bool { return !usage.Final })
		if len(report.Usage) == 0 {
			return nil
		}
	}
	if err := c.requireActiveNode(req.NodeID); err != nil {
		if errors.Is(err, ErrForbidden) {
			return nil
		}
		return err
	}
	if !live {
		c.actor = l0
		_, err := c.recordHostedUsage(report, nil)
		return err
	}
	if report.AttentionKind != "" && !report.AttentionKind.Valid() {
		return invalid("unknown hosted L3 attention kind")
	}
	node.HostSeenAt = c.at
	if err := c.tx.RecordHostInstance(c.ctx, node); err != nil {
		return err
	}
	prior, err := c.tx.HostedL3Heartbeat(c.ctx, report.MemberID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if prior.Epoch != report.Epoch {
		prior = domain.HostedL3Heartbeat{}
	}
	hb, failed := applyHostedL3Report(prior, req.NodeID, report, later(c.at, prior.LastSeenAt))
	key := "hosted_l3_failed:" + string(report.MemberID)
	if failed {
		_, err := c.upsertOperationalAlert(domain.AlertHostedL3Failed, key,
			report.MemberID, domain.InboxP0,
			fmt.Sprintf("teuet could not restart %s's hosted L3 on node %s after %d consecutive attempts", report.MemberID, req.NodeID, hb.RestartCount),
			nil, nil)
		if err != nil {
			return err
		}
	} else if !report.Exited && hb.Unavailable == "" {
		if err := c.resolveOperationalAlert(domain.AlertHostedL3Failed, key, "condition_cleared"); err != nil {
			return err
		}
	}
	c.actor = l0
	if hb.Usage, err = c.recordHostedUsage(report, prior.Usage); err != nil {
		return err
	}
	return c.tx.RecordHostedL3Heartbeat(c.ctx, hb)
}

// LiveMessages hands a node its active leases' still-undelivered `teuet say` notes and
// records delivery for the ones it reports acknowledging (SPEC §2.7).
// A node calls this on its own heartbeat cadence, alongside Heartbeat; acknowledging and
// fetching are independent, so a stale Ack from a slow node never blocks the fetch.
func (s *service) LiveMessages(ctx context.Context, actor domain.Principal, req LiveMessagesRequest) (LiveMessagesResult, error) {
	if !authenticated(actor) {
		return LiveMessagesResult{}, ErrForbidden
	}
	if actor != l0 && (actor.Kind != domain.PrincipalNode || actor.ID != req.NodeID) {
		return LiveMessagesResult{}, ErrForbidden
	}
	var result LiveMessagesResult
	if len(req.Ack) > 0 || req.Start != nil {
		brief, err := write(ctx, s, actor, func(c command) (string, error) {
			if len(req.Ack) > 0 {
				if err := c.ackLiveMessages(req.NodeID, req.Ack); err != nil {
					return "", err
				}
			}
			if req.Start == nil {
				return "", nil
			}
			return c.startWorker(req.NodeID, *req.Start)
		})
		if err != nil {
			return LiveMessagesResult{}, err
		}
		result.Brief = brief
	}
	if len(req.RunIDs) == 0 {
		return result, nil
	}
	result.Messages = map[domain.ID][]domain.Steer{}
	if err := s.db.View(ctx, func(r store.Reader) error {
		at := s.clock.Now()
		workers := map[domain.ID]domain.Run{}
		for _, runID := range req.RunIDs {
			run, err := r.Run(ctx, runID)
			switch {
			case errors.Is(err, store.ErrNotFound):
				continue
			case err != nil:
				return err
			case run.NodeID == "" || run.NodeID != req.NodeID:
				continue
			case run.EndedAt != nil:
				result.EndedRunIDs = append(result.EndedRunIDs, runID)
				continue
			case run.DossierID == nil || run.Role != domain.RunWorker || leaseExpired(run, at):
				continue
			}
			workers[runID] = run
		}
		pendingByDossier := map[domain.ID][]domain.Steer{}
		for runID, run := range workers {
			dossierID := *run.DossierID
			pending, ok := pendingByDossier[dossierID]
			if !ok {
				var err error
				pending, err = r.PendingLiveMessages(ctx, dossierID)
				if err != nil {
					return err
				}
				pendingByDossier[dossierID] = pending
			}
			for _, msg := range pending {
				if liveMessageForWorker(msg, run) {
					result.Messages[runID] = append(result.Messages[runID], msg)
				}
			}
		}
		return nil
	}); err != nil {
		return LiveMessagesResult{}, err
	}
	return result, nil
}

const workerInject = "inject"

func (c command) workerStart(id domain.ID) (domain.AuditRow, error) {
	return c.tx.LatestAudit(c.ctx, store.AuditFilter{EntityID: &id, Kinds: []domain.EventKind{domain.EventRunStarted}})
}

// Close the gap between lease and launch in the same transaction that makes
// the adapter's capability visible to say. A failed run returns these notes
// with the rest of its lease brief.
func (c command) startWorker(nodeID domain.ID, start WorkerStart) (string, error) {
	run, err := c.submissionRun(start.RunID)
	if err != nil {
		return "", err
	}
	if run.NodeID != nodeID || run.Role != domain.RunWorker || run.Kind != domain.KindItem || run.DossierID == nil || run.LeasedAt == nil {
		return "", invalid("worker start requires an item worker lease")
	}
	if err := c.requireLiveSubmission(run, start.LeaseEpoch, "worker"); err != nil {
		return "", err
	}
	if prior, err := c.workerStart(run.ID); err == nil {
		if (prior.Detail.ReasonCode == workerInject) != start.CanInject {
			return "", invalid("worker already started with a different capability")
		}
		return "", nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	event := c.event(domain.EventRunStarted, domain.EntityRun, run.ID, run.DossierID)
	if start.CanInject {
		event.Detail.ReasonCode = workerInject
	}
	if err := c.tx.AppendEvent(c.ctx, event); err != nil {
		return "", err
	}
	brief, _, err := dispatch.TakePendingLiveMessages(c.ctx, c.tx, *run.DossierID, run.Role, *run.LeasedAt)
	return brief, err
}

func liveMessageForWorker(msg domain.Steer, run domain.Run) bool {
	return msg.TargetRunID != nil && *msg.TargetRunID == run.ID &&
		run.Role == domain.RunWorker && run.DossierID != nil && *run.DossierID == msg.DossierID &&
		!msg.Payload.ForReviewer()
}

// A node may acknowledge an injection that completed just before its run ended.
func (c command) ackLiveMessages(nodeID domain.ID, ids []domain.ID) error {
	var delivered []domain.ID
	for _, id := range ids {
		msg, err := c.tx.Steer(c.ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			return err
		case !msg.Live || msg.DeliveredAt != nil || msg.TargetRunID == nil:
			continue
		}
		run, err := c.tx.Run(c.ctx, *msg.TargetRunID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			return err
		case run.NodeID != "" && run.NodeID == nodeID && liveMessageForWorker(msg, run):
			delivered = append(delivered, id)
		}
	}
	return c.tx.MarkLiveMessagesDelivered(c.ctx, delivered, c.at)
}

// normalizeLeaseEvents translates each lease's node-clock LastEventAt to the kernel
// clock by the offset between the node's reported NodeNow and the kernel's own at
// (SPEC K2: L0, not the node, decides the normalized time). A lease reporting no event
// this heartbeat, or a request with no NodeNow to compute an offset from, is left with
// a zero LastEventAt so RecordNodeHeartbeat leaves its stored value untouched. The result
// is clamped to at so clock skew never reports a run's last event as being in the future.
func normalizeLeaseEvents(leases []domain.LeaseHeartbeat, nodeNow, at time.Time) []domain.LeaseHeartbeat {
	if len(leases) == 0 {
		return leases
	}
	offset := time.Duration(0)
	if !nodeNow.IsZero() {
		offset = at.Sub(nodeNow)
	}
	out := make([]domain.LeaseHeartbeat, len(leases))
	for i, lease := range leases {
		out[i] = lease
		out[i].Checks = nil
		for _, check := range lease.Checks {
			if nodeNow.IsZero() || check.Since.IsZero() || !hasText(string(check.ID)) {
				continue
			}
			check.Since = check.Since.Add(offset)
			if check.Since.After(at) {
				check.Since = at
			}
			id, _ := domain.RedactText(string(check.ID))
			check.ID = domain.ID(id)
			line, _, _ := strings.Cut(check.LastLine, "\n")
			check.LastLine = ""
			if len(line) <= 1024 {
				if cleaned := domain.RedactJSONCredentials([]byte(line)); cleaned != nil {
					line = string(cleaned)
				}
				check.LastLine, _ = domain.RedactText(strings.TrimSpace(line))
			}
			out[i].Checks = append(out[i].Checks, check)
		}
		if lease.LastEventAt.IsZero() || nodeNow.IsZero() {
			out[i].LastEventAt = time.Time{}
			continue
		}
		normalized := lease.LastEventAt.Add(offset)
		if normalized.After(at) {
			normalized = at
		}
		out[i].LastEventAt = normalized
	}
	return out
}

// syncPoolAvailability reconciles the configured pool IDs and the live runtime set.
func (c command) syncPoolAvailability(nodeID domain.ID, liveRuntimes []string, poolIDs []domain.ID) error {
	pools, err := c.tx.Pools(c.ctx, &nodeID)
	if err != nil {
		return err
	}
	for _, p := range pools {
		reason := p.Unavailable
		switch {
		case poolIDs != nil && !slices.Contains(poolIDs, p.ID):
			reason = dispatch.PoolRetired
		case poolIDs == nil && p.Unavailable == dispatch.PoolRetired:
			continue
		case liveRuntimes != nil && !slices.Contains(liveRuntimes, p.Runtime):
			reason = domain.PoolUnavailableRuntimeNotServed
		case p.Unavailable == dispatch.PoolRetired || (liveRuntimes != nil && p.Unavailable == domain.PoolUnavailableRuntimeNotServed):
			reason = ""
		}
		if p.Unavailable == reason {
			continue
		}
		next := p
		// Retiring clears the pool's health, so a probe time on a retired pool is
		// from after retirement. A row that kept an older one is cleared on return.
		if reason == dispatch.PoolRetired || (p.Unavailable == dispatch.PoolRetired && p.LastProbeAt != nil && p.LastProbeAt.Before(p.UpdatedAt)) {
			next.Circuit, next.IncidentID, next.RetryAt = domain.CircuitClosed, "", nil
			next.LastProbeAt, next.ProbeOK = nil, nil
			next.RemainingUnits = domain.Unavailable[int](domain.PoolUnavailableAwaitingProbe, c.at)
			next.RemainingFraction = domain.Unavailable[float64](domain.PoolUnavailableAwaitingProbe, c.at)
		}
		// Without a probe the stored models may be out of date: wait for one.
		if reason == "" && next.LastProbeAt == nil {
			reason = domain.PoolUnavailableAwaitingProbe
		}
		if reason == dispatch.PoolRetired {
			if err := c.resolvePoolAlerts(p.ID, dispatch.PoolRetired); err != nil {
				return err
			}
		}
		next.Unavailable = reason
		next.UpdatedAt = c.at
		kind := domain.EventPoolUnavailable
		if reason == "" {
			kind = domain.EventPoolAvailable
		}
		ev := c.event(kind, domain.EntityPool, p.ID, nil)
		ev.Detail.RelatedIDs = []domain.ID{nodeID}
		ev.Detail.ReasonCode = reason
		if err := c.tx.UpsertPool(c.ctx, next, ev); err != nil {
			return err
		}
	}
	return nil
}

// markPoolUnavailable persists a pool's lease-loss circuit-breaker trip (SPEC §4.5,
// §8.4): dispatch already excluded it from this decision's own routing, but a
// different node that still owns the pool would re-grant it on its own next Pull
// without this. A fresh successful probe clears it (ReportProbe).
func (c command) markPoolUnavailable(poolID domain.ID, reason string, dossierID domain.ID) error {
	pool, err := c.tx.Pool(c.ctx, poolID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pool.Unavailable == dispatch.PoolRetired || pool.Unavailable == reason {
		return nil
	}
	pool.Unavailable = reason
	pool.UpdatedAt = c.at
	ev := c.event(domain.EventPoolUnavailable, domain.EntityPool, pool.ID, &dossierID)
	ev.Detail.ReasonCode = reason
	return c.tx.UpsertPool(c.ctx, pool, ev)
}

// budgetStopped is the final side-effect check (SPEC §4.10): the dossier's own token or
// wall-time cap is exhausted. Cost never stops work (SPEC §10.1).
func (c command) budgetStopped(d domain.Dossier) (bool, error) {
	if d.WaitingOn == domain.WaitBudget {
		return true, nil
	}
	reached, err := c.budgetBlocked(d)
	return reached != "", err
}

func (s *service) ApplyCoordinatorDecision(ctx context.Context, actor domain.Principal, req ApplyCoordinatorDecisionRequest) (ApplyCoordinatorDecisionResult, error) {
	if actor != l0 && !canSubmitRun(actor, req.RunID) {
		return ApplyCoordinatorDecisionResult{}, ErrForbidden
	}
	if !hasText(string(req.RunID)) || req.LeaseEpoch <= 0 ||
		!hasText(string(req.Decision.DossierID)) || req.Decision.BaseRev <= 0 {
		return ApplyCoordinatorDecisionResult{}, invalid("coordinator decision requires run, epoch, dossier, and base revision")
	}
	if !req.Decision.Decision.Valid() {
		return ApplyCoordinatorDecisionResult{}, invalid("unknown coordinator decision action")
	}
	if req.Decision.FailureClass != "" && !req.Decision.FailureClass.Valid() {
		return ApplyCoordinatorDecisionResult{}, invalid("unknown failure class")
	}
	result, err := s.applyCoordinatorDecision(ctx, actor, req)
	var refused l2Refusal
	if !errors.As(err, &refused) {
		return result, err
	}
	// Nothing of the refused decision was written. The supervisor gets it with both reasons.
	ctx = coord.WithRefusal(ctx, req.Decision, refused.Error())
	req.Decision = domain.CoordinatorDecision{
		DossierID: req.Decision.DossierID, BaseRev: req.Decision.BaseRev, Decision: domain.CoordEscalateIntent,
		Brief: fmt.Sprintf("L0 refused %s: %v. L2 wanted it because: %s", req.Decision.Decision, refused, req.Decision.Reason()),
	}
	result, err = s.applyCoordinatorDecision(ctx, actor, req)
	result.Refused = refused.Error()
	return result, err
}

func (s *service) applyCoordinatorDecision(ctx context.Context, actor domain.Principal, req ApplyCoordinatorDecisionRequest) (ApplyCoordinatorDecisionResult, error) {
	return write(ctx, s, actor, func(c command) (ApplyCoordinatorDecisionResult, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return ApplyCoordinatorDecisionResult{}, err
		}
		if run.Role != domain.RunCoordinator {
			return ApplyCoordinatorDecisionResult{}, ErrForbidden
		}
		if err := c.requireLiveSubmission(run, req.LeaseEpoch, "coordinator"); err != nil {
			return ApplyCoordinatorDecisionResult{}, err
		}
		res, err := s.cfg.Coord.ApplyDecision(ctx, c.tx, coordEffects{command: c}, run, req.Decision, c.at)
		if err != nil {
			return ApplyCoordinatorDecisionResult{}, err
		}
		if res.StaleBaseRev && res.EscalatedToL3 {
			d, err := c.tx.Dossier(ctx, req.Decision.DossierID)
			if err != nil {
				return ApplyCoordinatorDecisionResult{}, err
			}
			upstreamOnly, err := c.isUpstreamOnlyWake(run, d.ID)
			if err != nil {
				return ApplyCoordinatorDecisionResult{}, err
			}
			if upstreamOnly {
				if err := c.escalateUpstreamOnly(run.ID, d.ID); err != nil {
					return ApplyCoordinatorDecisionResult{}, err
				}
			} else {
				if d, err = c.holdForSupervisor(d, domain.AboutWakeBudget, "L2 wake budget exhausted"); err != nil {
					return ApplyCoordinatorDecisionResult{}, err
				}
				res.CurrentRev = d.Rev
			}
		}
		return ApplyCoordinatorDecisionResult{
			Refused:       res.Refused,
			Applied:       res.Applied,
			StaleBaseRev:  res.StaleBaseRev,
			CurrentRev:    res.CurrentRev,
			EscalatedToL3: res.EscalatedToL3,
			Attempt:       res.Attempt,
		}, nil
	})
}

func (s *service) RecordDeadmanAlert(ctx context.Context, actor domain.Principal, req DeadmanAlertRequest) (domain.Alert, error) {
	if actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalNode {
		return domain.Alert{}, ErrForbidden
	}
	period, message := strings.TrimSpace(req.PeriodKey), strings.TrimSpace(req.Message)
	if period == "" || message == "" || !hasText(string(req.Addressee)) || req.Addressee == l0.ID {
		return domain.Alert{}, invalid("deadman alert requires a period key, a message and a human addressee")
	}
	return write(ctx, s, actor, func(c command) (domain.Alert, error) {
		if err := c.requireMayChangeItem(req.Addressee, ""); err != nil {
			return domain.Alert{}, err
		}
		rootKey := "deadman:" + period
		open := domain.AlertOpen
		alerts, err := c.tx.Alerts(ctx, &open)
		if err != nil {
			return domain.Alert{}, err
		}
		for _, a := range alerts {
			if a.Kind == domain.AlertDeadman && a.RootCauseKey == rootKey {
				return a, nil
			}
		}
		alert := domain.Alert{
			ID: s.ids.NewID(), Kind: domain.AlertDeadman, RootCauseKey: rootKey, Addressee: req.Addressee,
			Tier: domain.InboxP0, Message: message, DossierIDs: []domain.ID{}, State: domain.AlertOpen, OpenedAt: c.at,
		}
		ev := c.event(domain.EventDeadmanAlert, domain.EntityAlert, alert.ID, nil)
		ev.Detail.ReasonCode = period
		if err := c.tx.InsertAlert(ctx, alert, ev); err != nil {
			return domain.Alert{}, err
		}
		return alert, c.queueAlertPush(alert)
	})
}

// endDeadmanAlerts resolves the alerts about a missing daily digest once one was delivered.
func (c command) endDeadmanAlerts() error {
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	alerts = slices.DeleteFunc(alerts, func(a domain.Alert) bool { return a.Kind != domain.AlertDeadman })
	if len(alerts) == 0 {
		return nil
	}
	digests, err := c.tx.Digests(c.ctx, inbox.DigestDaily)
	if err != nil {
		return err
	}
	for _, a := range alerts {
		if !inbox.DigestDelivered(digests, a.OpenedAt) {
			continue
		}
		if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, c.actor, a, c.at, "condition_cleared"); err != nil {
			return err
		}
	}
	return nil
}

// --- Lifecycle adapters for coord and inbox processors ---

type coordEffects struct {
	command
}

func (c coordEffects) ApplyCoordinatorEffect(ctx context.Context, tx store.Tx, run domain.Run, d domain.Dossier, decision domain.CoordinatorDecision, now time.Time) (domain.Dossier, *domain.Attempt, error) {
	cmd := command{s: c.s, ctx: ctx, tx: tx, actor: domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}, at: utc(now)}
	if d.Rev != decision.BaseRev {
		return domain.Dossier{}, nil, store.ErrConflict
	}
	if domain.TerminalState(d.State) {
		return d, nil, cmd.answerClosedFindings(d, run, decision.Findings)
	}
	upstreamOnly, err := c.isUpstreamOnlyWake(run, d.ID)
	if err != nil {
		return domain.Dossier{}, nil, err
	}
	if upstreamOnly && decision.Decision != domain.CoordNoAction && decision.Decision != domain.CoordEscalateIntent {
		return domain.Dossier{}, nil, l2Refusal{invalid("upstream_changed wake allows only no_action or escalate_intent")}
	}
	if decision.Decision == domain.CoordNoAction {
		if !hasText(decision.Brief) {
			return domain.Dossier{}, nil, l2Refusal{invalid("the decision gives no reason")}
		}
		return d, nil, nil
	}
	if decision.Decision == domain.CoordEscalateIntent && upstreamOnly {
		return d, nil, cmd.escalateUpstreamOnly(run.ID, d.ID)
	}
	var refused error
	switch decision.Decision {
	case domain.CoordEscalateIntent:
	case domain.CoordPatch, domain.CoordRedesign, domain.CoordStop:
		var why string
		if _, why, refused = dispatch.RefuseL2(ctx, tx, cmd.s.cfg.CAS, d, decision.Decision, run.ID); why != "" {
			refused = invalid(why)
		}
	default:
		var saved domain.Dossier
		if saved, refused = cmd.applyL2Action(d, decision); refused == nil {
			return saved, nil, nil
		}
	}
	if errors.Is(refused, ErrInvalid) || errors.Is(refused, ErrForbidden) {
		refused = l2Refusal{refused}
	}
	if refused != nil {
		return domain.Dossier{}, nil, refused
	}
	fc := decision.FailureClass
	if fc == "" {
		if decision.Decision == domain.CoordEscalateIntent {
			fc = domain.FailureIntentUnclear
		} else {
			fc = domain.FailureOther
		}
	}
	if !fc.Valid() {
		return domain.Dossier{}, nil, invalid("unknown failure class")
	}
	counts := fc.ConsumesBudget()
	if decision.Decision == domain.CoordEscalateIntent {
		counts = false
	}

	runs, err := tx.Runs(ctx, &d.ID)
	if err != nil {
		return domain.Dossier{}, nil, err
	}
	runIDs := []domain.ID{}
	for _, r := range runs {
		if r.IntentRev == d.Intent.Rev && r.Role == domain.RunWorker && r.Kind != domain.KindShadow {
			runIDs = append(runIDs, r.ID)
		}
	}
	links, err := tx.ArtifactLinks(ctx, d.ID)
	if err != nil {
		return domain.Dossier{}, nil, err
	}
	hashes := []domain.Hash{}
	for _, link := range links {
		if link.IntentRev == d.Intent.Rev {
			hashes = append(hashes, link.ArtifactSHA256)
		}
	}
	slices.Sort(hashes)
	hashes = slices.Compact(hashes)

	approach := d.Approach
	if approach == "" {
		approach = decision.Brief
	}
	attempt := domain.Attempt{
		AttemptNo:           len(d.Attempts) + 1,
		IntentRev:           d.Intent.Rev,
		Approach:            approach,
		RunIDs:              runIDs,
		ArtifactHashes:      hashes,
		Verification:        domain.Verification{Result: domain.VerificationFail, EvidenceRefs: []string{}},
		FailureClass:        &fc,
		LearnedHypothesis:   decision.Hypothesis,
		CountsAgainstBudget: counts,
		RouterStateVer:      run.RouterStateVer,
		PolicyPackVer:       d.PolicyPackVer,
		DecidedBy:           cmd.actor,
	}

	next := d
	next.Attempts = append(slices.Clone(d.Attempts), attempt)
	if counts {
		next.ReworkCount++
	}

	detail := domain.EventDetail{ReasonCode: string(decision.Decision), RelatedIDs: []domain.ID{run.ID}}
	var saved domain.Dossier
	switch decision.Decision {
	case domain.CoordPatch, domain.CoordRedesign:
		if hasText(decision.Brief) {
			next.Approach = decision.Brief
		}
		if next.State == domain.DossierDelivered {
			next.State = domain.DossierRunning
		}
		next.WaitingOn = domain.WaitNone
		saved, err = cmd.save(d, next, domain.EventL2Decision, detail)
		if err != nil {
			return domain.Dossier{}, nil, err
		}
		// Woken for a silent run: the decision replaces the worker that is still leased, also one
		// that finishes its round on an earlier goal.
		if i := slices.IndexFunc(runs, func(r domain.Run) bool {
			return r.Role == domain.RunWorker && r.Kind != domain.KindShadow && r.EndedAt == nil
		}); i >= 0 {
			active := &runs[i]
			if err := cmd.revokeRun(*active, "coordinator_"+string(decision.Decision)); err != nil {
				return domain.Dossier{}, nil, err
			}
			if saved, err = cmd.resumeWorkerWithApproach(saved, domain.RunFromRework, saved.Approach); err != nil {
				return domain.Dossier{}, nil, err
			}
		}
	case domain.CoordEscalateIntent:
		next.WaitingOn = domain.WaitL3
		saved, err = cmd.save(d, next, domain.EventL2Decision, detail)
		if err != nil {
			return domain.Dossier{}, nil, err
		}
		escEv := cmd.event(domain.EventL3Escalated, domain.EntityDossier, saved.ID, &saved.ID)
		escEv.Detail.RelatedIDs = []domain.ID{run.ID}
		escEv.Detail.ReasonCode = "l2_escalate_intent"
		if err := tx.AppendEvent(ctx, escEv); err != nil {
			return domain.Dossier{}, nil, err
		}
		if err := cmd.openHoldAsk(saved, domain.AboutEscalation.Key(string(saved.ID)),
			l3HoldAskQuestion(saved, "L2 escalated the item to L3"), "retry"); err != nil {
			return domain.Dossier{}, nil, err
		}
	case domain.CoordStop:
		text := strings.TrimSpace(decision.Brief)
		if text == "" {
			text = "Coordinator stopped execution"
		}
		if err := cmd.revokeRunsExcept(d.ID, "coordinator_stop", run.ID); err != nil {
			return domain.Dossier{}, nil, err
		}
		if transitionAllowed(next.State, domain.DossierParked) {
			next.State = domain.DossierParked
			next.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: text}
			next.WaitingOn = domain.WaitNone
		}
		saved, err = cmd.save(d, next, domain.EventL2Decision, detail)
		if err != nil {
			return domain.Dossier{}, nil, err
		}
	default:
		return domain.Dossier{}, nil, invalid("unknown coordinator decision action")
	}

	attemptEv := cmd.event(domain.EventAttemptRecorded, domain.EntityDossier, saved.ID, &saved.ID)
	attemptEv.Detail.RelatedIDs = []domain.ID{run.ID}
	attemptEv.Detail.ReasonCode = string(fc)
	if err := tx.AppendEvent(ctx, attemptEv); err != nil {
		return domain.Dossier{}, nil, err
	}
	reworkEv := cmd.event(domain.EventReworkDecided, domain.EntityDossier, saved.ID, &saved.ID)
	reworkEv.Detail.RelatedIDs = []domain.ID{run.ID}
	reworkEv.Detail.ReasonCode = string(decision.Decision)
	if err := tx.AppendEvent(ctx, reworkEv); err != nil {
		return domain.Dossier{}, nil, err
	}
	return saved, &attempt, nil
}

type inboxEffects struct {
	command
}

func (c inboxEffects) ParkForAskTimeout(ctx context.Context, tx store.Tx, dossierID domain.ID, askID domain.ID, now time.Time) error {
	cmd := command{s: c.s, ctx: ctx, tx: tx, actor: l0, at: utc(now)}
	d, err := tx.Dossier(ctx, dossierID)
	if err != nil {
		return err
	}
	if !transitionAllowed(d.State, domain.DossierParked) {
		return nil
	}
	reason := domain.ParkReason{Kind: domain.ParkAskTimeout, Text: "Ask deadline passed"}
	_, err = cmd.park(d, reason, domain.EventDetail{ReasonCode: "ask_timeout", RelatedIDs: []domain.ID{askID}})
	return err
}

func (c inboxEffects) EscalateAskTimeout(ctx context.Context, tx store.Tx, ask domain.Ask, now time.Time) error {
	cmd := command{s: c.s, ctx: ctx, tx: tx, actor: l0, at: utc(now)}
	if ask.TimeoutDefault == domain.TimeoutRouteToDeputy {
		member, err := tx.TeamMember(ctx, ask.Addressee)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if member.DeputyID == nil {
			ask.TimeoutDefault = domain.TimeoutKeepWaiting
			ev := cmd.askEvent(ask, domain.EventL3Escalated, "deputy_unconfigured")
			if err := tx.UpdateAsk(ctx, domain.AskTimedOut, ask, ev); err != nil {
				return err
			}
			return cmd.refreshAskDossiers(ask, "")
		}
		next := domain.Ask{
			Kind: ask.Kind, Addressee: *member.DeputyID, RootCauseKey: ask.RootCauseKey, Question: ask.Question,
			Options: ask.Options, Tier: ask.Tier, State: domain.AskOpen, OpenedAt: cmd.at,
			Deadline: cmd.at.Add(ask.Kind.DefaultDuration()), TimeoutDefault: domain.TimeoutKeepWaiting,
		}
		for _, id := range ask.DossierIDs {
			d, err := tx.Dossier(ctx, id)
			if err != nil {
				return err
			}
			if !domain.TerminalState(d.State) {
				next.DossierIDs = append(next.DossierIDs, id)
			}
		}
		if len(ask.DossierIDs) == 0 {
			// The opening event links the deputy's answer to the original question.
			_, err := cmd.insertAskWithDetails(next, nil, ask.ID)
			return err
		}
		if len(next.DossierIDs) > 0 {
			// Never join: l0 may change every item, so this could rewrite another owner's question.
			_, err := cmd.insertAsk(next)
			return err
		}
		return nil
	}
	for _, id := range ask.DossierIDs {
		d, err := tx.Dossier(ctx, id)
		if err != nil {
			return err
		}
		if _, err := cmd.refreshWait(d); err != nil {
			return err
		}
	}
	var dossierID *domain.ID
	if len(ask.DossierIDs) > 0 {
		id := ask.DossierIDs[0]
		dossierID = &id
	}
	ev := cmd.event(domain.EventL3Escalated, domain.EntityAsk, ask.ID, dossierID)
	ev.Detail.ReasonCode = "ask_timeout"
	ev.Detail.RelatedIDs = slices.Clone(ask.DossierIDs)
	return tx.AppendEvent(ctx, ev)
}

// --- Shared fleet persistence helpers ---

func (c command) currentPools() ([]domain.PoolSnapshot, error) {
	pools, err := c.activeNodePools()
	if err != nil {
		return nil, err
	}
	pools = c.s.cfg.Broker.Snapshot(pools, c.at)
	return pools, nil
}

func (c command) upsertOperationalAlert(kind domain.AlertKind, rootCauseKey string, addressee domain.ID, tier domain.InboxTier, message string, dossierIDs []domain.ID, poolID *domain.ID) (domain.Alert, error) {
	next := domain.Alert{
		Kind: kind, RootCauseKey: rootCauseKey, Addressee: addressee, Tier: tier,
		Message: message, DossierIDs: dossierIDs, PoolID: poolID,
	}
	alert, opened, err := audit.ObserveAlert(c.ctx, c.tx, c.s.ids, c.actor, next, c.at)
	if err == nil && opened {
		err = c.queueAlertPush(alert)
	}
	return alert, err
}

func (c command) resolvePoolAlerts(poolID domain.ID, reason string) error {
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	for _, a := range alerts {
		if a.PoolID == nil || *a.PoolID != poolID {
			continue
		}
		signIn := a.Kind == domain.AlertCredentialInvalid || a.Kind == domain.AlertNotice
		if reason != dispatch.PoolRetired && !signIn && (reason == "pool_credentials_confirmed" || a.Kind != domain.AlertFailover) {
			continue
		}
		if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, c.actor, a, c.at, reason); err != nil {
			return err
		}
	}
	key := string(domain.AlertCredentialInvalid) + ":" + string(poolID)
	return c.endStoredNotices(func(ask domain.Ask) bool { return ask.RootCauseKey == key })
}

// failedOverBefore reports whether a quota reading only repeats that before was already closed for
// quota: not newly closed, and not closed by its reserve or for its credential.
func (c command) failedOverBefore(kind domain.AlertKind, before domain.PoolSnapshot, opened bool) (bool, error) {
	if kind != domain.AlertFailover || opened || before.ReservePercent != nil && *before.ReservePercent == 100 {
		return false, nil
	}
	alerts, err := c.tx.Alerts(c.ctx, new(domain.AlertOpen))
	return !slices.ContainsFunc(alerts, func(a domain.Alert) bool {
		return a.Kind == domain.AlertCredentialInvalid && a.PoolID != nil && *a.PoolID == before.ID
	}), err
}

// endFailovers resolves each quota failover none of whose items still waits for a run. Dispatch
// leaves the closed pool out by itself, and the pool shows with the quota (SPEC §8.5).
func (c command) endFailovers() error {
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	runs, err := c.tx.ActiveRuns(c.ctx)
	if err != nil {
		return err
	}
	waiting := map[domain.ID]bool{}
	for _, run := range runs {
		if run.DossierID != nil && run.LeaseEpoch == 0 {
			waiting[*run.DossierID] = true
		}
	}
	for _, a := range alerts {
		if a.Kind != domain.AlertFailover || a.PoolID == nil ||
			slices.ContainsFunc(a.DossierIDs, func(id domain.ID) bool { return waiting[id] }) {
			continue
		}
		if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, c.actor, a, c.at, "failed_over"); err != nil {
			return err
		}
	}
	return nil
}

func (c command) resolveOperationalAlert(kind domain.AlertKind, key, reason string) error {
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	for _, a := range alerts {
		if a.Kind == kind && a.RootCauseKey == key {
			return audit.ResolveAlert(c.ctx, c.tx, c.s.ids, c.actor, a, c.at, reason)
		}
	}
	return nil
}

func (c command) releaseRunPathClaims(runID domain.ID, reason string) error {
	claims, err := c.tx.PathClaims(c.ctx, nil)
	if err != nil {
		return err
	}
	for _, cl := range claims {
		if cl.RunID != runID || cl.ReleasedAt != nil {
			continue
		}
		ev := c.event(domain.EventPathReleased, domain.EntityPathClaim, cl.ID, &cl.DossierID)
		ev.Detail.RelatedIDs = []domain.ID{cl.RepoID, runID}
		ev.Detail.ReasonCode = reason
		if err := c.tx.ReleasePathClaim(c.ctx, cl.ID, later(c.at, cl.ClaimedAt), ev); err != nil {
			return err
		}
	}
	return nil
}

func (c command) finishCoordinator(run domain.Run, reason string) error {
	escalated, err := coord.FinishRun(c.ctx, c.tx, c.s.ids, run, c.at, reason)
	if err != nil {
		return err
	}
	triggers, err := c.tx.WakeTriggers(c.ctx, run.ShardKey, false)
	if err != nil {
		return err
	}
	upstreamDetails := make(map[domain.ID][]string)
	upstreamOnly := make(map[domain.ID]bool)
	for _, tr := range triggers {
		if tr.ConsumedByRunID == nil || *tr.ConsumedByRunID != run.ID {
			continue
		}
		if tr.Cause != domain.WakeUpstreamChanged {
			upstreamOnly[tr.DossierID] = false
			continue
		}
		if _, seen := upstreamOnly[tr.DossierID]; !seen {
			upstreamOnly[tr.DossierID] = true
		}
		upstreamDetails[tr.DossierID] = append(upstreamDetails[tr.DossierID], tr.Detail)
	}
	toAlert := make(map[domain.ID]bool)
	for _, id := range escalated {
		if upstreamOnly[id] {
			toAlert[id] = true
			continue
		}
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		if domain.TerminalState(d.State) {
			continue // the next sweep passes its findings on
		}
		if _, err := c.holdForSupervisor(d, domain.AboutWakeBudget, "L2 wake budget exhausted"); err != nil {
			return err
		}
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventL3Escalated}})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.DossierID != nil && row.Detail.ReasonCode == upstreamEscalatedReason && slices.Contains(row.Detail.RelatedIDs, run.ID) {
			toAlert[*row.DossierID] = true
		}
	}
	if len(toAlert) == 0 {
		return nil
	}
	var items []upstreamAlertItem
	for _, id := range domain.OrderedIDs(slices.Collect(maps.Keys(toAlert))) {
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		items = append(items, upstreamAlertItem{dossier: d, details: upstreamDetails[id]})
	}
	return c.emitUpstreamAlerts(items)
}

func (c command) appendAttempt(d domain.Dossier, attempt domain.Attempt, reason string) (domain.Dossier, error) {
	if attempt.AttemptNo <= 0 {
		attempt.AttemptNo = len(d.Attempts) + 1
	}
	if attempt.IntentRev == 0 {
		attempt.IntentRev = d.Intent.Rev
	}
	if attempt.RunIDs == nil {
		attempt.RunIDs = []domain.ID{}
	}
	if attempt.ArtifactHashes == nil {
		attempt.ArtifactHashes = []domain.Hash{}
	}
	if attempt.Verification.EvidenceRefs == nil {
		attempt.Verification.EvidenceRefs = []string{}
	}
	if attempt.PolicyPackVer == "" {
		attempt.PolicyPackVer = d.PolicyPackVer
	}
	if attempt.DecidedBy.ID == "" {
		attempt.DecidedBy = l0
	}
	// Preserve an existing attempt number on replay.
	for _, existing := range d.Attempts {
		if existing.AttemptNo == attempt.AttemptNo {
			return d, nil
		}
	}
	next := d
	next.Attempts = append(slices.Clone(d.Attempts), attempt)
	if attempt.CountsAgainstBudget {
		next.ReworkCount++
	}
	detail := domain.EventDetail{ReasonCode: reason, RelatedIDs: slices.Clone(attempt.RunIDs), ArtifactHashes: slices.Clone(attempt.ArtifactHashes)}
	saved, err := c.save(d, next, domain.EventAttemptRecorded, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	return saved, nil
}

// deriveAttemptVerification is the single source of truth for an attempt's verification
// (dossier goal id-7E2LOZQJHTTUQ7ZBD2ZVNSK4TA): pass only when every required probe or mutation
// check recorded against this delivery's artifacts passed; fail when any required check failed;
// inconclusive otherwise (missing or not-yet-recorded results, K7). A fail_on_base probe's own
// result already encodes "failed on base, passed on delivery" (internal/plugin verifier), so no
// extra base-commit check is needed here. A worker's own success receipt or artifact hash is
// never sufficient evidence by itself.
func deriveAttemptVerification(checks []domain.Check, probes []domain.ProbeResult, intentRev domain.Revision, artifactHashes []domain.Hash) domain.Verification {
	deliveries := make(map[domain.Hash]bool, len(artifactHashes))
	for _, h := range artifactHashes {
		deliveries[h] = true
	}
	byCheck := make(map[domain.ID]domain.ProbeResult)
	for _, p := range probes {
		if p.IntentRev != intentRev || !deliveries[p.DeliverySHA256] {
			continue
		}
		if existing, ok := byCheck[p.CheckID]; !ok || p.RecordedAt.After(existing.RecordedAt) {
			byCheck[p.CheckID] = p
		}
	}
	refs := []string{}
	failed, allPass, anyRequired := false, true, false
	for _, check := range checks {
		if !check.Required || !check.Kind.IsCommand() {
			continue
		}
		anyRequired = true
		p, ok := byCheck[check.ID]
		if !ok {
			allPass = false
			continue
		}
		refs = append(refs, string(p.ID))
		switch p.Result {
		case domain.VerificationPass:
		case domain.VerificationFail:
			failed, allPass = true, false
		default:
			allPass = false
		}
	}
	if p := byCheck[domain.ScopedCheckID]; p.Result == domain.VerificationFail || p.Result == domain.VerificationInconclusive {
		if !slices.Contains(refs, string(p.ID)) {
			refs = append(refs, string(p.ID))
		}
		failed, allPass = failed || p.Result == domain.VerificationFail, false
	}
	switch {
	case failed:
		return domain.Verification{Result: domain.VerificationFail, EvidenceRefs: refs}
	case anyRequired && allPass:
		return domain.Verification{Result: domain.VerificationPass, EvidenceRefs: refs}
	default:
		return domain.Verification{Result: domain.VerificationInconclusive, EvidenceRefs: refs}
	}
}

// attemptApproachOrNotReported fills Attempt.Approach from the worker's own receipt when it
// reported one; an empty receipt field is recorded as "not reported" (K7), never as "".
func attemptApproachOrNotReported(reported string) string {
	if reported = strings.TrimSpace(reported); reported == "" {
		return domain.AttemptApproachNotReported
	}
	return reported
}

// refreshAttemptVerifications recomputes every current-revision attempt's verification against
// probes, in the same transaction as the probe results that triggered the call (K3): an attempt
// appended before a required probe returned must not keep a stale verification once it lands.
// Attempts from an earlier intent revision are left as recorded: their checks are no longer known.
func (c command) refreshAttemptVerifications(d domain.Dossier, probes []domain.ProbeResult, reason string) (domain.Dossier, error) {
	if len(d.Attempts) == 0 {
		return d, nil
	}
	attempts := slices.Clone(d.Attempts)
	changed := false
	for i, a := range attempts {
		if a.IntentRev != d.Intent.Rev {
			continue
		}
		v := deriveAttemptVerification(d.Intent.Acceptance, probes, a.IntentRev, a.ArtifactHashes)
		if v.Result != a.Verification.Result || !slices.Equal(v.EvidenceRefs, a.Verification.EvidenceRefs) {
			attempts[i].Verification = v
			changed = true
		}
	}
	if !changed {
		return d, nil
	}
	next := d
	next.Attempts = attempts
	return c.save(d, next, domain.EventAttemptRecorded, domain.EventDetail{ReasonCode: reason})
}

func (c command) noteWakeTrigger(d domain.Dossier, cause domain.WakeCause, detail string) error {
	// SPEC §4.5: once rework_count has reached the cap, the next acceptance
	// failure is a kernel escalation. It must run before the missing-pool
	// path, which would otherwise open an L2-unavailable Ask instead.
	if cause == domain.WakeAcceptanceFailure || cause == domain.WakeReviewBlock {
		if _, final := dispatch.Failures(cause, d, nil); final {
			return c.escalateReworkCap(d, detail)
		}
	}
	if !domain.TerminalState(d.State) && d.State != domain.DossierParked {
		switches, err := c.l2Switches()
		if err != nil {
			return err
		}
		if off, err := c.l2OffFor(d, switches); err != nil {
			return err
		} else if off != "" {
			_, err = c.holdForSupervisor(d, domain.AboutEscalation, l2OffHeadline)
			return err
		}
		configured, err := c.coordinatorPoolConfigured()
		if err != nil {
			return err
		}
		if !configured {
			return c.escalateUnavailableCoordinator(d, coordinatorUnavailable)
		}
	}
	res, err := c.s.cfg.Coord.NoteTrigger(c.ctx, c.tx, coord.TriggerRequest{
		DossierID: d.ID,
		Cause:     cause,
		Detail:    detail,
		Now:       c.at,
	})
	if err != nil {
		return err
	}
	if res.EscalatedToL3 {
		budgetEv := c.event(domain.EventL2BudgetExhausted, domain.EntityDossier, d.ID, &d.ID)
		budgetEv.Detail.ReasonCode = res.Reason
		if err := c.tx.AppendEvent(c.ctx, budgetEv); err != nil {
			return err
		}
		escEv := c.event(domain.EventL3Escalated, domain.EntityDossier, d.ID, &d.ID)
		escEv.Detail.ReasonCode = res.Reason
		if err := c.tx.AppendEvent(c.ctx, escEv); err != nil {
			return err
		}
		fc := domain.FailureOther
		d, err = c.appendAttempt(d, domain.Attempt{
			IntentRev:           d.Intent.Rev,
			Approach:            d.Approach,
			Verification:        domain.Verification{Result: domain.VerificationFail, EvidenceRefs: []string{}},
			FailureClass:        &fc,
			LearnedHypothesis:   detail,
			CountsAgainstBudget: fc.ConsumesBudget(),
			RouterStateVer:      dispatch.RouterStateVer,
			PolicyPackVer:       d.PolicyPackVer,
			DecidedBy:           l0,
		}, "l2_wake_budget_exhausted")
		if err != nil {
			return err
		}
		_, err = c.holdForSupervisor(d, domain.AboutWakeBudget, "L2 wake budget exhausted")
		return err
	}
	if res.Trigger != nil && (d.State == domain.DossierOpen || d.State == domain.DossierRunning || d.State == domain.DossierDelivered) {
		_, err = c.setWaiting(d, domain.WaitL2, string(cause))
		return err
	}
	return nil
}

func (c command) coordinatorPoolConfigured() (bool, error) {
	nodes, err := c.registeredNodes()
	if err != nil {
		return false, err
	}
	pools, err := c.activeNodePools()
	return err == nil && dispatch.CoordinatorPoolConfigured(nodes, pools), err
}

// escalateReworkCap gives the supervisor the triggering message and previous human rejection.
func (c command) escalateReworkCap(d domain.Dossier, detail string) error {
	question := fmt.Sprintf("Rework budget exhausted without a confirmed delivery for %s.", questionItem(d))
	if msg := strings.TrimSpace(detail); msg != "" {
		question = fmt.Sprintf("%s Run's final message: %s.", question, msg)
	}
	reason, sha := c.latestHumanRejectReason(d)
	if reason != "" {
		question = fmt.Sprintf("%s Latest human reject reason: %s.", question, reason)
	}
	if sha != "" {
		question = fmt.Sprintf("%s Previous delivery %s %s.", question, sha, deliveryPlace(d))
	}
	return c.holdAtReworkCap(d, question)
}

// holdAtReworkCap escalates once without spending another rework or opening an L2 wake.
func (c command) holdAtReworkCap(d domain.Dossier, question string) error {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked || d.WaitingOn == domain.WaitL3 {
		return nil
	}
	ev := c.event(domain.EventL3Escalated, domain.EntityDossier, d.ID, &d.ID)
	ev.Actor = l0
	ev.Detail.ReasonCode = "rework_cap"
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return err
	}
	if _, err := c.setWaiting(d, domain.WaitL3, "rework_cap"); err != nil {
		return err
	}
	return c.openHoldAsk(d, domain.AboutReworkCap.Key(string(d.ID)), question, "retry", "cancel")
}

// latestHumanRejectReason returns the most recent human (or human-relayed) reject
// verdict's reason and the artifact it rejected, if any, best-effort for an Ask's text.
func (c command) latestHumanRejectReason(d domain.Dossier) (string, domain.Hash) {
	verdicts, err := c.tx.Verdicts(c.ctx, d.ID)
	if err != nil {
		return "", ""
	}
	var latest domain.Verdict
	for _, v := range verdicts {
		if v.Decision != domain.DecisionReject || v.DeniedAt != nil {
			continue
		}
		if v.Provenance != domain.VerdictHuman && v.Provenance != domain.VerdictHumanRelayed {
			continue
		}
		if latest.ID == "" || v.CreatedAt.After(latest.CreatedAt) {
			latest = v
		}
	}
	return latest.Reason, latest.ArtifactSHA256
}

// l3HoldAskQuestion gives the cause of the hold before naming the item.
func l3HoldAskQuestion(d domain.Dossier, headline string) string {
	return fmt.Sprintf("%s for %s without a confirmed delivery. Retry?", headline, questionItem(d))
}

// holdForSupervisor gives the supervisor an event that L2 does not handle: its wakes are spent, or
// it is off (SPEC §4.2).
func (c command) holdForSupervisor(d domain.Dossier, topic domain.AskTopic, headline string) (domain.Dossier, error) {
	d, err := c.setWaiting(d, domain.WaitL3, string(topic))
	if err != nil {
		return domain.Dossier{}, err
	}
	return d, c.openHoldAsk(d, topic.Key(string(d.ID)), l3HoldAskQuestion(d, headline), "retry")
}

// holdForRefusal holds the item on L3 after the model platforms refused it in role (SPEC §4.5).
func (c command) holdForRefusal(d domain.Dossier, role domain.RunRole) error {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked || d.WaitingOn == domain.WaitL3 {
		return nil
	}
	vendors, err := dispatch.RefusedVendors(c.ctx, c.tx, d.ID, role)
	if err != nil {
		return err
	}
	if _, err := c.setWaiting(d, domain.WaitL3, dispatch.PlatformRefused); err != nil {
		return err
	}
	question := fmt.Sprintf("The platform refused to run the %s for safety reasons. This affects %s. Vendors that refused: %s. "+
		"No other vendor gets it without your decision. The content was not changed. "+
		"Retry offers the same content again, also to these vendors. Retry or cancel?",
		role, questionItem(d), strings.Join(vendors, ", "))
	return c.openHoldAsk(d, dispatch.RefusedAskKey(d.ID, role), question, "retry", "cancel")
}

// holdForUnknownModel stops retries when the vendor refuses a named model, records the
// reason on the item, and tells whoever named it without waking L2.
func (c command) holdForUnknownModel(d domain.Dossier, run domain.Run, errMsg string) error {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return nil
	}
	model := ""
	if run.Model != nil {
		model = *run.Model
	}
	msg := fmt.Sprintf("%s does not know the model %s", run.Runtime, model)
	if vendorWords, _ := domain.RedactText(strings.TrimSpace(errMsg)); vendorWords != "" {
		msg += ": " + vendorWords
	}
	if _, err := c.setWaiting(d, domain.WaitL3, msg); err != nil {
		return err
	}
	ask := c
	ask.actor = l0
	_, err := ask.openAsk(domain.Ask{
		Kind: domain.AskProductTradeoff, Addressee: c.modelNamer(d, run.Runtime, model), DossierIDs: []domain.ID{d.ID},
		RootCauseKey: domain.AboutUnknownModel.Key(string(d.ID)),
		Question:     msg + ". Route this item to another model or cancel?",
		Options:      []string{"cancel"},
		Deadline:     c.at.Add(domain.AskProductTradeoff.DefaultDuration()), TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: c.at,
	})
	return err
}

func namedModelFromJSON(raw json.RawMessage) (string, string) {
	if len(raw) == 0 {
		return "", ""
	}
	var caps []string
	if json.Unmarshal(raw, &caps) != nil {
		return "", ""
	}
	return domain.NamedWorkerModel(caps)
}

func (c command) matchesNamedRoute(d domain.Dossier, run domain.Run) bool {
	if run.Role != domain.RunWorker {
		return true
	}
	runModel := ""
	if run.Model != nil {
		runModel = *run.Model
	}
	curRuntime, curModel := domain.NamedWorkerModel(d.RequiredCapabilities)
	if curModel != "" {
		return curRuntime == run.Runtime && curModel == runModel
	}
	if runModel == "" {
		return true
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierSteered, domain.EventIntentRevised}})
	if err != nil {
		return true
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].At.Before(run.QueuedAt) {
			break
		}
		for _, ch := range rows[i].Detail.Changes {
			if ch.Field != "required_capabilities" {
				continue
			}
			if brt, bm := namedModelFromJSON(ch.Before); brt == run.Runtime && bm == runModel {
				return false
			}
		}
	}
	return true
}

func (c command) modelNamer(d domain.Dossier, runtime, model string) domain.ID {
	actor := d.CreatedBy
	if rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierSteered, domain.EventIntentRevised}}); err == nil {
		for i := len(rows) - 1; i >= 0; i-- {
			for _, ch := range rows[i].Detail.Changes {
				if ch.Field != "required_capabilities" {
					continue
				}
				art, am := namedModelFromJSON(ch.After)
				brt, bm := namedModelFromJSON(ch.Before)
				if art == runtime && am == model && (brt != runtime || bm != model) {
					actor = rows[i].Actor
					goto found
				}
			}
		}
	}
found:
	if byMember, err := store.ByMember(c.ctx, c.tx); err == nil && canPlan(actor) {
		return byMember(actor).ID
	}
	return d.Owner
}

// openHoldAsk opens, as L0, the Ask that tells the owner why the item is held.
func (c command) openHoldAsk(d domain.Dossier, key, question string, options ...string) error {
	c.actor = l0
	if slices.Contains(options, "retry") {
		acc, err := c.repeatable(d)
		if err != nil {
			return err
		}
		if acc != nil {
			question += " A required check failed on the delivered commit. If the check was wrong and is repaired, " +
				domain.RerunCheckOption + " runs it again without a worker."
			options = append([]string{domain.RerunCheckOption}, options...)
		}
	}
	ask := domain.Ask{
		Kind: domain.AskProductTradeoff, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: key, Question: question, Options: options,
		Deadline: c.at.Add(domain.AskProductTradeoff.DefaultDuration()), TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: c.at,
	}
	if ask.Is(domain.AboutReworkCap) || ask.Is(domain.AboutWakeBudget) {
		effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
		if err != nil {
			return err
		}
		rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierReopened}})
		if err != nil {
			return err
		}
		var places []string
		for _, landed := range landedCommits(d, effects, rows) {
			places = append(places, fmt.Sprintf("%s on %s", landed.Commit, landed.Branch))
		}
		if len(places) > 0 {
			ask.Question += " Unconfirmed work remains at " + strings.Join(places, ", ") + "."
		}
	}
	if ask.Rule().Escalated {
		analysis, err := c.l2Analysis(d)
		if err != nil {
			return err
		}
		ask.Question += analysis
	}
	_, err := c.openAsk(ask)
	return err
}

// retryHeld releases an L3 hold and adds the question and answer to the approach of the next worker. The
// l3_retry reason resets the wake budget of the intent revision (SPEC §4.2).
func (c command) retryHeld(d domain.Dossier, ask domain.Ask, reason string) error {
	if d.WaitingOn != domain.WaitL3 || d.State == domain.DossierParked {
		return nil
	}
	if err := c.closeHoldAsks(d.ID, nil); err != nil {
		return err
	}
	next := d
	next.WaitingOn = domain.WaitNone
	if d.State != domain.DossierDelivered {
		// Approach may already hold this round's cause, such as the findings of a review.
		if question := redact(ask.Question); !strings.Contains(question, d.Approach) {
			next.Approach += "\n" + question
		} else {
			next.Approach = question
		}
		if hasText(reason) {
			next.Approach += "\nReason given with retry: " + redact(reason)
		}
	}
	d, err := c.save(d, next, domain.EventDossierWaitingChanged, domain.EventDetail{ReasonCode: domain.L3RetryReason})
	if err != nil || d.WaitingOn != domain.WaitNone {
		return err
	}
	if d.State == domain.DossierDelivered {
		_, err = c.settle(d, "", nil, false)
		return err
	}
	var cause domain.RunCause
	if ask.Is(domain.AboutMergeConflict) {
		cause = domain.RunCauseConflict
	}
	return c.enqueueReworkWorker(d, cause)
}

func (c command) enqueueReworkWorker(d domain.Dossier, cause domain.RunCause) error {
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	// No resume hint: the delivering worker's session already reported its work done, so
	// only a full brief, with the failure that caused the hold, gives a run something to do.
	req := dispatch.EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Cause: cause, Provenance: domain.RunFromRework, Pools: pools}
	_, err = c.enqueueRun(&d, req)
	return err
}

var coordinatorUnavailable = fmt.Sprintf("L2 unavailable: no %s-tier pool", domain.BaseTier(nil, domain.RunCoordinator, false))

func (c command) escalateUnavailableCoordinator(d domain.Dossier, reason string) error {
	c.actor = l0
	ev := c.event(domain.EventL3Escalated, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode = reason
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return err
	}
	return c.openHoldAsk(d, domain.AboutL2Unavailable.Key(string(d.ID)), reason+". Retry the dossier?", "retry")
}

// environmentParkBackoff is how long a dossier stays parked after the environment
// circuit breaker trips before the maintenance sweep reactivates it for another try.
const environmentParkBackoff = 15 * time.Minute

// stopForEnvironment parks a dossier whose environment keeps failing once the
// dispatch circuit breaker trips, scheduling a backoff reactivation so a repaired
// environment recovers on its own. The loop alert makes the stall visible instead
// of letting a doomed retry burn a node every poll (SPEC §4.6, §8.5).
func (c command) stopForEnvironment(d domain.Dossier, reason string) error {
	reasonText := strings.TrimSpace(reason)
	if reasonText == "" {
		reasonText = "repeated environment failures"
	}
	if _, err := c.upsertOperationalAlert(
		domain.AlertLoop, "loop:environment:"+string(d.ID), d.Owner, domain.InboxP1,
		"Repeated environment failures; dossier parked with a retry backoff", []domain.ID{d.ID}, nil,
	); err != nil {
		return err
	}
	if !transitionAllowed(d.State, domain.DossierParked) {
		return nil
	}
	when := c.at.Add(environmentParkBackoff)
	_, err := c.park(d, domain.ParkReason{Kind: domain.ParkEnvironment, Text: reasonText, ReactivateWhen: &when}, domain.EventDetail{ReasonCode: "environment_circuit_open"})
	return err
}

func (c command) tryEnqueue(d domain.Dossier, role domain.RunRole, failoverFrom *domain.ID, provenance domain.RunProvenance, pools []domain.PoolSnapshot) (bool, error) {
	res, err := c.enqueueRun(&d, dispatch.EnqueueRequest{
		DossierID:    d.ID,
		Role:         role,
		FailoverFrom: failoverFrom,
		Provenance:   provenance,
		Pools:        pools,
	})
	return res.Queued, err
}

// enqueueRun asks dispatch to queue one run and applies the wait-state consequence to
// the dossier. A nil dossier marks a system-scoped run (proposer).
func (c command) enqueueRun(dp *domain.Dossier, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
	req.Kind = req.AsRun().Kind
	if dp != nil && dp.Operation() != "" && req.Role == domain.RunWorker {
		if req.Kind == domain.KindShadow {
			return dispatch.EnqueueResult{Cause: "an operation has no shadow run"}, nil
		}
		if held, err := c.holdOperation(*dp); held || err != nil {
			return dispatch.EnqueueResult{WaitReason: domain.WaitHuman, Cause: "operation waits for a person"}, err
		}
	}
	req.Now, req.CAS = c.at, c.s.cfg.CAS
	res, err := c.s.cfg.Dispatch.Enqueue(c.ctx, c.tx, req)
	if err != nil || dp == nil || req.Kind.In(domain.KindShadow, domain.KindAudit) {
		return res, err
	}
	d := *dp
	if res.Cause == dispatch.PlatformRefused {
		return res, c.holdForRefusal(d, req.Role)
	}
	if res.Queued {
		if err := c.recordWaitBeforeQueue(d, res.Run); err != nil {
			return res, err
		}
		if d.WaitingOn != domain.WaitNone {
			if _, err := c.setWaiting(d, domain.WaitNone, "run_queued"); err != nil {
				return res, err
			}
		}
		return res, nil
	}
	if res.WaitReason != "" && res.WaitReason != d.WaitingOn {
		if _, err := c.setWaiting(d, res.WaitReason, res.Cause); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (c command) holdForMerge(d domain.Dossier, topic domain.AskTopic, question string) error {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return nil
	}
	if _, err := c.setWaiting(d, domain.WaitL3, string(topic)); err != nil {
		return err
	}
	return c.openHoldAsk(d, topic.Key(string(d.ID)), question, "retry")
}

// withdrawSupersededAsks closes questions that belonged to the delivery being replaced.
func (c command) withdrawSupersededAsks(id domain.ID) error {
	asks, err := c.tx.Asks(c.ctx, &id)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if !ask.Rule().EndsWithRevision || (ask.State != domain.AskOpen && ask.State != domain.AskTimedOut) {
			continue
		}
		if _, err := c.closeAskWithReason(ask, domain.AskWithdrawn, nil, nil, false, id, "obsolete"); err != nil {
			return err
		}
	}
	return nil
}
