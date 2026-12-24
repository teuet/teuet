package domain

import "time"

// AttentionKind says why an item waits on the human.
type AttentionKind string

const (
	AttentionConfirm  AttentionKind = "confirm"  // a delivery awaits the owner's decision
	AttentionAsk      AttentionKind = "ask"      // an open Ask addressed to the principal
	AttentionFinding  AttentionKind = "finding"  // an open audit finding awaits acknowledgement
	AttentionConflict AttentionKind = "conflict" // work is held on a human before delivery (for example a merge conflict past its rework limit)
	// AttentionKRLanded is an open, unpaused Key Result whose landed work covers it with nothing
	// open, running, or delivered left: it stays done-looking unless someone closes it or files more work.
	AttentionKRLanded AttentionKind = "kr_landed"
)

// AttentionView is the one ordered list of everything waiting on the signed-in human (K4). Owner and L3 partition
// Items (SPEC §2.5): Owner is what only the human can settle, L3 is everything it is already handling on the
// human's behalf. When nothing waits, Items is empty and Idle says what the fleet is doing instead.
type AttentionView struct {
	ContractVersion int             `json:"contract_version"`
	AsOf            time.Time       `json:"as_of"`
	Items           []AttentionItem `json:"items"`
	Owner           []AttentionItem `json:"owner"`
	L3              []AttentionItem `json:"l3"`
	Idle            *AttentionIdle  `json:"idle,omitempty"`
	// Reminders are standalone operational notes that need no decision and claim no item slot
	// (SPEC §4.3) — for example "model costs incomplete on <pool>" when a pool's owner has
	// declared a cost for some but not all of its models.
	Reminders []string `json:"reminders,omitempty"`
}

// AttentionItem is one dossier or fleet-level Ask waiting on the human. An Ask or open findings on the same dossier
// ride on its item rather than listing it twice.
type AttentionItem struct {
	Kind          AttentionKind `json:"kind"`
	DossierID     ID            `json:"dossier_id,omitempty"` // empty for a fleet-level Ask
	Handle        string        `json:"handle,omitempty"`
	Title         string        `json:"title"`   // the dossier's display title, never its goal
	Summary       string        `json:"summary"` // one short line: the finding's first sentence, the Ask, or the delivery's checks
	AskID         ID            `json:"ask_id,omitempty"`
	AskKind       AskKind       `json:"ask_kind,omitempty"`
	UniquelyHuman string        `json:"uniquely_human,omitempty"` // non-empty only for an EVHI human-context escalation
	FindingID     ID            `json:"finding_id,omitempty"`
	OwnerReason   string        `json:"owner_reason,omitempty"`
	Question      string        `json:"question,omitempty"`
	Options       []string      `json:"options"`
	Since         time.Time     `json:"since"`
	Deadline      *time.Time    `json:"deadline,omitempty"`
	Probes        MetricRatio   `json:"probes"`           // passed / total in the latest probe round
	Review        string        `json:"review,omitempty"` // the latest agent reviewer decision
	OpenFindings  int           `json:"open_findings"`
}

// NeedsOwner reports whether only the human, not L3, can settle this item: an EVHI human-context escalation
// (UniquelyHuman set) or an irreversible-risk/authorization Ask raised by the autonomy policy hold. Everything
// else — audit findings, deliveries awaiting confirmation, and field-acceptance Asks without human context — is
// L3's job.
func (it AttentionItem) NeedsOwner() bool {
	if it.AskID == "" {
		return false
	}
	return it.OwnerReason != "" || it.UniquelyHuman != "" || it.AskKind == AskIrreversibleRisk || it.AskKind == AskAuthorization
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
	Alias     string       `json:"alias,omitempty"`
	Goal      string       `json:"goal"`
	Title     string       `json:"title"`
	State     DossierState `json:"state"`
	WaitingOn WaitingOn    `json:"waiting_on"`
	Since     time.Time    `json:"since"`
	Owner     ID           `json:"owner,omitempty"`
}
