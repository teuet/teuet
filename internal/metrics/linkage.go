package metrics

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

const baselineExclusionReason = "pre-registration commits older than the repository retro-registration window are recorded as baseline and excluded from the linkage rate"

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

// deliveredCommits matches landed results, recorded deliveries and their manifest entries.
func deliveredCommits(effects []domain.SideEffect, rows []domain.AuditRow) func(domain.Observation) bool {
	landed := make(map[string]bool)
	for _, se := range effects {
		if se.State == domain.SideEffectCommitted && se.Reason != domain.SideEffectAlreadyPresent && domain.ValidOID(se.ResultRef) {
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

// linkageRate is the share of the commits observed in the window that belong to an item, and puts
// the repositories it covers into report. A landing counts once, by its result, with or without a
// scan. Work without an observed commit is outside its scope. Pre-registration baseline commits
// and unlinked fleet-only or delivered commits are excluded (SPEC §13.3 and K7).
func linkageRate(repositories func() ([]domain.Repository, error), readObservations func() ([]domain.Observation, error), sideEffects func() ([]domain.SideEffect, error), evidence evidenceIndex, events []domain.AuditRow, window domain.TimeRange, asOf time.Time, scanInterval time.Duration, report *Report) (Measurement, error) {
	repos, err := repositories()
	if err != nil {
		return Measurement{}, fmt.Errorf("read registered repositories: %w", err)
	}
	orderedRepos := slices.DeleteFunc(slices.Clone(repos), domain.Repository.External)
	slices.SortFunc(orderedRepos, func(a, b domain.Repository) int { return cmp.Compare(a.ID, b.ID) })
	report.RepoIDs = make([]domain.ID, 0, len(orderedRepos))
	report.Repositories = make([]domain.RepositoryStatus, 0, len(orderedRepos))
	var unscanned []domain.ID
	scans := make(map[domain.ID]time.Time, len(orderedRepos))
	oldestScan := asOf
	var observed, linked cohort
	for _, repo := range orderedRepos {
		report.RepoIDs = append(report.RepoIDs, repo.ID)
		report.Repositories = append(report.Repositories, repo.ScanStatus(asOf, scanInterval))
		if repo.LastScanAt == nil {
			unscanned = append(unscanned, repo.ID)
			continue
		}
		scans[repo.ID] = repo.LastScanAt.UTC()
		if scans[repo.ID].Before(oldestScan) {
			oldestScan = scans[repo.ID]
		}
		evidence.at(domain.EventRepoScanned, repo.ID, *repo.LastScanAt, &observed)
	}

	observations, err := readObservations()
	if err != nil {
		return Measurement{}, fmt.Errorf("read Git observations: %w", err)
	}
	effects, err := sideEffects()
	if err != nil {
		return Measurement{}, fmt.Errorf("read side effects: %w", err)
	}
	delivered := deliveredCommits(effects, events)
	var fleetExcluded bool
	linkedOIDs := make(map[string]bool)
	for _, observation := range observations {
		if !InWindow(observation.ObservedAt, window) {
			continue
		}
		if observation.Baseline {
			report.BaselineExcluded++
			continue
		}
		if observation.IsUnlinkedFleetCommit() || observation.AutoLinkedDossierID == nil && delivered(observation) {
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
			linkedOIDs[observation.GitOID] = true
		}
	}
	countLandings(effects, evidence, scans, linkedOIDs, window, &observed, &linked)

	empty := ReasonCode("no_window_observations", nil)
	if len(orderedRepos) == 0 {
		empty = "no registered Git repositories"
	} else if len(unscanned) != 0 {
		empty = fmt.Sprintf("no successful scan for registered repositories %v", unscanned)
	} else if report.BaselineExcluded > 0 {
		empty = ReasonCode("no_window_observations_baseline_excluded", map[string]any{"excluded": report.BaselineExcluded})
	} else if fleetExcluded {
		empty = ReasonCode("no_window_observations_fleet_excluded", nil)
	}
	if report.BaselineExcluded > 0 {
		report.BaselineExclusionReason = baselineExclusionReason
	}
	return rate(LinkageRate, linked, observed, oldestScan, empty), nil
}

// countLandings adds each landed result of the window as one commit of its item, unless the scan
// linked that commit already. Where no scan has read the branch since, it also adds what else
// arrived between two landings, from the counts their nodes reported.
func countLandings(effects []domain.SideEffect, evidence evidenceIndex, scans map[domain.ID]time.Time, linkedOIDs map[string]bool, window domain.TimeRange, observed, linked *cohort) {
	landings := slices.DeleteFunc(slices.Clone(effects), func(se domain.SideEffect) bool {
		return se.State != domain.SideEffectCommitted || se.Reason == domain.SideEffectAlreadyPresent || !domain.ValidOID(se.ResultRef)
	})
	slices.SortStableFunc(landings, func(a, b domain.SideEffect) int { return a.UpdatedAt.Compare(b.UpdatedAt) })
	heights := make(map[domain.LandingCount]int)
	for _, se := range landings {
		var count domain.LandingCount
		committed := evidence[evidenceKey{domain.EventSideEffectCommitted, domain.ID(se.OpID)}]
		for _, event := range committed {
			for _, change := range event.Detail.Changes {
				if change.Field == domain.LandingCountField {
					_ = json.Unmarshal(change.After, &count)
				}
			}
		}
		branch := domain.LandingCount{RepoID: count.RepoID, Branch: count.Branch}
		before, known := heights[branch]
		if count.Height > 0 {
			heights[branch] = count.Height
		}
		if !InWindow(se.UpdatedAt, window) {
			continue
		}
		if !linkedOIDs[se.ResultRef] {
			observed.count++
			linked.count++
			observed.dossiers = append(observed.dossiers, se.DossierID)
			for _, event := range committed {
				observed.addEvent(*event)
			}
		}
		scanned, ok := scans[count.RepoID]
		if outside := count.Height - before - count.Added; known && outside > 0 && !(ok && !scanned.Before(se.UpdatedAt)) {
			observed.count += outside
		}
	}
}
