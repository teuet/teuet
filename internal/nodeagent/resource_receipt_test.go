package nodeagent

import (
	"testing"

	"github.com/teuet/teuet/internal/kernel"
)

func TestRunReceiptReportsMissingResources(t *testing.T) {
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{modelRun("unmeasured-run")}}
	ag := aliceNode(t, Config{Machine: roomForOne}, client, &fakeRuntime{})
	ran, err := ag.RunOnce(t.Context())
	if !ran || err != nil || len(client.receipts) != 1 {
		t.Fatalf("RunOnce = %v, %v, receipts %d", ran, err, len(client.receipts))
	}
	got := client.receipts[0].ProcessUsage
	if got == nil || got.PeakBytes != nil || got.CPUSeconds != nil || got.PeakUnavailable == "" || got.CPUUnavailable == "" {
		t.Fatalf("process usage = %+v, want two unavailable readings with reasons", got)
	}
}
