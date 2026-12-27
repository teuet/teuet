package cli

import (
	"context"

	"github.com/teuet/teuet/internal/domain"
)

// foldOperation handles `dossier fold <child> --into <parent>` (SPEC §2.6, human/L3 only):
// folds a cancelled, or superseding-confirmed, retry item under the dossier it retried.
func foldOperation(p *options, args []string) (parsedOp, error) {
	into := p.text("into", "parent dossier ID or handle to fold the dossier into")
	baseRev := optional(p, "base-rev", "current dossier revision (default: the revision read now)", revision)
	return p.buildID(args, "dossier", "dossier", domain.EntityDossier, nil, func(ctx context.Context, s *operator, id domain.ID) (opResult, error) {
		parentID, err := resolveID(ctx, s, domain.EntityDossier, domain.ID(*into))
		if err != nil {
			return opResult{}, err
		}
		rev, _, err := defaultBaseRev(ctx, s, id, *baseRev)
		if err != nil {
			return opResult{}, err
		}
		before, err := s.l0.Dossier(ctx, id)
		if err != nil {
			return opResult{}, err
		}
		folded, err := s.l0.FoldDossier(ctx, s.actor, id, rev, parentID)
		if err != nil {
			return opResult{}, err
		}
		return summary(folded, "folded %s into %s", before.Handle.Handle, shortID(parentID)), nil
	})
}

// transferOperation handles `dossier transfer <item> --to <member> --reason "..."` (SPEC §7.1).
func transferOperation(p *options, args []string) (parsedOp, error) {
	to := p.text("to", "target team member ID")
	reason := p.text("reason", "reason for transferring the item")
	return p.buildID(args, "dossier", "dossier", domain.EntityDossier, nil, func(ctx context.Context, s *operator, id domain.ID) (opResult, error) {
		memberID, err := resolveID(ctx, s, domain.EntityMember, domain.ID(*to))
		if err != nil {
			return opResult{}, err
		}
		moved, err := s.l0.TransferDossier(ctx, s.actor, id, memberID, *reason)
		if err != nil {
			return opResult{}, err
		}
		return summary(moved, "transferred %s to %s", moved.Handle.Handle, moved.Owner), nil
	})
}
