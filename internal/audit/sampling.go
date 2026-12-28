package audit

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// SelectBlindSamples deterministically selects 5% (min 1, max 5) of the items confirmed in the last
// complete ISO week, whether or not they had findings (SPEC §5.6). The population of a complete
// week no longer changes, so the draw does not depend on when in the week an item was confirmed.
// Items of a key result with its own rate are drawn when they close instead.
func (e *engine) SelectBlindSamples(ctx context.Context, tx store.Tx, now time.Time) ([]domain.BlindSample, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.requireIDs(); err != nil {
		return nil, err
	}
	at := domain.UTC(now)
	year, week := at.AddDate(0, 0, -7).ISOWeek()
	weekKey := fmt.Sprintf("%04d-W%02d", year, week)

	dossiers, err := tx.Dossiers(ctx)
	if err != nil {
		return nil, fmt.Errorf("audit: read dossiers for blind sampling: %w", err)
	}
	krs, err := tx.KeyResults(ctx)
	if err != nil {
		return nil, fmt.Errorf("audit: read key results for blind sampling: %w", err)
	}
	ownRate := make(map[domain.ID]bool)
	for _, kr := range krs {
		ownRate[kr.ID] = kr.Recheck != ""
	}
	var population []domain.Dossier
	byID := make(map[domain.ID]domain.Dossier)
	for _, d := range dossiers {
		if d.State != domain.DossierConfirmed || d.ConfirmedAt == nil || ownRate[d.KRID] {
			continue
		}
		if dy, dw := d.ConfirmedAt.UTC().ISOWeek(); dy == year && dw == week {
			population = append(population, d)
			byID[d.ID] = d
		}
	}
	if len(population) == 0 {
		return []domain.BlindSample{}, nil
	}
	existing, err := tx.BlindSamples(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("audit: read existing blind samples: %w", err)
	}
	drawn := 0
	alreadySampled := make(map[domain.ID]bool)
	for _, s := range existing {
		if s.WeekKey == weekKey {
			drawn++
		}
		if s.WeekKey == weekKey || s.AtClose() && s.Covers(byID[s.DossierID]) {
			alreadySampled[s.DossierID] = true
		}
	}
	target := int(math.Round(BlindSampleRate * float64(len(population))))
	needed := min(BlindSampleMax, max(1, target)) - drawn
	slices.SortFunc(population, func(a, b domain.Dossier) int {
		return cmp.Or(cmp.Compare(sampleRank(weekKey, a.ID), sampleRank(weekKey, b.ID)), cmp.Compare(a.ID, b.ID))
	})
	selected := []domain.BlindSample{}
	for _, d := range population {
		if len(selected) >= needed {
			break
		}
		if alreadySampled[d.ID] {
			continue
		}
		sample, err := e.insertSample(ctx, tx, weekKey, d.ID, at)
		if err != nil {
			return nil, err
		}
		selected = append(selected, sample)
	}
	return selected, nil
}

func (e *engine) SampleAtClose(ctx context.Context, tx store.Tx, d domain.Dossier, now time.Time) error {
	kr, err := tx.KeyResult(ctx, d.KRID)
	if err != nil {
		return fmt.Errorf("audit: read key result %s: %w", d.KRID, err)
	}
	// An item without one repository to check out has no reviewer; the counts of its key result say so.
	if kr.Recheck == "" || kr.Recheck == "0" || len(d.RepoTargets) != 1 {
		return nil
	}
	percent, err := strconv.Atoi(kr.Recheck)
	if err != nil {
		return fmt.Errorf("audit: read recheck rate of key result %s: %w", kr.ID, err)
	}
	samples, err := tx.BlindSamples(ctx, "")
	if err != nil {
		return fmt.Errorf("audit: read blind samples: %w", err)
	}
	key := domain.CloseKey(d.Intent.Rev)
	draw := 100*sampleRank(key, d.ID) < float64(percent)
	for _, s := range samples {
		if s.DossierID != d.ID {
			continue
		}
		if s.Covers(d) {
			return nil
		}
		// The repair of an item judged wrong is always checked.
		draw = draw || s.State == domain.BlindSampleMissedDrift
	}
	if draw {
		_, err = e.insertSample(ctx, tx, key, d.ID, domain.UTC(now))
	}
	return err
}

func sampleRank(key string, dossierID domain.ID) float64 {
	return hashFraction(fmt.Sprintf("%s|%s|blind-sample", key, dossierID))
}

func (e *engine) insertSample(ctx context.Context, tx store.Tx, key string, dossierID domain.ID, at time.Time) (domain.BlindSample, error) {
	sample := domain.BlindSample{
		ID: e.ids.NewID(), WeekKey: key, DossierID: dossierID,
		State: domain.BlindSampleOpen, EvidenceRefs: []string{}, SelectedAt: at,
	}
	ev := e.event(domain.EventBlindSampleSelected, domain.EntityBlindSample, sample.ID, &sample.DossierID, kernelActor, at)
	ev.Detail.BlindSampleID = &sample.ID
	ev.Detail.ReasonCode = key
	if err := tx.InsertBlindSample(ctx, sample, ev); err != nil {
		return domain.BlindSample{}, fmt.Errorf("audit: insert blind sample %s: %w", sample.ID, err)
	}
	return sample, nil
}

