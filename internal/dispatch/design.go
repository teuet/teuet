package dispatch

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	// DesignReviewRequestLine is the standalone final line a worker writes to end a
	// design-only run and request one design review.
	DesignReviewRequestLine = "Design-Review: request"
	designTextMarker        = "\n[design-artifact-text]\n"
)

// DesignStatus is the derived state of the optional design step for a dossier's
// current intent revision (no stored stage, no new state, no new object).
type DesignStatus struct {
	Required       bool
	Delivered      bool
	PriorWorkerRun bool
	Artifact       domain.Hash
	WorkerRunID    domain.ID
	Verdict        *domain.Verdict
}

// AwaitingDesign reports whether the current goal revision asked for a design
// before code and none has been recorded yet.
func (s DesignStatus) AwaitingDesign() bool {
	return !s.Delivered && s.Required && s.Artifact == ""
}

// AwaitingReview reports whether a design artifact is waiting for its one review.
func (s DesignStatus) AwaitingReview() bool {
	return !s.Delivered && s.Artifact != "" && s.Verdict == nil
}

// GoalWrong reports whether the design review found that the goal itself is wrong
// or contradicts itself.
func (s DesignStatus) GoalWrong() bool {
	return !s.Delivered && s.Artifact != "" && s.Verdict != nil && s.Verdict.Decision == domain.DecisionModify
}

// ReadyForCode reports whether the design has been reviewed (approved or changes
// requested) and the worker should now write the code.
func (s DesignStatus) ReadyForCode() bool {
	return !s.Delivered && s.Artifact != "" && s.Verdict != nil &&
		(s.Verdict.Decision == domain.DecisionApprove || s.Verdict.Decision == domain.DecisionReject)
}

// CanWorkerChooseDesign reports whether a worker may end this run with a design
// artifact and no commit to trigger the one design review for this goal revision.
func (s DesignStatus) CanWorkerChooseDesign() bool {
	return !s.Delivered && s.Artifact == "" && !s.PriorWorkerRun
}

// DesignState derives the design status for d's current intent revision from its
// linked design artifacts and agent verdicts.
func DesignState(ctx context.Context, r store.Reader, d domain.Dossier) (DesignStatus, error) {
	status := DesignStatus{
		Required:  d.Intent.DesignFirst,
		Delivered: d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev,
	}
	runs, err := r.Runs(ctx, &d.ID)
	if err != nil {
		return DesignStatus{}, err
	}
	var firstWorker *domain.Run
	for i := range runs {
		rn := &runs[i]
		if rn.Role != domain.RunWorker || rn.IntentRev != d.Intent.Rev || rn.ShadowProposalID != nil {
			continue
		}
		if rn.EndedAt != nil {
			status.PriorWorkerRun = true
		}
		if firstWorker == nil || rn.StartedAt.Before(firstWorker.StartedAt) || (rn.StartedAt.Equal(firstWorker.StartedAt) && rn.ID < firstWorker.ID) {
			firstWorker = rn
		}
	}
	links, err := r.ArtifactLinks(ctx, d.ID)
	if err != nil {
		return DesignStatus{}, err
	}
	var designLinks []domain.ArtifactLink
	for _, l := range links {
		if l.IntentRev != d.Intent.Rev || l.RunID == nil {
			continue
		}
		if !d.Intent.DesignFirst && (firstWorker == nil || *l.RunID != firstWorker.ID) {
			continue
		}
		art, err := r.Artifact(ctx, l.ArtifactSHA256)
		if err != nil || art.Type != domain.ArtifactDesign {
			continue
		}
		designLinks = append(designLinks, l)
	}
	if len(designLinks) == 0 {
		return status, nil
	}
	slices.SortFunc(designLinks, func(a, b domain.ArtifactLink) int {
		return cmp.Or(a.LinkedAt.Compare(b.LinkedAt), cmp.Compare(a.ID, b.ID))
	})
	first := designLinks[0]
	status.Artifact = first.ArtifactSHA256
	status.WorkerRunID = *first.RunID

	verdicts, err := r.Verdicts(ctx, d.ID)
	if err != nil {
		return DesignStatus{}, err
	}
	for i := range verdicts {
		v := &verdicts[i]
		if v.IntentRev == d.Intent.Rev && v.ArtifactSHA256 == status.Artifact &&
			v.Provenance == domain.VerdictAgent && v.DeniedAt == nil {
			if status.Verdict == nil || v.CreatedAt.After(status.Verdict.CreatedAt) {
				cp := *v
				status.Verdict = &cp
			}
		}
	}
	return status, nil
}

// DesignContinueDelta builds the resume delta sent to the worker after design review.
func DesignContinueDelta(rev domain.Revision, decision domain.Decision, reason string) string {
	if decision == domain.DecisionReject {
		return fmt.Sprintf("Intent rev %d\nDesign review requested changes:\n%s\nWork these changes into the implementation and commit the result. Do not submit another design.", rev, strings.TrimSpace(reason))
	}
	return fmt.Sprintf("Intent rev %d\nDesign review approved. Implement the design and commit the result.", rev)
}

// InjectDesignText replaces the design text placeholder in a rendered brief with
// the redacted design artifact text (bounded to 16 KiB).
func InjectDesignText(brief, text string) string {
	if !strings.Contains(brief, designTextMarker) {
		return brief
	}
	body := strings.TrimSpace(text)
	const maxDesignBytes = 16 << 10
	if len(body) > maxDesignBytes {
		body = cut(body, maxDesignBytes, "\n...(truncated)")
	}
	return strings.ReplaceAll(brief, designTextMarker, "\n"+body+"\n")
}
