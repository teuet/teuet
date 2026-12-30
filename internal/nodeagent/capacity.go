package nodeagent

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

const (
	// MemoryPerRun is the fallback memory need of one run.
	MemoryPerRun uint64 = 1 << 30 // 1 GiB
	// Keep a larger fallback reserve when neither pressure nor run memory can be read.
	minFreeMemoryFraction = 0.20
	// Pause well before an OOM intervention. The minute average smooths brief reclaim stalls.
	maxFullMemoryPressure = 10.0
	// The minute average smooths bursts. Leave room above ordinary busy hosts
	// (15–20%) and pause before the sustained contention seen at 58%.
	maxSomeCPUPressure = 40.0
	// MaxAutomaticRuns bounds automatic admission against a runaway; high enough
	// that pools, memory, or the queue govern in normal use.
	MaxAutomaticRuns = 32
	// Limit automatic starts when the host cannot guide admission.
	unmeasuredRuns = 2
)

// Machine is a snapshot of host CPU and memory resources available to this process.
type Machine struct {
	Cores                     int      // total machine cores
	CPUSet                    int      // cores this process may actually use; 0 falls back to Cores
	MemoryTotal               uint64   // total RAM in bytes; 0 means unavailable
	MemoryAvailable           uint64   // currently available RAM in bytes
	MemoryUnavailable         string   // reason when the platform could not read memory
	MemoryPressureUnavailable string   // reason when an expected pressure reading is missing
	CPUPressureUnavailable    string   // reason when an expected pressure reading is missing
	cpuSome60                 *float64 // percent of time at least one task stalled for CPU, or nil if unavailable
	memoryFull60              *float64 // percent of time all work stalled for memory, or nil if unavailable
	runMemory                 func([]string) (map[string]uint64, error)
}

func (m Machine) memoryStalled() bool {
	return m.memoryFull60 != nil && *m.memoryFull60 > maxFullMemoryPressure
}

func (m Machine) cpuStalled() bool {
	return m.cpuSome60 != nil && *m.cpuSome60 > maxSomeCPUPressure
}

// CurrentMachine reads the host. It is a variable so that tests do not depend on the host's load.
var CurrentMachine = hostMachine

// UsableCores returns the cores this process may really use, at least 1.
func (m Machine) UsableCores() int {
	if m.CPUSet > 0 {
		return m.CPUSet
	}
	if m.Cores > 0 {
		return m.Cores
	}
	return 1
}

// RunLimitKind names what currently limits starting another model run on a node.
type RunLimitKind string

const (
	LimitNone       RunLimitKind = ""
	LimitPool       RunLimitKind = "pool"
	LimitMemory     RunLimitKind = "memory"
	LimitCPU        RunLimitKind = "cpu"
	LimitConfigured RunLimitKind = "limit"
)

// RunCapacityInput carries the live state needed to decide whether one more run may start.
type RunCapacityInput struct {
	Configured int  // group limit from node.json; 0 means automatic
	Active     int  // occupied places in the group being admitted
	Shared     int  // other model runs that share its automatic ceiling
	CPUCeiling int  // ceiling under CPU pressure; zero ignores CPU pressure
	Verifier   bool // allows an idle check without process measurements
	// Starting charges unsettled model runs and occupied check places without process measurements.
	Starting          int
	ExpectedMemory    uint64  // estimate for the next run; zero uses MemoryPerRun
	HeadroomMemory    uint64  // estimate to keep free; zero uses the current run's estimate or the unmeasured fallback
	UnallocatedMemory uint64  // outstanding reservations beyond measured use
	AllowFirstRun     bool    // the node is idle and may use the first-run memory exception
	Machine           Machine // host cores, CPU set, and memory
	PoolUnavailable   bool    // true when no configured pool can take work (at reserve or circuit open)
	HostingL3         bool    // true when this process only hosts an L3 supervisor
}

// RunCapacity is the single decision shared by node run, its heartbeat, and `teuet do`.
type RunCapacity struct {
	More          int  // additional model runs that can start now
	Allowed       bool // may one more run start here?
	Limit         RunLimitKind
	Reason        string // one-line summary for operators
	memoryStalled bool   // also pauses work that normally bypasses the byte estimate
}

