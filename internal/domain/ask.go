package domain

import (
	"slices"
	"strings"
	"time"
)

// DefaultDuration returns the Ask deadline interval (SPEC §2.5), or zero for an unknown kind.
func (kind AskKind) DefaultDuration() time.Duration {
	switch kind {
	case AskAuthorization, AskIrreversibleRisk:
		return 24 * time.Hour
	case AskProductTradeoff:
		return 48 * time.Hour
	case AskFieldAcceptance:
		return 72 * time.Hour
	default:
		return 0
	}
}

// AskTopic is what an Ask is about, set where it is opened. The RootCauseKey starts with it.
type AskTopic string

const (
	AboutVerdictCheck     AskTopic = "relayed_spot_check"
	AboutReworkCap        AskTopic = "rework_cap"
	AboutWakeBudget       AskTopic = "l2_wake_budget_exhausted"
	AboutEscalation       AskTopic = "escalate_intent"
	AboutPlatformRefusal  AskTopic = "platform_refused"
	AboutUnknownModel     AskTopic = "unknown_model"
	AboutL2Unavailable    AskTopic = "l2_unavailable"
	AboutInconclusive     AskTopic = "inconclusive_check"
	AboutRegression       AskTopic = "post_merge_regression"     // a check that keeps failing on a publisher result
	AboutAuthorization    AskTopic = "side_effect_authorization" // whether a held effect may go on
	AboutHumanContext     AskTopic = "human_context_escalation"  // what only a person knows about a held effect
	AboutUnknownOutcome   AskTopic = "outcome_unknown"
	AboutExternalChange   AskTopic = "external_change"      // SPEC §12.4
	AboutExternalComments AskTopic = "publication_comments" // quotes text from outside (SPEC §12.4)
	AboutWorkRequest      AskTopic = "work_request"         // SPEC §7.1
	AboutWorkBack         AskTopic = "work_request_back"    // a landed item did not meet what was needed

	// Merge-stop keys are reserved for L0 notices. A new goal ends an existing question.
	AboutMergeScope   AskTopic = "merge_scope_rejected"
	AboutMergeRefused AskTopic = "merge_remote_refused"

	AboutMergeConflict AskTopic = "merge_conflict" // a rebase that is not mechanical
)

// AskRule is how L0 treats the Asks about one topic.
type AskRule struct {
	Reserved         bool // only L0 opens it
	Informs          bool // holds no work: it says why something happened
	Hold             bool // explains an L3 hold and ends with it
	Escalated        bool // the L3 may answer retry with its own token
	RetryNeedsGrant  bool // the L3 may answer retry only under an acceptance grant
	SupervisorFirst  bool // SPEC §7.4
	AllowsChecks     bool // a delivered item is checked and reviewed meanwhile
	EndsWithRevision bool // a new goal revision withdraws it
	OutlivesItem     bool // stays when its items have ended
}

// askRules has a row for each topic L0 knows. Any other Ask holds its items and goes to its addressee.
var askRules = map[AskTopic]AskRule{
	AboutVerdictCheck:     {Reserved: true, Informs: true, OutlivesItem: true},
	AboutReworkCap:        {Reserved: true, Informs: true, Hold: true, RetryNeedsGrant: true, SupervisorFirst: true},
	AboutWakeBudget:       {Reserved: true, Informs: true, Hold: true, Escalated: true, SupervisorFirst: true},
	AboutEscalation:       {Reserved: true, Informs: true, Hold: true, Escalated: true, SupervisorFirst: true},
	AboutPlatformRefusal:  {Reserved: true, Informs: true, Hold: true, RetryNeedsGrant: true},
	AboutUnknownModel:     {Reserved: true, Informs: true, Hold: true},
	AboutL2Unavailable:    {Reserved: true},
	AboutInconclusive:     {Reserved: true, SupervisorFirst: true, EndsWithRevision: true},
	AboutRegression:       {Reserved: true, Informs: true, EndsWithRevision: true},
	AboutAuthorization:    {AllowsChecks: true, EndsWithRevision: true}, // prepareAsk checks who opens it
	AboutHumanContext:     {},                                           // validateEscalation checks what it names
	AboutUnknownOutcome:   {Reserved: true},
	AboutExternalChange:   {Reserved: true, Informs: true},
	AboutExternalComments: {Reserved: true},
	AboutWorkRequest:      {Reserved: true, SupervisorFirst: true},
	AboutWorkBack:         {Reserved: true, Informs: true, SupervisorFirst: true, OutlivesItem: true},
	AboutMergeScope:       {Reserved: true, Informs: true, Hold: true},
	AboutMergeRefused:     {Reserved: true, Informs: true, Hold: true},
	AboutMergeConflict:    {Reserved: true, Informs: true, Hold: true, SupervisorFirst: true},
}

// Key is the root cause key of an Ask about t; rest tells it from others about the same topic.
func (t AskTopic) Key(rest string) string { return string(t) + ":" + rest }

// Rule returns how L0 treats Asks about t.
func (t AskTopic) Rule() AskRule { return askRules[t] }

// About returns the topic of the Ask, and what its key says besides.
func (a Ask) About() (AskTopic, string) {
	topic, rest, ok := strings.Cut(a.RootCauseKey, ":")
	if !ok {
		return "", ""
	}
	return AskTopic(topic), rest
}

