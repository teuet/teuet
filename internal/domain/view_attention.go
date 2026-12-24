package domain

import "time"

// AttentionView is what waits for a member: the lines of their status in the groups needs you and stopped.
// Owner holds what only the person can settle (SPEC §7.4), L3 what their supervisor goes first with. When
// nothing waits, Idle says what the fleet is doing instead.
type AttentionView struct {
	ContractVersion int            `json:"contract_version"`
	AsOf            time.Time      `json:"as_of"`
	Owner           []StatusLine   `json:"owner"`
	L3              []StatusLine   `json:"l3"`
	Idle            *AttentionIdle `json:"idle,omitempty"`
	// Reminders are standalone operational notes that need no decision and claim no item slot
	// (SPEC §4.3) — for example "model costs incomplete on <pool>" when a pool's owner has
	// declared a cost for some but not all of its models.
	Reminders []string `json:"reminders,omitempty"`
}

// AttentionIdle is the calm state: how much is running and what landed last.
type AttentionIdle struct {
	Running    int        `json:"running"`
	LastLanded *LandedRow `json:"last_landed,omitempty"`
}

// LandedRow is a delivered or confirmed dossier; Since is the time of that.
type LandedRow struct {
	DossierID ID           `json:"dossier_id"`
	Handle    string       `json:"handle"`
	Goal      string       `json:"goal"`
	Title     string       `json:"title"`
	State     DossierState `json:"state"`
	WaitingOn WaitingOn    `json:"waiting_on"`
	Since     time.Time    `json:"since"`
	Owner     ID           `json:"owner,omitempty"`
}
