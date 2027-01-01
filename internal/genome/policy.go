package genome

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// RuleReaders are the roles a rule can name.
var RuleReaders = []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunCoordinator, domain.ReaderSupervisor}

// ParseRuleRole returns a comma-separated list of readers in one fixed order.
func ParseRuleRole(role domain.RunRole) (domain.RunRole, bool) {
	var readers []string
	for part := range strings.SplitSeq(string(role), ",") {
		part = strings.TrimSpace(part)
		if !slices.Contains(RuleReaders, domain.RunRole(part)) {
			return "", false
		}
		readers = append(readers, part)
	}
	slices.Sort(readers)
	return domain.RunRole(strings.Join(slices.Compact(readers), ",")), true
}

// ChangeApplies reports whether a policy change (rule, anti-pattern, or lens) applies to dossierID.
// Active changes apply to all items; pending changes apply to none; comparing changes apply to half
// of items chosen by sha256(dossierID|changeID).
func ChangeApplies(state domain.RuleState, changeID, dossierID domain.ID) bool {
	switch state {
	case domain.RulePendingApproval:
		return false
	case domain.RuleComparing:
		return dossierID != "" && sha256.Sum256([]byte(string(dossierID) + "|" + string(changeID)))[0]&1 == 1
	default:
		return true
	}
}

// ComparingCount returns the number of changes currently under comparison across all kinds in p.
func ComparingCount(p domain.PolicyPackPayload) int {
	n := 0
	for _, r := range p.GlobalRules {
		if r.State == domain.RuleComparing {
			n++
		}
	}
	for _, ap := range p.AntiPatterns {
		if ap.State == domain.RuleComparing {
			n++
		}
	}
	for _, l := range p.ReviewLenses {
		if l.State == domain.RuleComparing {
			n++
		}
	}
	for _, l := range p.AuditLenses {
		if l.State == domain.RuleComparing {
			n++
		}
	}
	return n
}

// ForItem filters comparing rules, anti-patterns, and lenses for dossierID using ChangeApplies.
// When dossierID is empty, comparing changes do not apply. When a comparing replacement applies
// to dossierID, the replaced rule is suppressed for that item so treatment sees only the
// replacement and control sees only the existing rule.
func (bc BriefContext) ForItem(dossierID domain.ID) BriefContext {
	bc.AntiPatterns = slices.DeleteFunc(slices.Clone(bc.AntiPatterns), func(ap domain.AntiPattern) bool {
		return !ChangeApplies(ap.State, ap.ID, dossierID)
	})
	replaced := map[domain.ID]bool{}
	bc.GlobalRules = slices.DeleteFunc(slices.Clone(bc.GlobalRules), func(r domain.GlobalRule) bool {
		if !ChangeApplies(r.State, r.ID, dossierID) {
			return true
		}
		if r.ReplacesRuleID != nil && *r.ReplacesRuleID != "" {
			replaced[*r.ReplacesRuleID] = true
		}
		return false
	})
	if len(replaced) > 0 {
		bc.GlobalRules = slices.DeleteFunc(bc.GlobalRules, func(r domain.GlobalRule) bool {
			return replaced[r.ID]
		})
	}
	bc.Lenses = slices.DeleteFunc(slices.Clone(bc.Lenses), func(l domain.Lens) bool {
		return !ChangeApplies(l.State, l.ID, dossierID)
	})
	if bc.Role == domain.RunWorker {
		bc.limitLearned()
	}
	return bc
}

// learnedCap bounds the rules and anti-patterns in the brief of a worker, in bytes.
const learnedCap = 1 << 10

// limitLearned leaves out the oldest learned rules and anti-patterns over learnedCap. Rules of a
// person and changes under comparison stay: the first hold always, the others are being measured.
func (bc *BriefContext) limitLearned() {
	type learned struct {
		id   domain.ID
		at   time.Time
		size int
	}
	var all []learned
	left := learnedCap
	add := func(id domain.ID, at time.Time, text string, stays bool) {
		if stays {
			left -= len(text)
		} else {
			all = append(all, learned{id, at, len(text)})
		}
	}
	for _, r := range bc.GlobalRules {
		add(r.ID, r.AddedAt, r.Text, r.Person() != "" || r.Author.Kind == domain.PrincipalHuman || r.State == domain.RuleComparing)
	}
	for _, ap := range bc.AntiPatterns {
		add(ap.ID, ap.AddedAt, ap.Text, ap.Author.Kind == domain.PrincipalHuman || ap.State == domain.RuleComparing)
	}
	slices.SortStableFunc(all, func(a, b learned) int { return b.at.Compare(a.at) })
	omitted := map[domain.ID]bool{}
	for _, l := range all {
		if left -= l.size; left < 0 {
			omitted[l.id] = true
		}
	}
	bc.Omitted = len(omitted)
	bc.GlobalRules = slices.DeleteFunc(bc.GlobalRules, func(r domain.GlobalRule) bool { return omitted[r.ID] })
	bc.AntiPatterns = slices.DeleteFunc(bc.AntiPatterns, func(ap domain.AntiPattern) bool { return omitted[ap.ID] })
}

// Carries reports whether the brief holds the rule, in either wording, or the anti-pattern or lens with this ID.
func (bc BriefContext) Carries(id domain.ID) bool {
	return slices.ContainsFunc(bc.GlobalRules, func(r domain.GlobalRule) bool {
		return r.ID == id || r.ReplacesRuleID != nil && *r.ReplacesRuleID == id
	}) ||
		slices.ContainsFunc(bc.AntiPatterns, func(ap domain.AntiPattern) bool { return ap.ID == id }) ||
		slices.ContainsFunc(bc.Lenses, func(l domain.Lens) bool { return l.ID == id })
}

// ResolveBrief resolves the policy_pack content for one role and item (or non-comparing active
// changes when dossierID is empty).
func ResolveBrief(ctx context.Context, r store.Reader, policyPackVer string, role domain.RunRole, tags []string, dossierID domain.ID) (BriefContext, error) {
	bc, err := resolveBrief(ctx, r, policyPackVer, role, tags)
	if err != nil {
		return BriefContext{}, err
	}
	return bc.ForItem(dossierID), nil
}