// ReviewBlindSample records human or cross-vendor review of a blind sample (SPEC §5.6).
// Blind-sample reviews never set ActiveCorrection=true so they are excluded from active-correction counts.
func (e *engine) ReviewBlindSample(ctx context.Context, tx store.Tx, actor domain.Principal, rev BlindSampleReview, now time.Time) (domain.BlindSample, error) {
	if err := ctx.Err(); err != nil {
		return domain.BlindSample{}, err
	}
	if err := e.requireIDs(); err != nil {
		return domain.BlindSample{}, err
	}
	if actor.ID == "" || (actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalRun) {
		return domain.BlindSample{}, fmt.Errorf("audit: blind sample review requires human or cross-vendor run actor: %w", ErrForbidden)
	}
	if rev.SampleID == "" {
		return domain.BlindSample{}, fmt.Errorf("audit: sample_id is required: %w", ErrInvalidInput)
	}
	switch rev.Result {
	case domain.BlindSampleReviewedClean:
		if rev.MissedCategory != nil {
			return domain.BlindSample{}, fmt.Errorf("audit: reviewed_clean must not set missed_category: %w", ErrInvalidInput)
		}
	case domain.BlindSampleMissedDrift:
		if rev.MissedCategory == nil || !rev.MissedCategory.Valid() {
			return domain.BlindSample{}, fmt.Errorf("audit: missed_drift requires a valid missed_category: %w", ErrInvalidInput)
		}
	default:
		return domain.BlindSample{}, fmt.Errorf("audit: unsupported blind sample review result %q: %w", rev.Result, ErrInvalidInput)
	}

	current, err := tx.BlindSample(ctx, rev.SampleID)
	if err != nil {
		return domain.BlindSample{}, fmt.Errorf("audit: read blind sample %s: %w", rev.SampleID, err)
	}
	if current.State != domain.BlindSampleOpen {
		return domain.BlindSample{}, fmt.Errorf("audit: blind sample %s is already %s: %w", current.ID, current.State, ErrInvalidTransition)
	}

	reviewedAt := laterTime(now, current.SelectedAt)
	reviewer := actor
	updated := current
	updated.State = rev.Result
	if rev.MissedCategory != nil {
		cat := *rev.MissedCategory
		updated.MissedCategory = &cat
	} else {
		updated.MissedCategory = nil
	}
	updated.Notes = strings.TrimSpace(rev.Notes)
	updated.EvidenceRefs = cleanStrings(rev.EvidenceRefs)
	updated.Reviewer = &reviewer
	updated.ReviewedAt = &reviewedAt

	dID := updated.DossierID
	sID := updated.ID
	ev := e.event(domain.EventBlindSampleReviewed, domain.EntityBlindSample, updated.ID, &dID, actor, reviewedAt)
	ev.Detail.ActiveCorrection = false
	ev.Detail.BlindSampleID = &sID
	ev.Detail.ReasonCode = string(updated.State)
	if updated.MissedCategory != nil {
		ev.Detail.AuditCategory = *updated.MissedCategory
	}
	if err := tx.UpdateBlindSample(ctx, domain.BlindSampleOpen, updated, ev); err != nil {
		return domain.BlindSample{}, fmt.Errorf("audit: update blind sample %s: %w", updated.ID, err)
	}
	if rev.OpenFinding {
		if err := e.openSampleFinding(ctx, tx, actor, updated, reviewedAt); err != nil {
			return domain.BlindSample{}, err
		}
	}
	return updated, nil
}

// openSampleFinding gives the L3 the sample reviewer's reasoning as one ordinary P1 finding.
// It skips the caps of SubmitFindings: a sample finding is rare and names one item.
func (e *engine) openSampleFinding(ctx context.Context, tx store.Tx, actor domain.Principal, sample domain.BlindSample, at time.Time) error {
	run, err := tx.Run(ctx, actor.ID)
	if err != nil {
		return fmt.Errorf("audit: read sample review run %s: %w", actor.ID, err)
	}
	d, err := tx.Dossier(ctx, sample.DossierID)
	if err != nil {
		return fmt.Errorf("audit: read dossier %s: %w", sample.DossierID, err)
	}
	refs := []string{"blind_sample:" + string(sample.ID)}
	hash := domain.EvidenceSetHash(refs)
	finding := domain.AuditFinding{
		ID: e.ids.NewID(), DossierID: d.ID, Category: domain.AuditIntentDeviation, Severity: domain.SeverityP1,
		EvidenceRefs: refs, EvidenceHash: hash, DedupeKey: domain.FindingDedupeKey(d.ID, domain.AuditIntentDeviation, hash),
		RecommendedAction: sample.Notes, Addressee: normalizeAddressee(d.Owner), ShardKey: "KR:" + string(d.KRID),
		AuditorRunID: run.ID, PolicyPackVer: run.PolicyPackVer, State: domain.FindingOpen,
		CreatedAt: at,
	}
	if d.KRID == "" {
		finding.ShardKey = "dossier:" + string(d.ID)
	}
	dID := d.ID
	ev := e.event(domain.EventFindingOpened, domain.EntityFinding, finding.ID, &dID, actor, at)
	ev.Detail.RelatedIDs = []domain.ID{run.ID}
	ev.Detail.AuditCategory = finding.Category
	ev.Detail.ReasonCode = string(finding.Severity)
	if err := tx.InsertAuditFinding(ctx, finding, ev); err != nil {
		return fmt.Errorf("audit: insert finding %s: %w", finding.ID, err)
	}
	return nil
}
