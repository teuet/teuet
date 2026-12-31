//go:build linux

package nodeagent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestRunReceiptMeasuresChildResources(t *testing.T) {
	const childAck = "TEUET_TEST_CHILD_ACK"
	if ack := os.Getenv(childAck); ack != "" {
		data := make([]byte, 32<<20)
		for i := range data {
			data[i] = byte(i)
		}
		var digest [32]byte
		for {
			digest = sha256.Sum256(data)
			var usage syscall.Rusage
			if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
				t.Fatal(err)
			}
			if usage.Utime.Nano() >= int64(30*time.Millisecond) {
				break
			}
		}
		fmt.Printf("ready %x\n", digest)
		for {
			if _, err := os.Stat(ack); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
		runtime.KeepAlive(data)
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ack := filepath.Join(t.TempDir(), "sampled")
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{modelRun("resource-run")}}
	machine := roomForOne()
	machine.runMemory = plugin.RunMemory
	var ag *agent
	rt := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
		_, _, err := plugin.StreamDetachedCommand(ctx, "", slices.Concat(os.Environ(), []string{childAck + "=" + ack}), nil,
			func(line []byte) error {
				if err := ag.sampleRunMemory(ctx); err != nil {
					return err
				}
				return os.WriteFile(ack, nil, 0600)
			}, "sh", "-c", `"$@" & wait $!`, "sh", exe, "-test.run=^TestRunReceiptMeasuresChildResources$")
		return err
	}}
	ag = aliceNode(t, Config{Machine: func() Machine { return machine }}, client, rt)
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	if ran, err := ag.RunOnce(ctx); !ran || err != nil {
		t.Fatalf("RunOnce = %v, %v", ran, err)
	}
	if len(client.receipts) != 1 {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	wire, err := json.Marshal(client.receipts[0])
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		ProcessUsage *struct {
			PeakBytes  *uint64  `json:"peak_bytes"`
			CPUSeconds *float64 `json:"cpu_seconds"`
		} `json:"process_usage"`
	}
	if err := json.Unmarshal(wire, &receipt); err != nil {
		t.Fatal(err)
	}
	got := receipt.ProcessUsage
	if got == nil || got.PeakBytes == nil || *got.PeakBytes < 32<<20 || got.CPUSeconds == nil || *got.CPUSeconds < 0.02 {
		t.Fatalf("receipt usage = %+v, want peak memory and CPU from the child", got)
	}
}

// TestShortMergeLeavesMemorySample: the commands of a merge end between two periodic samples, so
// the node reads the memory as one of them starts.
func TestShortMergeLeavesMemorySample(t *testing.T) {
	x := newExternalDrill(t, "fake")
	x.bind("")
	machine := x.node.readMachine()
	machine.runMemory = plugin.RunMemory
	x.node.cfg.Machine = func() Machine { return machine }
	x.create("Land on the local branch")
	x.deliver(x.commit(x.main(), "a.txt=1"))
	lease := x.pull(domain.RunMerge)
	defer x.node.countRun(*lease.Run)()
	receipt := x.node.executeRun(x.ctx, *lease.Run, lease)
	x.equal("merge "+receipt.ErrorMessage, receipt.Outcome, domain.RunSucceeded)
	if usage := receipt.ProcessUsage; usage == nil || usage.PeakBytes == nil || *usage.PeakBytes == 0 {
		t.Fatalf("memory of the merge = %+v, want one sample", usage)
	}
}