// RunCapacityError says why `node run --once` started no model run.
type RunCapacityError struct{ RunCapacity }

func (e *RunCapacityError) Error() string { return "no run may start here now: " + e.Reason }

// CheckRunCapacity answers whether one more run may start on this machine, and if not, why.
func CheckRunCapacity(in RunCapacityInput) RunCapacity {
	m := in.Machine
	stalled := m.memoryStalled()
	if stalled && (!in.AllowFirstRun || in.Active != 0 || m.MemoryAvailable < 2*MemoryPerRun) {
		return RunCapacity{Limit: LimitMemory, memoryStalled: true,
			Reason: fmt.Sprintf("memory pressure (%.2f%% full stalls over one minute; 0 more runs at once)", *m.memoryFull60)}
	}
	if in.HostingL3 {
		return RunCapacity{Limit: LimitConfigured, Reason: "hosts L3 only (0 runs at once)"}
	}
	ceiling, mode := MaxAutomaticRuns, "automatic"
	active, limit := in.Active+in.Shared, LimitConfigured
	if in.Configured > 0 {
		active, ceiling, mode = in.Active, in.Configured, "given limit"
	} else if m.MemoryTotal == 0 || m.cpuSome60 == nil {
		ceiling, mode = unmeasuredRuns, "safe default (CPU pressure unavailable)"
		if m.MemoryTotal == 0 {
			mode = "safe default (host memory unavailable)"
		}
	}
	if m.cpuStalled() && in.CPUCeiling > 0 && in.CPUCeiling-in.Active < ceiling-active {
		active, ceiling, limit = in.Active, in.CPUCeiling, LimitCPU
		mode = fmt.Sprintf("CPU pressure (%.2f%% some stalls over one minute)", *m.cpuSome60)
	}
	if stalled {
		ceiling = 1
		mode = fmt.Sprintf("memory pressure (%.2f%% full stalls over one minute)", *m.memoryFull60)
	}
	room := ceiling - active
	firstRunOnly := false
	if m.MemoryTotal > 0 {
		expected := in.ExpectedMemory
		if expected == 0 {
			expected = MemoryPerRun
		}
		reserve := float64(expected)
		if in.HeadroomMemory > 0 {
			reserve = float64(in.HeadroomMemory)
		} else if in.ExpectedMemory == 0 && m.memoryFull60 == nil {
			reserve = float64(m.MemoryTotal) * minFreeMemoryFraction
		}
		spare := float64(m.MemoryAvailable) - reserve - float64(in.UnallocatedMemory) - float64(in.Starting)*float64(MemoryPerRun)
		memoryRoom := int(min(float64(ceiling), max(0, spare)/float64(expected)))
		if in.Active == 0 && in.AllowFirstRun {
			switch {
			case m.MemoryAvailable < 2*MemoryPerRun && !(in.Verifier && in.ExpectedMemory == 0):
				memoryRoom = 0
			case memoryRoom < 1:
				memoryRoom = 1
				firstRunOnly = true
			}
		}
		room = min(room, memoryRoom)
	}
	switch {
	case active >= ceiling:
		return RunCapacity{Limit: limit, Reason: fmt.Sprintf("%s (%d runs at once)", mode, ceiling)}
	case in.PoolUnavailable:
		return RunCapacity{Limit: LimitPool, Reason: "pool (at reserve or unavailable; 0 more runs at once)"}
	case room < 1:
		runs := "runs"
		if in.Active == 1 {
			runs = "run"
		}
		charge := fmt.Sprintf("%d starting", in.Starting)
		if in.ExpectedMemory > 0 {
			charge = fmt.Sprintf("%.1f GiB reserved for active runs", float64(in.UnallocatedMemory)/float64(MemoryPerRun))
		}
		return RunCapacity{Limit: LimitMemory, Reason: fmt.Sprintf("memory (%d %s at once, %s; %.1f GiB available)",
			in.Active, runs, charge, float64(m.MemoryAvailable)/float64(MemoryPerRun))}
	case firstRunOnly && !stalled:
		return RunCapacity{Allowed: true, More: room, Reason: fmt.Sprintf("memory (up to 1 run at once; %.1f GiB available)", float64(m.MemoryAvailable)/float64(MemoryPerRun))}
	}
	if active+room < ceiling {
		mode = "memory"
	}
	reason := fmt.Sprintf("%s (up to %d runs at once)", mode, active+room)
	if why := in.Machine.MemoryUnavailable; why != "" {
		reason += ", memory unavailable: " + why
	}
	return RunCapacity{Allowed: true, More: room, Reason: reason}
}