func resolveBrief(ctx context.Context, r store.Reader, policyPackVer string, role domain.RunRole, tags []string) (BriefContext, error) {
	if err := ctx.Err(); err != nil {
		return BriefContext{}, err
	}
	label := strings.TrimSpace(policyPackVer)
	label, payload, err := ReadPolicyCandidate(ctx, r, label)
	if err != nil {
		return BriefContext{}, err
	}

	tagSet := TagSet(tags)
	antiPatterns := []domain.AntiPattern{}
	for _, ap := range payload.AntiPatterns {
		if ap.State != domain.RulePendingApproval && TagsOverlap(tagSet, ap.Tags) {
			cp := ap
			cp.Tags = slices.Clone(ap.Tags)
			antiPatterns = append(antiPatterns, cp)
		}
	}
	slices.SortFunc(antiPatterns, func(a, b domain.AntiPattern) int { return cmp.Compare(a.ID, b.ID) })

	globalRules := []domain.GlobalRule{}
	for _, r := range payload.GlobalRules {
		if r.State == domain.RulePendingApproval {
			continue
		}
		if !r.ReadBy(role) {
			continue
		}
		globalRules = append(globalRules, r)
	}
	slices.SortFunc(globalRules, func(a, b domain.GlobalRule) int { return cmp.Compare(a.ID, b.ID) })

	lenses := []domain.Lens{}
	switch role {
	case domain.RunReviewer:
		for _, l := range payload.ReviewLenses {
			if l.Active && l.State != domain.RulePendingApproval {
				cp := l
				cp.Tags = slices.Clone(l.Tags)
				lenses = append(lenses, cp)
			}
		}
	case domain.RunAuditor:
		for _, l := range payload.AuditLenses {
			if l.Active && l.State != domain.RulePendingApproval {
				cp := l
				cp.Tags = slices.Clone(l.Tags)
				lenses = append(lenses, cp)
			}
		}
	}
	slices.SortFunc(lenses, func(a, b domain.Lens) int { return cmp.Compare(a.ID, b.ID) })

	verifiers := []domain.VerifierScript{}
	for _, vs := range payload.VerifierScripts {
		if len(vs.Tags) == 0 || TagsOverlap(tagSet, vs.Tags) {
			cp := vs
			cp.Tags = slices.Clone(vs.Tags)
			verifiers = append(verifiers, cp)
		}
	}
	slices.SortFunc(verifiers, func(a, b domain.VerifierScript) int { return cmp.Compare(a.ID, b.ID) })

	return BriefContext{
		PolicyPackVer:   label,
		Role:            role,
		Template:        payload.BriefTemplates[role],
		AntiPatterns:    antiPatterns,
		GlobalRules:     globalRules,
		Lenses:          lenses,
		Autonomy:        payload.Autonomy,
		VerifierScripts: verifiers,
	}, nil
}

// RuleChecks returns the checks in effect for rules that an item with these tags must pass beside
// its own.
func RuleChecks(pack domain.PolicyPackPayload, tags []string) []domain.Check {
	var checks []domain.Check
	for _, vs := range pack.VerifierScripts {
		if vs.RuleID != nil && (len(vs.Tags) == 0 || TagsOverlap(TagSet(tags), vs.Tags)) {
			checks = append(checks, domain.Check{ID: "rule-check-" + vs.ID, Kind: domain.CheckProbe, Required: true, Spec: vs.Spec, RuleID: *vs.RuleID})
		}
	}
	return checks
}

func (m *manager) BriefContext(ctx context.Context, r store.Reader, policyPackVer string, role domain.RunRole, tags []string) (BriefContext, error) {
	return resolveBrief(ctx, r, policyPackVer, role, tags)
}

// ReadPolicyCandidate resolves a recorded policy pack or a proposal's immutable preview.
func ReadPolicyCandidate(ctx context.Context, r store.Reader, label string) (string, domain.PolicyPackPayload, error) {
	if id, ok := strings.CutPrefix(label, "proposal:"); ok {
		p, err := r.Proposal(ctx, domain.ID(id))
		if err != nil {
			return "", domain.PolicyPackPayload{}, err
		}
		payload, err := ProposalPolicy(ctx, r, p)
		return label, payload, err
	}
	gv, payload, err := ReadPolicyPack(ctx, r, label)
	return gv.Label, payload, err
}

// ProposalPromotion returns the same candidate change for previews and promotion.
func ProposalPromotion(p domain.Proposal) PromotePolicyRequest {
	return PromotePolicyRequest{
		ProposalID: &p.ID, Layer: p.Layer, LadderRung: p.LadderRung,
		SkipJustification: p.SkipJustification, Diff: p.Diff,
		ReplaceRuleID: p.ReplaceRuleID, DeletesRuleID: p.DeletesRuleID,
	}
}

// ProposalPolicy reconstructs the immutable candidate from its recorded base.
func ProposalPolicy(ctx context.Context, r store.Reader, p domain.Proposal) (domain.PolicyPackPayload, error) {
	_, payload, err := decodePolicyPack(r.GenomeVersion(ctx, domain.TrackPolicyPack, p.BaseGenomeVer))
	if err != nil {
		return domain.PolicyPackPayload{}, err
	}
	return (&manager{}).ValidatePolicyDiff(payload, p.CreatedBy, ProposalPromotion(p))
}

func (m *manager) ValidateForbiddenZone(actor domain.Principal, diff domain.PolicyDiff) error {
	if actor.Kind == domain.PrincipalHuman {
		return nil
	}
	for _, field := range diff.TargetFields {
		if domain.IsForbiddenZoneTarget(field) {
			return fmt.Errorf("%w: %s", ErrForbiddenZone, strings.TrimSpace(field))
		}
	}
	return nil
}

func (m *manager) auditForbiddenZone(ctx context.Context, tx store.Tx, actor domain.Principal, req PromotePolicyRequest, err error, at time.Time) {
	if !errors.Is(err, ErrForbiddenZone) {
		return
	}
	_ = tx.AppendEvent(ctx, domain.AuditRow{
		EventID:    m.ids.NewID(),
		Kind:       domain.EventForbiddenZoneBlocked,
		EntityKind: domain.EntityGenome,
		EntityID:   domain.ID(domain.TrackPolicyPack),
		Actor:      actor,
		At:         at,
		Detail:     domain.EventDetail{RelatedIDs: ptrIDSlice(req.ProposalID), ReasonCode: err.Error()},
	})
}

// validateAutonomy applies the §9.10 forbidden zone to an autonomy edit: only a human may edit
// the taxonomy, the merge gating or the vendor wait, or widen the envelope; automated actors may
// tune Params and may narrow the envelope.
func validateAutonomy(cur domain.AutonomyPolicy, actor domain.Principal, next domain.AutonomyPolicy) error {
	if next.OtherVendorWaitMinutes < -1 {
		return errors.New("other_vendor_wait_minutes must be -1 or more")
	}
	if actor.Kind == domain.PrincipalHuman {
		return nil
	}
	if !maps.Equal(cur.Taxonomy, next.Taxonomy) {
		return fmt.Errorf("%w: autonomy_taxonomy", ErrForbiddenZone)
	}
	if cur.HumanChecksGateMerge != next.HumanChecksGateMerge {
		return fmt.Errorf("%w: autonomy_gating", ErrForbiddenZone)
	}
	if cur.OtherVendorWaitMinutes != next.OtherVendorWaitMinutes {
		return fmt.Errorf("%w: autonomy_vendor_wait", ErrForbiddenZone)
	}
	if cur.LearnedRoutingEnabled() != next.LearnedRoutingEnabled() {
		return fmt.Errorf("%w: autonomy_learned_routing", ErrForbiddenZone)
	}
	if cur.Envelope.Widens(next.Envelope) {
		return fmt.Errorf("%w: autonomy_envelope", ErrForbiddenZone)
	}
	return nil
}

