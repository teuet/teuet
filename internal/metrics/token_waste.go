package metrics

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
)

// TokenWaste judges recorded token use by its result (SPEC §5.1 token_waste).
type TokenWaste struct {
	items []*tokenItem
	at    time.Time
}

// tokenItem holds the leased runs of one item. Runs that never started are no rounds.
type tokenItem struct {
	domain.Dossier
	runs     []tokenRun
	tokens   int64
	repeated bool
	missing  int
	causes   map[string]int64 // tokens by why they count as waste
}

type tokenRun struct {
	domain.Run
	label string // item and round
	waste string // why the run counts as waste, or empty
}

// NewTokenWaste reads the recorded cause and outcome of each run once.
func NewTokenWaste(dossiers []domain.Dossier, runs []domain.Run, at time.Time) TokenWaste {
	byID := make(map[domain.ID]*tokenItem, len(dossiers))
	w := TokenWaste{at: at}
	for _, d := range dossiers {
		item := &tokenItem{Dossier: d, causes: map[string]int64{}}
		byID[d.ID] = item
		w.items = append(w.items, item)
	}
	for _, r := range runs {
		if r.DossierID == nil || r.LeasedAt == nil || r.EndedAt == nil || r.Kind.In(domain.KindShadow, domain.KindSample) {
			continue
		}
		if item := byID[*r.DossierID]; item != nil {
			item.runs = append(item.runs, tokenRun{Run: r})
		}
	}
	for _, item := range w.items {
		item.classify()
	}
	return w
}

func (d *tokenItem) classify() {
	slices.SortFunc(d.runs, func(a, b tokenRun) int {
		return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID))
	})
	round, reviewed := 0, false
	for i := range d.runs {
		r := &d.runs[i]
		noResult := r.Outcome != nil && (*r.Outcome == domain.RunFailed || *r.Outcome == domain.RunCancelled || *r.Outcome == domain.RunLeaseLost)
		switch {
		case r.Role == domain.RunWorker:
			round++
			switch r.Cause {
			case domain.RunCauseRejected, domain.RunCauseConflict, domain.RunCauseFailedCheck:
				r.waste = "rounds repeated after " + strings.ReplaceAll(string(r.Cause), "_", " ")
			case domain.RunCauseFirst, domain.RunCauseGoalChanged:
				reviewed = false // new work gets its own first review
			}
		case r.Role == domain.RunReviewer && !r.CommentReview():
			if reviewed {
				r.waste = "repeated reviews"
			}
			reviewed = reviewed || !noResult
		}
		r.label = fmt.Sprintf("%s round %d", cmp.Or(d.Handle.Handle, string(d.ID)), max(round, 1))
		if tokenRound(r.Run) {
			if noResult {
				r.waste = "rounds without a result"
			}
			if r.Tokens == nil {
				d.missing++
			}
		}
		var tokens int64
		if r.Tokens != nil {
			tokens = *r.Tokens
		}
		d.tokens += tokens
		d.repeated = d.repeated || r.waste != ""
		r.addWaste(d.causes)
	}
}

// addWaste attributes each token at most once. Waiting is directly observed. Cached input
// after a long history keeps an allowance for the initial context and any observed waiting.
func (r tokenRun) addWaste(causes map[string]int64) int64 {
	if r.Tokens == nil || !tokenRound(r.Run) {
		return 0
	}
	tokens := *r.Tokens
	var waiting, history int64
	if r.WaitingTokens != nil {
		waiting = min(tokens, *r.WaitingTokens)
	}
	if r.MedianStepTokens != nil && *r.MedianStepTokens > audit.TokenWasteHistoryMedian &&
		r.PeakStepTokens != nil && r.CacheRead != nil {
		history = max(0, min(tokens, *r.CacheRead)-min(tokens, *r.PeakStepTokens)-waiting)
	}
	if waiting <= tokens/audit.TokenWasteWaitDivisor {
		waiting = 0
	}
	if waiting > 0 {
		causes["waiting for commands"] += waiting
	}
	if history > 0 {
		causes["a long history"] += history
	}
	if r.waste != "" {
		causes[r.waste] += tokens - waiting - history
		return tokens
	}
	return waiting + history
}

