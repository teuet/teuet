package nodeagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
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

// TestEndedRunKeepsProcessMeasurement: L0 ended a run that was still at work and refuses its
// receipt. The node then reports once what it measured, for a merge and a check too.
func TestEndedRunKeepsProcessMeasurement(t *testing.T) {
	x := newExternalDrill(t, "fake")
	x.bind("")
	x.create("Land on the local branch")
	x.deliver(x.commit(x.main(), "a.txt=1"))
	lease := x.pull(domain.RunMerge)
	x.clock.at = x.clock.at.Add(dispatch.LeaseTTL + time.Second)
	x.ok(x.l0.Sweep(x.ctx))
	x.equal("run still live", x.live(*lease.Run), false)

	x.ok(x.node.runClaimedLease(x.ctx, lease))
	x.ok(x.db.View(x.ctx, func(r store.Reader) error {
		run, err := r.Run(x.ctx, lease.Run.ID)
		if err == nil && (run.Resources == nil || run.Resources.Process == nil) {
			t.Fatalf("resources of the ended run = %+v, want what the node measured", run.Resources)
		}
		return err
	}))
}

// TestFailedMemoryReadKeepsEarlierPeak: one read that fails does not take back the samples
// before it.
func TestFailedMemoryReadKeepsEarlierPeak(t *testing.T) {
	machine := roomForOne()
	reads := 0
	machine.runMemory = func([]string) (map[string]uint64, error) {
		if reads++; reads > 1 {
			return nil, errors.New("cannot read process PSS")
		}
		return map[string]uint64{"mark": 5 << 20}, nil
	}
	ag := aliceNode(t, Config{Machine: func() Machine { return machine }}, &fakeKernelClient{}, &fakeRuntime{})
	defer ag.countRun(domain.Run{ID: "run", Role: domain.RunWorker})()
	ag.markRunMemory("run", "mark")
	for range 2 {
		if err := ag.sampleRunMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if usage := ag.processUsage("run", &runCPU{}); usage.PeakBytes == nil || *usage.PeakBytes != 5<<20 {
		t.Fatalf("process usage = %+v, want the peak of the first sample", usage)
	}
}
