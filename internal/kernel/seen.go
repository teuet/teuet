package kernel

import (
	"errors"
	"slices"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// whyReviewStays says why v does not replace the review of d's current delivery (SPEC §4.4), or ""
// when it does. A fact that is missing keeps the review.
func (c command) whyReviewStays(d domain.Dossier, v domain.Verdict, review dispatch.DeliveryReviewStatus) (string, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || v.ArtifactSHA256 != d.Delivery.ArtifactSHA256 {
		return "it is not about the current delivery", nil
	}
	if review.ExplicitRejection {
		return "a review asked for changes", nil
	}
	if accepts, err := c.verdictGrantsAcceptance(v, d); err != nil || !accepts {
		return "no acceptance grant of the owner covers it", err
	}
	required := slices.DeleteFunc(slices.Clone(d.Intent.Acceptance), func(check domain.Check) bool { return !check.Required })
	if len(required) == 0 || slices.ContainsFunc(required, func(check domain.Check) bool {
		return check.Kind != domain.CheckReview && !check.Kind.IsCommand()
	}) {
		return "a person has to approve this item", nil
	}
	if d.Operation() != "" {
		return "the item is an operation on " + d.Operation(), nil
	}
	if why, err := c.whyNotAWorkers(d); err != nil || why != "" {
		return why, err
	}
	return dispatch.NotOnlyReport(c.ctx, c.tx, d)
}

// whyNotAWorkers says why the current delivery may be the acting supervisor's own work, or "" when
// L0's own records show that a node started the worker run and that its session is another one.
func (c command) whyNotAWorkers(d domain.Dossier) (string, error) {
	own, err := c.ownDelivery(d)
	if err != nil {
		return "", err
	}
	links, err := c.tx.ArtifactLinks(c.ctx, d.ID)
	if err != nil {
		return "", err
	}
	var sessions []string
	started := true
	for _, link := range links {
		if link.IntentRev != d.Intent.Rev || link.ArtifactSHA256 != d.Delivery.ArtifactSHA256 || link.RunID == nil {
			continue
		}
		run, err := c.tx.Run(c.ctx, *link.RunID)
		if err != nil {
			return "", err
		}
		if run.Role == domain.RunWorker {
			sessions = append(sessions, run.SessionID)
			byNode, err := c.startedByNode(run.ID)
			if err != nil {
				return "", err
			}
			started = started && byNode
		}
	}
	if own || len(sessions) == 0 {
		return "no worker run delivered it", nil
	}
	if slices.Contains(sessions, "") {
		return "the run that delivered it names no session, so it may be the supervisor's own", nil
	}
	hosted, err := c.tx.HostedL3Heartbeat(c.ctx, c.actor.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}, EntityID: &c.actor.ID})
	if err != nil {
		return "", err
	}
	if slices.Contains(sessions, hosted.SessionID) || slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return row.Detail.HostedTokenUsage != nil && slices.Contains(sessions, row.Detail.HostedTokenUsage.Session)
	}) {
		return "the supervisor's own session wrote it", nil
	}
	if !started {
		return "its author could not be established, because no record shows that a node started the run that delivered it", nil
	}
	return "", nil
}

// startedByNode reports whether the lease of the run records that the node's own process pulled it.
// The session name in a receipt is only what its sender says.
func (c command) startedByNode(runID domain.ID) (bool, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunLeased}, EntityID: &runID})
	if err != nil || len(rows) == 0 {
		return false, err
	}
	return slices.ContainsFunc(rows[len(rows)-1].Detail.Changes, func(change domain.FieldChange) bool {
		return change.Field == domain.NodeProcessField
	}), nil
}

// replacesReview reports whether v, about to be recorded, is an approval that stands for the review
// that d's delivery still owes.
func (c command) replacesReview(d domain.Dossier, v domain.Verdict) (bool, error) {
	if v.Provenance != domain.VerdictL3Delegated || v.Decision != domain.DecisionApprove {
		return false, nil
	}
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil || review.Cleared {
		return false, err
	}
	why, err := c.whyReviewStays(d, v, review)
	return why == "" && err == nil, err
}

// withdrawReviews ends the reviews and audits of d that wait or run, once a supervisor's approval
// replaced them.
func (c command) withdrawReviews(d domain.Dossier) error {
	return c.revokeRunsWhere(d.ID, dispatch.SeenByL3Code, func(run domain.Run) bool {
		return run.IntentRev != d.Intent.Rev || run.CommentReview() || !run.Kind.In(domain.KindItem, domain.KindAudit) ||
			run.Role != domain.RunReviewer && run.Role != domain.RunAuditor
	})
}

// openAfterApproval is openReason, and for a supervisor's approval also why the review stays.
func (c command) openAfterApproval(d domain.Dossier, v domain.Verdict) (string, error) {
	open, err := c.openReason(d)
	if err != nil || open == "" || v.Provenance != domain.VerdictL3Delegated {
		return open, err
	}
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil || review.Cleared {
		return open, err
	}
	why, err := c.whyReviewStays(d, v, review)
	if err != nil || why == "" {
		return open, err
	}
	return open + "; this approval does not replace the review: " + why, nil
}
