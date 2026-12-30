package metrics

import (
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func landingToConfirmation(dossiers []domain.Dossier, effects []domain.SideEffect, events []domain.AuditRow, window domain.TimeRange, asOf time.Time) (domain.LandingToConfirmation, domain.Evidence) {
	type itemTarget struct {
		item   domain.ID
		target string
	}
	cancelled := make(map[domain.ID]bool)
	for _, d := range dossiers {
		if d.State == domain.DossierCancelled || d.FoldedInto != nil {
			cancelled[d.ID] = true
		}
	}
	byOperation := make(map[domain.ID]domain.SideEffect)
	for _, effect := range effects {
		if effect.Action == domain.ActionMerge && effect.State == domain.SideEffectCommitted &&
			(domain.ValidOID(effect.ResultRef) || effect.ResultRef == "" && !merge.IsExternal(effect)) {
			byOperation[domain.ID(effect.OpID)] = effect
		}
	}

	tips := make(map[itemTarget]string)
	inWindow := make(map[domain.ID][]domain.AuditRow)
	latest := make(map[domain.ID]domain.AuditRow)
	var seconds []float64
	var facts cohort
	out := domain.LandingToConfirmation{}
	// Audit order breaks ties, including a landing and confirmation committed together.
	for _, event := range events {
		if event.At.After(asOf) {
			continue
		}
		switch {
		case event.Kind == domain.EventSideEffectCommitted:
			effect, ok := byOperation[event.EntityID]
			if !ok {
				continue
			}
			// Naming a previously recorded landing adds evidence to the same operation.
			delete(byOperation, event.EntityID)
			// A new delivery can give the operation an artifact suffix on the same branch.
			target := effect.Target
			if i := strings.LastIndexByte(target, '@'); i >= 0 && domain.ValidDigest(domain.Hash(target[i+1:])) {
				target = target[:i]
			}
			key := itemTarget{effect.DossierID, target}
			previous, seen := tips[key]
			// A human can record a landing without naming its commit. A repeat
			// needs a new tip to establish that the branch moved.
			if seen && (effect.ResultRef == "" || previous == effect.ResultRef) {
				continue
			}
			tips[key] = effect.ResultRef
			if effect.Reason == domain.SideEffectAlreadyPresent ||
				event.Detail.ReasonCode == domain.SideEffectAlreadyPresent {
				continue
			}
			latest[effect.DossierID] = event
			if InWindow(event.At, window) {
				inWindow[effect.DossierID] = append(inWindow[effect.DossierID], event)
			}
		case isConfirmation(event):
			item := event.EntityID
			if event.DossierID != nil {
				item = *event.DossierID
			}
			delete(latest, item)
			starts := inWindow[item]
			if len(starts) == 0 {
				continue
			}
			for _, start := range starts {
				seconds = append(seconds, max(0, event.At.Sub(start.At).Seconds()))
				facts.addEvent(start)
			}
			delete(inWindow, item)
			facts.addEvent(event)
		case isCancellation(event):
			item := event.EntityID
			if event.DossierID != nil {
				item = *event.DossierID
			}
			delete(latest, item)
			delete(inWindow, item)
		}
	}
	for item, event := range latest {
		if cancelled[item] || !InWindow(event.At, window) {
			continue
		}
		out.Pending++
		facts.addEvent(event)
	}
	out.Confirmed = len(seconds)
	if out.Confirmed == 0 {
		reason := "no landings in the window"
		if out.Pending > 0 {
			reason = "no landings confirmed yet"
		}
		out.MedianSeconds = domain.Unavailable[float64](reason, asOf)
	} else {
		slices.Sort(seconds)
		out.MedianSeconds = domain.Measured(MedianSorted(seconds), asOf)
	}
	return out, facts.evidence
}

func isCancellation(event domain.AuditRow) bool {
	return event.Kind == domain.EventDossierStateChanged &&
		slices.ContainsFunc(event.Detail.Changes, func(ch domain.FieldChange) bool {
			return ch.Field == "state" && string(ch.After) == `"cancelled"`
		})
}
