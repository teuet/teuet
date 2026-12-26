package genome

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const policyPackFormat = "teuet.policy_pack/v1"

// PolicyPackArchive carries an immutable version's content and source lineage.
// SHA256 is the ledger digest of Content as compact, HTML-escaped JSON.
type PolicyPackArchive struct {
	Format     string               `json:"format"`
	Track      domain.GenomeTrack   `json:"track"`
	Version    int64                `json:"ver"`
	SHA256     domain.Hash          `json:"sha256"`
	ParentVer  *int64               `json:"parent_ver"`
	Content    json.RawMessage      `json:"content"`
	Diff       json.RawMessage      `json:"diff"`
	Provenance policyPackProvenance `json:"provenance"`
}

type policyPackProvenance struct {
	CreatedBy     domain.ID              `json:"created_by"`
	CreatedByKind domain.PrincipalKind   `json:"created_by_kind"`
	CreatedAt     time.Time              `json:"created_at"`
	ProposalID    *domain.ID             `json:"proposal_id,omitempty"`
	Layer         *domain.EvolutionLayer `json:"layer,omitempty"`
}

// ExportPolicyPack encodes the recorded content, digest, and provenance as JSON.
func ExportPolicyPack(v domain.GenomeVersion) ([]byte, error) {
	archive := PolicyPackArchive{
		Format: policyPackFormat, Track: v.Track, Version: v.Version, SHA256: v.SHA256, ParentVer: v.ParentVer,
		Content: json.RawMessage(v.PayloadJSON), Diff: json.RawMessage(v.DiffJSON),
		Provenance: policyPackProvenance{
			CreatedBy: v.CreatedBy.ID, CreatedByKind: v.CreatedBy.Kind, CreatedAt: v.CreatedAt.UTC(),
			ProposalID: v.ProposalID, Layer: v.Layer,
		},
	}
	if err := archive.verify(); err != nil {
		return nil, err
	}
	return json.Marshal(archive)
}

// DecodePolicyPackArchive verifies the format and content digest before use.
func DecodePolicyPackArchive(data []byte) (PolicyPackArchive, error) {
	var archive PolicyPackArchive
	if err := domain.DecodeJSON(data, &archive, domain.RejectUnknownFields); err != nil {
		return PolicyPackArchive{}, fmt.Errorf("decode policy pack archive: %w", err)
	}
	return archive, archive.verify()
}

func (a PolicyPackArchive) verify() error {
	if a.Format != policyPackFormat {
		return fmt.Errorf("unsupported policy pack archive format: got %q, want %q", a.Format, policyPackFormat)
	}
	if a.Track != domain.TrackPolicyPack {
		return fmt.Errorf("invalid policy pack archive track: got %q, want %q", a.Track, domain.TrackPolicyPack)
	}
	if a.Version < 1 || (a.ParentVer != nil && (*a.ParentVer < 1 || *a.ParentVer >= a.Version)) {
		return errors.New("invalid policy pack archive version or parent version")
	}
	compact, err := json.Marshal(a.Content)
	if err != nil || compact[0] != '{' {
		return errors.New("policy pack archive content must be a JSON object")
	}
	if domain.SHA256Hex(compact) != a.SHA256 {
		return errors.New("policy pack archive sha256 mismatch")
	}
	return nil
}

