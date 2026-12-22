package evolution

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
)

func prepareImportDraft(draft *ProposalDraft, current domain.PolicyPackPayload) (changed bool, err error) {
	archive, err := genome.DecodePolicyPackArchive(draft.PolicyPackArchive)
	if err != nil {
		return false, err
	}
	diff, err := archive.Delta(current)
	if err != nil || diff == nil {
		return false, err
	}
	// One import advances one layer. Execution is staged before routing, and
	// routing before audit, so a pack cannot co-evolve execution and audit.
	layer, staged, ok := firstLayer(*diff, current)
	if !ok {
		return false, nil
	}
	draft.Track = domain.TrackPolicyPack
	draft.Title = fmt.Sprintf("Import policy pack v%d (%s)", archive.Version, archive.SHA256)
	draft.Diff = staged
	draft.Layer = layer
	draft.LadderRung = importLadder(staged)
	draft.SkipJustification = ""
	if draft.LadderRung > domain.LadderProbe {
		draft.SkipJustification = "Evaluate the shared pack with its existing safeguards intact."
	}
	draft.ReplaceRuleID, draft.DeletesRuleID = nil, nil
	return true, nil
}

// ProposalLayerError rejects a diff that crosses layers or wears the wrong label (SPEC §6.5, §6.8).
// Exported so tests can check a draft's layer/diff pairing without re-deriving this rule.
func ProposalLayerError(layer domain.EvolutionLayer, diff domain.PolicyDiff, current domain.PolicyPackPayload) error {
	got := touchedLayers(diff, current)
	if len(got) == 0 || (len(got) == 1 && got[0] == layer) {
		return nil
	}
	return fmt.Errorf("%s layer does not match the policy diff", layer)
}

func firstLayer(diff domain.PolicyDiff, current domain.PolicyPackPayload) (domain.EvolutionLayer, domain.PolicyDiff, bool) {
	for _, layer := range []domain.EvolutionLayer{domain.LayerPolicy, domain.LayerRouting, domain.LayerAudit} {
		staged := sliceDiff(diff, current, layer)
		if len(touchedLayers(staged, current)) == 1 {
			return layer, staged, true
		}
	}
	return "", domain.PolicyDiff{}, false
}

func touchedLayers(diff domain.PolicyDiff, current domain.PolicyPackPayload) []domain.EvolutionLayer {
	var layers []domain.EvolutionLayer
	if policyDiff(diff, current) {
		layers = append(layers, domain.LayerPolicy)
	}
	if routingDiff(diff) {
		layers = append(layers, domain.LayerRouting)
	}
	if auditDiff(diff, current) {
		layers = append(layers, domain.LayerAudit)
	}
	return layers
}

func policyDiff(diff domain.PolicyDiff, current domain.PolicyPackPayload) bool {
	if len(diff.AddVerifierScripts) > 0 || len(diff.RemoveVerifierIDs) > 0 ||
		len(diff.AddAntiPatterns) > 0 || len(diff.RemoveAntiPatternIDs) > 0 ||
		len(diff.AddGlobalRules) > 0 || len(diff.RemoveGlobalRuleIDs) > 0 ||
		len(templatesFor(diff.BriefTemplates, false)) > 0 ||
		len(lensesByKind(diff.UpsertLenses, false)) > 0 ||
		len(lensIDsIn(diff.RemoveLensIDs, current.ReviewLenses)) > 0 {
		return true
	}
	policy, _ := splitThresholds(diff.Thresholds)
	return policy != nil
}

func routingDiff(diff domain.PolicyDiff) bool {
	if diff.RouterOverrides != nil || len(diff.RouterWeightAdjustments) > 0 || len(diff.DeclarationChanges) > 0 {
		return true
	}
	_, routing := splitThresholds(diff.Thresholds)
	return routing != nil
}

func auditDiff(diff domain.PolicyDiff, current domain.PolicyPackPayload) bool {
	return len(templatesFor(diff.BriefTemplates, true)) > 0 ||
		len(lensesByKind(diff.UpsertLenses, true)) > 0 ||
		len(lensIDsIn(diff.RemoveLensIDs, current.AuditLenses)) > 0
}

