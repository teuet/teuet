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

// TokenParts are optional runtime measurements. Input excludes cache writes when CacheWrite is
// known. Without it, Input includes any writes the runtime did not report on their own.
type TokenParts struct {
	Input      *int64 `json:"input,omitempty"`
	CacheWrite *int64 `json:"cache_write,omitempty"`
	CacheRead  *int64 `json:"cache_read,omitempty"`
	Output     *int64 `json:"output,omitempty"`
	Turns      *int64 `json:"turns,omitempty"`
}

func (p TokenParts) Valid() bool {
	for _, n := range []*int64{p.Input, p.CacheWrite, p.CacheRead, p.Output, p.Turns} {
		if n != nil && *n < 0 {
			return false
		}
	}
	return true
}

// CachedInputParts splits a count whose input includes the cache reads and writes, as Codex reports it.
func CachedInputParts(input, write, read, output *int64) TokenParts {
	parts := TokenParts{CacheWrite: write, CacheRead: read, Output: output}
	if cached := addTokens(cmp.Or(write, new(int64)), read); input != nil && cached != nil && *input >= *cached {
		parts.Input = new(*input - *cached)
	}
	return parts
}

func addTokens(a, b *int64) *int64 {
	if a == nil || b == nil || *a < 0 || *b < 0 || *b > math.MaxInt64-*a {
		return nil
	}
	return new(*a + *b)
}

// Uncached counts all input that was not read from the cache, cache writes included.
func (p TokenParts) Uncached() *int64 {
	if p.CacheWrite == nil {
		return p.Input
	}
	return addTokens(p.Input, p.CacheWrite)
}

// AlignWrites gives Input the same meaning in p and q before they are added or subtracted:
// when only one knows its cache writes, they count as part of its input again.
func AlignWrites(p, q TokenParts) (TokenParts, TokenParts) {
	if (p.CacheWrite == nil) != (q.CacheWrite == nil) {
		p.Input, p.CacheWrite = p.Uncached(), nil
		q.Input, q.CacheWrite = q.Uncached(), nil
	}
	return p, q
}

// Add preserves missing measurements when combining two executions.
func (p TokenParts) Add(q TokenParts) TokenParts {
	p, q = AlignWrites(p, q)
	return TokenParts{
		Input: addTokens(p.Input, q.Input), CacheWrite: addTokens(p.CacheWrite, q.CacheWrite),
		CacheRead: addTokens(p.CacheRead, q.CacheRead), Output: addTokens(p.Output, q.Output), Turns: addTokens(p.Turns, q.Turns),
	}
}

