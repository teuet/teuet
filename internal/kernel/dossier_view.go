package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// stageOrder ranks pipeline stages for deterministic DossierView.StageArtifacts output (SPEC
// §1.3 K2, §14.1): Requirement/Design before Work, the six core stages in pipeline order,
// Feedback last.
var stageOrder = map[domain.PipelineStage]int{
	domain.StageRequirement: 0, domain.StageDesign: 1, domain.StageWork: 2, domain.StageVerify: 3,
	domain.StageReview: 4, domain.StageAudit: 5, domain.StageMerge: 6, domain.StageConfirm: 7, domain.StageFeedback: 8,
}

// groupStageArtifacts computes each run's CAS artifacts under its pipeline stage (SPEC §1.3 K4,
// §14.1), reusing runStage's role -> stage mapping (node_retire.go) so the detail panel never
// derives that binding itself. A link with no run (item-level evidence, not one run's output) or
// whose artifact row is not yet replicated contributes to no group. Groups are ordered by stage,
// then run ID; artifacts within a group keep the caller's (sha256-sorted) order.
func groupStageArtifacts(runs []domain.Run, links []domain.ArtifactLink, artifacts []domain.Artifact) []domain.StageArtifactGroup {
	byHash := make(map[domain.Hash]domain.Artifact, len(artifacts))
	for _, a := range artifacts {
		byHash[a.SHA256] = a
	}
	roleByRun := make(map[domain.ID]domain.RunRole, len(runs))
	for _, r := range runs {
		roleByRun[r.ID] = r.Role
	}
	type key struct {
		stage domain.PipelineStage
		run   domain.ID
	}
	var order []key
	byKey := map[key][]domain.Artifact{}
	seen := map[key]map[domain.Hash]bool{}
	for _, link := range links {
		if link.RunID == nil {
			continue
		}
		a, ok := byHash[link.ArtifactSHA256]
		if !ok {
			continue
		}
		role, ok := roleByRun[*link.RunID]
		if !ok {
			continue
		}
		k := key{stage: runStage(role), run: *link.RunID}
		if seen[k] == nil {
			seen[k] = map[domain.Hash]bool{}
			order = append(order, k)
		}
		if seen[k][a.SHA256] {
			continue
		}
		seen[k][a.SHA256] = true
		byKey[k] = append(byKey[k], a)
	}
	slices.SortFunc(order, func(a, b key) int {
		if d := stageOrder[a.stage] - stageOrder[b.stage]; d != 0 {
			return d
		}
		return cmp.Compare(a.run, b.run)
	})
	groups := make([]domain.StageArtifactGroup, 0, len(order))
	for _, k := range order {
		groups = append(groups, domain.StageArtifactGroup{Stage: k.stage, RunID: k.run, Artifacts: byKey[k]})
	}
	return groups
}

// currentProbes selects the latest receipt per check for the current delivery.
// Published checkout evidence takes precedence for probes that acceptance runs after merge.
func currentProbes(ctx context.Context, r store.Reader, d domain.Dossier, probes []domain.ProbeResult, rows []domain.AuditRow) ([]domain.ProbeResult, error) {
	if len(probes) == 0 || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil, nil
	}
	published, sameTree, err := publishedProbeBasis(ctx, r, d)
	if err != nil {
		return nil, err
	}
	kinds := make(map[domain.ID]domain.CheckKind, len(d.Intent.Acceptance))
	for _, c := range d.Intent.Acceptance {
		kinds[c.ID] = c.Kind
	}
	eligible := make(map[domain.ID]domain.ProbeResult)
	for _, p := range probes {
		if p.IntentRev != d.Intent.Rev || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 {
			continue
		}
		postMerge := kinds[p.CheckID] == domain.CheckProbe && published != nil && !sameTree
		if published[p.RunID] == postMerge {
			eligible[p.ID] = p
		}
	}
	if len(eligible) == 0 {
		return nil, nil
	}
	if rows == nil {
		rows, err = r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
		if err != nil {
			return nil, err
		}
	}
	latest := map[domain.ID]domain.ProbeResult{}
	for _, row := range rows {
		if p, ok := eligible[row.EntityID]; row.Kind == domain.EventProbeRecorded && ok {
			latest[p.CheckID] = p
		}
	}
	out := make([]domain.ProbeResult, 0, len(latest))
	for _, p := range latest {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b domain.ProbeResult) int { return cmp.Compare(a.CheckID, b.CheckID) })
	return out, nil
}

// auditTestedCommit returns the commit recorded on a probe result's audit event, or "".
func auditTestedCommit(row domain.AuditRow) string {
	for _, change := range row.Detail.Changes {
		var oid string
		if change.Field == domain.TestedCommitField && json.Unmarshal(change.After, &oid) == nil {
			return oid
		}
	}
	return ""
}

// probeCommits extracts the recorded checkout and merge evidence of each probe.
func probeCommits(rows []domain.AuditRow) (map[domain.ID]string, map[domain.ID]domain.ProbeMerge) {
	commits := map[domain.ID]string{}
	merges := map[domain.ID]domain.ProbeMerge{}
	for _, row := range rows {
		if row.Kind != domain.EventProbeRecorded {
			continue
		}
		if oid := auditTestedCommit(row); oid != "" {
			commits[row.EntityID] = oid
		}
		for _, change := range row.Detail.Changes {
			var m domain.ProbeMerge
			if change.Field == domain.ProbeMergeField && json.Unmarshal(change.After, &m) == nil {
				merges[row.EntityID] = m
			}
		}
	}
	return commits, merges
}

func compareProbeRecency(a, b domain.ProbeResult) int {
	return cmp.Or(a.RecordedAt.Compare(b.RecordedAt), cmp.Compare(a.ID, b.ID))
}

func publishedProbeBasis(ctx context.Context, r store.Reader, d domain.Dossier) (map[domain.ID]bool, bool, error) {
	published, err := dispatch.PublishedVerifierRuns(ctx, r, d)
	// Keep using published evidence once a verifier has been leased for it.
	if err != nil || published == nil || len(published) > 0 {
		return published, false, err
	}
	matches, err := dispatch.DeliveryRuns(ctx, r, d)
	if err != nil {
		return nil, false, err
	}
	same, err := dispatch.SamePublishedTree(ctx, r, d, matches)
	return published, same, err
}
