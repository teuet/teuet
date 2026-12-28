package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ReviewsDelivery identifies an item review of its current delivery.
func ReviewsDelivery(run domain.Run, d domain.Dossier) bool {
	return run.Role == domain.RunReviewer && run.Kind == domain.KindItem && !run.CommentReview() &&
		d.State == domain.DossierDelivered && d.Delivery != nil && d.Delivery.IntentRev == run.IntentRev &&
		run.IntentRev == d.Intent.Rev
}

// ReviewCheckWait holds a delivery review until its required command checks pass
// or only a scoped comparison blocked by a red base remains.
func ReviewCheckWait(ctx context.Context, tx store.Reader, d domain.Dossier) (waiting bool, readyAt time.Time, err error) {
	if d.State != domain.DossierDelivered || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || !d.Intent.HasRequiredCommandCheck() {
		return false, time.Time{}, nil
	}
	results, err := LatestCommandResults(ctx, tx, d, nil)
	if err != nil {
		return false, time.Time{}, err
	}
	scoped := results[domain.ScopedCheckID]
	base, err := RedScopedBase(ctx, tx, scoped)
	if err != nil {
		return false, time.Time{}, err
	}
	if scoped.Result == domain.VerificationFail || scoped.Result == domain.VerificationInconclusive && base == "" {
		return true, time.Time{}, nil
	}
	readyAt = scoped.RecordedAt
	for _, check := range d.Intent.Acceptance {
		if !check.Required || !check.Kind.IsCommand() || check.ID == domain.ScopedCheckID && base != "" {
			continue
		}
		result := results[check.ID]
		if result.Result != domain.VerificationPass {
			return true, time.Time{}, nil
		}
		if result.RecordedAt.After(readyAt) {
			readyAt = result.RecordedAt
		}
	}
	return false, readyAt, nil
}

// CheckOutputMark is replaced by the node with the location of the run's copy of the output.
func CheckOutputMark(hash domain.Hash) string { return "[output " + string(hash) + "]" }

func addReviewChecks(ctx context.Context, tx store.Reader, d domain.Dossier, ref *Reference) error {
	results, err := LatestCommandResults(ctx, tx, d, nil)
	if err != nil {
		return err
	}
	human := "awaiting human decision"
	if slices.ContainsFunc(d.Intent.Acceptance, func(c domain.Check) bool { return c.Required && c.Kind == domain.CheckHuman }) {
		verdicts, err := tx.Verdicts(ctx, d.ID)
		if err != nil {
			return err
		}
		var latest domain.Verdict
		for _, v := range verdicts {
			if v.Provenance == domain.VerdictAgent || v.DeniedAt != nil || v.IntentRev != d.Intent.Rev ||
				v.ArtifactSHA256 != d.Delivery.ArtifactSHA256 || v.CreatedAt.Before(latest.CreatedAt) ||
				v.Decision != domain.DecisionApprove && v.Decision != domain.DecisionReject {
				continue
			}
			latest = v
		}
		switch latest.Decision {
		case domain.DecisionApprove:
			human = "approval recorded"
		case domain.DecisionReject:
			human = "rejection recorded"
		}
	}
	checks := slices.DeleteFunc(slices.Clone(d.Intent.Acceptance), func(c domain.Check) bool { return !c.Required })
	if _, ok := results[domain.ScopedCheckID]; ok && !slices.ContainsFunc(checks, func(c domain.Check) bool { return c.ID == domain.ScopedCheckID }) {
		checks = append(checks, domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe})
	}
	if len(checks) == 0 {
		return nil
	}
	var scopedNote string
	if scoped, ok := results[domain.ScopedCheckID]; ok {
		rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.EntityID != scoped.ID {
				continue
			}
			for _, ch := range row.Detail.Changes {
				if ch.Field == domain.ProbeFailureField {
					_ = json.Unmarshal(ch.After, &scopedNote)
				}
			}
		}
	}
	var b strings.Builder
	b.WriteString("Checks for this delivery:\n")
	for _, check := range checks {
		result := results[check.ID]
		status, output := string(result.Result), "no output recorded"
		switch {
		case check.Kind == domain.CheckReview:
			status = "awaiting this review"
		case check.Kind == domain.CheckHuman:
			status = human
		case status == "":
			status = "pending"
		case domain.ValidDigest(result.EvidenceSHA256):
			hash := result.EvidenceSHA256
			output = CheckOutputMark(hash)
			if !slices.Contains(ref.CheckOutputs, hash) {
				ref.CheckOutputs = append(ref.CheckOutputs, hash)
			}
		}
		fmt.Fprintf(&b, "- %s: %s (%s)", quoted(string(check.ID)), status, output)
		if check.ID == domain.ScopedCheckID && scopedNote != "" {
			fmt.Fprintf(&b, "; %s", strings.Join(strings.Fields(scopedNote), " "))
		}
		b.WriteByte('\n')
	}
	b.WriteString("Use only the output files named here. Search nowhere else for check output.\n\n")
	ref.Text = b.String() + ref.Text
	return nil
}