// EstimateTokenParts gives every run that reports a total without any part the parts of the runs
// of its runtime and model that report them, in their proportions, and marks it. Without such
// runs it stays as it is and counts as not measured. The input is not changed.
func EstimateTokenParts(runs []Run) []Run {
	type profile struct{ runtime, model string }
	mixes := make(map[profile]*[4]float64)
	var bare []int
	for i, r := range runs {
		if r.Tokens == nil || *r.Tokens <= 0 || r.Model == nil {
			continue
		}
		if r.Input == nil && r.CacheWrite == nil && r.CacheRead == nil && r.Output == nil {
			bare = append(bare, i)
		} else if r.Input != nil && r.CacheRead != nil && r.Output != nil {
			key := profile{r.Runtime, *r.Model}
			if mixes[key] == nil {
				mixes[key] = new([4]float64)
			}
			for j, n := range []*int64{r.Input, r.CacheRead, r.Output, r.CacheWrite} {
				if n != nil {
					mixes[key][j] += float64(*n)
				}
			}
		}
	}
	out := runs
	for _, i := range bare {
		r := runs[i]
		mix := mixes[profile{r.Runtime, *r.Model}]
		if mix == nil || mix[0]+mix[1]+mix[2]+mix[3] <= 0 {
			continue
		}
		if &out[0] == &runs[0] {
			out = append([]Run(nil), runs...)
		}
		part := func(j int) int64 {
			return int64(float64(*r.Tokens) * mix[j] / (mix[0] + mix[1] + mix[2] + mix[3]))
		}
		read, output, write := part(1), part(2), part(3)
		r.TokenParts = TokenParts{Input: new(*r.Tokens - read - output - write), CacheRead: &read, Output: &output, Turns: r.Turns}
		if mix[3] > 0 {
			r.CacheWrite = &write
		}
		r.PartsEstimated = true
		out[i] = r
	}
	return out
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

// TokenTally carries the coverage of its parts: the total adds every reported total, the parts
// add the runs with a breakdown, measured or estimated.
type TokenTally struct {
	Tokens *int64 `json:"tokens"`
	TokenParts
	Unavailable string    `json:"unavailable,omitempty"`
	Coverage    *Coverage `json:"coverage,omitempty"`
}

// TokenGroup says in CacheWriteCoverage how many of the runs with a breakdown report the cache
// writes that CacheWrite adds; the writes of the others stay inside Input.
type TokenGroup struct {
	Name string `json:"name"`
	Runs int    `json:"runs"`
	TokenTally
	CacheWriteCoverage *Coverage `json:"cache_write_coverage,omitempty"`
	Share              *float64  `json:"share,omitempty"`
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
	Coverage     *Coverage                 `json:"coverage,omitempty"` // finished runs of the counted items with a total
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

// ItemTokens counts finished model runs and the supervisor's assigned usage.
type ItemTokens struct {
	Workers          int64 `json:"workers"`
	WorkersMissing   int   `json:"workers_missing,omitempty"` // finished rounds without a number
	Reviewers        int64 `json:"reviewers,omitempty"`
	ReviewersMissing int   `json:"reviewers_missing,omitempty"`
	Supervisor       int64 `json:"supervisor"`
}

// TokensByItem adds up the finished item rounds and the assigned hosted_l3.token_usage events.
func TokensByItem(runs []Run, events []AuditRow) map[ID]ItemTokens {
	items := make(map[ID]ItemTokens)
	for _, r := range runs {
		if r.DossierID == nil || r.Kind != KindItem || r.LeasedAt == nil || r.EndedAt == nil {
			continue
		}
		t := items[*r.DossierID]
		add := func(total *int64, missing *int) {
			if r.Tokens == nil {
				*missing++
			} else {
				*total += *r.Tokens
			}
		}
		switch r.Role {
		case RunWorker:
			add(&t.Workers, &t.WorkersMissing)
		case RunReviewer:
			add(&t.Reviewers, &t.ReviewersMissing)
		default:
			continue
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
	usage := func(total int64, missing int) string {
		switch missing {
		case 0:
			return fmt.Sprint(total)
		case 1:
			return fmt.Sprintf("at least %d, 1 run reported no usage", total)
		default:
			return fmt.Sprintf("at least %d, %d runs reported no usage", total, missing)
		}
	}
	text := "workers " + usage(t.Workers, t.WorkersMissing)
	if t.Reviewers > 0 || t.ReviewersMissing > 0 {
		text += ", reviewers " + usage(t.Reviewers, t.ReviewersMissing)
	}
	if t.Supervisor == 0 {
		return text + ", supervisor none assigned"
	}
	text += fmt.Sprintf(", supervisor %d", t.Supervisor)
	if t.Workers > 0 && t.WorkersMissing == 0 {
		text += fmt.Sprintf(" (%.0f%%)", 100*float64(t.Supervisor)/float64(t.Workers))
	}
	return text
}

type WasteUnit string

const (
	WasteTokens WasteUnit = "tokens"
	WasteUSD    WasteUnit = "usd"
)

// Unit treats earlier JSON readings without a unit as tokens.
func (u WasteUnit) Unit() WasteUnit { return cmp.Or(u, WasteTokens) }

// TokenWasteShare is the hourly detector's 24-hour measure for one person.
type TokenWasteShare struct {
	Owner          ID               `json:"owner"`
	Unit           WasteUnit        `json:"unit"`
	Basis          Basis            `json:"basis,omitempty"`
	TotalUSD       *float64         `json:"total_usd,omitempty"`
	WasteUSD       *float64         `json:"waste_usd,omitempty"`
	PricingReason  string           `json:"pricing_reason,omitempty"`
	Total          int64            `json:"total_tokens"`
	Waste          int64            `json:"waste_tokens"`
	Share          float64          `json:"share_percent"`
	RepeatedRounds int              `json:"repeated_rounds"`
	FinishedRounds int              `json:"finished_rounds"`
	Unmeasured     int              `json:"unmeasured_runs"`
	Unavailable    string           `json:"unavailable,omitempty"`
	Parts          []TokenWastePart `json:"parts"`
}

type TokenWastePart struct {
	Cause  string          `json:"cause"`
	USD    *float64        `json:"usd,omitempty"`
	Tokens int64           `json:"tokens"`
	Share  float64         `json:"share_percent"`
	Runs   []TokenWasteRun `json:"largest_runs"`
}

type TokenWasteRun struct {
	Item                ID       `json:"item,omitempty"`
	Handle              string   `json:"handle,omitempty"`
	Round               int      `json:"round,omitempty"`
	RunID               ID       `json:"run_id,omitempty"`
	Session             ID       `json:"session,omitempty"`
	Tokens              int64    `json:"tokens"`
	Waste               int64    `json:"waste_tokens"`
	USD                 *float64 `json:"usd,omitempty"`
	WasteUSD            *float64 `json:"waste_usd,omitempty"`
	ModelCalls          *int64   `json:"model_calls,omitempty"`
	MedianTokensPerCall *int64   `json:"median_tokens_per_call,omitempty"`
	BeforeFirstWrite    *int64   `json:"tokens_before_first_write,omitempty"`
}

func (r TokenWasteRun) String() string {
	label := fmt.Sprintf("%s round %d (run %s)", cmp.Or(r.Handle, string(r.Item)), r.Round, r.RunID)
	if r.Session != "" {
		label = "supervisor session " + string(r.Session)
		if r.Item != "" {
			label += " on " + string(r.Item)
		}
	}
	if r.USD != nil && r.WasteUSD != nil {
		label += fmt.Sprintf(", $%.2f estimated ($%.2f counted)", *r.USD, *r.WasteUSD)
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
	return "Token waste, 24 h: " + s.Summary()
}

func (s TokenWasteShare) Summary() string {
	var text string
	switch {
	case s.Unavailable != "":
		text = "no data (" + s.Unavailable + ")"
	case s.Unit == WasteUSD:
		text = fmt.Sprintf("%.1f%% of estimated cost ($%.2f of $%.2f), %d of %d tokens", s.Share, *s.WasteUSD, *s.TotalUSD, s.Waste, s.Total)
	default:
		text = fmt.Sprintf("%.1f%% of tokens (%d of %d)", s.Share, s.Waste, s.Total)
	}
	if s.PricingReason != "" {
		text += ". " + s.PricingReason
	}
	return text
}

func (p TokenWastePart) Summary() string {
	if p.USD != nil {
		return fmt.Sprintf("$%.2f (%.1f%% of estimated cost), %d tokens", *p.USD, p.Share, p.Tokens)
	}
	return fmt.Sprintf("%d tokens (%.1f%% of all tokens)", p.Tokens, p.Share)
}

// TokenWasteMeasures records the three shares for one day's comparison.
type TokenWasteMeasures struct {
	Waste    CountedShare `json:"waste"`
	Unit     WasteUnit    `json:"unit"`
	WasteUSD *float64     `json:"waste_usd,omitempty"`
	TotalUSD *float64     `json:"total_usd,omitempty"`
	Repeated CountedShare `json:"repeated_rounds"`
	Problems CountedShare `json:"post_merge_problems"`
}

type CountedShare struct {
	Percent *float64 `json:"percent,omitempty"`
	Count   int64    `json:"count"`
	Total   int64    `json:"total"`
}

func (s CountedShare) String() string {
	return fmt.Sprintf("%s (%d/%d)", s.percentText(), s.Count, s.Total)
}

func (s CountedShare) percentText() string {
	if s.Percent == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1f%%", *s.Percent)
}

func (b TokenWasteMeasures) WasteText() string {
	value := b.Waste.String()
	if b.Unit == WasteUSD && b.WasteUSD != nil && b.TotalUSD != nil {
		return fmt.Sprintf("%s of estimated cost ($%.2f/$%.2f), %d/%d tokens",
			b.Waste.percentText(), *b.WasteUSD, *b.TotalUSD, b.Waste.Count, b.Waste.Total)
	}
	return value + " tokens"
}

func (b TokenWasteMeasures) Compare(a TokenWasteMeasures) string {
	return fmt.Sprintf("waste %s to %s, repeated rounds %s to %s, and post-confirmation problems %s to %s",
		b.WasteText(), a.WasteText(), b.Repeated, a.Repeated, b.Problems, a.Problems)
}

type TokenWasteChange struct {
	AlertID ID `json:"alert_id"`
	AlertAnswer
}