func (m *manager) ValidatePolicyDiff(current domain.PolicyPackPayload, actor domain.Principal, req PromotePolicyRequest) (domain.PolicyPackPayload, error) {
	if err := m.ValidateForbiddenZone(actor, req.Diff); err != nil {
		return domain.PolicyPackPayload{}, err
	}
	if req.Layer != "" && !req.Layer.Valid() {
		return domain.PolicyPackPayload{}, fmt.Errorf("invalid evolution layer %q", req.Layer)
	}
	if !req.LadderRung.Valid() {
		return domain.PolicyPackPayload{}, fmt.Errorf("invalid ladder rung %d", req.LadderRung)
	}
	if req.LadderRung > domain.LadderProbe && strings.TrimSpace(req.SkipJustification) == "" {
		return domain.PolicyPackPayload{}, fmt.Errorf("ladder rung %d requires non-empty skip_justification", req.LadderRung)
	}
	if len(req.Diff.AddGlobalRules) > 0 && req.LadderRung < domain.LadderGlobalRule {
		return domain.PolicyPackPayload{}, fmt.Errorf("adding global rules requires ladder rung %d", domain.LadderGlobalRule)
	}
	if len(req.Diff.AddAntiPatterns) > 0 && req.LadderRung < domain.LadderAntiPattern {
		return domain.PolicyPackPayload{}, fmt.Errorf("adding anti-patterns requires ladder rung %d or higher", domain.LadderAntiPattern)
	}

	next := clonePolicyPayload(current)
	if a := req.Diff.Autonomy; a != nil {
		merged := cloneAutonomy(*a)
		if merged.LearnedRouting == nil && current.Autonomy.LearnedRouting != nil {
			v := *current.Autonomy.LearnedRouting
			merged.LearnedRouting = &v
		}
		if err := validateAutonomy(current.Autonomy, actor, merged); err != nil {
			return domain.PolicyPackPayload{}, err
		}
		next.Autonomy = merged
	}

	// Verifier scripts (rung 1).
	next.VerifierScripts = removeByID(next.VerifierScripts, req.Diff.RemoveVerifierIDs, func(v domain.VerifierScript) domain.ID { return v.ID })
	for _, vs := range req.Diff.AddVerifierScripts {
		if strings.TrimSpace(vs.Name) == "" || strings.TrimSpace(vs.Spec) == "" {
			return domain.PolicyPackPayload{}, errors.New("verifier script requires non-empty name and spec")
		}
		item := vs
		item.Tags = normalizeTags(vs.Tags)
		item.RuleID = req.Diff.RuleID
		item.ID = verifierID(item)
		if manualVerifierImport(req) {
			item.SourceProposalID = req.ProposalID
			item.AddedAt = time.Time{}
			if i := slices.IndexFunc(current.VerifierScripts, func(old domain.VerifierScript) bool { return old.ID == item.ID }); i >= 0 {
				item.RuleID = current.VerifierScripts[i].RuleID
			}
		}
		if item.SourceProposalID == nil && req.ProposalID != nil {
			pid := *req.ProposalID
			item.SourceProposalID = &pid
		}
		next.VerifierScripts = upsertByID(next.VerifierScripts, item, func(v domain.VerifierScript) domain.ID { return v.ID })
	}

	// Tag-scoped anti-patterns (rung 3).
	next.AntiPatterns = removeByID(next.AntiPatterns, req.Diff.RemoveAntiPatternIDs, func(a domain.AntiPattern) domain.ID { return a.ID })
	for _, ap := range req.Diff.AddAntiPatterns {
		if strings.TrimSpace(ap.Text) == "" {
			return domain.PolicyPackPayload{}, errors.New("anti-pattern requires non-empty text")
		}
		normTags := normalizeTags(ap.Tags)
		if len(normTags) == 0 {
			return domain.PolicyPackPayload{}, errors.New("anti-pattern requires at least one repo/stack tag")
		}
		item := ap
		item.Tags = normTags
		if item.ID == "" {
			item.ID = derivedItemID("antipattern", strings.Join(normTags, ",")+"|"+item.Text)
		}
		if item.SourceProposalID == nil && req.ProposalID != nil {
			pid := *req.ProposalID
			item.SourceProposalID = &pid
		}
		next.AntiPatterns = upsertByID(next.AntiPatterns, item, func(a domain.AntiPattern) domain.ID { return a.ID })
	}

	// Global rules (rung 4): <= 15 hard cap with mandatory one-in-one-out replacement.
	removeRules := slices.Clone(req.Diff.RemoveGlobalRuleIDs)
	if req.DeletesRuleID != nil && *req.DeletesRuleID != "" {
		if !hasRuleID(next.GlobalRules, *req.DeletesRuleID) {
			return domain.PolicyPackPayload{}, fmt.Errorf("deletes_rule_id %q not found in active policy_pack", *req.DeletesRuleID)
		}
		removeRules = append(removeRules, *req.DeletesRuleID)
	}
	if req.ReplaceRuleID != nil && *req.ReplaceRuleID != "" {
		if !hasRuleID(next.GlobalRules, *req.ReplaceRuleID) {
			return domain.PolicyPackPayload{}, fmt.Errorf("replace_rule_id %q not found in active policy_pack: %w", *req.ReplaceRuleID, ErrRuleCapExceeded)
		}
		removeRules = append(removeRules, *req.ReplaceRuleID)
	}
	next.GlobalRules = slices.DeleteFunc(next.GlobalRules, func(r domain.GlobalRule) bool {
		target, trial := Wording(current.GlobalRules, r)
		return slices.Contains(removeRules, r.ID) || trial && slices.Contains(removeRules, target.ID)
	})
	for _, gr := range req.Diff.AddGlobalRules {
		if strings.TrimSpace(gr.Text) == "" {
			return domain.PolicyPackPayload{}, errors.New("global rule requires non-empty text")
		}
		item := gr
		if gr.Role != "" {
			var ok bool
			if item.Role, ok = ParseRuleRole(gr.Role); !ok {
				return domain.PolicyPackPayload{}, fmt.Errorf("invalid rule role %q", gr.Role)
			}
		}
		if _, wording := Wording(current.GlobalRules, item); item.State == domain.RuleComparing && item.ReadBy(domain.ReaderSupervisor) &&
			(!wording || item.Role == domain.ReaderSupervisor) {
			return domain.PolicyPackPayload{}, fmt.Errorf("a rule for supervisors cannot be compared: %w", store.ErrConflict)
		}
		if req.ProposalID != nil {
			item.Relay, item.Stricter = nil, false // a proposal speaks for no person, but their rule stays theirs
			for _, old := range current.GlobalRules {
				if old.ID == item.ID || item.ReplacesRuleID != nil && old.ID == *item.ReplacesRuleID {
					item.Relay, item.Stricter = old.Relay, old.Stricter
				}
			}
		}
		if item.ID == "" {
			item.ID = derivedItemID("rule", string(item.Role)+"|"+item.Text)
		}
		if item.ReplacesRuleID != nil && *item.ReplacesRuleID != "" &&
			(item.State == domain.RuleComparing || item.State == domain.RulePendingApproval) {
			target := *item.ReplacesRuleID
			if target == item.ID || !hasRuleID(next.GlobalRules, target) {
				return domain.PolicyPackPayload{}, fmt.Errorf("replace_rule_id %q not found in active policy_pack: %w", target, ErrRuleCapExceeded)
			}
			for _, other := range next.GlobalRules {
				if other.ID == target && other.Role != item.Role {
					return domain.PolicyPackPayload{}, fmt.Errorf("replacement must have the same role as rule %q: %w", target, store.ErrConflict)
				}
				if other.ID != item.ID && other.ReplacesRuleID != nil && *other.ReplacesRuleID == target &&
					(other.State == domain.RuleComparing || other.State == domain.RulePendingApproval) {
					return domain.PolicyPackPayload{}, fmt.Errorf("rule %q already has a replacement under comparison: %w", target, store.ErrConflict)
				}
			}
		}
		if item.SourceProposalID == nil && req.ProposalID != nil {
			pid := *req.ProposalID
			item.SourceProposalID = &pid
		}
		next.GlobalRules = upsertByID(next.GlobalRules, item, func(g domain.GlobalRule) domain.ID { return g.ID })
	}
	if err := checkRuleCap(next.GlobalRules); err != nil {
		return domain.PolicyPackPayload{}, err
	}
	// The checks of a rule go with it.
	next.VerifierScripts = slices.DeleteFunc(next.VerifierScripts, func(v domain.VerifierScript) bool {
		return v.RuleID != nil && slices.Contains(removeRules, *v.RuleID) && !hasRuleID(next.GlobalRules, *v.RuleID)
	})

	// Review and audit lenses.
	next.ReviewLenses = removeByID(next.ReviewLenses, req.Diff.RemoveLensIDs, func(l domain.Lens) domain.ID { return l.ID })
	next.AuditLenses = removeByID(next.AuditLenses, req.Diff.RemoveLensIDs, func(l domain.Lens) domain.ID { return l.ID })
	for _, lens := range req.Diff.UpsertLenses {
		if strings.TrimSpace(lens.Name) == "" || strings.TrimSpace(lens.Prompt) == "" {
			return domain.PolicyPackPayload{}, errors.New("lens requires non-empty name and prompt")
		}
		item := lens
		item.Tags = normalizeTags(lens.Tags)
		if item.ID == "" {
			item.ID = derivedItemID("lens", item.Kind+"|"+item.Name)
		}
		if item.SourceProposalID == nil && req.ProposalID != nil {
			pid := *req.ProposalID
			item.SourceProposalID = &pid
		}
		switch item.Kind {
		case "review":
			next.ReviewLenses = upsertByID(next.ReviewLenses, item, func(l domain.Lens) domain.ID { return l.ID })
		case "audit":
			next.AuditLenses = upsertByID(next.AuditLenses, item, func(l domain.Lens) domain.ID { return l.ID })
		default:
			return domain.PolicyPackPayload{}, fmt.Errorf("invalid lens kind %q", item.Kind)
		}
	}
	if c := ComparingCount(next); c > MaxComparingChanges {
		return domain.PolicyPackPayload{}, fmt.Errorf("%w: %d exceeds %d", ErrComparingCapExceeded, c, MaxComparingChanges)
	}

	// Brief templates.
	for role, tmpl := range req.Diff.BriefTemplates {
		if strings.TrimSpace(tmpl) == "" {
			delete(next.BriefTemplates, role)
			continue
		}
		next.BriefTemplates[role] = tmpl
	}

	// Non-forbidden thresholds (Appendix A "Pol" rows).
	if req.Diff.Thresholds != nil {
		merged, err := mergeThresholds(next.Thresholds, *req.Diff.Thresholds)
		if err != nil {
			return domain.PolicyPackPayload{}, err
		}
		next.Thresholds = merged
	}

	sortPolicyPayload(&next)
	return next, nil
}

