package kernel

import (
	"cmp"
	"context"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// FoldDossier folds a duplicate retry item under the dossier that superseded it (SPEC §2.6,
// human/L3 only): history otherwise keeps a separate row for every cancel-and-re-file retry of
// the same goal. child must be terminal (cancelled, or confirmed when it was superseded by
// parent) and share parent's Key Result. One transaction (K3): the child's folded_into is
// recorded, its handle is remembered as a former handle that resolves to parent (SPEC §2.6; the same
// mechanism a move uses to keep a replaced handle resolving), and the audit row is written
// against the child. The child's runs, attempts, and artifacts are untouched in the ledger;
// DossierView and the board read them as the parent's earlier attempts.
func (s *service) FoldDossier(ctx context.Context, actor domain.Principal, childID domain.ID, base domain.Revision, parentID domain.ID) (domain.Dossier, error) {
	if !canPlan(actor) {
		return domain.Dossier{}, ErrForbidden
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Dossier, error) {
		child, err := c.tx.Dossier(ctx, childID)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.requireMayChangeItem(child.Owner); err != nil {
			return domain.Dossier{}, err
		}
		if child.Rev != base {
			return domain.Dossier{}, store.StaleRevision(child.ID, child.Rev)
		}
		if child.ID == parentID {
			return domain.Dossier{}, invalid("cannot fold a dossier into itself")
		}
		if child.FoldedInto != nil {
			return domain.Dossier{}, invalid("dossier " + child.Handle.Handle + " is already folded")
		}
		if !domain.TerminalState(child.State) {
			return domain.Dossier{}, invalid("dossier " + child.Handle.Handle + " must be cancelled or confirmed to fold")
		}
		parent, err := c.tx.Dossier(ctx, parentID)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.requireMayChangeItem(parent.Owner); err != nil {
			return domain.Dossier{}, err
		}
		if parent.FoldedInto != nil {
			return domain.Dossier{}, invalid("cannot fold into " + parent.Handle.Handle + ": it is itself folded")
		}
		if child.KRID != parent.KRID {
			return domain.Dossier{}, invalid("dossier " + child.Handle.Handle + " and " + parent.Handle.Handle + " must share a Key Result to fold")
		}
		next := child
		id := parent.ID
		next.FoldedInto = &id
		folded, err := c.save(child, next, domain.EventDossierFolded, domain.EventDetail{RelatedIDs: []domain.ID{parent.ID}})
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.tx.RememberHandle(ctx, domain.FormerHandle{
			Handle: child.Handle.Handle, Kind: domain.EntityDossier, ID: parent.ID, ParentID: child.KRID, Ordinal: child.Ordinal,
		}); err != nil {
			return domain.Dossier{}, err
		}
		return folded, c.closeHoldAsks(folded.ID, nil)
	})
}

// foldedAttempts collects the attempts and runs of every dossier folded into parentID, in ordinal
// order, each attempt tagged with the folded dossier's handle for the detail panel's
// "attempt N (folded from <handle>)" label (SPEC §2.6, §14.1). Returned in the order they
// should precede the parent's own attempts: earlier retries first. Items without folded
// children return without reading runs.
func foldedAttempts(ctx context.Context, r store.Reader, parentID domain.ID) ([]domain.Attempt, []domain.Run, error) {
	all, err := r.Dossiers(ctx)
	if err != nil {
		return nil, nil, err
	}
	byParent := make(map[domain.ID][]domain.Dossier)
	for _, d := range all {
		if d.FoldedInto != nil {
			byParent[*d.FoldedInto] = append(byParent[*d.FoldedInto], d)
		}
	}
	children := byParent[parentID]
	for i := 0; i < len(children); i++ {
		children = append(children, byParent[children[i].ID]...)
	}
	slices.SortFunc(children, func(a, b domain.Dossier) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	var out []domain.Attempt
	var runs []domain.Run
	for _, c := range children {
		for _, a := range c.Attempts {
			a.FoldedFrom = c.Handle.Handle
			out = append(out, a)
		}
		cRuns, err := r.Runs(ctx, &c.ID)
		if err != nil {
			return nil, nil, err
		}
		runs = append(runs, cRuns...)
	}
	return out, runs, nil
}
