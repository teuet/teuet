package kernel

import (
	"cmp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// recordReviewDisposition runs inside the receipt transaction after the evidence is linked.
func (c command) recordReviewDisposition(d domain.Dossier, run domain.Run, r ReviewDisposition, evidence receiptEvidence) (bool, error) {
	if d.Delivery == nil || d.State != domain.DossierDelivered ||
		r.ArtifactSHA256 != d.Delivery.ArtifactSHA256 ||
		(r.Decision != domain.DecisionApprove && r.Decision != domain.DecisionReject) {
		return false, nil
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
		return false, nil
	}
	matches, err := dispatch.PinnedDeliveryRuns(c.ctx, c.tx, d)
	if err != nil || !matches[run.ID] {
		return false, err
	}

	if run.CommentReview() {
		return c.judgeComments(d, run, r)
	}
	v := domain.Verdict{
		ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: run.IntentRev, ArtifactSHA256: r.ArtifactSHA256,
		Decision: r.Decision, Provenance: domain.VerdictAgent,
		Principal:      domain.Principal{Kind: domain.PrincipalRun, ID: run.ID},
		IdempotencyKey: dispatch.ReviewDispositionKey(run), Unsolicited: true, CreatedAt: c.at,
	}
	if r.Decision == domain.DecisionReject {
		v.Reason = redact(cmp.Or(r.Reason, r.Conclusion))
		if sev, scenario := primaryReviewFinding(r.Findings); sev != "" {
			v.Severity = &sev
			v.ProductionScenario = redact(scenario)
		}
	}
	ev := c.event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID)
	ev.Detail.ReasonCode = dispatch.ReviewDispositionCode
	ev.Detail.RelatedIDs = []domain.ID{run.ID}
	ev.Detail.ArtifactHashes = append([]domain.Hash{v.ArtifactSHA256}, reviewEvidence...)
	return true, c.tx.InsertVerdict(c.ctx, v, ev)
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
