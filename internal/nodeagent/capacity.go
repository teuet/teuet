package nodeagent

import (
	"fmt"
	"strconv"
	"strings"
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
