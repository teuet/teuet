package nodeagent

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// TestRunHardCapStopsRuntime covers G1: the node enforces the run hard cap (SPEC
// §10.1) during execution, on the only measurement it has — streamed Usage events
// — and nowhere else. A runtime that keeps reporting growing cost past the run's
// cap is stopped (its context cancelled) and the receipt is classified as a clear,
// reusable cost_cap failure rather than settled as a success.
func TestRunHardCapStopsRuntime(t *testing.T) {
	cap := 1.0
	run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", DossierID: ptr(domain.ID("dossier")), CostCapUSD: &cap}
	client := &fakeKernelClient{}
	client.pulls = []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "do the work"}}

	var emitted []float64
	runtime := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		basis := domain.BasisMeasured
		for _, cost := range []float64{0.3, 0.6, 0.9, 1.2, 1.5, 1.8} {
			c := cost
			if err := emit(plugin.Event{Usage: &plugin.Usage{Cost: &c, Basis: &basis}}); err != nil {
				return err
			}
			emitted = append(emitted, cost)
			if ctx.Err() != nil {
				return ctx.Err()
			}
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
	receipt := client.receipts[0]
	if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorCostCap) {
		t.Fatalf("receipt = %+v, want a cost_cap failure", receipt)
	}
	if !strings.Contains(receipt.ErrorMessage, "1.2000") || !strings.Contains(receipt.ErrorMessage, "1.0000") {
		t.Fatalf("receipt message = %q, want the crossing cost and the cap", receipt.ErrorMessage)
	}
	// The runtime must not have been left to run past the cap: the fourth emission
	// (1.2, the first over the 1.0 cap) is the last one the node let through before
	// its cancellation reached the fake's own ctx.Err() check.
	if len(emitted) > 5 {
		t.Fatalf("runtime kept emitting after the cap was crossed: %v", emitted)
	}
}

func TestMultiRepoWorkerSharesRunCap(t *testing.T) {
	for _, firstCost := range []float64{0.7, 1.0} {
		t.Run(fmt.Sprintf("first repo costs %.1f", firstCost), func(t *testing.T) {
			ctx := t.Context()
			cap := 1.0
			run := domain.Run{ID: "worker", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", CostCapUSD: &cap}
			pull := kernel.PullLeaseResult{PathClaims: []domain.PathClaim{{RepoID: "first"}, {RepoID: "second"}}}
			var calls, secondEvents int
			runtime := &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				calls++
				costs := []float64{firstCost}
				if calls == 2 {
					costs = []float64{0.2, 0.4, 0.7}
				}
				for _, cost := range costs {
					if calls == 2 {
						secondEvents++
					}
					if err := emit(plugin.Event{Usage: &plugin.Usage{Cost: &cost, Basis: ptr(domain.BasisMeasured)}}); err != nil {
						return err
					}
					if ctx.Err() != nil {
						return ctx.Err()
					}
				}
				testGit(t, req.CWD, "commit", "--allow-empty", "-m", "delivery")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}}
			ag := &agent{
				cfg: Config{CASRoot: t.TempDir(), RepoRoots: map[domain.ID]string{
					"first": testRepository(t), "second": testRepository(t),
				}},
				runtimes: map[string]plugin.Runtime{"fake": runtime}, worktrees: NewGitWorktreeManager(t.TempDir()),
			}
			receipt := ag.executeWorkerRun(ctx, run, pull)
			if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorCostCap) || receipt.DeliverySHA256 != nil {
				t.Fatalf("want cost_cap failure without delivery, got %+v", receipt)
			}
			wantCalls, wantEvents, wantCost := 2, 2, 1.1
			if firstCost == cap {
				wantCalls, wantEvents, wantCost = 1, 0, cap
			}
			if calls != wantCalls || secondEvents != wantEvents || receipt.Cost == nil || math.Abs(*receipt.Cost-wantCost) > 1e-9 {
				t.Fatalf("calls=%d, second events=%d, cost=%v, want %d, %d, %.2f", calls, secondEvents, receipt.Cost, wantCalls, wantEvents, wantCost)
			}
		})
	}
}

// TestRunUnderCapSucceeds guards against a false positive: a run that stays at or
// under its cap is unaffected.
func TestRunUnderCapSucceeds(t *testing.T) {
	cap := 1.0
	run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", DossierID: ptr(domain.ID("dossier")), CostCapUSD: &cap}
	client := &fakeKernelClient{}
	client.pulls = []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "do the work"}}

	runtime := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		basis := domain.BasisMeasured
		c := 0.5
		if err := emit(plugin.Event{Usage: &plugin.Usage{Cost: &c, Basis: &basis}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	ag := &agent{client: client, runtimes: map[string]plugin.Runtime{"fake": runtime}, activeLeases: make(map[domain.ID]int64)}

	worked, err := ag.RunOnce(t.Context())
	if err != nil || !worked {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded || client.receipts[0].ErrorClass != "" {
		t.Fatalf("receipt = %+v, want a plain success", client.receipts[0])
	}
}

// TestRunWithNoCapNeverStops covers runs the dispatcher could not derive a cap for
// (CostCapUSD nil): the node must not invent one.
func TestRunWithNoCapNeverStops(t *testing.T) {
	run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", DossierID: ptr(domain.ID("dossier"))}
	client := &fakeKernelClient{}
	client.pulls = []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "do the work"}}

	runtime := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		basis := domain.BasisMeasured
		c := 100.0
		if err := emit(plugin.Event{Usage: &plugin.Usage{Cost: &c, Basis: &basis}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	ag := &agent{client: client, runtimes: map[string]plugin.Runtime{"fake": runtime}, activeLeases: make(map[domain.ID]int64)}

	worked, err := ag.RunOnce(t.Context())
	if err != nil || !worked {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipt = %+v, want success with no cap to enforce", client.receipts[0])
	}
}
