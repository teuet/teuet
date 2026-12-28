package audit

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// baseBrokenAlerts builds one alert per repository from the receipts that reported packages
// broken on the base: it names every package reported within BaseBrokenWindow and goes to the
// owners of the items that reported them.
func baseBrokenAlerts(receipts []domain.AuditRow, dossierByID map[domain.ID]domain.Dossier, at time.Time) []domain.Alert {
	type report struct {
		packages map[string]bool
		dossiers []domain.ID
	}
	byRepo := make(map[domain.ID]*report)
	for _, row := range receipts {
		if row.DossierID == nil || at.Sub(row.At) >= BaseBrokenWindow {
			continue
		}
		d := dossierByID[*row.DossierID]
		broken := map[domain.ID][]string{}
		for _, change := range row.Detail.Changes {
			switch {
			case change.Field == domain.RepoPackagesBrokenOnBaseField:
				_ = json.Unmarshal(change.After, &broken)
			case change.Field == domain.PackagesBrokenOnBaseField && len(d.RepoTargets) == 1:
				var packages []string
				_ = json.Unmarshal(change.After, &packages)
				broken[d.RepoTargets[0].RepoID] = packages
			}
		}
		for repo, packages := range broken {
			if len(packages) == 0 {
				continue
			}
			r := byRepo[repo]
			if r == nil {
				r = &report{packages: map[string]bool{}}
				byRepo[repo] = r
			}
			for _, p := range packages {
				r.packages[p] = true
			}
			r.dossiers = append(r.dossiers, d.ID)
		}
	}
	var alerts []domain.Alert
	for _, repo := range slices.Sorted(maps.Keys(byRepo)) {
		r := byRepo[repo]
		alerts = append(alerts, domain.Alert{
			Kind: domain.AlertBaseBroken, RootCauseKey: "base_broken:" + string(repo),
			Tier: domain.InboxFYI, DossierIDs: domain.OrderedIDs(r.dossiers),
			Message: fmt.Sprintf("Packages failing on the base of repository %s, skipped by scoped verify in the last %s: %s",
				repo, BaseBrokenWindow, strings.Join(slices.Sorted(maps.Keys(r.packages)), ", ")),
		})
	}
	return alerts
}

type testFailureObs struct {
	dossierID domain.ID
	at        time.Time
}

type repoTestKey struct {
	repo domain.ID
	test string
}

