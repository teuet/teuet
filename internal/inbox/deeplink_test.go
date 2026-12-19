package inbox_test

import (
	"context"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
)

// A pushed item carries a portal deep link: an Ask opens focused on its row, anything else on #/now.
func TestSendPushCarriesDeepLink(t *testing.T) {
	for _, tc := range []struct {
		entity domain.EntityKind
		want   string
	}{{domain.EntityAsk, "#/now?ask=e1"}, {domain.EntityAlert, "#/now"}} {
		var got string
		notify := func(ctx context.Context, _ domain.InboxTier, _ string) (bool, string, error) {
			got = inbox.DeepLink(ctx)
			return true, "", nil
		}
		ev := domain.AuditRow{EventID: "ev", EntityKind: tc.entity, EntityID: "e1"}
		if ok, _ := inbox.SendPush(t.Context(), notify, ev); !ok || got != tc.want {
			t.Errorf("%s: ok=%v link=%q, want %q", tc.entity, ok, got, tc.want)
		}
	}
}