// Is reports whether the Ask is about t.
func (a Ask) Is(t AskTopic) bool {
	topic, _ := a.About()
	return topic == t
}

// Rule returns how L0 treats the Ask.
func (a Ask) Rule() AskRule {
	topic, _ := a.About()
	return topic.Rule()
}

// WorkRequest carries a cross-member work request or landed-item feedback on an Ask (SPEC §7.1).
type WorkRequest struct {
	Requester     ID      `json:"requester,omitempty"`
	ForDossierID  ID      `json:"for_dossier_id,omitempty"`
	BackDossierID ID      `json:"back_dossier_id,omitempty"`
	Title         string  `json:"title,omitempty"`
	Goal          string  `json:"goal,omitempty"`
	Checks        []Check `json:"checks,omitempty"`
	Reason        string  `json:"reason,omitempty"`
}

// WorkRequestAsk reports whether ask is a cross-member work request or landed-item feedback.
func WorkRequestAsk(ask Ask) bool {
	return ask.Is(AboutWorkRequest) || ask.Is(AboutWorkBack)
}

// L3RetryReason marks the dossier.waiting_changed event an owner's "retry" answer writes when
// it clears a rework-cap, wake-budget, or escalate-intent L3 hold (kernel.retryHeld).
// coord's dossierWakes (SPEC §4.2) reads the latest one back as the per-dossier wake-budget
// reset point: the kernel's own ledger is the single record of "the owner authorized a fresh
// attempt," so no separate reset counter or dossier field is needed.
const L3RetryReason = "l3_retry"

// SupervisorMayAnswer reports whether the addressee's supervisor may choose option with its own
// token (SPEC §4.5). An answer that needs a grant is not among them.
func (a Ask) SupervisorMayAnswer(option string) bool {
	rule := a.Rule()
	switch {
	case WorkRequestAsk(a), rule.Reserved && option == RerunCheckOption:
		return true
	case a.Is(AboutExternalComments):
		return option != "park" && !strings.Contains(a.RootCauseKey, ":owner:")
	}
	return option == "retry" && (rule.Escalated || a.Is(AboutMergeConflict))
}

// RerunCheckOption answers an Ask about a failed required check: the check runs again on the
// delivered commit. It decides nothing, so the owner's L3 may choose it (SPEC §4.5).
const RerunCheckOption = "rerun_check"

// BlockingAsk returns the question that keeps a run of role from starting.
func (d Dossier) BlockingAsk(role RunRole, asks []Ask) *Ask {
	if role == RunAuditor {
		return nil
	}
	for i := range asks {
		ask := &asks[i]
		rule := ask.Rule()
		if !slices.Contains(ask.DossierIDs, d.ID) || rule.Informs ||
			rule.AllowsChecks && d.State == DossierDelivered && (role == RunVerifier || role == RunReviewer) {
			continue
		}
		if ask.State == AskOpen || ask.KeepsWaiting(asks, d.ID) {
			return ask
		}
	}
	return nil
}

// StoredNotice identifies an older question about a sign-in, session or node that only needed acknowledgement.
func (a Ask) StoredNotice() bool {
	return a.Kind == AskAuthorization && len(a.DossierIDs) == 0 && slices.Equal(a.Options, []string{"acknowledge"})
}

// KeepsWaiting reports whether a timed-out question still needs an answer for this item.
// An empty dossier ID checks all its items, or the question itself when it has none.
// A work request expires so the requester can proceed without its answer.
func (a Ask) KeepsWaiting(asks []Ask, dossierID ID) bool {
	if a.State != AskTimedOut || a.TimeoutDefault != TimeoutKeepWaiting || a.Rule().Informs || a.Is(AboutWorkRequest) || a.StoredNotice() {
		return false
	}
	if dossierID == "" {
		return len(a.DossierIDs) == 0 || slices.ContainsFunc(a.DossierIDs, func(id ID) bool { return a.KeepsWaiting(asks, id) })
	}
	return !slices.ContainsFunc(asks, func(other Ask) bool {
		return other.ID != a.ID && slices.Contains(other.DossierIDs, dossierID) &&
			a.ClosedAt != nil && !other.OpenedAt.Before(*a.ClosedAt) &&
			(other.State != AskTimedOut || other.OpenedAt.After(a.OpenedAt)) &&
			(SameQuestion(a, other) || SameMergeAuthorization(a, other))
	})
}

func SameQuestion(a, b Ask) bool {
	return a.RootCauseKey == b.RootCauseKey && a.Addressee == b.Addressee &&
		a.Kind == b.Kind && a.Question == b.Question && slices.Equal(a.Options, b.Options)
}

func SameMergeAuthorization(a, b Ask) bool {
	return a.Kind == AskAuthorization && b.Kind == a.Kind && a.Addressee == b.Addressee &&
		a.Is(AboutAuthorization) && a.RootCauseKey == b.RootCauseKey &&
		slices.Equal(a.DossierIDs, b.DossierIDs)
}

// Rank orders InboxTiers by urgency: P0 (0) < P1 (1) < FYI (2) < unknown (3).
func (t InboxTier) Rank() int {
	switch t {
	case InboxP0:
		return 0
	case InboxP1:
		return 1
	case InboxFYI:
		return 2
	default:
		return 3
	}
}
