package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// sampleReviewPools excludes every vendor with a succeeded worker run on the item.
func sampleReviewPools(ctx context.Context, tx store.Reader, runs []domain.Run, pools []domain.PoolSnapshot) ([]domain.PoolSnapshot, error) {
	workers := make(map[string]bool)
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.Outcome == nil || *run.Outcome != domain.RunSucceeded {
			continue
		}
		pool, err := reviewRunPool(ctx, tx, run)
		if err != nil {
			return nil, err
		}
		if vendor := domain.PoolVendor(pool); vendor != "" {
			workers[vendor] = true
		}
	}
	var eligible []domain.PoolSnapshot
	for _, pool := range pools {
		if !workers[domain.PoolVendor(pool)] {
			eligible = append(eligible, pool)
		}
	}
	return eligible, nil
}

// sampleReviewAfter is when the next sample review of an item may be queued. The weekly draw
// pauses six hours after any. Under a rate of its key result only a review that keeps ending
// without a result on this goal revision is held back.
func sampleReviewAfter(runs []domain.Run, rev domain.Revision, kr domain.KeyResult) time.Time {
	var last time.Time
	ended := 0
	for _, run := range runs {
		if run.Kind != domain.KindSample || run.EndedAt == nil || kr.Recheck != "" && run.IntentRev != rev {
			continue
		}
		ended++
		if run.EndedAt.After(last) {
			last = *run.EndedAt
		}
	}
	if kr.Recheck != "" {
		return last.Add(sessionlessBackoff(ended))
	}
	return last.Add(6 * time.Hour)
}

func sampleApproverPool(ctx context.Context, tx store.Reader, review DeliveryReviewStatus) (domain.PoolSnapshot, error) {
	var latest domain.Run
	for _, run := range review.Runs {
		if !slices.Contains(review.Approvers, run.ID) {
			continue
		}
		if latest.EndedAt == nil || run.EndedAt.After(*latest.EndedAt) ||
			run.EndedAt.Equal(*latest.EndedAt) && run.ID > latest.ID {
			latest = run
		}
	}
	if latest.ID == "" {
		return domain.PoolSnapshot{}, nil
	}
	return reviewRunPool(ctx, tx, latest)
}

func reviewRunPool(ctx context.Context, tx store.Reader, run domain.Run) (domain.PoolSnapshot, error) {
	pool, err := tx.Pool(ctx, run.PoolID)
	if errors.Is(err, store.ErrNotFound) {
		return domain.PoolSnapshot{Runtime: run.Runtime}, nil
	}
	return pool, err
}

// sampleReviewBrief is the brief of a sample review run: the goal, the acceptance checks, the
// changed files and the review rules, and nothing of the item's history. It does not say that
// the review is a sample.
func (s *scheduler) sampleReviewBrief(ctx context.Context, tx store.Reader, d domain.Dossier, run domain.Run, baseRefs map[domain.ID]string, changed []string, knownText string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Policy: %s | Router: %s | Role: %s\n", run.PolicyPackVer, run.RouterStateVer, run.Role)
	if knownText != "" {
		b.WriteString(knownText)
	}
	fmt.Fprintf(&b, "Dossier: %s (intent rev %d)\n", d.ID, d.Intent.Rev)
	fmt.Fprintf(&b, "Goal: %s\n", d.Intent.Goal)
	for _, id := range slices.Sorted(maps.Keys(baseRefs)) {
		fmt.Fprintf(&b, "Merge target %s: %s\n", id, baseRefs[id])
	}
	note, err := reviewCheckoutNote(ctx, tx, d, baseRefs)
	if err != nil {
		return "", err
	}
	b.WriteString(note + " Because the delivery may be much older than the target, compare with git show <merge target>:<path>.\n")
	if len(changed) > 0 {
		b.WriteString("Changed files in this delivery:\n")
		for _, p := range changed {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	if len(d.Intent.Acceptance) > 0 {
		b.WriteString("Acceptance checks:\n")
		for _, chk := range d.Intent.Acceptance {
			label := "optional"
			if chk.Required {
				label = "required"
			}
			fmt.Fprintf(&b, "- [%s] %s (%s): %s\n", label, chk.ID, chk.Kind, chk.Spec)
		}
	}
	if s.genome != nil {
		bc, err := s.genome.BriefContext(ctx, tx, run.PolicyPackVer, run.Role, d.Tags)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		bc = bc.ForItem(d.ID)
		if bc.Template != "" {
			fmt.Fprintf(&b, "Role instructions:\n%s\n", bc.Template)
		}
		for _, rule := range bc.GlobalRules {
			fmt.Fprintf(&b, "Rule: %s\n", rule.Text)
		}
		for _, lens := range bc.Lenses {
			fmt.Fprintf(&b, "Lens %s: %s\n", lens.Name, lens.Prompt)
		}
	}
	b.WriteString("Your review counts as evidence only if it cites file:line locations in the files this delivery changed. " +
		"If your worktree does not contain this delivery's changes, say so explicitly and stop instead of reviewing the base.\n" +
		"Request changes only when an acceptance criterion is not met, or when normal use gives a wrong result or changes data that must not change. " +
		"Style, naming and rare edge cases are not a reason. " +
		"A request for changes must give file and line, a command or steps that show the error, and one sentence saying whether the current merge target still has it. " +
		"When requesting changes, add one standalone line before Review-Disposition: Target-Still-Has-Error: yes or Target-Still-Has-Error: no.\n" +
		reviewRealPathNote +
		"Keep your review prose and findings. End with exactly one standalone final line: " +
		"Review-Disposition: approve or Review-Disposition: request_changes (choose one).\n")
	return b.String(), nil
}