// baseBrokenTestAlerts detects a named Go test that fails required checks of at least
// BaseBrokenMinItems distinct single-repository items targeting the same repository within
// BaseBrokenWindow (excluding time limits and killed processes) (SPEC §5.1). One FYI alert per
// test and repository stays open while any failure remains within BaseBrokenWindow and closes
// once BaseBrokenWindow passes after the latest failure.
func baseBrokenTestAlerts(ctx context.Context, tx store.Tx, dossierByID map[domain.ID]domain.Dossier, at time.Time) ([]domain.Alert, error) {
	probeEvents, err := tx.Audit(ctx, store.AuditFilter{
		Kinds:  []domain.EventKind{domain.EventProbeRecorded},
		Window: domain.TimeRange{From: at.Add(-BaseBrokenWindow), To: at.Add(time.Microsecond)},
	})
	if err != nil {
		return nil, fmt.Errorf("audit: read probe events: %w", err)
	}
	if len(probeEvents) == 0 {
		return nil, nil
	}
	ids := make([]domain.ID, 0, len(probeEvents))
	for _, event := range probeEvents {
		ids = append(ids, event.EntityID)
	}
	probes, err := tx.ProbeResultsByID(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("audit: read probe results: %w", err)
	}
	openState := domain.AlertOpen
	openAlerts, err := tx.Alerts(ctx, &openState)
	if err != nil {
		return nil, fmt.Errorf("audit: read open alerts: %w", err)
	}
	existingByRoot := make(map[string]domain.Alert)
	for _, a := range openAlerts {
		if a.Kind == domain.AlertBaseBroken {
			existingByRoot[a.RootCauseKey] = a
		}
	}

	failureByProbe := make(map[domain.ID]string, len(probeEvents))
	reasonByProbe := make(map[domain.ID]string, len(probeEvents))
	for _, row := range probeEvents {
		reasonByProbe[row.EntityID] = row.Detail.ReasonCode
		for _, ch := range row.Detail.Changes {
			if ch.Field == domain.ProbeFailureField {
				var text string
				if json.Unmarshal(ch.After, &text) == nil {
					failureByProbe[row.EntityID] = text
				}
			}
		}
	}

	failures := make(map[repoTestKey][]testFailureObs)
	for _, p := range probes {
		if p.Result != domain.VerificationFail || p.RecordedAt.After(at) || at.Sub(p.RecordedAt) >= BaseBrokenWindow {
			continue
		}
		if p.ScopedTimeout != nil || reasonByProbe[p.ID] == domain.ReasonScopedTimeout || reasonByProbe[p.ID] == domain.ReasonScopedHang {
			continue
		}
		d, ok := dossierByID[p.DossierID]
		if !ok || len(d.RepoTargets) != 1 || !isRequiredCheck(d, p.CheckID) {
			continue
		}
		tests, _, timeoutOrKill := domain.ParseProbeFailure(failureByProbe[p.ID])
		if timeoutOrKill || len(tests) == 0 {
			continue
		}
		repo := d.RepoTargets[0].RepoID
		for _, test := range tests {
			k := repoTestKey{repo: repo, test: test}
			failures[k] = append(failures[k], testFailureObs{dossierID: d.ID, at: p.RecordedAt})
		}
	}
	if len(failures) == 0 {
		return nil, nil
	}

	keys := slices.SortedFunc(maps.Keys(failures), func(a, b repoTestKey) int {
		return cmp.Or(cmp.Compare(a.repo, b.repo), cmp.Compare(a.test, b.test))
	})
	var alerts []domain.Alert
	for _, k := range keys {
		obs := failures[k]
		var (
			items    []domain.ID
			seen     = make(map[domain.ID]bool)
			firstAt  time.Time
			latestAt time.Time
		)
		for _, o := range obs {
			if !seen[o.dossierID] {
				seen[o.dossierID] = true
				items = append(items, o.dossierID)
			}
			if firstAt.IsZero() || o.at.Before(firstAt) {
				firstAt = o.at
			}
			if latestAt.IsZero() || o.at.After(latestAt) {
				latestAt = o.at
			}
		}
		rootKey := domain.BaseBrokenRootCauseKey(k.repo, k.test)
		existing, alreadyOpen := existingByRoot[rootKey]
		if !alreadyOpen && len(items) < BaseBrokenMinItems {
			continue
		}
		if alreadyOpen {
			items = append(items, existing.DossierIDs...)
			if prevFirst, ok := parseAlertFirst(existing.Message); ok && prevFirst.Before(firstAt) {
				firstAt = prevFirst
			}
		}
		items = domain.OrderedIDs(items)
		msg := fmt.Sprintf("%s failed required checks of %d items on %s (first %s, latest %s); one repair should settle it, and this alert closes after %s without a failure: %s",
			k.test, len(items), k.repo,
			firstAt.UTC().Format(time.RFC3339), latestAt.UTC().Format(time.RFC3339),
			BaseBrokenWindow, domain.JoinIDs(items))
		alerts = append(alerts, domain.Alert{
			Kind:         domain.AlertBaseBroken,
			RootCauseKey: rootKey,
			Addressee:    baseBrokenTestAddressee(items, dossierByID),
			Tier:         domain.InboxFYI,
			DossierIDs:   items,
			Message:      msg,
		})
	}
	return alerts, nil
}

// baseBrokenTestAddressee returns the sole owner when all affected items share one owner, or
// fallbackAddressee when multiple owners (or no owner) are affected so one ledger alert carries
// every item and inbox aggregation delivers it to each affected owner.
func baseBrokenTestAddressee(items []domain.ID, dossierByID map[domain.ID]domain.Dossier) domain.ID {
	var single domain.ID
	for _, id := range items {
		owner := dossierByID[id].Owner
		if owner == "" {
			continue
		}
		if single == "" {
			single = owner
		} else if single != owner {
			return fallbackAddressee
		}
	}
	if single != "" {
		return single
	}
	return fallbackAddressee
}

func parseAlertFirst(msg string) (time.Time, bool) {
	_, rest, ok := strings.Cut(msg, "(first ")
	if !ok {
		return time.Time{}, false
	}
	token, _, _ := strings.Cut(rest, ",")
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(token))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func isRequiredCheck(d domain.Dossier, checkID domain.ID) bool {
	for _, c := range d.Intent.Acceptance {
		if c.ID == checkID {
			return c.Required
		}
	}
	return false
}