func sliceDiff(diff domain.PolicyDiff, current domain.PolicyPackPayload, layer domain.EvolutionLayer) domain.PolicyDiff {
	out := domain.PolicyDiff{}
	switch layer {
	case domain.LayerPolicy:
		out.AddVerifierScripts = diff.AddVerifierScripts
		out.RemoveVerifierIDs = diff.RemoveVerifierIDs
		out.AddAntiPatterns = diff.AddAntiPatterns
		out.RemoveAntiPatternIDs = diff.RemoveAntiPatternIDs
		out.AddGlobalRules = diff.AddGlobalRules
		out.RemoveGlobalRuleIDs = diff.RemoveGlobalRuleIDs
		out.BriefTemplates = templatesFor(diff.BriefTemplates, false)
		out.UpsertLenses = lensesByKind(diff.UpsertLenses, false)
		out.RemoveLensIDs = lensIDsIn(diff.RemoveLensIDs, current.ReviewLenses)
		out.Thresholds, _ = splitThresholds(diff.Thresholds)
	case domain.LayerRouting:
		out.RouterOverrides = diff.RouterOverrides
		out.RouterWeightAdjustments = diff.RouterWeightAdjustments
		_, out.Thresholds = splitThresholds(diff.Thresholds)
	case domain.LayerAudit:
		out.BriefTemplates = templatesFor(diff.BriefTemplates, true)
		out.UpsertLenses = lensesByKind(diff.UpsertLenses, true)
		out.RemoveLensIDs = lensIDsIn(diff.RemoveLensIDs, current.AuditLenses)
	}
	if len(touchedLayers(out, current)) == 1 && len(diff.TargetFields) > 0 {
		out.TargetFields = slices.Clone(diff.TargetFields)
	}
	return out
}

func templatesFor(all map[domain.RunRole]string, audit bool) map[domain.RunRole]string {
	if len(all) == 0 {
		return nil
	}
	out := map[domain.RunRole]string{}
	for role, tmpl := range all {
		if (role == domain.RunAuditor) == audit {
			out[role] = tmpl
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lensesByKind(lenses []domain.Lens, audit bool) []domain.Lens {
	var out []domain.Lens
	for _, lens := range lenses {
		if (lens.Kind == "audit") == audit {
			out = append(out, lens)
		}
	}
	return out
}

func lensIDsIn(ids []domain.ID, lenses []domain.Lens) []domain.ID {
	var out []domain.ID
	for _, id := range ids {
		if slices.ContainsFunc(lenses, func(l domain.Lens) bool { return l.ID == id }) {
			out = append(out, id)
		}
	}
	return out
}

func splitThresholds(th *domain.PolicyThresholds) (policy, routing *domain.PolicyThresholds) {
	if th == nil {
		return nil, nil
	}
	p := *th
	r := domain.PolicyThresholds{
		CapabilityHalfLifeDays:   p.CapabilityHalfLifeDays,
		MinRunsForAutoRouting:    p.MinRunsForAutoRouting,
		RouterStepCap:            p.RouterStepCap,
		RouterRollbackMultiplier: p.RouterRollbackMultiplier,
	}
	p.CapabilityHalfLifeDays = 0
	p.MinRunsForAutoRouting = 0
	p.RouterStepCap = 0
	p.RouterRollbackMultiplier = 0
	if p != (domain.PolicyThresholds{}) {
		policy = &p
	}
	if r != (domain.PolicyThresholds{}) {
		routing = &r
	}
	return policy, routing
}

func importLadder(diff domain.PolicyDiff) domain.LadderRung {
	switch {
	case len(diff.AddGlobalRules) > 0 || len(diff.RemoveGlobalRuleIDs) > 0:
		return domain.LadderGlobalRule
	case len(diff.AddAntiPatterns) > 0:
		return domain.LadderAntiPattern
	case diff.RouterOverrides != nil || len(diff.RouterWeightAdjustments) > 0 || routingDiff(diff):
		return domain.LadderRouting
	default:
		return domain.LadderProbe
	}
}

func bindImportEvidence(p *domain.Proposal, triggers []ProposerTrigger) {
	// Imported lineage carries no evidence from this ledger. Name a local
	// recurrence for replay, or use the normal stale-rule trigger for a deletion.
	for _, trigger := range triggers {
		if trigger.DeletesRuleID == nil {
			if len(p.NamedFailures) == 0 {
				p.NamedFailures = domain.OrderedIDs(trigger.Cluster.DossierIDs)
			}
			continue
		}
		deletion := domain.PolicyDiff{TargetFields: p.Diff.TargetFields, RemoveGlobalRuleIDs: []domain.ID{*trigger.DeletesRuleID}}
		if reflect.DeepEqual(p.Diff, deletion) {
			p.DeletesRuleID = trigger.DeletesRuleID
			p.Diff.RemoveGlobalRuleIDs = nil
			p.NamedFailures = p.NamedFailures[:0]
			return
		}
	}
}