func tokenRound(r domain.Run) bool {
	return r.Role == domain.RunWorker || r.Role == domain.RunReviewer
}

func (w TokenWaste) recent(at *time.Time, window time.Duration) bool {
	return at != nil && !at.After(w.at) && w.at.Sub(*at) < window
}

// tokenShare is one person's use over TokenWasteWindow.
type tokenShare struct {
	total, waste int64
	causes       map[string]int64
	largest      *tokenRun
	largestWaste int64
	items        []domain.ID
	missing      []string
	unavailable  string
}

func (w TokenWaste) share(owner domain.ID) tokenShare {
	s := tokenShare{causes: map[string]int64{}}
	rounds := 0
	for _, d := range w.items {
		if d.Owner != owner {
			continue
		}
		for i := range d.runs {
			r := &d.runs[i]
			if !w.recent(r.EndedAt, audit.TokenWasteWindow) {
				continue
			}
			if tokenRound(r.Run) {
				rounds++
				if r.Tokens == nil {
					s.missing = append(s.missing, r.label)
				}
			}
			if r.Tokens == nil {
				continue
			}
			s.total += *r.Tokens
			waste := r.addWaste(s.causes)
			if waste == 0 {
				continue
			}
			s.waste += waste
			s.items = append(s.items, d.ID)
			if waste > s.largestWaste {
				s.largest, s.largestWaste = r, waste
			}
		}
	}
	switch {
	case rounds < audit.TokenWasteMinSample:
		s.unavailable = fmt.Sprintf("%d finished rounds, %d needed", rounds, audit.TokenWasteMinSample)
	case s.total == 0:
		s.unavailable = "no run reported tokens"
	}
	return s
}

// missingRuns counts and names the runs that reported no tokens.
func (s tokenShare) missingRuns() string {
	if len(s.missing) == 0 {
		return ""
	}
	return fmt.Sprintf("; %d runs without a number: %s", len(s.missing), strings.Join(s.missing, ", "))
}

// topCause names the cause that took the most tokens.
func topCause(causes map[string]int64) string {
	names := slices.Sorted(maps.Keys(causes))
	return slices.MaxFunc(names, func(a, b string) int { return cmp.Compare(causes[a], causes[b]) })
}

// closedAlert describes one person's oversized closed items, the largest three by name.
func closedAlert(items []*tokenItem) string {
	slices.SortStableFunc(items, func(a, b *tokenItem) int { return cmp.Compare(b.tokens, a.tokens) })
	var largest []string
	missing := 0
	for i, d := range items {
		missing += d.missing
		if i < 3 {
			largest = append(largest, fmt.Sprintf("%s, %d tokens, likely cause: %s", d.runs[len(d.runs)-1].label, d.tokens, topCause(d.causes)))
		}
	}
	text := fmt.Sprintf("Closed items over %d times the median tokens of their kind: %d", audit.TokenWasteItemRatio, len(items))
	if missing > 0 {
		text += fmt.Sprintf(" (%d runs without a number)", missing)
	}
	if len(items) > len(largest) {
		text += "; all: `teuet status --json`"
	}
	return text + "; largest: " + strings.Join(largest, "; ")
}

// TokenWasteRoot begins the root cause of every token_waste alert.
const TokenWasteRoot = "token_waste:"

// TokenWasteReading carries the comparison number even below the alert threshold.
type TokenWasteReading struct {
	domain.Alert
	Value *float64
	Cause string
}

