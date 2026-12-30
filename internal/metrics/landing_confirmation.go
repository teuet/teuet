package metrics

import (
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func landingToConfirmation(effects []domain.SideEffect, events []domain.AuditRow, window domain.TimeRange, asOf time.Time) (domain.LandingToConfirmation, domain.Evidence) {
	type itemTarget struct {
		item   domain.ID
		target string
	}
	byOperation := make(map[domain.ID]domain.SideEffect)
	for _, effect := range effects {
		if effect.Action == domain.ActionMerge && effect.State == domain.SideEffectCommitted &&
			(domain.ValidOID(effect.ResultRef) || effect.ResultRef == "" && !merge.IsExternal(effect)) {
			byOperation[domain.ID(effect.OpID)] = effect
		}
	}

	tips := make(map[itemTarget]string)
	pending := make(map[domain.ID][]time.Time)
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
				event.Detail.ReasonCode == domain.SideEffectAlreadyPresent || !InWindow(event.At, window) {
				continue
			}
			pending[effect.DossierID] = append(pending[effect.DossierID], event.At)
			out.Pending++
			facts.addEvent(event)
		case isConfirmation(event):
			item := event.EntityID
			if event.DossierID != nil {
				item = *event.DossierID
			}
			starts := pending[item]
			if len(starts) == 0 {
				continue
			}
			for _, start := range starts {
				seconds = append(seconds, max(0, event.At.Sub(start).Seconds()))
			}
			out.Pending -= len(starts)
			delete(pending, item)
			facts.addEvent(event)
		}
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
		out.MedianSeconds = domain.Measured(medianSorted(seconds), asOf)
	}
	return out, facts.evidence
}
