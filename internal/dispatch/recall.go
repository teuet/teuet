package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// RecallCap is the default size of recalled conclusions in bytes, and the limit in a brief.
const RecallCap = 2 << 10

const (
	recallTextCap = 500
	recallHead    = "Conclusions of other items about the files of this item. Where they differ from the code, the code decides. More: teuet recall <file|symbol|word>...\n"
)

var conclusionKinds = []domain.EventKind{domain.EventRunQueued, domain.EventRunFailover, domain.EventRunCompleted}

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

// recallTokens splits text into words and paths. Spellings of one name that differ only in case,
// "_" or "-" give the same token.
func recallTokens(s string) []string {
	s = strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(s))
	var out []string
	for _, t := range strings.FieldsFunc(s, func(r rune) bool {
		return r != '.' && r != '/' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if t = strings.Trim(t, "."); strings.Trim(t, "/") != "" {
			out = append(out, t)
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

// relevance counts the words a text holds; a name counts more than a part of one.
func relevance(tokens, words []string) (score int) {
	for _, w := range words {
		switch {
		case slices.ContainsFunc(tokens, func(t string) bool { return names(t, w) }):
			score += 3
		case len(w) >= 3 && slices.ContainsFunc(tokens, func(t string) bool { return strings.Contains(t, w) }):
			score++
		}
	}
	return score
}

type recalled struct {
	kind, text, doubt string
	item              domain.Dossier // empty for an entry of the page of what holds now
	at                time.Time
	score             int
}

// Recall renders the decisions, risks and learned facts of the space that match the words, and
// the entries of the page of what holds now, in at most limit bytes. What comes from an item that
// was later reopened or judged wrong stands last. Texts of the skipped items are left out, also
// where another item repeats them; domain.KnownMemberID skips the page.
func Recall(ctx context.Context, r store.Reader, words []string, limit int, skip ...domain.ID) (string, error) {
	words = recallTokens(strings.Join(words, " "))
	slices.Sort(words)
	if words = slices.Compact(words); len(words) == 0 {
		return "", nil
	}
	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return "", err
	}
	var found []recalled
	seen := map[string]bool{}
	add := func(id domain.ID, e recalled) {
		tokens := recallTokens(e.text)
		if e.score = relevance(tokens, words); e.score == 0 || !domain.Said(e.text) {
			return
		}
		if slices.Contains(skip, id) {
			seen[strings.Join(tokens, " ")] = true
			return
		}
		found = append(found, e)
	}

	j, err := r.LatestL3Journal(ctx, domain.KnownMemberID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	page, err := domain.KnownPageFromJournal(j)
	if err != nil {
		return "", err
	}
	for _, e := range page.Entries {
		at, _ := time.Parse(time.DateOnly, e.Date)
		add(domain.KnownMemberID, recalled{kind: "What holds now, " + e.ID, text: e.Text, at: at})
	}

	matching := slices.DeleteFunc(slices.Clone(dossiers), func(d domain.Dossier) bool {
		return !slices.ContainsFunc(d.Attempts, func(a domain.Attempt) bool {
			return ownWords(a) && relevance(recallTokens(a.Approach), words) > 0
		})
	})
	history := map[domain.ID][]domain.AuditRow{}
	if len(matching) > 0 {
		rows, err := r.Audit(ctx, store.AuditFilter{Kinds: append(slices.Clone(conclusionKinds),
			domain.EventDossierReopened, domain.EventDossierStateChanged, domain.EventBlindSampleReviewed)})
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			if row.DossierID != nil {
				history[*row.DossierID] = append(history[*row.DossierID], row)
			}
		}
	}
	for _, d := range matching {
		for _, e := range conclusionsOf(d, history[d.ID]) {
			add(d.ID, e)
		}
	}

	slices.SortStableFunc(found, func(a, b recalled) int {
		return cmp.Or(cmp.Compare(min(1, len(a.doubt)), min(1, len(b.doubt))), cmp.Compare(b.score, a.score), b.at.Compare(a.at))
	})
	found = slices.DeleteFunc(found, func(e recalled) bool {
		key := strings.Join(recallTokens(e.text), " ")
		defer func() { seen[key] = true }()
		return seen[key]
	})
	const more = "%d more; name more words or raise --limit\n"
	var b strings.Builder
	for i, e := range found {
		line := e.render(dossiers, history)
		if b.Len()+len(line)+len(more)+8 > limit {
			fmt.Fprintf(&b, more, len(found)-i)
			break
		}
		b.WriteString(line)
	}
	return b.String(), nil
}

// conclusionsOf lists what holds of an item after all its rounds.
func conclusionsOf(d domain.Dossier, rows []domain.AuditRow) (out []recalled) {
	c := conclude(d.Attempts, rows)
	if c == nil {
		return nil
	}
	wrong, wrongAt := doubt(rows)
	add := func(kind, text string, from domain.Attempt) {
		e := recalled{kind: kind, text: text, item: d, at: d.CreatedAt}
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

func (e recalled) render(dossiers []domain.Dossier, history map[domain.ID][]domain.AuditRow) string {
	source := e.kind
	if e.item.ID != "" {
		source += fmt.Sprintf(", item %s (%s) %s", e.item.ID, e.item.State, cut(quoted(e.item.Intent.Title), 80, "..."))
	}
	source += ", " + e.at.UTC().Format(time.DateOnly)
	if n := e.laterChanges(dossiers, history); n > 0 {
		source += fmt.Sprintf("; its file changed in %d later items", n)
	}
	return fmt.Sprintf("- %s [%s%s]\n", cut(quoted(e.text), recallTextCap, "..."), source, e.doubt)
}

// laterChanges counts the items confirmed since that changed a file the text names.
func (e recalled) laterChanges(dossiers []domain.Dossier, history map[domain.ID][]domain.AuditRow) (n int) {
	files := slices.DeleteFunc(recallTokens(e.text), func(t string) bool { return !strings.ContainsAny(t, "./") })
	for _, d := range dossiers {
		if len(files) == 0 || d.ID == e.item.ID || d.ConfirmedAt == nil || !d.ConfirmedAt.After(e.at) || d.Delivery == nil {
			continue
		}
		raw := deliveryChangeFromHistory(history[d.ID], d.Delivery.ArtifactSHA256, ChangedPathsField)
		var paths []string
		_ = json.Unmarshal(raw, &paths) // unknown paths count as no change
		changed := recallTokens(strings.Join(paths, "\n"))
		if slices.ContainsFunc(files, func(f string) bool {
			return slices.ContainsFunc(changed, func(p string) bool { return p == f || strings.HasSuffix(p, "/"+f) })
		}) {
			n++
		}
	}
	return n
}

// recallForItem renders what other items concluded about the files of an item, for its worker.
// Its own rounds, its upstream and the page of what holds now stand elsewhere in the brief.
func recallForItem(ctx context.Context, tx store.Reader, d domain.Dossier) (string, error) {
	files, err := DeliveredPaths(ctx, tx, d)
	if err != nil {
		return "", err
	}
	for _, t := range d.RepoTargets {
		files = append(files, normalizePaths(t.PathsHint)...)
	}
	for i, f := range files {
		if files[i] = strings.TrimRight(f, "/*"); !strings.ContainsAny(files[i], "./") {
			files[i] += "/" // a directory at the root, not every use of its word
		}
	}
	text, err := Recall(ctx, tx, files, RecallCap-len(recallHead), append(slices.Clone(d.DependsOn), d.ID, domain.KnownMemberID)...)
	if text == "" || err != nil {
		return "", err
	}
	return recallHead + text, nil
}