// Readings measures each cause for each person. A message marks an active condition.
func (w TokenWaste) Readings(since time.Time) []TokenWasteReading {
	var readings []TokenWasteReading
	add := func(key string, owner domain.ID, value *float64, cause string, items []domain.ID, message string) {
		readings = append(readings, TokenWasteReading{
			Alert: domain.Alert{Kind: domain.AlertTokenWaste, RootCauseKey: TokenWasteRoot + key + ":" + string(owner),
				Addressee: owner, Tier: domain.InboxP1, DossierIDs: domain.OrderedIDs(items), Message: message},
			Value: value, Cause: cause,
		})
	}
	medians := w.kindMedians()
	closed := map[domain.ID][]*tokenItem{}
	closedRatios := map[domain.ID]float64{}
	largeStart := map[domain.ID]*tokenRun{} // a nil entry means only clean finishes were measured
	startItems := map[domain.ID][]domain.ID{}
	var owners []domain.ID
	for _, d := range w.items {
		owners = append(owners, d.Owner)
		clean := (d.State == domain.DossierDelivered || d.State == domain.DossierConfirmed) && !d.repeated
		median, ok := medians[tokenKind(d.Dossier)]
		if ok && d.State == domain.DossierConfirmed && w.recent(d.ConfirmedAt, audit.TokenWasteWindow) && d.ConfirmedAt.After(since) {
			if len(d.runs) > 0 && d.missing == 0 {
				ratio := float64(d.tokens) / median
				if clean {
					ratio = 0
				}
				closedRatios[d.Owner] = max(closedRatios[d.Owner], ratio)
			}
			if !clean && float64(d.tokens) > audit.TokenWasteItemRatio*median {
				closed[d.Owner] = append(closed[d.Owner], d)
			}
		}
		for i := range d.runs {
			r := &d.runs[i]
			if r.Role != domain.RunWorker || !w.recent(r.EndedAt, audit.TokenWasteWindow) ||
				r.TokensBeforeFirstWrite == nil {
				continue
			}
			top, measured := largeStart[d.Owner]
			if clean {
				if !measured {
					largeStart[d.Owner] = nil
				}
				continue
			}
			if *r.TokensBeforeFirstWrite > audit.TokenWasteFirstStep {
				startItems[d.Owner] = append(startItems[d.Owner], d.ID)
			}
			if top == nil || *r.TokensBeforeFirstWrite > *top.TokensBeforeFirstWrite {
				largeStart[d.Owner] = r
			}
		}
	}
	slices.Sort(owners)
	for _, owner := range slices.Compact(owners) {
		s := w.share(owner)
		var value *float64
		var cause, message string
		if s.unavailable == "" && len(s.missing) == 0 {
			value = new(100 * float64(s.waste) / float64(s.total))
		}
		if s.unavailable == "" && s.waste*100 > s.total*audit.TokenWastePercent {
			cause = topCause(s.causes)
			message = fmt.Sprintf("%d of %d tokens in 24 h counted as waste; largest: %s (%d tokens); likely cause: %s (%d tokens)%s",
				s.waste, s.total, s.largest.label, s.largestWaste, cause, s.causes[cause], s.missingRuns())
		}
		add("share", owner, value, cause, s.items, message)

		message = ""
		var ids []domain.ID
		var ratio *float64
		if n, ok := closedRatios[owner]; ok {
			ratio = &n
		}
		if items := closed[owner]; len(items) > 0 {
			message = closedAlert(items)
			for _, d := range items {
				ids = append(ids, d.ID)
				if d.missing > 0 {
					ratio = nil
				}
			}
			cause = topCause(items[0].causes)
		} else {
			cause = ""
		}
		add("closed_items", owner, ratio, cause, ids, message)

		const firstStepCause = "a large brief, instruction set or search before the work"
		value, message = nil, ""
		if r, measured := largeStart[owner]; r != nil {
			value = new(float64(*r.TokensBeforeFirstWrite))
			if len(startItems[owner]) > 0 {
				message = fmt.Sprintf("%s used %d tokens before its first write, over %d; likely cause: %s",
					r.label, *r.TokensBeforeFirstWrite, audit.TokenWasteFirstStep, firstStepCause)
			}
		} else if measured {
			value = new(0.0)
		}
		add("first_step", owner, value, firstStepCause, startItems[owner], message)
	}
	return readings
}

