package dispatch

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// RecallCap is the default size of recalled conclusions in bytes.
const RecallCap = 2 << 10

const (
	recallTextCap          = 500
	workerRecallCandidates = 12
	recallFrequencyCap     = 128
	recallHead             = "Related conclusions from other items. Where they differ from the code, the code decides. More: teuet recall <file|symbol|word>...\n"
)

var conclusionKinds = []domain.EventKind{domain.EventRunQueued, domain.EventRunFailover, domain.EventRunCompleted}

var hexCode = regexp.MustCompile(`^0x[[:xdigit:]]+$`)

// ownWords reports whether an attempt carries the worker's own closing text: one with a failure
// class carries a coordinator's.
func ownWords(a domain.Attempt) bool {
	return a.FailureClass == nil && a.Approach != "" && a.Approach != domain.AttemptApproachNotReported
}

// conclusion is what holds after all rounds of an item, with the round each part comes from.
type conclusion struct {
	domain.ApproachCloseout
	last, decision, learned domain.Attempt // last is the latest round that was not mechanical
}

// Conclude folds the closing lines of the rounds, or returns nil without any. A round without a
// Decision or Learned keeps the earlier one, and a mechanical round replaces nothing.
func Conclude(attempts []domain.Attempt, rows []domain.AuditRow) *domain.ApproachCloseout {
	c := conclude(attempts, rows)
	if c == nil || c.Changed == "" && c.Decision == "" && c.Evidence == "" && c.Risk == "" && len(c.Learned) == 0 {
		return nil
	}
	return &c.ApproachCloseout
}

func conclude(attempts []domain.Attempt, rows []domain.AuditRow) (out *conclusion) {
	mechanical := mechanicalRuns(rows)
	for _, a := range attempts {
		if !ownWords(a) {
			continue
		}
		var c domain.ApproachCloseout
		if parsed := domain.ParseApproachCloseout(a.Approach); parsed != nil {
			c = *parsed
		}
		if out == nil {
			out = &conclusion{c, a, a, a}
			continue
		}
		replay := slices.ContainsFunc(a.RunIDs, func(id domain.ID) bool { return mechanical[id] })
		if !replay {
			out.Changed, out.Evidence, out.Risk, out.last = c.Changed, c.Evidence, c.Risk, a
		}
		if domain.Said(c.Decision) && (!replay || !domain.Said(out.Decision)) {
			out.Decision, out.decision = c.Decision, a
		}
		if len(c.Learned) > 0 && (!replay || len(out.Learned) == 0) {
			out.Learned, out.learned = c.Learned, a
		}
	}
	return out
}

// report is the text of the last round with the Decision and Learned that other rounds left.
func (c conclusion) report() string {
	text := c.last.Approach
	if c.Decision != "" && c.decision.Approach != c.last.Approach {
		text += "\nDecision: " + c.Decision
	}
	if len(c.Learned) > 0 && c.learned.Approach != c.last.Approach {
		text += "\nLearned: " + strings.Join(c.Learned, "\nLearned: ")
	}
	return text
}

// mechanicalRuns finds the runs of one item that only replayed its change: those queued as a
// rebase, and those that delivered the same patch as an earlier run.
func mechanicalRuns(rows []domain.AuditRow) map[domain.ID]bool {
	out, patches := map[domain.ID]bool{}, map[string]bool{}
	for _, row := range rows {
		if queuedLowestEffort(row) {
			out[row.EntityID] = true
		}
		if row.Kind != domain.EventRunCompleted {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field == PatchIdentityField {
				out[row.EntityID] = out[row.EntityID] || patches[string(change.After)]
				patches[string(change.After)] = true
			}
		}
	}
	return out
}

// names reports whether a token of a text names the word itself: the same name, its last part,
// or for a path the file name alone.
func names(token, word string) bool {
	return token == word || strings.HasSuffix(token, "/"+word) || strings.HasSuffix(token, "."+word) ||
		strings.Contains(token, ".") && strings.HasSuffix(word, "/"+token)
}