// parseCPUList counts CPUs in a Linux kernel cpuset list such as "0-3,8-11,15".
func parseCPUList(s string) int {
	total := 0
	for part := range strings.SplitSeq(strings.TrimSpace(s), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if loStr, hiStr, ok := strings.Cut(part, "-"); ok {
			lo, err1 := strconv.Atoi(loStr)
			hi, err2 := strconv.Atoi(hiStr)
			if err1 == nil && err2 == nil && hi >= lo {
				total += hi - lo + 1
			}
			continue
		}
		if _, err := strconv.Atoi(part); err == nil {
			total++
		}
	}
	return total
}

// parseMemInfo reads MemTotal and MemAvailable (in bytes) from Linux /proc/meminfo text.
func parseMemInfo(data []byte) (total, avail uint64) {
	var free, buffers, cached uint64
	var hasAvail bool
	for line := range strings.SplitSeq(string(data), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		bytes := kb * 1024
		switch key {
		case "MemTotal":
			total = bytes
		case "MemAvailable":
			avail, hasAvail = bytes, true
		case "MemFree":
			free = bytes
		case "Buffers":
			buffers = bytes
		case "Cached":
			cached = bytes
		}
	}
	if !hasAvail && total > 0 {
		avail = free + buffers + cached
	}
	return total, avail
}

// settleRun ends the startup charge when process memory cannot be measured.
func (a *agent) settleRun(id domain.ID) {
	a.mu.Lock()
	if run := a.runMemory[id]; run != nil && !run.settled {
		run.settled = true
		a.wakePoll()
	}
	a.mu.Unlock()
}

func (a *agent) readMachine() Machine {
	if a.cfg.Machine != nil {
		return a.cfg.Machine()
	}
	return CurrentMachine()
}

