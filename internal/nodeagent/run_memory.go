package nodeagent

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const (
	memorySampleInterval = 2 * time.Second
	runMemoryWindow      = 3 * time.Minute
)

type runMemory struct {
	role          domain.RunRole
	repo          domain.ID
	mark          string
	settled       bool
	sampleFailed  bool
	current, peak uint64
	firstSample   time.Time
	recent        []memoryPeak
}

type memoryPeak struct {
	at    time.Time
	bytes uint64
}

func (a *agent) expectedMemory(repo domain.ID, role domain.RunRole) (uint64, bool) {
	peak, ok := a.memoryEstimates[repo][role]
	if !ok {
		peak, ok = a.memoryEstimates[""][role]
	}
	if !ok {
		return MemoryPerRun, false
	}
	return peak, true
}

func (a *agent) markRunMemory(id domain.ID, mark string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if run := a.runMemory[id]; run != nil {
		run.mark = mark
	}
	if run := a.mergeMemory[id]; run != nil {
		run.mark = mark
	}
}

func (a *agent) sampleRunMemory(context.Context) error {
	read := a.readMachine().runMemory
	a.readRunMemory(read)
	if read != nil {
		a.sampleMemory(read, true)
	}
	return nil
}

// sampleShortMerge reads the memory of a merge without a sample as one of its commands starts:
// they can all end between two periodic samples.
func (a *agent) sampleShortMerge(id domain.ID) {
	a.mu.Lock()
	run := a.mergeMemory[id]
	sampled := run == nil || run.peak > 0
	a.mu.Unlock()
	if read := a.readMachine().runMemory; !sampled && read != nil {
		a.sampleMemory(read, true)
	}
}

func (a *agent) readRunMemory(read func([]string) (map[string]uint64, error)) {
	if read == nil {
		return
	}
	a.sampleMemory(read, false)
}

// Merge memory is sampled separately because merges do not reserve model or check room.
func (a *agent) sampleMemory(read func([]string) (map[string]uint64, error), merges bool) {
	a.memorySampleMu.Lock()
	defer a.memorySampleMu.Unlock()
	a.mu.Lock()
	runs := a.runMemory
	if merges {
		runs = a.mergeMemory
		if len(runs) == 0 {
			a.mu.Unlock()
			return
		}
	}
	var marks []string
	for _, run := range runs {
		if run.mark != "" {
			marks = append(marks, run.mark)
		}
	}
	a.mu.Unlock()

	samples, err := read(marks)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !merges {
		a.memoryError = err
	}
	now := a.now()
	for _, run := range runs {
		if err != nil {
			run.sampleFailed = true
		}
		if bytes, ok := samples[run.mark]; ok {
			run.current = bytes
			run.peak = max(run.peak, bytes)
			if merges {
				continue
			}
			if run.firstSample.IsZero() && bytes > 0 {
				run.firstSample = now
			}
			run.recent = slices.DeleteFunc(run.recent, func(sample memoryPeak) bool {
				return now.Sub(sample.at) >= runMemoryWindow
			})
			run.recent = append(run.recent, memoryPeak{at: now, bytes: bytes})
		}
	}
}

func (a *agent) startingRunsLocked() int {
	starting := 0
	for _, run := range a.runMemory {
		if !run.settled && run.role != domain.RunVerifier {
			starting++
		}
	}
	return starting
}

// memoryCapacity reserves only the gap above current use, which is already reflected
// in host memory. The role estimate is a floor while the run is establishing its peak.
func (a *agent) memoryCapacity(machine Machine, repo domain.ID) (expected map[domain.RunRole]uint64, reserved uint64, report string) {
	switch {
	case machine.MemoryTotal == 0:
		return nil, 0, "memory limit unavailable (host memory unavailable)"
	case machine.runMemory == nil:
		report = "process tree measurement unavailable on this system"
	case a.memoryError != nil:
		report = a.memoryError.Error()
	}
	if report != "" {
		return nil, 0, "1 GiB per starting model run or occupied check place (default, " + report + ")"
	}
	now := a.now()
	roles := domain.MemoryRoles()
	labels := [...]string{"worker", "review", "check", "coordinator", "auditor", "proposer"}
	expected = make(map[domain.RunRole]uint64, len(roles))
	for i, role := range roles {
		var measured bool
		expected[role], measured = a.expectedMemory(repo, role)
		source := "default, no recent samples"
		if measured {
			source = "recent process tree peaks"
		}
		if i > 0 {
			report += ", "
		}
		report += fmt.Sprintf("%s %.2f GiB (%s)", labels[i], float64(expected[role])/float64(MemoryPerRun), source)
	}
	for _, run := range a.runMemory {
		need := run.current
		for _, sample := range run.recent {
			if now.Sub(sample.at) < runMemoryWindow {
				need = max(need, sample.bytes)
			}
		}
		if run.firstSample.IsZero() || now.Sub(run.firstSample) < runMemoryWindow {
			peak, _ := a.expectedMemory(run.repo, run.role)
			need = max(need, peak)
		}
		reserved += need - run.current
	}
	return expected, reserved, report
}

type runCPU struct {
	mu         sync.Mutex
	seconds    float64
	measured   bool
	incomplete bool
}

func (c *runCPU) observe(state *os.ProcessState, incomplete bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.incomplete = c.incomplete || incomplete
	if state != nil {
		c.measured = true
		c.seconds += (state.UserTime() + state.SystemTime()).Seconds()
	}
}

func (a *agent) processUsage(id domain.ID, cpu *runCPU) *domain.ProcessUsage {
	u := &domain.ProcessUsage{}
	cpu.mu.Lock()
	switch {
	case runtime.GOOS != "linux":
		u.CPUUnavailable = "process tree CPU is unavailable on this system"
	case cpu.incomplete:
		u.CPUUnavailable = "command ended without accounting for all descendants"
	case !cpu.measured:
		u.CPUUnavailable = "no command CPU was reported"
	default:
		u.CPUSeconds = new(cpu.seconds)
	}
	cpu.mu.Unlock()

	supported := a.readMachine().runMemory != nil
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.runMemory[id]
	if run == nil {
		run = a.mergeMemory[id]
	}
	switch {
	case !supported:
		u.PeakUnavailable = "process tree memory is unavailable on this system"
	case run != nil && run.peak > 0:
		// One failed read does not take back what the other samples measured.
		u.PeakBytes = new(run.peak)
	case run != nil && run.sampleFailed:
		u.PeakUnavailable = "process tree memory sampling failed"
	default:
		u.PeakUnavailable = "no process tree memory sample"
	}
	return u
}
