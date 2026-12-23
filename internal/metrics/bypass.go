package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const baselineExclusionReason = "pre-registration commits older than the repository retro-registration window are recorded as baseline and excluded from bypass denominators"

// ReasonCode encodes a K7 unavailable reason as a stable code plus parameters instead of English
// prose, so the web UI can translate it (lib/messages/*.js "reason.<code>" keys) rather than show
// internal text verbatim in zh mode. The encoding is a JSON object so Reading.Unavailable stays a
// plain string; DecodeReasonCode reverses it.
func ReasonCode(code string, params map[string]any) string {
	payload := make(map[string]any, len(params)+1)
	for k, v := range params {
		payload[k] = v
	}
	payload["code"] = code
	b, err := json.Marshal(payload)
	if err != nil {
		return code
	}
	return string(b)
}

// DecodeReasonCode reverses ReasonCode. ok is false for a legacy free-text reason or an empty one.
func DecodeReasonCode(reason string) (code string, params map[string]any, ok bool) {
	if len(reason) == 0 || reason[0] != '{' {
		return "", nil, false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(reason), &payload); err != nil {
		return "", nil, false
	}
	code, _ = payload["code"].(string)
	if code == "" {
		return "", nil, false
	}
	delete(payload, "code")
	return code, payload, true
}

// DeliveredCommits matches landed results, recorded deliveries and their manifest entries.
func DeliveredCommits(effects []domain.SideEffect, rows []domain.AuditRow) func(domain.Observation) bool {
	landed := make(map[string]bool)
	for _, se := range effects {
		if se.State == domain.SideEffectCommitted && domain.ValidOID(se.ResultRef) {
			landed[se.ResultRef] = true
		}
	}
	delivered := make(map[domain.Hash]bool)
	for _, row := range rows {
		if dispatch.DeliveryEvent(row) {
			delivered[row.Detail.ArtifactHashes[0]] = true
		}
	}
	commits := make(map[domain.Hash]bool)
	for _, row := range rows {
		if len(row.Detail.ArtifactHashes) != 1 || !delivered[row.Detail.ArtifactHashes[0]] {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field != dispatch.RepoDeliveriesField {
				continue
			}
			var repos []domain.RepositoryDelivery
			if json.Unmarshal(change.After, &repos) == nil {
				for _, repo := range repos {
					commits[repo.CommitSHA256] = true
				}
			}
		}
	}
	return func(obs domain.Observation) bool {
		return landed[obs.GitOID] || delivered[obs.ArtifactSHA256] || commits[obs.ArtifactSHA256]
	}
}

