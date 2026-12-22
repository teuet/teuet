package nodeagent

import (
	"context"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// TestNodeReceiptCarriesRuntimeApproach proves the node carries the runtime's "Approach:"
// extraction (plugin.Event.Approach, which rides alongside its own Output event) onto the
// worker run's receipt, bounded and redacted like every other receipt text field, instead of
// dropping it on the floor (dossier id-VEGFAQMLCZ7O5LV4ROHU7NL64Z).
func TestNodeReceiptCarriesRuntimeApproach(t *testing.T) {
	t.Run("approach text rides onto the receipt", func(t *testing.T) {
		run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", DossierID: ptr(domain.ID("dossier"))}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}, Brief: "do the work"}}}
		runtime := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{Output: "done", Approach: "Mapped requirement 1 by X and requirement 2 by Y."}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}}
		ag := &agent{client: client, runtimes: map[string]plugin.Runtime{"fake": runtime}, activeLeases: make(map[domain.ID]int64)}

		worked, err := ag.RunOnce(t.Context())
		if err != nil || !worked {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		want := "Mapped requirement 1 by X and requirement 2 by Y."
		if got := client.receipts[0].Approach; got != want {
			t.Fatalf("receipt.Approach = %q, want %q", got, want)
		}
	})

	t.Run("approach is redacted and bounded to domain.MaxApproachBytes", func(t *testing.T) {
		run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", DossierID: ptr(domain.ID("dossier"))}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}, Brief: "do the work"}}}
		secret := "sk-ant-abcdefghijklmnop"
		longApproach := "token=" + secret + " " + strings.Repeat("x", domain.MaxApproachBytes+1000)
		runtime := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{Approach: longApproach}); err != nil {
				return err
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}}
		ag := &agent{client: client, runtimes: map[string]plugin.Runtime{"fake": runtime}, activeLeases: make(map[domain.ID]int64)}

		worked, err := ag.RunOnce(t.Context())
		if err != nil || !worked {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		got := client.receipts[0].Approach
		if len(got) > domain.MaxApproachBytes {
			t.Fatalf("receipt.Approach length %d exceeds %d", len(got), domain.MaxApproachBytes)
		}
		if strings.Contains(got, secret) {
			t.Fatalf("receipt.Approach leaked the secret: %q", got[:min(60, len(got))])
		}
	})
}
