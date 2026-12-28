package domain

import (
	"math"
	"regexp"
	"strings"
	"time"
)

type ProcessUsage struct {
	CPUSeconds      *float64 `json:"cpu_seconds,omitempty"`
	PeakBytes       *uint64  `json:"peak_bytes,omitempty"`
	CPUUnavailable  string   `json:"cpu_unavailable,omitempty"`
	PeakUnavailable string   `json:"peak_unavailable,omitempty"`
}

func (u ProcessUsage) Valid() bool {
	return u.CPUSeconds == nil || *u.CPUSeconds >= 0 && !math.IsInf(*u.CPUSeconds, 0)
}

const (
	WaitMemory     = "memory"
	WaitPressure   = "pressure"
	WaitLimit      = "configured limit"
	WaitCheckPlace = "check place"
	WaitPool       = "pool"
	WaitPoolQuota  = "quota"
	WaitNamed      = "named resource" // report total; each wait names its resource
	WaitUnobserved = "unobserved"
)

type LeaseWait struct {
	Minutes     *float64           `json:"minutes,omitempty"`
	ByCause     map[string]float64 `json:"by_cause,omitempty"`
	Unavailable string             `json:"unavailable,omitempty"`
}

var resourceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func ValidResourceName(name string) bool { return resourceName.MatchString(name) }

type NamedResourceUsage struct {
	WaitSeconds float64 `json:"wait_seconds"`
	HeldSeconds float64 `json:"held_seconds"`
}

func (u NamedResourceUsage) Valid() bool {
	return u.WaitSeconds >= 0 && u.HeldSeconds >= 0 &&
		!math.IsInf(u.WaitSeconds, 0) && !math.IsInf(u.HeldSeconds, 0)
}

type NamedResourceStatus struct {
	Total   int        `json:"total"`
	Held    int        `json:"held"`
	Waiting []ID       `json:"waiting,omitempty"`
	Holders map[ID]int `json:"holders,omitempty"`
}

type RunResources struct {
	Named   map[string]NamedResourceUsage `json:"named,omitempty"`
	Process *ProcessUsage                 `json:"process,omitempty"`
	Wait    *LeaseWait                    `json:"lease_wait,omitempty"`
	Cause   string                        `json:"cause,omitempty"`
	Since   *int64                        `json:"since_us,omitempty"`
}

// WaitSpan is the audit record of a closed interval with an observed cause.
type WaitSpan struct {
	Cause string `json:"cause"`
	Start int64  `json:"start"` // ledger microseconds
}

func (r *RunResources) AddWait(cause string, since, at time.Time, detail *EventDetail) {
	if cause == "" || !at.After(since) {
		return
	}
	if r.Wait == nil {
		r.Wait = &LeaseWait{Minutes: new(0.0), ByCause: map[string]float64{}}
	}
	r.Wait.ByCause[cause] += at.Sub(since).Minutes()
	*r.Wait.Minutes += at.Sub(since).Minutes()
	detail.WaitSpan = &WaitSpan{Cause: cause, Start: since.UnixMicro()}
}

func (r *RunResources) ChangeWait(cause string, at time.Time, detail *EventDetail) {
	if r.Since != nil {
		r.AddWait(r.Cause, time.UnixMicro(*r.Since), at, detail)
	}
	r.Cause, r.Since = cause, new(at.UnixMicro())
}

func (r Run) ReportResources() *RunResources {
	out := RunResources{}
	if r.Resources != nil {
		out.Process, out.Wait, out.Named = r.Resources.Process, r.Resources.Wait, r.Resources.Named
	}
	if out.Process == nil {
		out.Process = &ProcessUsage{CPUUnavailable: "process CPU was not reported", PeakUnavailable: "process memory was not reported"}
	}
	switch {
	case r.LeasedAt == nil:
		out.Wait = &LeaseWait{Unavailable: "run ended without a lease"}
	case out.Wait == nil:
		waited := max(0, r.LeasedAt.Sub(r.QueuedAt).Minutes())
		out.Wait = &LeaseWait{Minutes: &waited}
		if waited > 0 {
			out.Wait.Unavailable = "wait cause was not recorded"
		}
	case out.Wait.ByCause[WaitUnobserved] > 0:
		wait := *out.Wait
		wait.Unavailable = "cause unavailable for part of the wait"
		out.Wait = &wait
	}
	return &out
}