// Bypass includes commits from registered local Git repositories. Sessions and
// work without an observed commit are outside the collection scope.
// Pre-registration baseline commits and unlinked fleet-only or delivered commits are excluded
// from bypass denominators (SPEC §13.3 and K7).
func bypassRates(ctx context.Context, rd store.Reader, evidence evidenceIndex, events []domain.AuditRow, window domain.TimeRange, asOf time.Time, scanInterval time.Duration) ([]domain.ID, []domain.RepositoryStatus, int, string, []Measurement, error) {
	repos, err := rd.Repositories(ctx)
	if err != nil {
		return nil, nil, 0, "", nil, fmt.Errorf("read registered repositories: %w", err)
	}
	orderedRepos := slices.DeleteFunc(slices.Clone(repos), domain.Repository.External)
	slices.SortFunc(orderedRepos, func(a, b domain.Repository) int { return cmp.Compare(a.ID, b.ID) })
	repoIDs := make([]domain.ID, 0, len(orderedRepos))
	statuses := make([]domain.RepositoryStatus, 0, len(orderedRepos))
	var unscanned []domain.ID
	var oldestScan time.Time
	var observed cohort
	for _, repo := range orderedRepos {
		repoIDs = append(repoIDs, repo.ID)
		statuses = append(statuses, repo.ScanStatus(asOf, scanInterval))
		if repo.LastScanAt == nil {
			unscanned = append(unscanned, repo.ID)
			continue
		}
		scanned := repo.LastScanAt.UTC()
		if oldestScan.IsZero() || scanned.Before(oldestScan) {
			oldestScan = scanned
		}
		evidence.at(domain.EventRepoScanned, repo.ID, *repo.LastScanAt, &observed)
	}
	if len(orderedRepos) == 0 {
		return repoIDs, statuses, 0, "", unavailableBypass(observed, asOf, "no registered Git repositories"), nil
	}
	if len(unscanned) != 0 {
		slices.Sort(unscanned)
		reason := fmt.Sprintf("no successful scan for registered repositories %v", unscanned)
		return repoIDs, statuses, 0, "", unavailableBypass(observed, asOf, reason), nil
	}

	observations, err := rd.Observations(ctx, nil)
	if err != nil {
		return nil, nil, 0, "", nil, fmt.Errorf("read Git observations: %w", err)
	}
	items, err := rd.Unclaimed(ctx, nil)
	if err != nil {
		return nil, nil, 0, "", nil, fmt.Errorf("read unclaimed work: %w", err)
	}
	effects, err := rd.SideEffects(ctx, nil)
	if err != nil {
		return nil, nil, 0, "", nil, fmt.Errorf("read side effects: %w", err)
	}
	delivered := DeliveredCommits(effects, events)
	byObservation := make(map[domain.ID]domain.UnclaimedWork, len(items))
	for _, item := range items {
		byObservation[item.ObservationID] = item
	}

	var linked, claimed, expired cohort
	var missing domain.ID
	var baselineExcluded int
	var fleetExcluded bool
	for _, observation := range observations {
		if !InWindow(observation.ObservedAt, window) {
			continue
		}
		if observation.Baseline {
			baselineExcluded++
			continue
		}
		item, ok := byObservation[observation.ID]
		if observation.IsUnlinkedFleetCommit() || (observation.AutoLinkedDossierID == nil &&
			item.State != domain.UnclaimedClaimed && delivered(observation)) {
			fleetExcluded = true
			continue
		}
		// The store guarantees one observation per (repository, Git object ID).
		observed.count++
		observed.observations = append(observed.observations, observation.ID)
		observed.evidence.ArtifactHashes = append(observed.evidence.ArtifactHashes, observation.ArtifactSHA256)
		evidence.at(domain.EventObservationRecorded, observation.ID, observation.ObservedAt, &observed)
		if observation.AutoLinkedDossierID != nil {
			observed.dossiers = append(observed.dossiers, *observation.AutoLinkedDossierID)
			linked.count++
			continue
		}
		if !ok {
			if missing == "" || observation.ID < missing {
				missing = observation.ID
			}
			continue
		}
		// Expiry and claims are committed by L0. An overdue open item remains open here.
		switch item.State {
		case domain.UnclaimedClaimed:
			claimed.count++
			if item.ClaimedDossierID != nil {
				observed.dossiers = append(observed.dossiers, *item.ClaimedDossierID)
			}
			for _, event := range evidence[evidenceKey{domain.EventUnclaimedClaimed, item.ID}] {
				claimed.addEvent(event)
			}
		case domain.UnclaimedExpired:
			expired.count++
			for _, event := range evidence[evidenceKey{domain.EventUnclaimedExpired, item.ID}] {
				expired.addEvent(event)
			}
		}
	}
	var exclusionReason string
	empty := ReasonCode("no_window_observations", nil)
	if baselineExcluded > 0 {
		exclusionReason = baselineExclusionReason
		empty = ReasonCode("no_window_observations_baseline_excluded", map[string]any{"excluded": baselineExcluded})
	} else if fleetExcluded {
		empty = ReasonCode("no_window_observations_fleet_excluded", nil)
	}
	linkage := rate(LinkageRate, linked, observed, oldestScan, empty)
	if missing != "" {
		reason := fmt.Sprintf("missing unclaimed-work record for observation %s", missing)
		return repoIDs, statuses, baselineExcluded, exclusionReason, []Measurement{
			linkage,
			unavailableBypassRate(BackfillRate, observed, oldestScan, reason),
			unavailableBypassRate(ExpiredRate, observed, oldestScan, reason),
		}, nil
	}
	return repoIDs, statuses, baselineExcluded, exclusionReason, []Measurement{
		linkage,
		rate(BackfillRate, claimed, observed, oldestScan, empty),
		rate(ExpiredRate, expired, observed, oldestScan, empty),
	}, nil
}

func unavailableBypass(samples cohort, freshness time.Time, reason string) []Measurement {
	return []Measurement{
		unavailableBypassRate(LinkageRate, samples, freshness, reason),
		unavailableBypassRate(BackfillRate, samples, freshness, reason),
		unavailableBypassRate(ExpiredRate, samples, freshness, reason),
	}
}

func unavailableBypassRate(name Name, samples cohort, freshness time.Time, reason string) Measurement {
	m := measurement(name, freshness, samples, cohort{})
	m.Reading.Unavailable = reason
	return m
}
