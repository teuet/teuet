package domain

import (
	"cmp"
	"fmt"
	"math"
)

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

// StepUsage summarizes model calls in a run. WaitingTokens counts only confirmed wait-only calls.
type StepUsage struct {
	MedianStepTokens *int64 `json:"median_step_tokens,omitempty"`
	PeakStepTokens   *int64 `json:"peak_step_tokens,omitempty"`
	WaitingTokens    *int64 `json:"waiting_tokens,omitempty"`
}

func (s StepUsage) Valid() bool {
	for _, n := range []*int64{s.MedianStepTokens, s.PeakStepTokens, s.WaitingTokens} {
		if n != nil && *n < 0 {
			return false
		}
	}
	return s.MedianStepTokens == nil || s.PeakStepTokens == nil || *s.MedianStepTokens <= *s.PeakStepTokens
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
	StepUsage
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

// NoTaskType labels confirmed items that have no task type in token reports.
const NoTaskType = "no_task_type"

type ConfirmedTaskTypeTokens struct {
	TaskType string   `json:"task_type"`
	Count    int      `json:"count"`
	Mean     *float64 `json:"mean,omitempty"`
	Median   *float64 `json:"median,omitempty"`
}

type ConfirmedTokenCost struct {
	Count        int                       `json:"count"`
	Mean         *float64                  `json:"mean,omitempty"`
	Median       *float64                  `json:"median,omitempty"`
	TopTenthMean *float64                  `json:"top_tenth_mean,omitempty"`
	ByTaskType   []ConfirmedTaskTypeTokens `json:"by_task_type,omitempty"`
}

type TokenReport struct {
	Resources     *ResourceReport    `json:"resources,omitempty"`
	Total         *int64             `json:"total_tokens"`
	Stages        []TokenGroup       `json:"stages"`
	FurtherRounds []TokenGroup       `json:"further_rounds,omitempty"`
	Waste         []TokenGroup       `json:"waste"`
	Confirmed     ConfirmedTokenCost `json:"confirmed"`
	Expensive     []ExpensiveRun     `json:"expensive"`
	// SupervisorNotAssigned is the part of the supervisor stage that no item is the ground for.
	SupervisorNotAssigned *int64 `json:"supervisor_not_assigned,omitempty"`
}

// ItemTokens sets what a supervisor spent on an item beside what its workers spent.
type ItemTokens struct {
	Workers        int64 `json:"workers"`
	WorkersMissing int   `json:"workers_missing,omitempty"` // finished rounds without a number
	Supervisor     int64 `json:"supervisor"`
}

// TokensByItem adds up the finished worker rounds and the assigned hosted_l3.token_usage events.
func TokensByItem(runs []Run, events []AuditRow) map[ID]ItemTokens {
	items := make(map[ID]ItemTokens)
	for _, r := range runs {
		if r.DossierID == nil || r.Role != RunWorker || r.Kind != KindItem || r.LeasedAt == nil || r.EndedAt == nil {
			continue
		}
		t := items[*r.DossierID]
		if r.Tokens != nil {
			t.Workers += *r.Tokens
		} else {
			t.WorkersMissing++
		}
		items[*r.DossierID] = t
	}
	for _, ev := range events {
		if up := ev.Detail.TokenIncrease; ev.Kind == EventHostedTokenUsage && up != nil && up.Item != "" && up.Tokens != nil {
			t := items[up.Item]
			t.Supervisor += *up.Tokens
			items[up.Item] = t
		}
	}
	return items
}

func (t ItemTokens) String() string {
	text := fmt.Sprintf("workers %d", t.Workers)
	if t.WorkersMissing > 0 {
		text += fmt.Sprintf(" (%d rounds without a number)", t.WorkersMissing)
	}
	if t.Supervisor == 0 {
		return text + ", supervisor none assigned"
	}
	text += fmt.Sprintf(", supervisor %d", t.Supervisor)
	if t.Workers > 0 {
		text += fmt.Sprintf(" (%.0f%%)", 100*float64(t.Supervisor)/float64(t.Workers))
	}
	return text
}

// TokenWasteShare is the hourly detector's 24-hour measure for one person.
type TokenWasteShare struct {
	Owner          ID               `json:"owner"`
	Total          int64            `json:"total_tokens"`
	Waste          int64            `json:"waste_tokens"`
	Share          float64          `json:"share_percent"`
	RepeatedRounds int              `json:"repeated_rounds"`
	FinishedRounds int              `json:"finished_rounds"`
	Unmeasured     int              `json:"unmeasured_runs"`
	KindUnmeasured int              `json:"unmeasured_kind_rounds"`
	Unavailable    string           `json:"unavailable,omitempty"`
	Parts          []TokenWastePart `json:"parts"`
}

type TokenWastePart struct {
	Cause  string          `json:"cause"`
	Tokens int64           `json:"tokens"`
	Share  float64         `json:"share_percent"`
	Runs   []TokenWasteRun `json:"largest_runs"`
}

type TokenWasteRun struct {
	Item                ID     `json:"item,omitempty"`
	Handle              string `json:"handle,omitempty"`
	Round               int    `json:"round,omitempty"`
	RunID               ID     `json:"run_id,omitempty"`
	Session             ID     `json:"session,omitempty"`
	Tokens              int64  `json:"tokens"`
	Waste               int64  `json:"waste_tokens"`
	ModelCalls          *int64 `json:"model_calls,omitempty"`
	MedianTokensPerCall *int64 `json:"median_tokens_per_call,omitempty"`
	BeforeFirstWrite    *int64 `json:"tokens_before_first_write,omitempty"`
}

func (r TokenWasteRun) String() string {
	label := fmt.Sprintf("%s round %d (run %s)", cmp.Or(r.Handle, string(r.Item)), r.Round, r.RunID)
	if r.Session != "" {
		label = "supervisor session " + string(r.Session)
		if r.Item != "" {
			label += " on " + string(r.Item)
		}
	}
	label += fmt.Sprintf(", %d tokens (%d counted)", r.Tokens, r.Waste)
	for _, field := range []struct {
		name  string
		value *int64
	}{
		{"model calls", r.ModelCalls},
		{"median tokens per call", r.MedianTokensPerCall},
		{"tokens before first write", r.BeforeFirstWrite},
	} {
		if field.value != nil {
			label += fmt.Sprintf(", %d %s", *field.value, field.name)
		}
	}
	return label
}

func (s TokenWasteShare) String() string {
	text := "Token waste, 24 h: "
	if s.Unavailable != "" {
		return text + "no data (" + s.Unavailable + ")"
	}
	return text + fmt.Sprintf("%.1f%% of tokens (%d of %d)", s.Share, s.Waste, s.Total)
}

// TokenWasteMeasures records the three shares for one day's comparison.
type TokenWasteMeasures struct {
	Waste    CountedShare `json:"waste"`
	Repeated CountedShare `json:"repeated_rounds"`
	Problems CountedShare `json:"post_merge_problems"`
}

type CountedShare struct {
	Percent *float64 `json:"percent,omitempty"`
	Count   int64    `json:"count"`
	Total   int64    `json:"total"`
}

func (s CountedShare) String() string {
	value := "unknown"
	if s.Percent != nil {
		value = fmt.Sprintf("%.1f%%", *s.Percent)
	}
	return fmt.Sprintf("%s (%d/%d)", value, s.Count, s.Total)
}

func (b TokenWasteMeasures) Compare(a TokenWasteMeasures) string {
	return fmt.Sprintf("waste %s to %s, repeated rounds %s to %s, and post-merge problems %s to %s",
		b.Waste, a.Waste, b.Repeated, a.Repeated, b.Problems, a.Problems)
}

type TokenWasteChange struct {
	AlertID ID `json:"alert_id"`
	AlertAnswer
}
