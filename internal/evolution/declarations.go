package evolution

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func (e *engine) createDeclarationProposal(ctx context.Context, tx store.Tx, p domain.Proposal, th resolvedThresholds) (domain.Proposal, error) {
	diff := p.Diff
	diff.DeclarationChanges = nil
	if !reflect.DeepEqual(diff, domain.PolicyDiff{}) || p.ReplaceRuleID != nil || p.DeletesRuleID != nil {
		return domain.Proposal{}, fmt.Errorf("model declarations require a separate proposal")
	}
	p.Diff.DeclarationChanges = slices.Clone(p.Diff.DeclarationChanges)
	for i, change := range p.Diff.DeclarationChanges {
		if change.Tier == "" && change.Cost == nil && len(change.Tags) == 0 {
			return domain.Proposal{}, fmt.Errorf("declaration change requires tier, cost, or tags")
		}
		if change.Cost != nil && (math.IsNaN(*change.Cost) || math.IsInf(*change.Cost, 0)) {
			return domain.Proposal{}, fmt.Errorf("declaration cost must be finite")
		}
		cap, err := domain.NormalizeModelCapability(domain.ModelCapability{
			Name: change.Model, Tier: change.Tier, Cost: change.Cost, Tags: change.Tags,
		})
		if err != nil {
			return domain.Proposal{}, err
		}
		change.Model, change.Tier, change.Tags = cap.Name, cap.Tier, cap.Tags
		pool, err := tx.Pool(ctx, change.PoolID)
		if err != nil {
			return domain.Proposal{}, err
		}
		if !slices.Contains(pool.Models, change.Model) {
			return domain.Proposal{}, fmt.Errorf("model %q is not declared on pool %s", change.Model, change.PoolID)
		}
		p.Diff.DeclarationChanges[i] = change
	}
	rows, err := tx.Proposals(ctx, nil)
	if err != nil {
		return domain.Proposal{}, err
	}
	if recentProposalCount(rows, p.CreatedAt) >= th.weeklyCap {
		return domain.Proposal{}, ErrProposalThrottled
	}
	p.State = domain.ProposalAwaitingApproval
	ev := e.newEvent(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil, p.CreatedBy, p.CreatedAt, domain.EventDetail{})
	return p, tx.InsertProposal(ctx, p, ev)
}

func (e *engine) approveDeclarationProposal(ctx context.Context, tx store.Tx, actor domain.Principal, p domain.Proposal, now time.Time) (domain.Proposal, error) {
	if err := genome.ValidateDeclarationProposal(p); err != nil {
		return p, err
	}
	if p.State != domain.ProposalPromoted && (p.State != domain.ProposalAwaitingApproval || !now.Before(p.ExpiresAt)) {
		return p, ErrEvidenceGateUnmet
	}
	for _, change := range p.Diff.DeclarationChanges {
		pool, err := tx.Pool(ctx, change.PoolID)
		if err != nil {
			return p, err
		}
		node, err := tx.Node(ctx, pool.NodeID)
		if err != nil {
			return p, err
		}
		if node.Owner != actor.ID {
			return p, ErrDeclarationOwner
		}
		if p.State == domain.ProposalPromoted {
			continue
		}
		if !slices.Contains(pool.Models, change.Model) {
			return p, store.ErrConflict
		}
		pool.ModelCapabilities = domain.ApplyDeclarationChanges(pool.ModelCapabilities, pool.Models, []domain.DeclarationChange{change})
		slices.SortFunc(pool.ModelCapabilities, func(a, b domain.ModelCapability) int {
			return cmp.Compare(a.Name, b.Name)
		})
		pool.ApprovedDeclarations = mergeApprovedDeclaration(pool.ApprovedDeclarations, change)
		pool.DeclarationsAt, pool.UpdatedAt = &now, now
		ev := e.newEvent(domain.EventPoolDeclarationChanged, domain.EntityPool, pool.ID, nil, actor, now,
			domain.EventDetail{RelatedIDs: []domain.ID{p.ID}})
		if err := tx.UpsertPool(ctx, pool, ev); err != nil {
			return p, err
		}
	}
	if p.State == domain.ProposalPromoted {
		return p, nil
	}
	return e.updateProposal(ctx, tx, p, domain.ProposalPromoted, "owner_approved", actor, now)
}

func mergeApprovedDeclaration(changes []domain.DeclarationChange, next domain.DeclarationChange) []domain.DeclarationChange {
	changes = slices.Clone(changes)
	i := slices.IndexFunc(changes, func(c domain.DeclarationChange) bool { return c.Model == next.Model })
	if i < 0 {
		return append(changes, next)
	}
	old := changes[i]
	if next.Tier == "" {
		next.Tier = old.Tier
	}
	if next.Cost == nil {
		next.Cost = old.Cost
	}
	if len(next.Tags) == 0 {
		next.Tags = old.Tags
	}
	changes[i] = next
	return changes
}
