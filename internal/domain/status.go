package domain

import (
	"cmp"
	"time"
)

// StatusGroup says what a line of the status asks of its reader (SPEC §14.1).
type StatusGroup string

const (
	StatusNeedsYou   StatusGroup = "needs_you"  // only the person can settle it
	StatusSupervisor StatusGroup = "supervisor" // their active supervisor can
	StatusRunning    StatusGroup = "running"
	StatusWaiting    StatusGroup = "waiting"
	StatusQuota      StatusGroup = "quota"
)

// StatusGroups is the order in which every surface shows the groups.
var StatusGroups = []StatusGroup{StatusNeedsYou, StatusSupervisor, StatusRunning, StatusWaiting, StatusQuota}

// ReasonMax bounds StatusLine.Question and StatusLine.Reason, in runes.
const ReasonMax = 300

// StatusLine says where one item, inbox entry without an item, or quota pool stands for one member. L0
// computes it once for every view; clients only translate the codes (K4).
type StatusLine struct {
	Group     StatusGroup `json:"group"`
	DossierID ID          `json:"dossier_id,omitempty"`
	Ref       ID          `json:"ref,omitempty"` // the Ask, alert, finding, Key Result or pool
	// Root names the group of audit findings the line stands for. It stays when Ref and DossierID
	// change with the findings that are left.
	Root   string `json:"root,omitempty"`
	Handle string `json:"handle,omitempty"`
	Title  string `json:"title"`
	// Member is whose move it is, in the groups needs you and supervisor and where another member
	// holds the item up; empty means everybody's.
	Member ID `json:"member,omitempty"`
	// Why is ask, alert, finding, decision, kr_landed, failed, parked, running, waiting, or
	// quota_left, quota_units, quota_reserved, quota_paused, quota_unknown.
	Why           string        `json:"why"`
	Stage         PipelineStage `json:"stage,omitempty"`
	Role          RunRole       `json:"role,omitempty"`
	Round         int           `json:"round,omitempty"`
	Model         string        `json:"model,omitempty"`
	MergeQueuePos int           `json:"merge_queue_pos,omitempty"`
	Landed        bool          `json:"landed,omitempty"`       // on its target, but not confirmed
	Return        *RoundReturn  `json:"return,omitempty"`       // the open reason for the present round (reopened / sent_back)
	CheckAlerts   []string      `json:"check_alerts,omitempty"` // informational check waits
	Notes         []string      `json:"notes,omitempty"`        // alerts on the item that offer nothing to choose
	Question      string        `json:"question,omitempty"`     // what the inbox entry asks
	More          int           `json:"more,omitempty"`         // further inbox entries on the same item
	Ask           *Ask          `json:"ask,omitempty"`          // the Ask that Ref names
	// SupervisorSince and OwnerReason are the routing of the Ask, as on Ask.
	SupervisorSince *time.Time `json:"supervisor_since,omitempty"`
	OwnerReason     string     `json:"owner_reason,omitempty"`
	// Reason is why the work stopped, from its evidence. ReasonUnavailable says why there is none (K7).
	Reason            string          `json:"reason,omitempty"`
	ReasonUnavailable string          `json:"reason_unavailable,omitempty"`
	Evidence          Hash            `json:"evidence,omitempty"`
	WaitingOn         WaitingOn       `json:"waiting_on,omitempty"`
	Detail            *WaitDetail     `json:"detail,omitempty"`
	WaitsFor          []StatusBlocker `json:"waits_for,omitempty"`
	PoolRunway        *PoolRunway     `json:"pool_runway,omitempty"`
	Windows           []QuotaReading  `json:"windows,omitempty"`
	Left              string          `json:"left,omitempty"` // quota left, as a percentage or in units
	Stale             bool            `json:"stale,omitempty"`
	Since             time.Time       `json:"since"`
	// Next is a pipeline stage or answer, approve, decide, look, acknowledge, close, coordinate,
	// reactivate, resume, start, retry, reset.
	Next             string     `json:"next,omitempty"`
	Until            *time.Time `json:"until,omitempty"`
	UntilUnavailable string     `json:"until_unavailable,omitempty"`
}

// Key names what the line is about: its item, or what stands there without one.
func (l StatusLine) Key() ID { return cmp.Or(l.DossierID, l.Ref) }

// Same reports whether both lines are about the same thing, at different times.
func (l StatusLine) Same(other StatusLine) bool {
	return l.Key() == other.Key() || l.Root != "" && l.Root == other.Root
}

// WaitsForMember reports whether the line waits for member or their supervisor.
func (l StatusLine) WaitsForMember(member ID) bool {
	return (l.Group == StatusNeedsYou || l.Group == StatusSupervisor) && (l.Member == "" || l.Member == member)
}

// StatusBlocker is an item that another one waits for. State is empty when the ledger does not know it.
type StatusBlocker struct {
	DossierID ID           `json:"dossier_id"`
	Handle    string       `json:"handle,omitempty"`
	Title     string       `json:"title"`
	State     DossierState `json:"state,omitempty"`
}

// PersonItem names a live item running for a member in PersonStatus.
type PersonItem struct {
	DossierID      ID            `json:"dossier_id"`
	Handle         string        `json:"handle,omitempty"`
	Title          string        `json:"title"`
	Stage          PipelineStage `json:"stage,omitempty"`
	OnCriticalPath bool          `json:"on_critical_path,omitempty"`
}

// PersonStatus is one member's line in `teuet status --people` and the Work page's People view (SPEC §14.1).
// L0 computes it once from the shared ledger; clients only translate the codes (K4).
type PersonStatus struct {
	Member         ID           `json:"member"`
	Running        []PersonItem `json:"running,omitempty"`
	WaitsFor       []ID         `json:"waits_for,omitempty"`
	WaitedBy       []ID         `json:"waited_by,omitempty"`
	NextDue        string       `json:"next_due,omitempty"`
	OnCriticalPath bool         `json:"on_critical_path,omitempty"`
	AtRisk         bool         `json:"at_risk,omitempty"`
	// RiskReasons names why AtRisk is true: "overdue", "dep_later", "dep_overdue".
	RiskReasons []string `json:"risk_reasons,omitempty"`
}
