package inbox

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type deliveryIDKey struct{}
type deepLinkKey struct{}
type recipientKey struct{}

// Recipient returns the member ID for this delivery, or empty for a shared notification.
func Recipient(ctx context.Context) domain.ID {
	id, _ := ctx.Value(recipientKey{}).(domain.ID)
	return id
}

// WithRecipient supplies the member ID for a notification delivery.
func WithRecipient(ctx context.Context, recipient domain.ID) context.Context {
	return context.WithValue(ctx, recipientKey{}, recipient)
}

// DeepLink returns the portal hash route that opens the pushed item, for the notifier to append to its
// base URL. It is a pointer for the operator, not authority: the notifier stays one-way.
func DeepLink(ctx context.Context) string {
	link, _ := ctx.Value(deepLinkKey{}).(string)
	return link
}

func deepLinkOf(ev domain.AuditRow) string {
	if ev.EntityKind == domain.EntityAsk {
		id, _, _ := strings.Cut(string(ev.EntityID), ":")
		return "#/now?ask=" + id
	}
	return "#/now"
}

// DeliveryID returns the durable idempotency key that a notifier must forward
// to its provider and use to deduplicate retries.
func DeliveryID(ctx context.Context) domain.ID {
	id, _ := ctx.Value(deliveryIDKey{}).(domain.ID)
	return id
}

// QueuePush persists the notification body and identity with the originating write.
func QueuePush(ctx context.Context, tx store.Tx, ev domain.AuditRow, tier domain.InboxTier, text string, recipient domain.ID) error {
	rows, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventInboxPushRequested}})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return row.EntityID == ev.EntityID && row.EntityKind == ev.EntityKind
	}) {
		return nil
	}
	raw, err := json.Marshal(text)
	if err != nil {
		return err
	}
	ev.Detail.ReasonCode = string(tier)
	ev.Detail.Changes = []domain.FieldChange{{Field: "text", After: raw}}
	if recipient != "" {
		raw, err := json.Marshal(recipient)
		if err != nil {
			return err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: "recipient", After: raw})
	}
	return tx.AppendEvent(ctx, ev)
}

// SendPush sends a committed request. Its identity is stable across transports and retries.
func SendPush(ctx context.Context, notify NotifyFunc, ev domain.AuditRow) (bool, string) {
	var text string
	var recipient domain.ID
	for _, change := range ev.Detail.Changes {
		if change.Field == "text" && json.Unmarshal(change.After, &text) != nil {
			return false, "invalid_notification"
		}
		if change.Field == "recipient" && json.Unmarshal(change.After, &recipient) != nil {
			return false, "invalid_notification"
		}
	}
	ctx = context.WithValue(context.WithValue(ctx, deliveryIDKey{}, ev.EventID), deepLinkKey{}, deepLinkOf(ev))
	accepted, reason, err := notify(WithRecipient(ctx, recipient), domain.InboxTier(ev.Detail.ReasonCode), text)
	switch {
	case err != nil:
		return false, "notifier_failed"
	case !accepted && reason == "":
		return false, "notifier_declined"
	case !accepted:
		return false, reason
	default:
		return true, ""
	}
}
