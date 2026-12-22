package merge

import (
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// Ledger reasons of an external publication (SPEC §4.10).
const (
	ReasonExternalMismatch    = "external_content_mismatch" // the landed content is not the reviewed delivery
	ReasonExternalClosed      = "external_closed"           // closed outside; the text from there follows
	ReasonExternalWithdrawn   = "external_withdrawn"        // closed after the item no longer wanted it
	ReasonPublishRefused      = "publish_refused"           // a publish call that learned nothing
	ReasonWithdrawUnsupported = "withdraw_unsupported"      // comes with an open change nobody can withdraw
)

// IsExternal reports whether se publishes to an external system. Every local target names a
// branch by its full ref, and a binding may not.
func IsExternal(se domain.SideEffect) bool {
	return se.Action == domain.ActionMerge && !strings.Contains(se.Target, "refs/heads/")
}

// externalRejection is the ledger reason a publication ended with, without the text from outside.
func externalRejection(se domain.SideEffect) string {
	if !IsExternal(se) || se.State != domain.SideEffectFenceRejected {
		return ""
	}
	reason, _, _ := strings.Cut(se.Reason, ":")
	return reason
}

// ExternalClosed reports whether the external change of se ended without landing.
func ExternalClosed(se domain.SideEffect) bool {
	reason := externalRejection(se)
	return reason == ReasonExternalClosed || reason == ReasonExternalWithdrawn
}

// NeedsNewDelivery reports whether the external system turned the delivery of se down.
func NeedsNewDelivery(se domain.SideEffect) bool {
	reason := externalRejection(se)
	return reason == ReasonExternalClosed || reason == ReasonExternalMismatch
}

// ExternalOpen reports whether the external change of se can still land. A refused update
// leaves the change of the earlier delivery open.
func ExternalOpen(se domain.SideEffect) bool {
	return IsExternal(se) && (se.State == domain.SideEffectSubmitted || se.State == domain.SideEffectOutcomeUnknown ||
		se.State == domain.SideEffectFenceRejected && se.ResultRef != "" && !ExternalClosed(se) && !NeedsNewDelivery(se))
}
