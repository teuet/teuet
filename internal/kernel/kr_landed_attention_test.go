package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestAttentionSurfacesKRWithAllWorkLanded checks that an open, unpaused Key Result whose landed
// items cover it, with nothing open, running, or delivered left, gets exactly one L3 attention
// entry naming it (SPEC §2.6): otherwise nobody is ever asked to close the KR or add more work, so
// it looks finished while staying open forever. A closed KR and a KR with work still in flight
// must not surface, and the entry must disappear once either becomes true again.
func TestAttentionSurfacesKRWithAllWorkLanded(t *testing.T) {
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	landedAt := at.Add(-time.Hour)

	allLanded := domain.KeyResult{ID: "kr-landed", ObjectiveID: "o1", Title: "Ship the thing", Handle: domain.NewHandle("O1", "KR", 1)}
	closedAllLanded := domain.KeyResult{ID: "kr-closed", ObjectiveID: "o1", Title: "Closed already", Closed: true, Handle: domain.NewHandle("O1", "KR", 2)}
	stillInFlight := domain.KeyResult{ID: "kr-inflight", ObjectiveID: "o1", Title: "Still cooking", Handle: domain.NewHandle("O1", "KR", 3)}
	krs := []domain.KeyResult{allLanded, closedAllLanded, stillInFlight}

	dossiers := []domain.Dossier{
		{ID: "d-landed", KRID: allLanded.ID, State: domain.DossierConfirmed, LastEventAt: landedAt},
		{ID: "d-closed-landed", KRID: closedAllLanded.ID, State: domain.DossierConfirmed, LastEventAt: landedAt},
		{ID: "d-inflight-landed", KRID: stillInFlight.ID, State: domain.DossierConfirmed, LastEventAt: landedAt},
		{ID: "d-inflight-running", KRID: stillInFlight.ID, State: domain.DossierRunning},
	}

	view := buildAttentionView(dossiers, krs, nil, nil, "u", at)

	byHandle := map[string]domain.AttentionItem{}
	for _, it := range view.Items {
		if it.Kind == domain.AttentionKRLanded {
			byHandle[it.Handle] = it
		}
	}
	equal(t, "exactly one kr_landed entry", len(byHandle), 1)
	it, ok := byHandle[allLanded.Handle.Handle]
	equal(t, "the all-landed KR is named", ok, true)
	equal(t, "it links the KR by handle", it.Handle, allLanded.Handle.Handle)
	equal(t, "it names closing or adding work", it.Summary, "KR has no remaining work: close it or add work")
	equal(t, "a closed KR does not surface", slices.ContainsFunc(view.Items, func(it domain.AttentionItem) bool {
		return it.Kind == domain.AttentionKRLanded && it.Handle == closedAllLanded.Handle.Handle
	}), false)
	equal(t, "a KR with work still in flight does not surface", slices.ContainsFunc(view.Items, func(it domain.AttentionItem) bool {
		return it.Kind == domain.AttentionKRLanded && it.Handle == stillInFlight.Handle.Handle
	}), false)
	equal(t, "the entry goes to L3, not the owner", slices.ContainsFunc(view.L3, func(it domain.AttentionItem) bool {
		return it.Kind == domain.AttentionKRLanded && it.Handle == allLanded.Handle.Handle
	}), true)
	equal(t, "the entry is not in Owner", slices.ContainsFunc(view.Owner, func(it domain.AttentionItem) bool {
		return it.Kind == domain.AttentionKRLanded
	}), false)

	// The running dossier lands and nothing else is open: the KR now qualifies too.
	dossiers[3].State = domain.DossierConfirmed
	dossiers[3].LastEventAt = at
	again := buildAttentionView(dossiers, krs, nil, nil, "u", at)
	equal(t, "landing the last item surfaces the KR", slices.ContainsFunc(again.Items, func(it domain.AttentionItem) bool {
		return it.Kind == domain.AttentionKRLanded && it.Handle == stillInFlight.Handle.Handle
	}), true)
}

// TestAttentionSkipsKRWithNoItemsOrOpenWork checks the entry's two guards (SPEC §2.6): a KR with
// zero items never qualifies (the Board shows it as no_work instead, not an attention item), and
// a paused KR does not qualify even once every item it has is landed.
func TestAttentionSkipsKRWithNoItemsOrOpenWork(t *testing.T) {
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	noItems := domain.KeyResult{ID: "kr-empty", ObjectiveID: "o1", Title: "Not started", Handle: domain.NewHandle("O1", "KR", 1)}
	paused := domain.KeyResult{ID: "kr-paused", ObjectiveID: "o1", Title: "Paused", Paused: true, Handle: domain.NewHandle("O1", "KR", 2)}
	krs := []domain.KeyResult{noItems, paused}

	dossiers := []domain.Dossier{
		{ID: "d-paused-landed", KRID: paused.ID, State: domain.DossierConfirmed, LastEventAt: at.Add(-time.Hour)},
	}

	view := buildAttentionView(dossiers, krs, nil, nil, "u", at)

	hasKRLanded := func(v domain.AttentionView) bool {
		return slices.ContainsFunc(v.Items, func(it domain.AttentionItem) bool { return it.Kind == domain.AttentionKRLanded })
	}
	equal(t, "no items and nothing landed raise no entry", hasKRLanded(view), false)

	// Unpausing with the same all-landed work now qualifies.
	krs[1].Paused = false
	again := buildAttentionView(dossiers, krs, nil, nil, "u", at)
	equal(t, "unpausing surfaces the KR", slices.ContainsFunc(again.Items, func(it domain.AttentionItem) bool {
		return it.Kind == domain.AttentionKRLanded && it.Handle == paused.Handle.Handle
	}), true)
}
