package kernel

import (
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// recordReviewDisposition runs inside the receipt transaction after the evidence is linked.
func (c command) recordReviewDisposition(d domain.Dossier, run domain.Run, req RunReceipt, evidence receiptEvidence) error {
	r := req.Review
	if r == nil || run.ShadowProposalID != nil || run.Role != domain.RunReviewer || req.Outcome != domain.RunSucceeded ||
		req.ErrorClass != "" || d.Delivery == nil || d.State != domain.DossierDelivered ||
		r.ArtifactSHA256 != d.Delivery.ArtifactSHA256 ||
		(r.Decision != domain.DecisionApprove && r.Decision != domain.DecisionReject) {
		return nil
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
		return nil
	}
	matches, err := dispatch.PinnedDeliveryRuns(c.ctx, c.tx, d)
	if err != nil || !matches[run.ID] {
		return err
	}

	v := domain.Verdict{
		ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: run.IntentRev, ArtifactSHA256: r.ArtifactSHA256,
		Decision: r.Decision, Provenance: domain.VerdictAgent,
		Principal:      domain.Principal{Kind: domain.PrincipalRun, ID: run.ID},
		IdempotencyKey: dispatch.ReviewDispositionKey(run), Unsolicited: true, CreatedAt: c.at,
	}
	if r.Decision == domain.DecisionReject {
		v.Reason = redact(r.Reason)
	}
	ev := c.event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID)
	ev.Detail.ReasonCode = dispatch.ReviewDispositionCode
	ev.Detail.RelatedIDs = []domain.ID{run.ID}
	ev.Detail.ArtifactHashes = append([]domain.Hash{v.ArtifactSHA256}, reviewEvidence...)
	return c.tx.InsertVerdict(c.ctx, v, ev)
}
