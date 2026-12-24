package kernel

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// errReviewFacts reports a review of a delivery that has no conclusion yet.
var errReviewFacts = errors.New(domain.ReviewFactsMissing)

// recordReviewDisposition runs inside the receipt transaction after the evidence is linked. It
// keeps the delivery in evidence only when it accepts the reviewer's own repair.
func (c command) recordReviewDisposition(d domain.Dossier, run domain.Run, r ReviewDisposition, evidence *receiptEvidence) (recorded bool, isDesign bool, err error) {
	repaired := evidence.delivery
	evidence.delivery, evidence.repairRefusal = nil, "the review itself does not count"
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
	reason := cmp.Or(r.Reason, r.Conclusion)
	if !isDesign {
		var ok bool
		if r.Decision, r.Findings, ok = domain.JudgeReview(r.Decision, r.Findings); !ok {
			return false, false, errReviewFacts
		}
		for i := range r.Findings {
			f := &r.Findings[i]
			f.Location = plugin.CutMiddle(redact(f.Location), 200)
			f.Scenario = plugin.CutMiddle(redact(f.Scenario), 2000)
		}
		reason = plugin.CutMiddle(domain.BlockingText(r.Findings), 4000)
	}
	v := domain.Verdict{
		ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: run.IntentRev, ArtifactSHA256: r.ArtifactSHA256,
		Decision: r.Decision, Provenance: domain.VerdictAgent,
		Principal:      domain.Principal{Kind: domain.PrincipalRun, ID: run.ID},
		IdempotencyKey: dispatch.ReviewDispositionKey(run), Unsolicited: true, CreatedAt: c.at,
	}
	if r.Decision != domain.DecisionApprove {
		v.Reason = redact(reason)
	}
	if !isDesign {
		v.Findings = r.Findings
		held, err := c.answerClaims(d, run, r)
		if err != nil {
			return false, false, err
		}
		v.Reason = strings.TrimSpace(v.Reason + held)
		if repaired != nil {
			may, err := dispatch.MayRepair(c.ctx, c.tx, d)
			if err != nil {
				return false, false, err
			}
			evidence.repairRefusal = domain.RepairRefusal(v.Findings, r.Repair)
			switch {
			case v.Decision != domain.DecisionReject:
				evidence.repairRefusal = "nothing in the review blocks the delivery"
			case !may:
				evidence.repairRefusal = "the item allows no repair by the reviewer"
			case evidence.repairRefusal == "":
				evidence.delivery = repaired
				v.Repair = &domain.ReviewerRepair{DeliverySHA256: *repaired, Model: run.ModelName(), Files: r.Repair}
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

// continueAfterDesignReview queues the code run; the enqueue rule continues the design
// session with the review's decision (SPEC §8.7).
func (c command) continueAfterDesignReview(d domain.Dossier) error {
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	_, err = c.enqueueRun(&d, dispatch.EnqueueRequest{
		DossierID:  d.ID,
		Role:       domain.RunWorker,
		Provenance: domain.RunFromScheduled,
		Pools:      pools,
		Now:        c.at,
	})
	return err
}

func (c command) retryOrEscalateDesignReview(d domain.Dossier) error {
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	var failed []domain.ID
	for _, r := range runs {
		if r.Role == domain.RunReviewer && r.IntentRev == d.Intent.Rev && r.Kind != domain.KindShadow &&
			r.Outcome != nil && *r.Outcome == domain.RunFailed && (r.ErrorClass == "" || r.ErrorClass == "failure") {
			failed = append(failed, r.ID)
		}
	}
	if _, final := domain.WakeReviewUnfinished.CountFailures(failed, 0); final {
		return c.escalateDesignGoalWrong(d, "design review failed twice without a conclusion")
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	_, err = c.tryEnqueue(d, domain.RunReviewer, nil, domain.RunFromScheduled, pools)
	return err
}
