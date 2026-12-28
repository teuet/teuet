package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"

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

func TestRunReceiptCollectsNamedResourceUsage(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, NodeConfigName)
	writeConfigFile(t, config, `{"resources":{"compile":2}}`)
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{modelRun("resource-run")}}
	rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
		dir := req.Env[ResourceReceiptsEnv]
		if dir == "" || req.Env["TEUET_RUN_ID"] != "resource-run" || req.Env["TEUET_HOME"] != home {
			t.Fatal("run did not receive the resource environment")
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{
			"use-first":      `{"compile":{"wait_seconds":3,"held_seconds":5}}`,
			"use-second":     `{"compile":{"wait_seconds":2,"held_seconds":4},"lint":{"held_seconds":1}}`,
			"use-incomplete": `{"compile":`,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}}
	ag := aliceNode(t, Config{Machine: roomForOne, ConfigFile: config}, client, rt)
	ran, err := ag.RunOnce(t.Context())
	if !ran || err != nil || len(client.receipts) != 1 {
		t.Fatalf("RunOnce = %v, %v, receipts %d", ran, err, len(client.receipts))
	}
	if got := client.receipts[0].NamedResourceUsage; len(got) != 2 ||
		got["compile"] != (domain.NamedResourceUsage{WaitSeconds: 5, HeldSeconds: 9}) ||
		got["lint"].HeldSeconds != 1 {
		t.Fatalf("named resource usage = %+v", got)
	}
}
