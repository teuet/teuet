package nodeagent

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const (
	memorySampleInterval = 2 * time.Second
	runMemoryWindow      = 3 * time.Minute
	memoryHistoryAge     = 30 * time.Minute
	memoryHistorySize    = 16
)

type runMemory struct {
	role          domain.RunRole
	mark          string
	settled       bool
	current, peak uint64
	firstSample   time.Time
	recent        []memoryPeak
}

type memoryPeak struct {
	at    time.Time
	bytes uint64
}

func memoryRole(role domain.RunRole) domain.RunRole {
	switch role {
	case domain.RunWorker, domain.RunVerifier:
		return role
	default:
		return domain.RunReviewer
	}
}

// estimateMemory is called under the agent lock. The upper quartile of recent peaks
// keeps a single high reading out of the estimate as soon as another run has been seen.
func (a *agent) estimateMemory(role domain.RunRole, now time.Time) (uint64, bool) {
	var peaks []uint64
	for _, peak := range a.memoryHistory[role] {
		if now.Sub(peak.at) < memoryHistoryAge {
			peaks = append(peaks, peak.bytes)
		}
	}
	if len(peaks) == 0 {
		return MemoryPerRun, false
	}
	slices.Sort(peaks)
	return peaks[(len(peaks)-1)*3/4], true
}

func (a *agent) markRunMemory(id domain.ID, mark string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if run := a.runMemory[id]; run != nil {
		run.mark = mark
	}
}

func (a *agent) sampleRunMemory(context.Context) error {
	a.readRunMemory(a.readMachine().runMemory)
	return nil
}

func (a *agent) readRunMemory(read func([]string) (map[string]uint64, error)) {
	if read == nil {
		return
	}
	a.memorySampleMu.Lock()
	defer a.memorySampleMu.Unlock()
	a.mu.Lock()
	var marks []string
	for _, run := range a.runMemory {
		if run.mark != "" {
			marks = append(marks, run.mark)
		}
	}
	a.mu.Unlock()

	samples, err := read(marks)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.memoryError = err
	now := a.now()
	for _, run := range a.runMemory {
		if bytes, ok := samples[run.mark]; ok {
			run.current = bytes
			run.peak = max(run.peak, bytes)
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
func (a *agent) memoryCapacity(machine Machine) (expected map[domain.RunRole]uint64, reserved uint64, report string) {
	switch {
	case machine.MemoryTotal == 0:
		return nil, 0, "memory limit unavailable (host memory unavailable)"
	case machine.runMemory == nil:
		report = "process tree measurement unavailable on this system"
	case a.memoryError != nil:
		report = a.memoryError.Error()
	}
	if report != "" {
		return nil, 0, "1 GiB per model run (default, " + report + ")"
	}
	now := a.now()
	roles := [...]domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunVerifier}
	labels := [...]string{"worker", "review", "check"}
	expected = make(map[domain.RunRole]uint64, len(roles))
	for i, role := range roles {
		var measured bool
		expected[role], measured = a.estimateMemory(role, now)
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
			need = max(need, expected[memoryRole(run.role)])
		}
		reserved += need - run.current
	}
	return expected, reserved, report
}
