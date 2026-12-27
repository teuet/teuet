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

// Alerts returns the open conditions, one per cause and person. Items closed up to since, when
// the rule took effect, are past.
func (w TokenWaste) Alerts(since time.Time) []domain.Alert {
	var alerts []domain.Alert
	add := func(cause string, owner domain.ID, items []domain.ID, format string, args ...any) {
		alerts = append(alerts, domain.Alert{Kind: domain.AlertTokenWaste, RootCauseKey: TokenWasteRoot + cause,
			Addressee: owner, Tier: domain.InboxP1, DossierIDs: domain.OrderedIDs(items), Message: fmt.Sprintf(format, args...)})
	}
	medians := w.kindMedians()
	closed := map[domain.ID][]*tokenItem{}
	largeStart := map[domain.ID]*tokenRun{}
	startItems := map[domain.ID][]domain.ID{}
	var owners []domain.ID
	for _, d := range w.items {
		owners = append(owners, d.Owner)
		done := d.State == domain.DossierDelivered || d.State == domain.DossierConfirmed
		if done && !d.repeated {
			continue // delivered without a repeat: its size is no waste
		}
		median, ok := medians[tokenKind(d.Dossier)]
		if ok && d.State == domain.DossierConfirmed && w.recent(d.ConfirmedAt, audit.TokenWasteWindow) && d.ConfirmedAt.After(since) &&
			float64(d.tokens) > audit.TokenWasteItemRatio*median {
			closed[d.Owner] = append(closed[d.Owner], d)
		}
		for i := range d.runs {
			r := &d.runs[i]
			if r.Role != domain.RunWorker || !w.recent(r.EndedAt, audit.TokenWasteWindow) ||
				r.TokensBeforeFirstWrite == nil || *r.TokensBeforeFirstWrite <= audit.TokenWasteFirstStep {
				continue
			}
			startItems[d.Owner] = append(startItems[d.Owner], d.ID)
			if top := largeStart[d.Owner]; top == nil || *r.TokensBeforeFirstWrite > *top.TokensBeforeFirstWrite {
				largeStart[d.Owner] = r
			}
		}
	}
	slices.Sort(owners)
	for _, owner := range slices.Compact(owners) {
		if s := w.share(owner); s.unavailable == "" && s.waste*100 > s.total*audit.TokenWastePercent {
			cause := topCause(s.causes)
			add("share:"+string(owner), owner, s.items,
				"%d of %d tokens in 24 h counted as waste; largest: %s (%d tokens); likely cause: %s (%d tokens)%s",
				s.waste, s.total, s.largest.label, s.largestWaste, cause, s.causes[cause], s.missingRuns())
		}
		if items := closed[owner]; len(items) > 0 {
			ids := make([]domain.ID, len(items))
			for i, d := range items {
				ids[i] = d.ID
			}
			add("closed_items:"+string(owner), owner, ids, "%s", closedAlert(items))
		}
		if r := largeStart[owner]; r != nil {
			add("first_step:"+string(owner), owner, startItems[owner],
				"%s used %d tokens before its first write, over %d; likely cause: a large brief, instruction set or search before the work",
				r.label, *r.TokensBeforeFirstWrite, audit.TokenWasteFirstStep)
		}
	}
	return alerts
}

// SupervisorTokensRoot begins the root cause of the alert about one item's supervisor.
const SupervisorTokensRoot = TokenWasteRoot + "supervisor:"

// SupervisorAlerts returns one condition for each open item on which the supervisor spent too
// much beside the workers.
func (w TokenWaste) SupervisorAlerts(usage []domain.AuditRow) []domain.Alert {
	var dossiers []domain.Dossier
	var runs []domain.Run
	for _, item := range w.items {
		dossiers = append(dossiers, item.Dossier)
		for _, r := range item.runs {
			runs = append(runs, r.Run)
		}
	}
	tokens := domain.TokensByItem(dossiers, runs, usage)
	var alerts []domain.Alert
	for _, d := range dossiers {
		if !tokens[d.ID].Over || domain.TerminalState(d.State) || d.FoldedInto != nil {
			continue
		}
		alerts = append(alerts, domain.Alert{Kind: domain.AlertTokenWaste, RootCauseKey: SupervisorTokensRoot + string(d.ID),
			Addressee: d.Owner, Tier: domain.InboxP1, DossierIDs: []domain.ID{d.ID},
			Message: fmt.Sprintf("The supervisor spent over %d%% of the workers' tokens on %s: %s; likely cause: work that belongs to a worker",
				domain.SupervisorTokenPercent, cmp.Or(d.Handle.Handle, string(d.ID)), tokens[d.ID])})
	}
	return alerts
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