func (m *manager) PromotePolicyPack(ctx context.Context, tx store.Tx, actor domain.Principal, req PromotePolicyRequest, now time.Time) (domain.GenomeVersion, error) {
	if err := ctx.Err(); err != nil {
		return domain.GenomeVersion{}, err
	}
	if m.ids == nil {
		return domain.GenomeVersion{}, errors.New("genome ID generator is not configured")
	}
	at := domain.UTC(now)

	if err := m.ValidateForbiddenZone(actor, req.Diff); err != nil {
		m.auditForbiddenZone(ctx, tx, actor, req, err, at)
		return domain.GenomeVersion{}, err
	}

	if !canPromotePolicy(actor, req) {
		return domain.GenomeVersion{}, errors.New("policy_pack promotion requires human approval")
	}

	layer := req.Layer
	if layer == "" {
		layer = domain.LayerPolicy
	}
	if !layer.Valid() {
		return domain.GenomeVersion{}, fmt.Errorf("invalid evolution layer %q", layer)
	}
	req.Layer = layer

	versions, err := tx.GenomeVersions(ctx, domain.TrackPolicyPack)
	if err != nil {
		return domain.GenomeVersion{}, fmt.Errorf("list policy_pack versions: %w", err)
	}

	active, current, err := ReadPolicyPack(ctx, tx, "")
	if err != nil {
		return domain.GenomeVersion{}, err
	}

	nextPayload, err := m.ValidatePolicyDiff(current, actor, req)
	if err != nil {
		m.auditForbiddenZone(ctx, tx, actor, req, err, at)
		return domain.GenomeVersion{}, err
	}
	if err := guardPersonRules(current, nextPayload, actor, req.Relay); err != nil {
		return domain.GenomeVersion{}, err
	}
	stampPolicyAddedAt(&nextPayload, req.Diff, at, active.Version+1, actor)

	payloadJSON, err := marshalJSON(nextPayload)
	if err != nil {
		return domain.GenomeVersion{}, fmt.Errorf("encode policy_pack: %w", err)
	}
	diff := req.Diff
	if strings.TrimSpace(diff.Reason) == "" {
		diff.Reason = strings.TrimSpace(cmp.Or(req.ReasonCode, req.SkipJustification))
	}
	diffJSON, err := marshalJSON(diff)
	if err != nil {
		return domain.GenomeVersion{}, fmt.Errorf("encode policy diff: %w", err)
	}

	if err := m.applyHumanRouterOverride(ctx, tx, actor, req, at); err != nil {
		return domain.GenomeVersion{}, err
	}

	return m.appendVersion(ctx, tx, versions, domain.GenomeVersion{
		Track:       domain.TrackPolicyPack,
		ParentVer:   &active.Version,
		CreatedBy:   actor,
		ProposalID:  req.ProposalID,
		Layer:       &layer,
		Active:      true,
		DiffJSON:    diffJSON,
		PayloadJSON: payloadJSON,
		CreatedAt:   at,
	}, domain.AuditRow{
		Kind: domain.EventPolicyPromoted,
		Detail: domain.EventDetail{
			RelatedIDs: ptrIDSlice(req.ProposalID),
			ReasonCode: cmp.Or(req.ReasonCode, string(layer)),
			Relay:      req.Relay, ActiveCorrection: req.Correction,
		},
	})
}

