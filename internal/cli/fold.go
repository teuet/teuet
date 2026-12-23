package cli

import (
	"context"

	"github.com/teuet/teuet/internal/domain"
)

// parseFoldOperator handles `dossier fold <child> --into <parent>` (SPEC §2.6, human/L3 only):
// folds a cancelled, or superseding-confirmed, retry item under the dossier it retried.
func parseFoldOperator(name string, p *options, args []string) (parsedOp, bool, error) {
	if name != "dossier fold" {
		return parsedOp{}, false, nil
	}
	rawArg := p.dossierArg()
	into := p.text("into", "parent dossier ID or handle to fold the dossier into")
	baseRev := optional(p, "base-rev", "current dossier revision (default: the revision read now)", revision)
	var raw domain.ID
	parsed, err := p.build(args, func() (err error) {
		raw, err = resolveDossierArg(*rawArg, p.positionals)
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		id, err := resolveID(ctx, s, domain.EntityDossier, raw)
		if err != nil {
			return opResult{}, err
		}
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
	return parsed, true, err
}

// parseTransferOperator handles `dossier transfer <item> --to <member> --reason "..."` (SPEC §7.1).
func parseTransferOperator(name string, p *options, args []string) (parsedOp, bool, error) {
	if name != "dossier transfer" {
		return parsedOp{}, false, nil
	}
	rawArg := p.dossierArg()
	to := p.text("to", "target team member ID")
	reason := p.text("reason", "reason for transferring the item")
	var raw domain.ID
	parsed, err := p.build(args, func() (err error) {
		raw, err = resolveDossierArg(*rawArg, p.positionals)
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		id, err := resolveID(ctx, s, domain.EntityDossier, raw)
		if err != nil {
			return opResult{}, err
		}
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
	return parsed, true, err
}