// relevance sums the inverse document frequencies of matching words.
func relevance(tokens, words []string, weights map[string]float64) (score float64) {
	for _, w := range words {
		weight := weights[w]
		if hexCode.MatchString(w) {
			if slices.ContainsFunc(tokens, func(t string) bool {
				return t == w || strings.HasPrefix(t, w+"/") || strings.HasPrefix(t, w+".")
			}) {
				score += weight
			}
			continue
		}
		switch {
		case slices.ContainsFunc(tokens, func(t string) bool { return names(t, w) }):
			score += weight
		case len(w) >= 3 && slices.ContainsFunc(tokens, func(t string) bool { return strings.Contains(t, w) }):
			score += weight / 3
		}
	}
	return score
}

type recalled struct {
	kind, text, doubt string
	key               string
	item              domain.ID // empty for an entry of the page of what holds now
	at                time.Time
	score             float64
}

// Recall renders the decisions, risks and learned facts of the space that match the words, and
// the entries of the page of what holds now, in at most limit bytes. What comes from an item that
// was later reopened or judged wrong stands last. Texts of the skipped items are left out, also
// where another item repeats them; domain.KnownMemberID skips the page.
func Recall(ctx context.Context, r store.Reader, words []string, limit int, skip ...domain.ID) (string, error) {
	return recall(ctx, r, words, limit, 0, skip...)
}

func recall(ctx context.Context, r store.Reader, words []string, limit, candidates int, skip ...domain.ID) (string, error) {
	words = domain.RecallTokens(strings.Join(words, " "))
	slices.Sort(words)
	if words = slices.Compact(words); len(words) == 0 {
		return "", nil
	}
	// A file can also be named by its basename. Use that broader frequency for
	// the weight, so spelling out a path does not make a ubiquitous file rare.
	frequencyTerm := func(word string) string {
		if base := word[strings.LastIndexByte(word, '/')+1:]; strings.Contains(base, ".") {
			return base
		}
		return word
	}
	frequencyTerms := make([]string, 0, len(words))
	for _, word := range words {
		frequencyTerms = append(frequencyTerms, frequencyTerm(word))
	}
	slices.Sort(frequencyTerms)
	freqCap := 0
	if candidates > 0 {
		freqCap = recallFrequencyCap
	}
	total, counts, known, err := r.RecallContext(ctx, slices.Compact(frequencyTerms), freqCap)
	if err != nil {
		return "", err
	}
	corpus := max(1, total)
	idf := func(count int) float64 {
		return max(0, math.Log(float64(corpus+1)/float64(count+1)))
	}
	weights := make(map[string]float64, len(words))
	words = slices.DeleteFunc(words, func(word string) bool {
		weight := idf(counts[frequencyTerm(word)])
		if weight == 0 {
			if candidates > 0 {
				return true
			}
			weight = 1e-9
		}
		weights[word] = weight
		return false
	})
	if len(words) == 0 {
		return "", nil
	}
	terms := slices.Clone(words)
	for _, word := range words {
		for suffix := word; strings.Contains(suffix, "/"); {
			_, suffix, _ = strings.Cut(suffix, "/")
			if strings.Contains(suffix, ".") {
				terms = append(terms, suffix)
			}
		}
	}
	slices.Sort(terms)
	sources, err := r.RecallSources(ctx, slices.Compact(terms))
	if err != nil {
		return "", err
	}
	var found []recalled
	seen := map[string]bool{}
	add := func(id domain.ID, e recalled) {
		tokens := domain.RecallTokens(e.text)
		if e.score = relevance(tokens, words, weights); e.score == 0 || !domain.Said(e.text) {
			return
		}
		e.key = strings.Join(tokens, " ")
		if slices.Contains(skip, id) {
			seen[e.key] = true
			return
		}
		found = append(found, e)
	}

	page, err := domain.DecodeKnownSnapshot(known)
	if err != nil {
		return "", err
	}
	for _, e := range page.Entries {
		at, _ := time.Parse(time.DateOnly, e.Date)
		add(domain.KnownMemberID, recalled{kind: "What holds now, " + e.ID, text: e.Text, at: at})
	}

	first, rest, weak := recallCandidates(sources, words, weights, skip)
	// A skipped item can suppress a duplicate. A doubted match cannot rule
	// out a weaker clean one. Resolve these cases before discarding any hits.
	for _, batch := range [][]store.RecallSource{first, rest} {
		if len(batch) == 0 {
			continue
		}
		history, err := recallHistory(ctx, r, batch)
		if err != nil {
			return "", err
		}
		for _, source := range batch {
			for _, e := range conclusionsOf(source, history[source.ID]) {
				add(source.ID, e)
			}
		}
		if weak > 0 && slices.ContainsFunc(found, func(e recalled) bool {
			return e.doubt == "" && e.score/2 > weak && !seen[e.key]
		}) {
			break
		}
	}

	slices.SortStableFunc(found, func(a, b recalled) int {
		if rank := cmp.Or(cmp.Compare(min(1, len(a.doubt)), min(1, len(b.doubt))), cmp.Compare(b.score, a.score)); rank != 0 {
			return rank
		}
		if (a.kind == "Risk") != (b.kind == "Risk") {
			if a.kind == "Risk" {
				return 1
			}
			return -1
		}
		return cmp.Or(b.at.Compare(a.at), cmp.Compare(a.item, b.item))
	})
	found = slices.DeleteFunc(found, func(e recalled) bool {
		duplicate := seen[e.key]
		seen[e.key] = true
		return duplicate
	})
	if len(found) > 0 {
		minimum := found[0].score / 2
		if candidates > 0 {
			// In worker briefs, weak matches must also narrow the search on their own.
			minimum = max(math.Log(4.0/3), minimum)
		}
		found = slices.DeleteFunc(found, func(e recalled) bool { return e.score < minimum })
	}
	const more = "%d more; name more words or raise --limit\n"
	var b strings.Builder
	// Fetch each displayed label once. The brief limits distinct items,
	// including all the lines of each selected item.
	labels := map[domain.ID]string{}
	for i, e := range found {
		if _, ok := labels[e.item]; e.item != "" && !ok {
			if candidates > 0 && len(labels) == candidates {
				continue
			}
			state, title, err := r.RecallLabel(ctx, e.item)
			if err != nil {
				return "", err
			}
			labels[e.item] = fmt.Sprintf(", item %s (%s) %s", e.item, state, cut(quoted(title), 80, "..."))
		}
		line, err := e.render(ctx, r, labels[e.item], len(first) > 0, candidates)
		if err != nil {
			return "", err
		}
		if b.Len()+len(line)+len(more)+8 > limit {
			if candidates > 0 {
				b.WriteString("More may match; use teuet recall.\n")
			} else {
				fmt.Fprintf(&b, more, len(found)-i)
			}
			break
		}
		b.WriteString(line)
	}
	return b.String(), nil
}