func (m *manager) applyHumanRouterOverride(
	ctx context.Context,
	tx store.Tx,
	actor domain.Principal,
	req PromotePolicyRequest,
	at time.Time,
) error {
	var tuning domain.PolicyThresholds
	if req.Diff.Thresholds != nil {
		tuning = *req.Diff.Thresholds
	}
	explicit := req.Diff.RouterOverrides
	adjustments := req.Diff.RouterWeightAdjustments
	if explicit == nil && len(adjustments) == 0 &&
		tuning.CapabilityHalfLifeDays == 0 && tuning.MinRunsForAutoRouting == 0 && tuning.RouterStepCap == 0 {
		return nil
	}
	active, err := tx.ActiveGenome(ctx, domain.TrackRouterState)
	if err != nil {
		return fmt.Errorf("read active router_state for override: %w", err)
	}
	versions, err := tx.GenomeVersions(ctx, domain.TrackRouterState)
	if err != nil {
		return fmt.Errorf("list router_state versions for override: %w", err)
	}
	var override domain.RouterStatePayload
	if explicit != nil {
		override = *explicit
		override.Arms = slices.Clone(explicit.Arms)
		override.ReviewerWeights = slices.Clone(explicit.ReviewerWeights)
	} else if err := json.Unmarshal([]byte(active.PayloadJSON), &override); err != nil {
		return fmt.Errorf("decode active router_state: %w", err)
	}
	// A supplied router setting takes precedence over its policy spelling.
	// A threshold-only edit changes the named controls and preserves learned state.
	if tuning.CapabilityHalfLifeDays > 0 && (explicit == nil || override.HalfLifeDays == 0) {
		override.HalfLifeDays = tuning.CapabilityHalfLifeDays
	}
	if tuning.MinRunsForAutoRouting > 0 && (explicit == nil || override.MinRunsForAutoRouting == 0) {
		override.MinRunsForAutoRouting = tuning.MinRunsForAutoRouting
	}
	if tuning.RouterStepCap > 0 && (explicit == nil || override.StepCapPerHour == 0) {
		override.StepCapPerHour = tuning.RouterStepCap
	}
	// Unlike explicit (a full-payload replace), each adjustment nudges exactly one arm
	// or reviewer pair and leaves every other learned weight untouched (SPEC §6.7).
	for _, adj := range adjustments {
		applyRouterWeightAdjustment(&override, adj)
	}
	sortRouterPayload(&override)
	payloadJSON, err := marshalJSON(override)
	if err != nil {
		return fmt.Errorf("encode router override: %w", err)
	}
	reasonCode := "human_router_override"
	diffJSON := `{"router_override":true}`
	if explicit == nil && len(adjustments) > 0 {
		reasonCode = "router_weight_adjustment"
		if raw, err := marshalJSON(adjustments); err == nil {
			diffJSON = string(raw)
		}
	}
	_, err = m.appendVersion(ctx, tx, versions, domain.GenomeVersion{
		Track:       domain.TrackRouterState,
		ParentVer:   &active.Version,
		CreatedBy:   actor,
		ProposalID:  req.ProposalID,
		Layer:       &req.Layer,
		Active:      true,
		DiffJSON:    diffJSON,
		PayloadJSON: payloadJSON,
		CreatedAt:   at,
	}, domain.AuditRow{
		Kind: domain.EventRouterUpdated,
		Detail: domain.EventDetail{
			RelatedIDs: ptrIDSlice(req.ProposalID),
			ReasonCode: reasonCode,
		},
	})
	return err
}

// applyRouterWeightAdjustment sets exactly one arm or reviewer-pair weight, adding the
// entry if it does not yet exist. Both routes clamp to the same absolute floor/ceiling
// the online bandit uses, so a promoted correction cannot leave router_state outside its
// normal weight range (SPEC §6.7).
func applyRouterWeightAdjustment(p *domain.RouterStatePayload, adj domain.RouterWeightAdjustment) {
	if adj.WorkerRuntime != "" || adj.ReviewerRuntime != "" {
		weight := clampFloat(adj.Weight, minReviewerWeight, maxReviewerWeight)
		for i := range p.ReviewerWeights {
			rw := &p.ReviewerWeights[i]
			if rw.WorkerRuntime == adj.WorkerRuntime && rw.ReviewerRuntime == adj.ReviewerRuntime {
				rw.Weight = weight
				return
			}
		}
		p.ReviewerWeights = append(p.ReviewerWeights, domain.ReviewerWeight{
			WorkerRuntime:   adj.WorkerRuntime,
			ReviewerRuntime: adj.ReviewerRuntime,
			Weight:          weight,
		})
		return
	}
	weight := clampFloat(adj.Weight, minArmWeight, maxArmWeight)
	for i := range p.Arms {
		a := &p.Arms[i]
		if a.Runtime == adj.Runtime && a.Model == adj.Model && a.Bucket == adj.Bucket {
			a.Weight = weight
			return
		}
	}
	p.Arms = append(p.Arms, domain.RouterArmState{
		Runtime: adj.Runtime, Model: adj.Model, Bucket: adj.Bucket,
		Alpha: 1.0, Beta: 1.0, Weight: weight,
	})
}

// ReadPolicyPack returns the active policy for an empty label or the exact
// recorded version for a nonempty label. Missing rows return store.ErrNotFound.
func ReadPolicyPack(ctx context.Context, r store.Reader, label string) (domain.GenomeVersion, domain.PolicyPackPayload, error) {
	return decodePolicyPack(resolvePolicyPack(ctx, r, strings.TrimSpace(label)))
}