type ResourceGroup struct {
	Role        RunRole            `json:"role,omitempty"`
	TaskType    string             `json:"task_type,omitempty"`
	Runs        int                `json:"runs"`
	CPUSeconds  ResourceRange      `json:"cpu_seconds"`
	PeakBytes   ResourceRange      `json:"peak_bytes"`
	WaitMinutes map[string]float64 `json:"wait_minutes,omitempty"`
}

type ResourceRange struct {
	Samples     int      `json:"samples"`
	Median      *float64 `json:"median,omitempty"`
	High        *float64 `json:"high,omitempty"`
	Unavailable string   `json:"unavailable,omitempty"`
}

type ResourceReport struct {
	Window          TimeRange          `json:"window"`
	WaitMinutes     map[string]float64 `json:"wait_minutes"`
	WaitUnavailable string             `json:"wait_unavailable,omitempty"`
	Groups          []ResourceGroup    `json:"groups"`
	Omitted         int                `json:"omitted_groups,omitempty"`
}

type ResourceShortage struct {
	Cause   string    `json:"cause"`
	Items   int       `json:"items"`
	Longest ID        `json:"longest"`
	Since   time.Time `json:"since"`
}

type CapacityShortages struct {
	NamedResources map[ID]map[string]NamedResourceStatus `json:"named_resources,omitempty"`
	Waiting        []ResourceShortage                    `json:"waiting"`
	Fits           []RunRole                             `json:"roles_with_room"`
}

type PoolRunway struct {
	Running  int          `json:"running_writers"`
	Writers  Reading[int] `json:"writers_until_reset"`
	ResetsAt *time.Time   `json:"resets_at,omitempty"`
}

func (w DossierWait) ResourceCause() string {
	if w.WaitingOn == WaitQuota {
		return WaitPoolQuota
	}
	if w.Detail == nil {
		return ""
	}
	token := w.Detail.Token
	switch {
	case w.Detail.Resource != "":
		return w.Detail.Resource
	case strings.HasPrefix(token, "waiting for CPU pressure"), strings.HasPrefix(token, "waiting for memory pressure"):
		return WaitPressure
	case strings.HasPrefix(token, "waiting for memory"):
		return WaitMemory
	case strings.HasPrefix(token, "limit:"), strings.HasPrefix(token, "waiting for given limit"),
		strings.HasPrefix(token, "waiting for automatic"):
		return WaitLimit
	case strings.HasPrefix(token, "waiting for verification"), strings.HasPrefix(token, "waiting for the first check"):
		return WaitCheckPlace
	case strings.HasPrefix(token, "waiting for pool"), strings.HasPrefix(token, "no eligible node or pool"),
		strings.HasPrefix(token, "waiting for capacity of pool"):
		return WaitPool
	}
	return ""
}

func (r *Run) ObserveWait(cause string, at time.Time, detail *EventDetail) {
	if r.Resources == nil {
		r.Resources = &RunResources{}
	}
	if r.Resources.Since == nil {
		r.Resources.Cause = WaitUnobserved
		r.Resources.Since = new(r.QueuedAt.UnixMicro())
	}
	r.Resources.ChangeWait(cause, at, detail)
}

func (r *Run) CloseWait(at time.Time, detail *EventDetail) {
	if at.After(r.QueuedAt) || r.Resources != nil {
		r.ObserveWait("", at, detail)
		r.Resources.Since = nil
	}
}
