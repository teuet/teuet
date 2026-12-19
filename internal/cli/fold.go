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