func decodePolicyPack(gv domain.GenomeVersion, err error) (domain.GenomeVersion, domain.PolicyPackPayload, error) {
	var payload domain.PolicyPackPayload
	if err != nil {
		return gv, payload, err
	}
	if err := json.Unmarshal([]byte(gv.PayloadJSON), &payload); err != nil {
		return gv, domain.PolicyPackPayload{}, fmt.Errorf("decode policy_pack %q: %w", gv.Label, err)
	}
	for role, former := range formerDirectives {
		if slices.Contains(former, payload.BriefTemplates[role]) {
			payload.BriefTemplates[role] = defaultPolicyPackPayload().BriefTemplates[role]
		}
	}
	if text, ok := payload.BriefTemplates[domain.RunCoordinator]; ok {
		payload.BriefTemplates[domain.RunCoordinator] = strings.Replace(text, formerCheckKindRule, checkKindRule, 1)
	}
	return gv, payload, nil
}

func resolvePolicyPack(ctx context.Context, r store.Reader, label string) (domain.GenomeVersion, error) {
	if label == "" {
		return r.ActiveGenome(ctx, domain.TrackPolicyPack)
	}
	if ver, ok := parseVersionLabel(domain.TrackPolicyPack, label); ok {
		gv, err := r.GenomeVersion(ctx, domain.TrackPolicyPack, ver)
		if err == nil && gv.Label == label {
			return gv, nil
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return domain.GenomeVersion{}, err
		}
	}
	versions, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
	if err != nil {
		return domain.GenomeVersion{}, err
	}
	for _, v := range versions {
		if v.Label == label {
			return v, nil
		}
	}
	return domain.GenomeVersion{}, store.ErrNotFound
}

func canPromotePolicy(actor domain.Principal, req PromotePolicyRequest) bool {
	if strings.TrimSpace(string(actor.ID)) == "" {
		return false
	}
	return actor.Kind == domain.PrincipalHuman || actor.Kind == domain.PrincipalKernel ||
		actor.Kind == domain.PrincipalL3 && (manualVerifierImport(req) || isComparableOnlyDiff(req.Diff) ||
			req.Diff.RuleID != nil && slices.Equal(Rungs(req.Diff), []domain.LadderRung{domain.LadderProbe}))
}

func manualVerifierImport(req PromotePolicyRequest) bool {
	return req.ReasonCode == domain.ManualVerifierImport && req.ProposalID != nil && req.Diff.VerifierOnly()
}

func verifierID(v domain.VerifierScript) domain.ID {
	return cmp.Or(v.ID, derivedItemID("verifier", v.Name+"|"+v.Spec))
}

// Wording returns the rule of a person that r words differently while both wordings are compared.
func Wording(rules []domain.GlobalRule, r domain.GlobalRule) (domain.GlobalRule, bool) {
	i := slices.IndexFunc(rules, func(old domain.GlobalRule) bool {
		return r.State == domain.RuleComparing && r.ReplacesRuleID != nil && *r.ReplacesRuleID == old.ID && old.Person() != ""
	})
	if i < 0 {
		return domain.GlobalRule{}, false
	}
	return rules[i], true
}

// Rungs lists the ladder rungs a diff uses, lowest first (SPEC §6.9). Whatever is neither a check,
// routing nor a tagged hint counts as words for everyone.
func Rungs(d domain.PolicyDiff) []domain.LadderRung {
	var out []domain.LadderRung
	if len(d.AddVerifierScripts) > 0 {
		out = append(out, domain.LadderProbe)
	}
	if len(d.RouterWeightAdjustments) > 0 {
		out = append(out, domain.LadderRouting)
	}
	if len(d.AddAntiPatterns) > 0 {
		out = append(out, domain.LadderAntiPattern)
	}
	if len(out) == 0 || len(d.AddGlobalRules)+len(d.UpsertLenses)+len(d.BriefTemplates)+len(d.RemoveGlobalRuleIDs)+
		len(d.RemoveAntiPatternIDs)+len(d.RemoveLensIDs)+len(d.RemoveVerifierIDs) > 0 ||
		d.Thresholds != nil || d.Autonomy != nil || d.RouterOverrides != nil {
		out = append(out, domain.LadderGlobalRule)
	}
	return out
}

// OnlyStricter reports whether a diff does nothing but add new checks, or let rules and hints with
// unchanged words reach more readers or tags. More words for reviewers may loosen a review.
func OnlyStricter(current domain.PolicyPackPayload, d domain.PolicyDiff) bool {
	switch {
	case slices.Equal(Rungs(d), []domain.LadderRung{domain.LadderProbe}):
		return !slices.ContainsFunc(d.AddVerifierScripts, func(v domain.VerifierScript) bool {
			return slices.ContainsFunc(current.VerifierScripts, func(old domain.VerifierScript) bool {
				return old.ID == verifierID(v)
			})
		})
	case isComparableOnlyDiff(d) && len(d.AddAntiPatterns)+len(d.AddGlobalRules) == 1 &&
		len(d.UpsertLenses)+len(d.RemoveGlobalRuleIDs)+len(d.RemoveAntiPatternIDs)+len(d.RemoveLensIDs) == 0:
		if len(d.AddAntiPatterns) == 1 {
			ap := d.AddAntiPatterns[0]
			return slices.ContainsFunc(current.AntiPatterns, func(old domain.AntiPattern) bool {
				return old.ID == ap.ID && old.Text == ap.Text && old.State == ap.State && containsAll(ap.Tags, old.Tags)
			})
		}
		return slices.ContainsFunc(current.GlobalRules, func(old domain.GlobalRule) bool { return widens(old, d.AddGlobalRules[0]) })
	}
	return false
}

// guardPersonRules refuses a change that drops, rewrites or compares a rule of a person without
// that person's approval: their own command or, below a review, their verified message (SPEC §6.5).
// Ending the comparison of a second wording needs none, because the person's words stay.
func guardPersonRules(current, next domain.PolicyPackPayload, actor domain.Principal, relay *domain.MessageRelay) error {
	for _, old := range current.GlobalRules {
		person := old.Person()
		_, trial := Wording(current.GlobalRules, old)
		if person == "" || trial && !hasRuleID(next.GlobalRules, old.ID) || actor.Kind == domain.PrincipalHuman && actor.ID == person ||
			relay != nil && relay.OnBehalfOf == person && !old.ReadBy(domain.RunReviewer) {
			continue
		}
		kept := slices.ContainsFunc(next.GlobalRules, func(r domain.GlobalRule) bool {
			return r.Person() == person && (r.State == old.State || r.State == domain.RuleActive) && widens(old, r)
		})
		compared := !trial && slices.ContainsFunc(next.GlobalRules, func(r domain.GlobalRule) bool {
			target, ok := Wording(next.GlobalRules, r)
			return ok && target.ID == old.ID && !hasRuleID(current.GlobalRules, r.ID)
		})
		unchecked := slices.ContainsFunc(current.VerifierScripts, func(v domain.VerifierScript) bool {
			return v.RuleID != nil && *v.RuleID == old.ID && !slices.ContainsFunc(next.VerifierScripts, func(n domain.VerifierScript) bool {
				return n.ID == v.ID && n.RuleID != nil && *n.RuleID == old.ID && n.Spec == v.Spec && slices.Equal(n.Tags, v.Tags)
			})
		})
		if !kept || compared || unchecked {
			return fmt.Errorf("rule %s is a rule of %s, who must approve its change or removal: %w", old.ID, person, store.ErrConflict)
		}
	}
	return nil
}