// A conclusion is a line of one round. The score of that whole round bounds
// its score, even when the item keeps a line from an earlier round.
func recallCandidates(sources []store.RecallSource, words []string, weights map[string]float64, skip []domain.ID) (first, rest []store.RecallSource, weak float64) {
	scores := make(map[domain.ID]float64, len(sources))
	var highest float64
	for _, source := range sources {
		for _, a := range source.Attempts {
			if ownWords(a) {
				scores[source.ID] = max(scores[source.ID], relevance(domain.RecallTokens(a.Approach), words, weights))
			}
		}
		highest = max(highest, scores[source.ID])
	}
	for _, source := range sources {
		score := scores[source.ID]
		if score == 0 {
			continue
		}
		if score >= highest/2 || slices.Contains(skip, source.ID) {
			first = append(first, source)
		} else {
			rest = append(rest, source)
			weak = max(weak, score)
		}
	}
	return first, rest, weak
}

func recallHistory(ctx context.Context, r store.Reader, sources []store.RecallSource) (map[domain.ID][]domain.AuditRow, error) {
	ids := make([]domain.ID, len(sources))
	for i, source := range sources {
		ids[i] = source.ID
	}
	rows, err := r.RecallHistory(ctx, ids)
	if err != nil {
		return nil, err
	}
	history := map[domain.ID][]domain.AuditRow{}
	for _, row := range rows {
		if row.DossierID != nil {
			history[*row.DossierID] = append(history[*row.DossierID], row)
		}
	}
	return history, nil
}