// Delta returns the ordinary proposal diff against the destination's current
// pack. The archive's recorded diff describes its source lineage.
func (a PolicyPackArchive) Delta(current domain.PolicyPackPayload) (*domain.PolicyDiff, error) {
	var recorded domain.PolicyDiff
	if err := json.Unmarshal(a.Diff, &recorded); err != nil {
		return nil, fmt.Errorf("decode source policy diff: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(a.Content, &fields); err != nil {
		return nil, err
	}
	var thresholdFields map[string]json.RawMessage
	if raw, ok := fields["thresholds"]; ok {
		if err := json.Unmarshal(raw, &thresholdFields); err != nil {
			return nil, fmt.Errorf("decode policy pack thresholds: %w", err)
		}
	}
	content := a.Content
	if _, ok := thresholdFields["spot_check_rate"]; ok { // removed; an older pack still imports
		delete(thresholdFields, "spot_check_rate")
		var err error
		if fields["thresholds"], err = json.Marshal(thresholdFields); err != nil {
			return nil, err
		}
		if content, err = json.Marshal(fields); err != nil {
			return nil, err
		}
	}
	targets := slices.Clone(recorded.TargetFields)
	targets = append(targets, slices.Sorted(maps.Keys(fields))...)
	targets = append(targets, slices.Sorted(maps.Keys(thresholdFields))...)
	// The pack is external input even when the importing operator is human.
	if err := (&manager{}).ValidateForbiddenZone(kernelPrincipal, domain.PolicyDiff{TargetFields: targets}); err != nil {
		return nil, err
	}
	var next domain.PolicyPackPayload
	if err := domain.DecodeJSON(content, &next, domain.RejectUnknownFields); err != nil {
		return nil, fmt.Errorf("decode policy pack content: %w", err)
	}

	var diff domain.PolicyDiff
	templates := make(map[domain.RunRole]string)
	for role, template := range next.BriefTemplates {
		if current.BriefTemplates[role] != template {
			templates[role] = template
		}
	}
	for role := range current.BriefTemplates {
		if _, ok := next.BriefTemplates[role]; !ok {
			templates[role] = ""
		}
	}
	if len(templates) > 0 {
		diff.BriefTemplates = templates
	}
	diff.RemoveVerifierIDs, diff.AddVerifierScripts = policyItemDelta(current.VerifierScripts, next.VerifierScripts, func(v domain.VerifierScript) domain.ID { return v.ID })
	diff.RemoveAntiPatternIDs, diff.AddAntiPatterns = policyItemDelta(current.AntiPatterns, next.AntiPatterns, func(a domain.AntiPattern) domain.ID { return a.ID })
	diff.RemoveGlobalRuleIDs, diff.AddGlobalRules = policyItemDelta(current.GlobalRules, next.GlobalRules, func(r domain.GlobalRule) domain.ID { return r.ID })
	diff.RemoveLensIDs, diff.UpsertLenses = policyLensDelta(current, next)
	var err error
	diff.Thresholds, err = policyThresholdDelta(current.Thresholds, next.Thresholds)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(current.Autonomy, next.Autonomy) {
		diff.Autonomy = &next.Autonomy
	}
	if reflect.DeepEqual(diff, domain.PolicyDiff{}) {
		return nil, nil
	}
	diff.TargetFields = recorded.TargetFields
	diff.Reason = recorded.Reason
	return &diff, nil
}

func policyItemDelta[T any](current, next []T, id func(T) domain.ID) (removed []domain.ID, upserts []T) {
	previous := make(map[domain.ID]T, len(current))
	for _, item := range current {
		previous[id(item)] = item
	}
	for _, item := range next {
		key := id(item)
		if old, ok := previous[key]; !ok || !policyItemEqual(old, item) {
			upserts = append(upserts, item)
		}
		delete(previous, key)
	}
	return slices.Sorted(maps.Keys(previous)), upserts
}

// policyItemEqual ignores proposal lineage. Promotion stamps SourceProposalID
// on the destination, so a later import of the same archive must not see that
// stamp as a content change.
func policyItemEqual(current, next any) bool {
	switch cur := current.(type) {
	case domain.VerifierScript:
		nxt := next.(domain.VerifierScript)
		cur.SourceProposalID, nxt.SourceProposalID = nil, nil
		cur.AddedAt, nxt.AddedAt = time.Time{}, time.Time{}
		return reflect.DeepEqual(cur, nxt)
	case domain.AntiPattern:
		nxt := next.(domain.AntiPattern)
		cur.SourceProposalID, nxt.SourceProposalID = nil, nil
		return reflect.DeepEqual(cur, nxt)
	case domain.GlobalRule:
		nxt := next.(domain.GlobalRule)
		cur.SourceProposalID, nxt.SourceProposalID = nil, nil
		cur.AuthorRuntime, nxt.AuthorRuntime = "", ""
		return reflect.DeepEqual(cur, nxt)
	default:
		return reflect.DeepEqual(current, next)
	}
}

func policyLensDelta(current, next domain.PolicyPackPayload) ([]domain.ID, []domain.Lens) {
	lensID := func(l domain.Lens) domain.ID { return l.ID }
	removedReview, addedReview := policyItemDelta(current.ReviewLenses, next.ReviewLenses, lensID)
	removedAudit, addedAudit := policyItemDelta(current.AuditLenses, next.AuditLenses, lensID)
	// The ordinary diff removes a lens ID from both lists. Restore a retained
	// lens if a lens of the other kind shared its ID.
	for _, lens := range next.ReviewLenses {
		if slices.Contains(removedAudit, lens.ID) && !slices.ContainsFunc(addedReview, func(l domain.Lens) bool { return l.ID == lens.ID }) {
			addedReview = append(addedReview, lens)
		}
	}
	for _, lens := range next.AuditLenses {
		if slices.Contains(removedReview, lens.ID) && !slices.ContainsFunc(addedAudit, func(l domain.Lens) bool { return l.ID == lens.ID }) {
			addedAudit = append(addedAudit, lens)
		}
	}
	return append(removedReview, removedAudit...), append(addedReview, addedAudit...)
}

func policyThresholdDelta(current, next domain.PolicyThresholds) (*domain.PolicyThresholds, error) {
	if current == next {
		return nil, nil
	}
	fields := func(th domain.PolicyThresholds) (map[string]json.RawMessage, error) {
		var result map[string]json.RawMessage
		encoded, err := json.Marshal(th)
		if err != nil {
			return nil, err
		}
		err = json.Unmarshal(encoded, &result)
		return result, err
	}
	old, err := fields(current)
	if err != nil {
		return nil, err
	}
	changed, err := fields(next)
	if err != nil {
		return nil, err
	}
	for _, key := range slices.Sorted(maps.Keys(old)) {
		if _, ok := changed[key]; !ok {
			return nil, fmt.Errorf("policy diffs cannot unset threshold %s", key)
		}
	}
	maps.DeleteFunc(changed, func(key string, value json.RawMessage) bool { return bytes.Equal(old[key], value) })
	encoded, err := json.Marshal(changed)
	if err != nil {
		return nil, err
	}
	var delta domain.PolicyThresholds
	err = json.Unmarshal(encoded, &delta)
	return &delta, err
}