// widens reports whether next is old for the same readers or more, reviewers excepted.
func widens(old, next domain.GlobalRule) bool {
	return next.ID == old.ID && next.Text == old.Text && (next.Role == old.Role ||
		old.Role != "" && containsAll(strings.Split(string(next.Role), ","), strings.Split(string(old.Role), ",")) &&
			next.ReadBy(domain.RunReviewer) == old.ReadBy(domain.RunReviewer))
}

func containsAll[T comparable](have, want []T) bool {
	return !slices.ContainsFunc(want, func(w T) bool { return !slices.Contains(have, w) })
}

func checkRuleCap(rules []domain.GlobalRule) error {
	for _, reader := range RuleReaders {
		n := 0
		for _, r := range rules {
			if r.ReadBy(reader) {
				n++
			}
		}
		if n > MaxGlobalRules {
			return fmt.Errorf("%w: %d for %s", ErrRuleCapExceeded, n, reader)
		}
	}
	return nil
}

// keepPersonPolicy restores the target with current person rules and manually imported checks.
func keepPersonPolicy(active, target domain.GenomeVersion, proposals []domain.Proposal) (string, error) {
	_, current, err := decodePolicyPack(active, nil)
	if err != nil {
		return "", err
	}
	_, next, err := decodePolicyPack(target, nil)
	if err != nil {
		return "", err
	}
	ofPerson := func(r domain.GlobalRule) bool { return r.Person() != "" }
	rules := slices.Concat(current.GlobalRules, next.GlobalRules)
	manual := make(map[domain.ID]bool)
	for _, p := range proposals {
		if p.State != domain.ProposalPromoted || p.DecisionReason != domain.ManualVerifierImport {
			continue
		}
		for _, v := range p.Diff.AddVerifierScripts {
			manual[verifierID(v)] = true
		}
		for _, id := range p.Diff.RemoveVerifierIDs {
			manual[id] = true
		}
	}
	if len(manual) == 0 && !slices.ContainsFunc(rules, ofPerson) {
		return target.PayloadJSON, nil
	}
	personCheck := func(v domain.VerifierScript, rules []domain.GlobalRule) bool {
		return v.RuleID != nil && slices.ContainsFunc(rules, func(r domain.GlobalRule) bool {
			return r.ID == *v.RuleID && ofPerson(r)
		})
	}
	next.VerifierScripts = slices.DeleteFunc(next.VerifierScripts, func(v domain.VerifierScript) bool {
		return manual[v.ID] || personCheck(v, rules)
	})
	for _, v := range current.VerifierScripts {
		if manual[v.ID] || personCheck(v, current.GlobalRules) {
			next.VerifierScripts = upsertByID(next.VerifierScripts, v, func(v domain.VerifierScript) domain.ID { return v.ID })
		}
	}
	next.GlobalRules = slices.DeleteFunc(next.GlobalRules, ofPerson)
	for _, r := range current.GlobalRules {
		if ofPerson(r) {
			next.GlobalRules = append(next.GlobalRules, r)
		}
	}
	if err := checkRuleCap(next.GlobalRules); err != nil {
		return "", err
	}
	sortPolicyPayload(&next)
	return marshalJSON(next)
}

func isComparableOnlyDiff(d domain.PolicyDiff) bool {
	hasComparable := len(d.AddGlobalRules) > 0 || len(d.RemoveGlobalRuleIDs) > 0 ||
		len(d.AddAntiPatterns) > 0 || len(d.RemoveAntiPatternIDs) > 0 ||
		len(d.UpsertLenses) > 0 || len(d.RemoveLensIDs) > 0
	return hasComparable &&
		len(d.AddVerifierScripts)+len(d.RemoveVerifierIDs)+len(d.BriefTemplates)+len(d.RouterWeightAdjustments) == 0 &&
		d.Thresholds == nil && d.Autonomy == nil && d.RouterOverrides == nil
}

// TagSet returns the distinct normalized tags of one item.
func TagSet(tags []string) map[string]bool {
	set := make(map[string]bool, len(tags))
	for _, t := range tags {
		if norm := strings.ToLower(strings.TrimSpace(t)); norm != "" {
			set[norm] = true
		}
	}
	return set
}

// TagsOverlap tests the tag scope of a change before comparison assignment.
func TagsOverlap(tagSet map[string]bool, itemTags []string) bool {
	if len(tagSet) == 0 || len(itemTags) == 0 {
		return false
	}
	for _, t := range itemTags {
		if tagSet[strings.ToLower(strings.TrimSpace(t))] {
			return true
		}
	}
	return false
}

func clonePolicyPayload(p domain.PolicyPackPayload) domain.PolicyPackPayload {
	out := domain.PolicyPackPayload{
		BriefTemplates:  make(map[domain.RunRole]string, len(p.BriefTemplates)),
		ReviewLenses:    make([]domain.Lens, len(p.ReviewLenses)),
		AuditLenses:     make([]domain.Lens, len(p.AuditLenses)),
		AntiPatterns:    make([]domain.AntiPattern, len(p.AntiPatterns)),
		GlobalRules:     make([]domain.GlobalRule, len(p.GlobalRules)),
		VerifierScripts: make([]domain.VerifierScript, len(p.VerifierScripts)),
		Thresholds:      p.Thresholds,
		Autonomy:        cloneAutonomy(p.Autonomy),
	}
	for k, v := range p.BriefTemplates {
		out.BriefTemplates[k] = v
	}
	copy(out.ReviewLenses, p.ReviewLenses)
	copy(out.AuditLenses, p.AuditLenses)
	for i, ap := range p.AntiPatterns {
		ap.Tags = slices.Clone(ap.Tags)
		out.AntiPatterns[i] = ap
	}
	copy(out.GlobalRules, p.GlobalRules)
	for i, vs := range p.VerifierScripts {
		vs.Tags = slices.Clone(vs.Tags)
		out.VerifierScripts[i] = vs
	}
	return out
}

func cloneAutonomy(a domain.AutonomyPolicy) domain.AutonomyPolicy {
	a.Envelope.AcceptableUncertainties = slices.Clone(a.Envelope.AcceptableUncertainties)
	a.Taxonomy = maps.Clone(a.Taxonomy)
	if a.LearnedRouting != nil {
		v := *a.LearnedRouting
		a.LearnedRouting = &v
	}
	return a
}

