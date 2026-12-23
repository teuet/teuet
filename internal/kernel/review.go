package kernel

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// recordReviewDisposition runs inside the receipt transaction after the evidence is linked.
func (c command) recordReviewDisposition(d domain.Dossier, run domain.Run, r ReviewDisposition, evidence receiptEvidence) (recorded bool, isDesign bool, err error) {
	design, derr := dispatch.DesignState(c.ctx, c.tx, d)
	if derr != nil {
		return false, false, derr
	}
	if design.AwaitingReview() && d.State == domain.DossierRunning && r.ArtifactSHA256 == design.Artifact {
		isDesign = true
		if run.IntentRev != d.Intent.Rev ||
			(r.Decision != domain.DecisionApprove && r.Decision != domain.DecisionReject && r.Decision != domain.DecisionModify) {
			return false, true, nil
		}
	} else if d.Delivery == nil || d.State != domain.DossierDelivered ||
		r.ArtifactSHA256 != d.Delivery.ArtifactSHA256 ||
		(r.Decision != domain.DecisionApprove && r.Decision != domain.DecisionReject) {
		return false, false, nil
	}
	var reviewEvidence []domain.Hash
	for _, hash := range evidence.hashes {
		switch evidence.artifacts[hash].Type {
		case domain.ArtifactLog, domain.ArtifactReview:
			if hash != r.ArtifactSHA256 && evidence.artifacts[hash].Size > 0 {
				reviewEvidence = append(reviewEvidence, hash)
			}
		}
	}
	if len(reviewEvidence) == 0 {
		return false, isDesign, nil
	}
	if !isDesign {
		matches, err := dispatch.PinnedDeliveryRuns(c.ctx, c.tx, d)
		if err != nil || !matches[run.ID] {
			return false, false, err
		}
		if run.CommentReview() {
			ok, err := c.judgeComments(d, run, r)
			return ok, false, err
		}
	}
	v := domain.Verdict{
		ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: run.IntentRev, ArtifactSHA256: r.ArtifactSHA256,
		Decision: r.Decision, Provenance: domain.VerdictAgent,
		Principal:      domain.Principal{Kind: domain.PrincipalRun, ID: run.ID},
		IdempotencyKey: dispatch.ReviewDispositionKey(run), Unsolicited: true, CreatedAt: c.at,
	}
	if r.Decision == domain.DecisionReject || r.Decision == domain.DecisionModify {
		v.Reason = redact(cmp.Or(r.Reason, r.Conclusion))
		if r.Decision == domain.DecisionReject {
			if sev, scenario := primaryReviewFinding(r.Findings); sev != "" {
				v.Severity = &sev
				v.ProductionScenario = redact(scenario)
			}
		}
	}
	ev := c.event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID)
	ev.Detail.ReasonCode = dispatch.ReviewDispositionCode
	ev.Detail.RelatedIDs = []domain.ID{run.ID}
	ev.Detail.ArtifactHashes = append([]domain.Hash{v.ArtifactSHA256}, reviewEvidence...)
	return true, isDesign, c.tx.InsertVerdict(c.ctx, v, ev)
}

func (c command) escalateDesignGoalWrong(d domain.Dossier, reason string) error {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked || d.WaitingOn == domain.WaitL3 {
		return nil
	}
	ev := c.event(domain.EventL3Escalated, domain.EntityDossier, d.ID, &d.ID)
	ev.Actor = l0
	ev.Detail.ReasonCode = "design_goal_wrong"
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return err
	}
	if _, err := c.setWaiting(d, domain.WaitL3, "design_goal_wrong"); err != nil {
		return err
	}
	question := fmt.Sprintf("Design review found the goal wrong or contradictory for %q.", d.Intent.Goal)
	if msg := strings.TrimSpace(reason); msg != "" {
		question = fmt.Sprintf("%s Finding: %s", question, msg)
	}
	return c.openHoldAsk(d, domain.EscalateIntentAskPrefix+string(d.ID), question, "retry", "cancel")
}

func (c command) continueAfterDesignReview(d domain.Dossier, workerRunID domain.ID, decision domain.Decision, reason string) error {
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	req := dispatch.EnqueueRequest{
		DossierID:  d.ID,
		Role:       domain.RunWorker,
		Provenance: domain.RunFromScheduled,
		Pools:      pools,
		Now:        c.at,
	}
	if workerRunID != "" {
		if prior, err := c.tx.Run(c.ctx, workerRunID); err == nil && prior.NodeID != "" {
			req.ResumeSessionID, req.ResumeNodeID, req.ResumeRunID = prior.SessionID, prior.NodeID, prior.ID
			req.ResumeBriefDelta = dispatch.DesignContinueDelta(d.Intent.Rev, decision, reason)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	_, err = c.enqueueRun(&d, req)
	return err
}

func (c command) retryOrEscalateDesignReview(d domain.Dossier) error {
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	failed := 0
	for _, r := range runs {
		if r.Role == domain.RunReviewer && r.IntentRev == d.Intent.Rev && r.ShadowProposalID == nil &&
			r.Outcome != nil && *r.Outcome == domain.RunFailed && (r.ErrorClass == "" || r.ErrorClass == "failure") {
			failed++
		}
	}
	if failed >= 2 {
		return c.escalateDesignGoalWrong(d, "design review failed twice without a conclusion")
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	_, err = c.tryEnqueue(d, domain.RunReviewer, nil, domain.RunFromScheduled, pools)
	return err
}

func primaryReviewFinding(findings []ReviewFinding) (domain.Severity, string) {
	order := []domain.Severity{domain.SeverityP0, domain.SeverityP1, domain.SeverityP2, domain.SeverityP3}
	best, scenario := len(order), ""
	for _, f := range findings {
		if r := slices.Index(order, f.Severity); r >= 0 && (r < best || (r == best && scenario == "")) {
			best, scenario = r, strings.TrimSpace(f.Scenario)
		}
	}
	if best == len(order) {
		return "", ""
	}
	return order[best], scenario
}