// conclusionsOf lists what holds of an item after all its rounds.
func conclusionsOf(d store.RecallSource, rows []domain.AuditRow) (out []recalled) {
	c := conclude(d.Attempts, rows)
	if c == nil {
		return nil
	}
	wrong, wrongAt := doubt(rows)
	add := func(kind, text string, from domain.Attempt) {
		e := recalled{kind: kind, text: text, item: d.ID, at: d.CreatedAt}
		for _, row := range rows {
			if row.Kind == domain.EventRunCompleted && slices.Contains(from.RunIDs, row.EntityID) {
				e.at = row.At
			}
		}
		if wrong != "" && !wrongAt.Before(e.at) {
			e.doubt = fmt.Sprintf("; %s %s, may be wrong", wrong, wrongAt.UTC().Format(time.DateOnly))
		}
		out = append(out, e)
	}
	add("Decision", c.Decision, c.decision)
	add("Risk", c.Risk, c.last)
	for _, fact := range c.Learned {
		add("Learned", fact, c.learned)
	}
	return out
}

// doubt says how an item was last found wrong, and when, unless that was taken back.
func doubt(rows []domain.AuditRow) (how string, at time.Time) {
	for _, row := range rows {
		reason := row.Detail.ReasonCode
		switch {
		case row.Kind == domain.EventDossierReopened:
			how, at = "reopened", row.At
		case row.Kind == domain.EventBlindSampleReviewed && reason == string(domain.BlindSampleMissedDrift):
			how, at = "judged wrong", row.At
		case row.Kind == domain.EventDossierStateChanged && reason == "closed_as_right",
			row.Kind == domain.EventBlindSampleReviewed && reason == string(domain.BlindSampleWronglyJudged):
			how = ""
		}
	}
	return how, at
}

func (e recalled) render(ctx context.Context, r store.Reader, label string, matched bool, candidates int) (string, error) {
	source := e.kind + label + ", " + e.at.UTC().Format(time.DateOnly)
	if matched {
		n, err := e.laterChanges(ctx, r, candidates)
		if err != nil {
			return "", err
		}
		if n > 0 {
			count := fmt.Sprint(n)
			if candidates > 0 {
				count = "at least " + count
			}
			source += "; its file changed in " + count + " later items"
		}
	}
	return fmt.Sprintf("- %s [%s%s]\n", cut(quoted(e.text), recallTextCap, "..."), source, e.doubt), nil
}

// laterChanges counts the items confirmed since that changed a file the text names.
func (e recalled) laterChanges(ctx context.Context, r store.Reader, candidates int) (int, error) {
	files := slices.DeleteFunc(domain.RecallTokens(e.text), func(t string) bool { return !strings.ContainsAny(t, "./") })
	if len(files) == 0 {
		return 0, nil
	}
	slices.Sort(files)
	files = slices.Compact(files)
	rows, err := r.RecallChanges(ctx, e.at, e.item, files, candidates)
	return len(rows), err
}

// Plain names must be quoted as code. A preceding noun cannot distinguish them from prose.
var briefRecallNames = regexp.MustCompile("`([\\pL\\pN_./-]+)`|" +
	`[\pL_][\pL\pN_]*\(|[\pL\pN_./-]*[\pL\pN][._/][\pL\pN][\pL\pN_./-]*|` +
	`\b0[xX][[:xdigit:]]+\b|[\pL\pN_./-]*[a-z][A-Z][\pL\pN_./-]*`)

// recallForItem renders conclusions related to the item for its worker.
// Its own rounds, its upstream and the page of what holds now stand elsewhere in the brief.
func recallForItem(ctx context.Context, tx store.Reader, d domain.Dossier, brief string) (string, error) {
	var words []string
	for _, t := range d.RepoTargets {
		for _, path := range normalizePaths(t.PathsHint) {
			prefix, _, _ := strings.Cut(path, "*")
			path = strings.TrimRight(prefix, "/")
			if strings.Contains(path, "/") || strings.IndexByte(path, '.') > 0 {
				words = append(words, path)
			}
		}
	}
	for _, source := range []string{d.Intent.Title, d.Intent.Goal, ExtractLaterWords(brief)} {
		for _, match := range briefRecallNames.FindAllStringSubmatch(source, -1) {
			name := cmp.Or(match[1], match[0])
			// A short hexadecimal selector by itself is shared across many codes.
			if len(name) > 4 || !hexCode.MatchString(strings.ToLower(name)) {
				words = append(words, name)
			}
		}
	}
	text, err := recall(ctx, tx, words, workerRecallCap-len(recallHead), workerRecallCandidates, append(slices.Clone(d.DependsOn), d.ID, domain.KnownMemberID)...)
	if text == "" || err != nil {
		return "", err
	}
	return recallHead + text, nil
}