func sortPolicyPayload(p *domain.PolicyPackPayload) {
	slices.SortFunc(p.ReviewLenses, func(a, b domain.Lens) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(p.AuditLenses, func(a, b domain.Lens) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(p.AntiPatterns, func(a, b domain.AntiPattern) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(p.GlobalRules, func(a, b domain.GlobalRule) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(p.VerifierScripts, func(a, b domain.VerifierScript) int { return cmp.Compare(a.ID, b.ID) })
}

func stampPolicyAddedAt(p *domain.PolicyPackPayload, diff domain.PolicyDiff, at time.Time, ver int64, actor domain.Principal) {
	for i := range p.GlobalRules {
		r := &p.GlobalRules[i]
		if r.AddedAt.IsZero() {
			r.AddedAt = at
		}
		r.Version = cmp.Or(r.Version, ver)
		if r.Author.ID == "" {
			r.Author = actor
		}
	}
	for i := range p.AntiPatterns {
		ap := &p.AntiPatterns[i]
		if ap.AddedAt.IsZero() {
			ap.AddedAt = at
		}
		ap.Version = cmp.Or(ap.Version, ver)
		if ap.Author.ID == "" {
			ap.Author = actor
		}
	}
	upsertedLenses := make(map[domain.ID]bool, len(diff.UpsertLenses))
	for _, l := range diff.UpsertLenses {
		id := l.ID
		if id == "" {
			id = derivedItemID("lens", l.Kind+"|"+l.Name)
		}
		upsertedLenses[id] = true
	}
	for i := range p.ReviewLenses {
		l := &p.ReviewLenses[i]
		if !upsertedLenses[l.ID] {
			continue
		}
		if l.AddedAt.IsZero() {
			l.AddedAt = at
		}
		l.Version = cmp.Or(l.Version, ver)
		if l.Author.ID == "" {
			l.Author = actor
		}
	}
	for i := range p.AuditLenses {
		l := &p.AuditLenses[i]
		if !upsertedLenses[l.ID] {
			continue
		}
		if l.AddedAt.IsZero() {
			l.AddedAt = at
		}
		l.Version = cmp.Or(l.Version, ver)
		if l.Author.ID == "" {
			l.Author = actor
		}
	}
	for i := range p.VerifierScripts {
		if p.VerifierScripts[i].AddedAt.IsZero() {
			p.VerifierScripts[i].AddedAt = at
		}
	}
}

func removeByID[T any](items []T, removeIDs []domain.ID, getID func(T) domain.ID) []T {
	if len(removeIDs) == 0 {
		return items
	}
	drop := make(map[domain.ID]bool, len(removeIDs))
	for _, id := range removeIDs {
		drop[id] = true
	}
	return slices.DeleteFunc(items, func(item T) bool { return drop[getID(item)] })
}

func upsertByID[T any](items []T, item T, getID func(T) domain.ID) []T {
	id := getID(item)
	for i := range items {
		if getID(items[i]) == id {
			items[i] = item
			return items
		}
	}
	return append(items, item)
}

func hasRuleID(rules []domain.GlobalRule, id domain.ID) bool {
	for _, r := range rules {
		if r.ID == id {
			return true
		}
	}
	return false
}

func derivedItemID(prefix, content string) domain.ID {
	sum := domain.SHA256Hex([]byte(prefix + ":" + content))
	return domain.ID(prefix + "-" + string(sum)[:12])
}

func mergeThresholds(cur, delta domain.PolicyThresholds) (domain.PolicyThresholds, error) {
	if delta.AutoParkDays < 0 || delta.L2WakesPerDossierRev < 0 || delta.L2ContextCapTokens < 0 ||
		delta.CapabilityHalfLifeDays < 0 || delta.MinRunsForAutoRouting < 0 ||
		delta.RouterStepCap < 0 || delta.RouterStepCap > 1 || delta.RouterRollbackMultiplier < 0 ||
		delta.ReviewRoundsMax < 0 || delta.ReworkEscalationThreshold < 0 ||
		delta.ProposalMinOccurrences < 0 || delta.ProposalMinDossiers < 0 ||
		delta.RuleProposalMinConfirmed < 0 || delta.ProposalWeeklyCap < 0 ||
		delta.ProposalExpiryDays < 0 || delta.RuleExpiryDays < 0 {
		return domain.PolicyThresholds{}, errors.New("policy thresholds must be non-negative and within valid bounds")
	}
	if delta.L2ContextCapTokens > 0 && (delta.L2ContextCapTokens < 16000 || delta.L2ContextCapTokens > 128000) {
		return domain.PolicyThresholds{}, errors.New("l2_context_cap_tokens must be between 16000 and 128000")
	}
	cur.AutoParkDays = overrideThreshold(cur.AutoParkDays, delta.AutoParkDays)
	cur.L2WakesPerDossierRev = overrideThreshold(cur.L2WakesPerDossierRev, delta.L2WakesPerDossierRev)
	cur.L2ContextCapTokens = overrideThreshold(cur.L2ContextCapTokens, delta.L2ContextCapTokens)
	cur.CapabilityHalfLifeDays = overrideThreshold(cur.CapabilityHalfLifeDays, delta.CapabilityHalfLifeDays)
	cur.MinRunsForAutoRouting = overrideThreshold(cur.MinRunsForAutoRouting, delta.MinRunsForAutoRouting)
	cur.RouterStepCap = overrideThreshold(cur.RouterStepCap, delta.RouterStepCap)
	cur.RouterRollbackMultiplier = overrideThreshold(cur.RouterRollbackMultiplier, delta.RouterRollbackMultiplier)
	cur.ReviewRoundsMax = overrideThreshold(cur.ReviewRoundsMax, delta.ReviewRoundsMax)
	cur.ReworkEscalationThreshold = overrideThreshold(cur.ReworkEscalationThreshold, delta.ReworkEscalationThreshold)
	cur.ProposalMinOccurrences = overrideThreshold(cur.ProposalMinOccurrences, delta.ProposalMinOccurrences)
	cur.ProposalMinDossiers = overrideThreshold(cur.ProposalMinDossiers, delta.ProposalMinDossiers)
	cur.RuleProposalMinConfirmed = overrideThreshold(cur.RuleProposalMinConfirmed, delta.RuleProposalMinConfirmed)
	cur.ProposalWeeklyCap = overrideThreshold(cur.ProposalWeeklyCap, delta.ProposalWeeklyCap)
	cur.ProposalExpiryDays = overrideThreshold(cur.ProposalExpiryDays, delta.ProposalExpiryDays)
	cur.RuleExpiryDays = overrideThreshold(cur.RuleExpiryDays, delta.RuleExpiryDays)
	return cur, nil
}

func overrideThreshold[T int | float64](current, proposed T) T {
	if proposed > 0 {
		return proposed
	}
	return current
}

func ptrIDSlice(id *domain.ID) []domain.ID {
	if id == nil || *id == "" {
		return nil
	}
	return []domain.ID{*id}
}