// SupervisorTokensRoot begins the root cause of the alert about one item's supervisor.
const SupervisorTokensRoot = TokenWasteRoot + "supervisor:"

// SupervisorReadings measures supervisor spend relative to worker spend on open items.
func (w TokenWaste) SupervisorReadings(usage []domain.AuditRow) []TokenWasteReading {
	var dossiers []domain.Dossier
	var runs []domain.Run
	for _, item := range w.items {
		dossiers = append(dossiers, item.Dossier)
		for _, r := range item.runs {
			runs = append(runs, r.Run)
		}
	}
	tokens := domain.TokensByItem(dossiers, runs, usage)
	var readings []TokenWasteReading
	for _, d := range dossiers {
		if domain.TerminalState(d.State) || d.FoldedInto != nil {
			continue
		}
		t := tokens[d.ID]
		const cause = "work that belongs to a worker"
		var value *float64
		if t.Workers > 0 && t.WorkersMissing == 0 {
			value = new(100 * float64(t.Supervisor) / float64(t.Workers))
		}
		var message string
		if t.Over {
			message = fmt.Sprintf("The supervisor spent over %d%% of the workers' tokens on %s: %s; likely cause: %s",
				domain.SupervisorTokenPercent, cmp.Or(d.Handle.Handle, string(d.ID)), t, cause)
		}
		readings = append(readings, TokenWasteReading{
			Alert: domain.Alert{Kind: domain.AlertTokenWaste, RootCauseKey: SupervisorTokensRoot + string(d.ID),
				Addressee: d.Owner, Tier: domain.InboxP1, DossierIDs: []domain.ID{d.ID}, Message: message},
			Value: value, Cause: cause,
		})
	}
	return readings
}

func tokenKind(d domain.Dossier) string {
	kind := d.TaskType + "/"
	if d.ComplexityTier != nil {
		kind += string(*d.ComplexityTier)
	}
	return kind
}

// kindMedians leaves out items with missing numbers and kinds with too few items.
func (w TokenWaste) kindMedians() map[string]float64 {
	byKind := map[string][]float64{}
	for _, d := range w.items {
		if d.State == domain.DossierConfirmed && d.tokens > 0 && d.missing == 0 {
			byKind[tokenKind(d.Dossier)] = append(byKind[tokenKind(d.Dossier)], float64(d.tokens))
		}
	}
	medians := map[string]float64{}
	for kind, tokens := range byKind {
		if len(tokens) >= audit.TokenWasteMinSample {
			slices.Sort(tokens)
			medians[kind] = medianSorted(tokens)
		}
	}
	return medians
}

// DigestLine opens the daily digest of one person.
func (w TokenWaste) DigestLine(owner domain.ID) string {
	var tokens []float64
	missing := 0
	for _, d := range w.items {
		if d.Owner != owner || d.State != domain.DossierConfirmed || !w.recent(d.ConfirmedAt, 7*24*time.Hour) {
			continue
		}
		if d.tokens > 0 && d.missing == 0 {
			tokens = append(tokens, float64(d.tokens))
		} else {
			missing++
		}
	}
	closed := "no data (no closed item with token numbers)"
	if len(tokens) > 0 {
		slices.Sort(tokens)
		closed = fmt.Sprintf("median %.0f (%d items)", medianSorted(tokens), len(tokens))
	}
	if missing > 0 {
		closed += fmt.Sprintf(", %d items without complete numbers", missing)
	}
	s := w.share(owner)
	waste := "no data (" + s.unavailable + ")"
	if s.unavailable == "" {
		waste = fmt.Sprintf("%.0f%% of tokens", 100*float64(s.waste)/float64(s.total))
	}
	return "Tokens per closed item, 7 days: " + closed + "; token waste, 24 h: " + waste + s.missingRuns()
}
