package dispatch

import (
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func namedResourceWriter(run domain.Run) bool {
	return itemWorker(run) && run.ResumeRunID == "" &&
		(run.Provenance == nil || *run.Provenance != domain.RunFromRework)
}

func fullNamedResources(room map[domain.ID]domain.NodeCapacity, runs []domain.Run, now time.Time) map[domain.ID][]string {
	var full map[domain.ID][]string
	for node, capacity := range room {
		for name, status := range capacity.NamedResources {
			if len(status.Waiting) == 0 || status.Total < 1 || status.Held < status.Total || !domain.ValidResourceName(name) {
				continue
			}
			if slices.ContainsFunc(runs, func(run domain.Run) bool {
				return run.NodeID == node && run.LeaseEpoch > 0 &&
					(run.LeaseExpiresAt == nil || now.Before(*run.LeaseExpiresAt)) && slices.Contains(status.Waiting, run.ID)
			}) {
				if full == nil {
					full = make(map[domain.ID][]string)
				}
				full[node] = append(full[node], name)
			}
		}
		slices.Sort(full[node])
	}
	return full
}

func (q *leaseQueue) blockingResource(ctx context.Context, run domain.Run, dossier domain.Dossier, node domain.ID) (string, error) {
	full := q.fullResources[node]
	if len(full) == 0 {
		return "", nil
	}
	history := q.history[dossier.ID]
	hasHistory := false
	for _, prev := range history {
		if prev.EndedAt == nil || prev.LeaseEpoch == 0 || prev.Role != run.Role || prev.Kind == domain.KindShadow {
			continue
		}
		hasHistory = true
		if prev.Resources != nil {
			for _, name := range full {
				if prev.Resources.Named[name].HeldSeconds > 0 {
					return name, nil
				}
			}
		}
	}
	repo := dossier.SingleRepo()
	if hasHistory || repo == "" {
		return "", nil
	}
	if q.repoResources == nil {
		q.repoResources = make(map[domain.ID]map[string]int)
	}
	counts, ok := q.repoResources[repo]
	if !ok {
		runs, err := q.reader.RecentResourceRuns(ctx, repo, run.Role)
		if err != nil {
			return "", err
		}
		counts = make(map[string]int)
		if len(runs) >= 2 {
			for _, run := range runs {
				if run.Resources != nil {
					for name, usage := range run.Resources.Named {
						if usage.HeldSeconds > 0 {
							counts[name]++
						}
					}
				}
			}
			for name, count := range counts {
				if count <= len(runs)/2 {
					delete(counts, name)
				}
			}
		}
		q.repoResources[repo] = counts
	}
	for _, name := range full {
		if counts[name] > 0 {
			return name, nil
		}
	}
	return "", nil
}
