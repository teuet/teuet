package merge

import (
	"slices"

	"github.com/teuet/teuet/internal/domain"
)

// planner batches ready deliveries in caller order and splits a failed batch in half (SPEC §4.9).
// It does not sort: dispatch order is the caller's priority. It has no clock and no I/O (K2).
type planner struct{}

// PlanBatches groups candidates that can publish onto targetRef.
// maxBatch is clamped to 1..DefaultBatchSize; a non-positive value uses DefaultBatchSize.
// A fleet/* target, an unsafe ref, a non-fleet source branch, a duplicate dossier, or a
// candidate aimed at a different target produces no batch entry. Returned slices are copies.
func (planner) PlanBatches(repoID domain.ID, targetRef string, candidates []Candidate, maxBatch int) []Batch {
	if IsFleetBranch(targetRef) || !validRef(targetRef) {
		return nil
	}
	limit := maxBatch
	if limit <= 0 || limit > DefaultBatchSize {
		limit = DefaultBatchSize
	}
	ready := make([]Candidate, 0, len(candidates))
	seen := make(map[domain.ID]struct{}, len(candidates))
	for _, c := range candidates {
		if !acceptableSource(c) {
			continue
		}
		if c.TargetRef != "" && c.TargetRef != targetRef {
			continue
		}
		if _, ok := seen[c.DossierID]; ok {
			continue
		}
		seen[c.DossierID] = struct{}{}
		c.TargetRef = targetRef
		ready = append(ready, c)
	}
	if len(ready) == 0 {
		return nil
	}
	batches := make([]Batch, 0, (len(ready)+limit-1)/limit)
	for chunk := range slices.Chunk(ready, limit) {
		batches = append(batches, Batch{RepoID: repoID, TargetRef: targetRef, Candidates: chunk})
	}
	return batches
}

// Bisect splits failed into the prefix [:n/2] and the suffix [n/2:].
// A one-candidate batch yields an empty left half and a right half equal to the input.
// Both halves keep the same repository and target. Candidate slices are copies.
func (planner) Bisect(failed Batch) (left Batch, right Batch) {
	mid := len(failed.Candidates) / 2
	left, right = failed, failed
	left.Candidates = append([]Candidate(nil), failed.Candidates[:mid]...)
	right.Candidates = append([]Candidate(nil), failed.Candidates[mid:]...)
	return left, right
}

func acceptableSource(c Candidate) bool {
	return c.DossierID != "" && domain.ValidOID(c.CommitOID) && validRef(c.Branch) && IsFleetBranch(c.Branch)
}
