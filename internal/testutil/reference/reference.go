package reference

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func RecallFrequencies(dossiers []domain.Dossier, terms []string, cap int) map[string]int {
	counts := make(map[string]int, len(terms))
	for _, d := range dossiers {
		for _, term := range terms {
			if (cap <= 0 || counts[term] < cap) && slices.ContainsFunc(d.Attempts, func(a domain.Attempt) bool {
				return a.FailureClass == nil && a.Approach != domain.AttemptApproachNotReported &&
					slices.ContainsFunc(domain.RecallTokens(a.Approach), func(token string) bool {
						return strings.Contains(token, term)
					})
			}) {
				counts[term]++
			}
		}
	}
	return counts
}

func RecallSources(dossiers []domain.Dossier, terms []string) []store.RecallSource {
	var sources []store.RecallSource
	for _, d := range dossiers {
		if slices.ContainsFunc(d.Attempts, func(a domain.Attempt) bool {
			return a.FailureClass == nil && referenceMatches(a.Approach, terms)
		}) {
			sources = append(sources, store.RecallSource{ID: d.ID, CreatedAt: d.CreatedAt, Attempts: d.Attempts})
		}
	}
	return sources
}

func referenceMatches(text string, terms []string) bool {
	text = strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(text))
	return slices.ContainsFunc(terms, func(term string) bool { return strings.Contains(text, term) })
}

func RecallChanges(dossiers []domain.Dossier, audit []domain.AuditRow, after time.Time, except domain.ID, files []string, limit int) []domain.AuditRow {
	var out []domain.AuditRow
	for _, d := range dossiers {
		if limit > 0 && len(out) == limit {
			break
		}
		if d.ID == except || d.ConfirmedAt == nil || !d.ConfirmedAt.After(after) || d.Delivery == nil {
			continue
		}
		for _, ev := range slices.Backward(audit) {
			if ev.DossierID == nil || *ev.DossierID != d.ID || ev.Kind != domain.EventRunCompleted || !slices.Contains(ev.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
				continue
			}
			if domain.RecallTouches(ev, files) {
				out = append(out, ev)
			}
			break
		}
	}
	return out
}

func ReferenceDecisions(dossiers map[domain.ID]domain.Dossier, steers []domain.Steer, items, upstream, krs []domain.ID, limit int) []domain.Steer {
	rank := func(id domain.ID) int {
		d, ok := dossiers[id]
		switch {
		case !ok:
			return 0
		case slices.Contains(items, id):
			return 1
		case slices.Contains(upstream, id):
			return 2
		case slices.Contains(krs, d.KRID):
			return 3
		}
		return 0
	}
	rows := slices.DeleteFunc(domain.ValidDecisions(steers), func(s domain.Steer) bool { return rank(s.DossierID) == 0 })
	slices.Reverse(rows)
	slices.SortStableFunc(rows, func(a, b domain.Steer) int { return cmp.Compare(rank(a.DossierID), rank(b.DossierID)) })
	return rows[:min(len(rows), limit)]
}
