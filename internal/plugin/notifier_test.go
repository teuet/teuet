package plugin

import (
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestNotifierReplyFormsAndExitFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture string
		status  string
		want    NotifyResult
	}{
		// The exit codes disagree with the replies so fallback cannot pass these cases.
		{"handshake reply", "notifier-handshake.jsonl", "7", NotifyResult{Accepted: true}},
		{"bare reply", "notifier-bare.jsonl", "0", NotifyResult{Reason: "channel unavailable"}},
		{"silent success", "", "0", NotifyResult{Accepted: true}},
		{"silent failure", "", "7", NotifyResult{Reason: "notifier exited with code 7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fixture string
			if tc.fixture != "" {
				fixture = filepath.Join(transcriptDir, tc.fixture)
			}
			n := NewCommandNotifier("sh", "-c", `cat >/dev/null; if [ -n "$1" ]; then cat "$1" || exit; fi; exit "$2"`, "notifier", fixture, tc.status)
			got, err := n.Notify(t.Context(), NotifyRequest{Tier: domain.InboxP0, Text: "example alert"})
			if err != nil || got != tc.want {
				t.Fatalf("Notify = (%+v, %v), want (%+v, nil)", got, err, tc.want)
			}
		})
	}
}