// Sample before pulling a lease. Keep the starting charge from before the read
// until a newer sample can account for those processes in system memory.
func (a *agent) capacity() (RunCapacity, *domain.NodeCapacity) {
	a.mu.Lock()
	starts := a.startingRunsLocked()
	a.mu.Unlock()

	machine := a.readMachine()
	if machine.runMemory != nil {
		// Read host memory after refreshing process use so the host reading
		// accounts for allocations already reflected in the process sample.
		a.readRunMemory(machine.runMemory)
		machine = a.readMachine()
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.machine, a.machineRead, a.machineStarts = machine, true, starts
	return a.capacityLocked()
}

func (a *agent) capacityLocked() (RunCapacity, *domain.NodeCapacity) {
	c, room := a.capacityForRepoLocked("")
	for repo := range a.memoryEstimates {
		if repo == "" {
			continue
		}
		_, scoped := a.capacityForRepoLocked(repo)
		if room.ByRepo == nil {
			room.ByRepo = make(map[domain.ID]domain.NodeCapacity)
		}
		room.ByRepo[repo] = *scoped
	}
	return c, room
}

func (a *agent) capacityForRepoLocked(repo domain.ID) (RunCapacity, *domain.NodeCapacity) {
	if !a.machineRead {
		c := RunCapacity{Reason: "waiting for machine capacity"}
		return c, &domain.NodeCapacity{Active: a.activeModels, Reason: c.Reason,
			Checking: a.uncheckedRuntimesLocked(), Verifying: a.activeVerifiers}
	}
	machine := a.machine
	expected, reserved, memory := a.memoryCapacity(machine, repo)
	workers := 0
	for _, run := range a.runMemory {
		if run.role == domain.RunWorker {
			workers++
		}
	}
	input := RunCapacityInput{
		Machine: machine, HostingL3: a.cfg.HostL3 != nil,
		UnallocatedMemory: reserved, AllowFirstRun: len(a.runMemory) == 0,
	}
	if expected == nil {
		input.Starting = max(a.machineStarts, a.startingRunsLocked()) + a.activeVerifiers
	}
	checkInput := input
	checkInput.Configured, checkInput.Active, checkInput.CPUCeiling = a.verifierConfigured, a.activeVerifiers, 1
	checkInput.ExpectedMemory, checkInput.Verifier = expected[domain.RunVerifier], true
	writerInput := input
	writerInput.PoolUnavailable = a.poolUnavailableLocked()
	writerInput.Configured, writerInput.Active, writerInput.CPUCeiling = a.concurrency, workers, max(2, machine.UsableCores()/8)
	writerInput.ExpectedMemory, writerInput.Shared = expected[domain.RunWorker], a.activeModels-workers
	if expected != nil {
		_, measuredWriter := a.expectedMemory(repo, domain.RunWorker)
		_, measuredCheck := a.expectedMemory(repo, domain.RunVerifier)
		if measuredWriter && measuredCheck {
			writerInput.HeadroomMemory, checkInput.HeadroomMemory = checkInput.ExpectedMemory, writerInput.ExpectedMemory
		}
	}
	check, c := CheckRunCapacity(checkInput), CheckRunCapacity(writerInput)
	input.PoolUnavailable = writerInput.PoolUnavailable
	input.Configured, input.Active, input.CPUCeiling = 0, a.activeModels-workers, 0
	input.ExpectedMemory, input.Shared = expected[domain.RunReviewer], 0
	if a.concurrency == 0 {
		input.Shared = workers
	}
	review := CheckRunCapacity(input)
	unqualified := len(a.specs) > 0 && len(a.runtimes) == 0
	if unqualified && (c.Allowed || review.Allowed) {
		c = RunCapacity{Reason: "waiting for runtime qualification"}
		review = c
	}
	room := &domain.NodeCapacity{Active: a.activeModels, More: c.More, Reason: c.Reason, Memory: memory,
		Checking: a.uncheckedRuntimesLocked(), Verifying: a.activeVerifiers, Verifiers: check.More, CheckMemoryLimited: check.Limit == LimitMemory}
	if !review.Allowed && review.Reason != c.Reason {
		room.Reason += domain.ReviewCapacitySeparator + review.Reason
	}
	if !check.Allowed {
		room.Reason += domain.CheckCapacitySeparator + check.Reason
	}
	if review.More != c.More {
		room.ReviewMore = new(review.More)
	}
	for _, role := range domain.MemoryRoles() {
		if expected == nil || unqualified || role == domain.RunWorker || role == domain.RunReviewer || role == domain.RunVerifier {
			continue
		}
		input.ExpectedMemory = expected[role]
		if more := CheckRunCapacity(input).More; more != review.More {
			if room.ByRole == nil {
				room.ByRole = make(map[domain.RunRole]int)
			}
			room.ByRole[role] = more
		}
	}
	return c, room
}

// Count the grant before the next pull, including while the goroutine is starting.
func (a *agent) countRun(run domain.Run) func() {
	if run.Role == domain.RunMerge {
		a.mu.Lock()
		if a.mergeMemory == nil {
			a.mergeMemory = make(map[domain.ID]*runMemory)
		}
		a.mergeMemory[run.ID] = &runMemory{}
		a.mu.Unlock()
		return func() {
			a.mu.Lock()
			delete(a.mergeMemory, run.ID)
			a.mu.Unlock()
			a.wakePoll()
		}
	}
	count := &a.activeModels
	if run.Role == domain.RunVerifier {
		count = &a.activeVerifiers
	}
	memory := &runMemory{role: run.Role, repo: run.MemoryRepo}
	a.mu.Lock()
	if a.runMemory == nil {
		a.runMemory = make(map[domain.ID]*runMemory)
	}
	a.runMemory[run.ID] = memory
	*count++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		*count--
		delete(a.runMemory, run.ID)
		a.notifyCheckCapacityLocked()
		a.mu.Unlock()
		a.wakePoll()
	}
}
