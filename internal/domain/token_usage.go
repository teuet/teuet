package domain

import "math"

// UsageScope states whether a runtime adapter's usage numbers are for one run or the whole session.
type UsageScope string

const (
	UsageScopeRun     UsageScope = "run"
	UsageScopeSession UsageScope = "session"
)

// RunCause records why L0 queued a run.
type RunCause string

const (
	RunCauseFirst       RunCause = "first"
	RunCauseRejected    RunCause = "rejected"
	RunCauseConflict    RunCause = "conflict"
	RunCauseFailedCheck RunCause = "failed_check"
	RunCauseGoalChanged RunCause = "goal_changed"
	RunCauseInterrupted RunCause = "interrupted"
)

const (
	TokensUnavailableUnknownPrior = "unknown_earlier_session_total"
	TokensUnavailableInterrupted  = "interrupted_before_usage"
)

// SessionUsage holds the vendor's raw cumulative session totals from the end of a session-counting run.
type SessionUsage struct {
	TokenParts
	Tokens *int64   `json:"tokens,omitempty"`
	Cost   *float64 `json:"cost,omitempty"`
}

// TokenParts are optional runtime measurements. Input includes cache writes.
type TokenParts struct {
	Input     *int64 `json:"input,omitempty"`
	CacheRead *int64 `json:"cache_read,omitempty"`
	Output    *int64 `json:"output,omitempty"`
	Turns     *int64 `json:"turns,omitempty"`
}

func (p TokenParts) Valid() bool {
	for _, n := range []*int64{p.Input, p.CacheRead, p.Output, p.Turns} {
		if n != nil && *n < 0 {
			return false
		}
	}
	return true
}

// Add preserves missing measurements when combining two executions.
func (p TokenParts) Add(q TokenParts) TokenParts {
	add := func(a, b *int64) *int64 {
		if a == nil || b == nil || *a < 0 || *b < 0 || *b > math.MaxInt64-*a {
			return nil
		}
		return new(*a + *b)
	}
	return TokenParts{add(p.Input, q.Input), add(p.CacheRead, q.CacheRead), add(p.Output, q.Output), add(p.Turns, q.Turns)}
}

type TokenTally struct {
	Tokens *int64 `json:"tokens"`
	TokenParts
	Unavailable string `json:"unavailable,omitempty"`
}

type TokenGroup struct {
	Name string `json:"name"`
	Runs int    `json:"runs"`
	TokenTally
	Share          *float64 `json:"share,omitempty"`
	WorkingSeconds *float64 `json:"working_seconds,omitempty"`
	WaitingSeconds *float64 `json:"waiting_seconds,omitempty"`
}

type ExpensiveRun struct {
	ID    ID     `json:"id"`
	Item  ID     `json:"item,omitempty"`
	Stage string `json:"stage"`
	Model string `json:"model,omitempty"`
	TokenTally
	BeforeFirstWrite *int64   `json:"before_first_write,omitempty"`
	AfterFirstWrite  *int64   `json:"after_first_write,omitempty"`
	WorkingSeconds   *float64 `json:"working_seconds,omitempty"`
	WaitingSeconds   *float64 `json:"waiting_seconds,omitempty"`
	InputPerTurn     *float64 `json:"input_per_turn,omitempty"`
}

// DurationShare summarizes total recorded working time for one check or Go test package in the window.
type DurationShare struct {
	Name           string  `json:"name"`
	Runs           int     `json:"runs"`
	WorkingSeconds float64 `json:"working_seconds"`
	Share          float64 `json:"share"`
}

// CheckTimings lists the slowest checks and Go test packages of the Efficiency window.
type CheckTimings struct {
	TotalCheckSeconds   float64         `json:"total_check_seconds"`
	SlowestChecks       []DurationShare `json:"slowest_checks,omitempty"`
	TotalPackageSeconds float64         `json:"total_package_seconds"`
	SlowestPackages     []DurationShare `json:"slowest_packages,omitempty"`
}

type ConfirmedTokenCost struct {
	Count        int      `json:"count"`
	Mean         *float64 `json:"mean,omitempty"`
	Median       *float64 `json:"median,omitempty"`
	TopTenthMean *float64 `json:"top_tenth_mean,omitempty"`
}

type TokenReport struct {
	Total         *int64             `json:"total_tokens"`
	Stages        []TokenGroup       `json:"stages"`
	FurtherRounds []TokenGroup       `json:"further_rounds,omitempty"`
	Waste         []TokenGroup       `json:"waste"`
	Confirmed     ConfirmedTokenCost `json:"confirmed"`
	Expensive     []ExpensiveRun     `json:"expensive"`
}
