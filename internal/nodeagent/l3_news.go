package nodeagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

const (
	// l3UnknownIdleDelay is how long news waits when nothing says whether the session is idle.
	l3UnknownIdleDelay = 2 * time.Minute
	// The first repeat of an open word or blocking question uses the same idle delay.
	l3OpenWordDelay        = 10 * time.Minute
	l3OpenQuestionInterval = time.Hour
	// l3SettleTimeout bounds asking L0 what is still open before news is sent.
	l3SettleTimeout = 15 * time.Second
	// l3QuestionSettled is the Why of an item's line whose question is gone and whose event is not told.
	l3QuestionSettled = "question_settled"
	l3NewsMaxLines    = 60
	l3NewsMaxBytes    = 12 << 10 // tmux refuses a command above 16 KiB
	l3NewsHeader      = "News for you, kept by your host until you were idle. Act on it, then end your turn:"
	l3OpenWordAgain   = "Said to you and still open. Deal with it, then close it with `teuet say --close <handle> \"<where it went>\"` or name the handle in the journal:"
)

// l3News is what the host keeps for its session across restarts, in one file so that the
// cursor and the news before it cannot disagree (SPEC §7.8).
type l3News struct {
	Cursor      int64                `json:"cursor"`
	Since       time.Time            `json:"since,omitzero"` // when the oldest untold news arrived
	Notices     []domain.WaitNotice  `json:"notices,omitempty"`
	Status      []domain.StatusLine  `json:"status,omitempty"`       // what woke, one line for each item
	Lines       []string             `json:"lines,omitempty"`        // of the summaries
	Open        []domain.StatusLine  `json:"open,omitempty"`         // the open decisions of the last answer
	Events      []domain.ID          `json:"events,omitempty"`       // items with untold news of their own
	Told        []string             `json:"told,omitempty"`         // handles of words told once
	Shown       map[domain.ID]string `json:"shown,omitempty"`        // the last decision text and its reminder progress
	WordLines   map[string]int       `json:"word_lines,omitempty"`   // lines already sent of unfinished words
	RepeatLines map[string]int       `json:"repeat_lines,omitempty"` // lines already sent of unfinished repeats
}

func (n *l3News) untold() bool { return len(n.Notices)+len(n.Status)+len(n.Lines) > 0 }

// humanReturn reports whether r records a person sending an item back.
func humanReturn(r *domain.RoundReturn) bool {
	return r != nil && r.By.Kind == domain.PrincipalHuman
}

// add merges a later answer, so that each thing is there once, in its latest state. A decision
// that is no longer open is left out, but not what else happened to its item, nor a person's
// untold return reason, nor the audit findings that are left when the one that named their
// line is settled.
func (n *l3News) add(result domain.WaitInboxResult) {
	n.Notices = appendNew(n.Notices, result.Notices)
	n.Lines = appendNew(n.Lines, result.Summary)
	n.Events = appendNew(n.Events, result.Events)
	var status []domain.StatusLine
	resultStatus := slices.Clone(result.Status)
	for _, line := range n.Status {
		now := lineOf(resultStatus, line)
		fromStatus := now != nil
		if now == nil {
			if open := lineOf(result.Open, line); open != nil {
				cp := *open
				now = &cp
			}
		}
		if now != nil && humanReturn(line.Return) && !humanReturn(now.Return) {
			now.Return = line.Return
		}
		if !fromStatus && now != nil {
			status = append(status, *now)
		}
		switch {
		case now != nil && now.DossierID == line.DossierID:
		case now == nil && lineOf(n.Open, line) == nil:
			status = append(status, line)
		case slices.Contains(n.Events, line.DossierID) || humanReturn(line.Return):
			kept := domain.StatusLine{DossierID: line.DossierID, Handle: line.Handle, Title: line.Title, Why: l3QuestionSettled, Since: line.Since}
			if humanReturn(line.Return) {
				kept.Return = line.Return
			}
			status = append(status, kept)
		}
	}
	n.Status, n.Open = append(status, resultStatus...), result.Open
}

// appendNew returns a new slice of old and those of more that it lacks.
func appendNew[T comparable](old, more []T) []T {
	out := slices.Clone(old)
	for _, v := range more {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func lineOf(lines []domain.StatusLine, of domain.StatusLine) *domain.StatusLine {
	if i := slices.IndexFunc(lines, func(l domain.StatusLine) bool { return l.Same(of) }); i >= 0 {
		return &lines[i]
	}
	return nil
}

// decisionText is what makes an open decision another one when it changes. Token counts,
// percentages, ages and display order do not; new options and a passed deadline do.
func decisionText(l domain.StatusLine, now time.Time) string {
	parts := []string{
		string(l.Ref), l.Title, l.Why, string(l.Stage), l.Question, fmt.Sprint(l.More),
		fmt.Sprint(l.SupervisorSince != nil), l.OwnerReason, l.Reason, l.ReasonUnavailable, l.Next,
		fmt.Sprint(l.Until != nil && !now.Before(*l.Until)),
	}
	if l.Ask != nil {
		opts := slices.Clone(l.Ask.Options)
		slices.Sort(opts)
		parts = append(parts, string(l.Ask.State), l.Ask.UniquelyHuman,
			fmt.Sprint(!l.Ask.Deadline.IsZero() && !now.Before(l.Ask.Deadline)))
		parts = append(parts, opts...)
	}
	return fmt.Sprintf("%q", parts)
}

type l3WaitAnswer struct {
	result domain.WaitInboxResult
	err    error
}

// tendNews keeps a wait of the member open and tells the session what came once it is idle.
func (h *hostL3Supervisor) tendNews(ctx context.Context) error {
	if h.waitNews == nil {
		return nil
	}
	briefErr := h.mendBrief(ctx)
	if h.news == nil {
		if err := h.loadNews(); err != nil {
			return cmp.Or(briefErr, err) // without a brief there is no cursor to start from
		}
	}
	return errors.Join(briefErr, h.gatherNews(ctx), h.tellNews(ctx))
}

// mendBrief fetches the brief that the session came up without and tells it so with the news.
func (h *hostL3Supervisor) mendBrief(ctx context.Context) error {
	if h.briefError == "" {
		return nil
	}
	_, err := h.writeBrief(ctx)
	h.noteRead(err)
	if err == nil && h.news == nil {
		err = h.loadNews()
	}
	if err == nil {
		err = h.keepNews(domain.WaitInboxResult{Cursor: h.news.Cursor,
			Summary: []string{"The brief is now available. Read the brief file named in your startup prompt, including its journal."}})
	}
	h.briefError = problemText(err)
	return err
}

// noteRead keeps from a read of the server whether this program is too old for it.
func (h *hostL3Supervisor) noteRead(err error) {
	if err == nil || errors.Is(err, errServerNewer) {
		h.outdated = problemText(err)
	}
}

func (h *hostL3Supervisor) newsPath() string {
	return filepath.Join(h.cfg.StateDir, "l3-news-"+string(h.spec.Member)+".json")
}

// loadNews reads what an earlier host kept. The first host starts where the brief it gave the
// session ends.
func (h *hostL3Supervisor) loadNews() error {
	var news l3News
	data, err := os.ReadFile(h.newsPath())
	if os.IsNotExist(err) {
		data, err = os.ReadFile(h.briefPath())
	}
	if err == nil {
		err = json.Unmarshal(data, &news)
	}
	if err == nil && news.Cursor <= 0 {
		err = errors.New("the brief has no cursor; update the server")
	}
	if err != nil {
		return fmt.Errorf("read the news of the hosted l3: %w", err)
	}
	h.news = &news
	return nil
}

func (h *hostL3Supervisor) saveNews(news l3News) error {
	data, err := json.Marshal(news)
	if err == nil {
		err = writePrivateFile(h.newsPath(), data)
	}
	if err != nil {
		return fmt.Errorf("keep the news of the hosted l3: %w", err)
	}
	return nil
}

// gatherNews keeps the answer of a finished wait and opens the next one.
func (h *hostL3Supervisor) gatherNews(ctx context.Context) error {
	var err error
	if h.waitAnswer != nil {
		select {
		case answer := <-h.waitAnswer:
			h.noteRead(answer.err)
			if err = answer.err; err == nil {
				err = h.keepNews(answer.result)
			}
		default:
			return nil
		}
	}
	waitCtx, cancel := context.WithCancel(ctx)
	answer, wait, cursor := make(chan l3WaitAnswer, 1), h.waitNews, h.news.Cursor
	h.waitAnswer, h.cancelWait = answer, cancel
	go func() {
		defer cancel()
		result, err := wait(waitCtx, cursor)
		answer <- l3WaitAnswer{result, err}
	}()
	return err
}

func (h *hostL3Supervisor) keepNews(result domain.WaitInboxResult) error {
	next := *h.news
	next.Cursor = result.Cursor
	if !result.TimedOut {
		next.add(result)
		if !h.news.untold() {
			next.Since = h.now()
		}
	} else if next.Cursor == h.news.Cursor {
		return nil
	}
	if err := h.saveNews(next); err != nil {
		return err // the next wait returns it again
	}
	h.news = &next
	return nil
}

// newsLines are the lines `teuet l3 wait` prints for result, redacted except words to the
// supervisor, which it must read as said. L0 refused their secrets.
func (h *hostL3Supervisor) newsLines(result domain.WaitInboxResult) []string {
	text := h.cfg.FormatL3News(result)
	if !slices.ContainsFunc(result.Notices, toSupervisor) {
		text, _ = domain.RedactText(text)
	}
	text = strings.TrimSuffix(text, "\n") // the words may end in more of them
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// toSupervisor reports whether n is a word to the supervisor and not news of an item.
func toSupervisor(n domain.WaitNotice) bool { return n.DossierID == "" && n.Handle != "" }

// noticeLines keeps the end of each notice so a capped wake can account for complete words.
func (h *hostL3Supervisor) noticeLines(notices []domain.WaitNotice, progress map[string]int) ([]string, []int) {
	var lines []string
	ends := make([]int, 0, len(notices))
	for _, notice := range notices {
		rendered := h.newsLines(domain.WaitInboxResult{Notices: []domain.WaitNotice{notice}})
		start := len(lines)
		for _, line := range rendered {
			if toSupervisor(notice) {
				const limit = l3NewsMaxBytes - 512 // room for the heading, continuation label and footer
				for len(line) > limit {
					cut := limit
					for !utf8.RuneStart(line[cut]) {
						cut--
					}
					lines = append(lines, line[:cut])
					line = line[cut:]
				}
			}
			lines = append(lines, line)
		}
		if skip := min(progress[notice.Handle], len(lines)-start); skip > 0 {
			lines = append(lines[:start], lines[start+skip:]...)
			if start < len(lines) {
				lines[start] = fmt.Sprintf("  Continuing %s: %s", notice.Handle, lines[start])
			}
		}
		ends = append(ends, len(lines))
	}
	return lines, ends
}

func advanceWords(notices []domain.WaitNotice, ends []int, kept int, progress map[string]int) (pending []domain.WaitNotice, told []string, partial map[string]int) {
	partial = map[string]int{}
	start := 0
	for i, notice := range notices {
		end := ends[i]
		if toSupervisor(notice) {
			if end <= kept {
				told = append(told, notice.Handle)
			} else {
				pending = append(pending, notice)
				if sent := progress[notice.Handle] + max(0, kept-start); sent > 0 {
					partial[notice.Handle] = sent
				}
			}
		}
		start = end
	}
	return
}

// settle returns what is kept without the words closed and the decisions made since it came.
// What L0 does not answer for stays as it is.
func (h *hostL3Supervisor) settle(ctx context.Context, refresh bool) (l3News, []domain.StatusLine, error) {
	ctx, cancel := context.WithTimeout(ctx, l3SettleTimeout)
	defer cancel()
	news := *h.news
	untold := news.untold()
	var wordsErr, statusErr error
	if slices.ContainsFunc(news.Notices, toSupervisor) {
		var open []domain.WaitNotice
		if open, wordsErr = h.openWords(ctx); wordsErr == nil {
			news.Notices = slices.DeleteFunc(slices.Clone(news.Notices), func(n domain.WaitNotice) bool {
				return toSupervisor(n) && !slices.ContainsFunc(open, func(w domain.WaitNotice) bool { return w.Handle == n.Handle })
			})
		}
	}
	var lines []domain.StatusLine
	hasHumanReturn := slices.ContainsFunc(news.Status, func(l domain.StatusLine) bool { return humanReturn(l.Return) })
	if refresh || len(news.Open)+len(news.Events) > 0 || hasHumanReturn {
		var open []domain.StatusLine
		if lines, statusErr = h.statusLines(ctx); statusErr == nil {
			if lines == nil {
				lines = []domain.StatusLine{}
			}
			now := h.now()
			for i := range lines {
				line := &lines[i]
				// The wait answer selected the evidence for this batch. Refresh
				// its state without bringing older reasons back from status,
				// while keeping any untold rejection by a person.
				pending := lineOf(news.Status, *line)
				line.CheckAlerts = nil
				switch {
				case pending != nil && humanReturn(pending.Return):
					line.Return = pending.Return
				case pending == nil || pending.Return == nil || line.Return == nil || *pending.Return != *line.Return:
					line.Return = nil
				}
				if line.Stage == domain.StageVerify && line.Evidence != "" && (pending == nil || pending.Evidence != line.Evidence) {
					line.Reason, line.ReasonUnavailable, line.Evidence = "", "", ""
				}
				if line.WaitsForMember(h.spec.Member) &&
					(lineOf(news.Open, *line) != nil || untold && blockingItem(line.Ask, lines, h.spec.Member, now) != nil) {
					open = append(open, *line)
				}
			}
			news.add(domain.WaitInboxResult{Open: open})
			for i, line := range news.Status {
				if now := lineOf(lines, line); now != nil && (line.Why == l3QuestionSettled || humanReturn(line.Return)) {
					news.Status[i] = *now
				}
			}
		}
	}
	return news, lines, errors.Join(wordsErr, statusErr)
}

// Shown records whether a displayed decision can come again and whether it has already done so.
const (
	shownDecision = "shown "
	shownQuestion = "question "
	shownReminder = "reminded "
)

func shownText(shown string) string {
	if i := strings.IndexByte(shown, '['); i >= 0 {
		return shown[i:]
	}
	return shown
}

func questionDue(shown string, idle time.Duration) bool {
	// A bare decision text from an older host is checked against live status once.
	return idle >= l3OpenWordDelay && (strings.HasPrefix(shown, shownQuestion) || strings.HasPrefix(shown, "[")) ||
		strings.HasPrefix(shown, shownReminder) && idle >= l3OpenQuestionInterval
}

// blockingItem finds the live item that waits on this Ask. An aggregated Ask has its own
// status line, while the wait itself is on the lines for its items.
func blockingItem(ask *domain.Ask, lines []domain.StatusLine, member domain.ID, now time.Time) *domain.StatusLine {
	if ask == nil || ask.State != domain.AskOpen || ask.Addressee != member ||
		ask.SupervisorSince == nil || !ask.Deadline.IsZero() && !now.Before(ask.Deadline) {
		return nil
	}
	for i := range lines {
		line := &lines[i]
		if !slices.Contains(ask.DossierIDs, line.DossierID) {
			continue
		}
		if line.Detail != nil && line.Detail.Ref == ask.ID {
			return line
		}
	}
	return nil
}

// tellNews delivers new and repeated news in one wake, after the session is idle.
func (h *hostL3Supervisor) tellNews(ctx context.Context) error {
	now := h.now()
	untold := h.news.untold()
	hasQuestions := h.questionsDue(l3OpenQuestionInterval)
	if h.attentionKind != "" || h.pendingCompact != nil || !now.After(h.quietUntil) || !untold && len(h.news.Told) == 0 && !hasQuestions {
		return nil
	}
	var session string
	if h.sessionStatus != nil {
		session = h.sessionStatus(ctx)
	}
	idle := session == sessionIdle
	if !idle {
		h.idleSince = time.Time{}
	} else if h.idleSince.IsZero() {
		h.idleSince = now
	}
	var idleFor time.Duration
	if idle {
		idleFor = now.Sub(h.idleSince)
	}
	wordsDue := idleFor >= l3OpenWordDelay && len(h.news.Told) > 0
	asksDue := h.questionsDue(idleFor)
	if !untold && !wordsDue && !asksDue {
		return nil
	}
	if session == "" { // unknown
		since := h.news.Since
		for _, at := range []time.Time{h.startedAt, h.quietUntil} {
			if at.After(since) {
				since = at
			}
		}
		idle = now.Sub(since) >= l3UnknownIdleDelay
	}
	if !idle {
		return nil
	}
	news, live, settleErr := h.settle(ctx, asksDue || untold && hasQuestions)
	status := slices.DeleteFunc(slices.Clone(news.Status), func(line domain.StatusLine) bool {
		open := lineOf(news.Open, line)
		text := decisionText(line, now)
		return open != nil && shownText(news.Shown[line.Key()]) == text && decisionText(*open, now) == text &&
			!slices.Contains(news.Events, line.DossierID) && !humanReturn(line.Return)
	})
	shown := map[domain.ID]string{}
	if !untold || live == nil {
		maps.Copy(shown, news.Shown)
	}
	var others, changed []domain.StatusLine
	for _, open := range news.Open {
		text := decisionText(open, now)
		old := news.Shown[open.Key()]
		switch {
		case lineOf(status, open) != nil:
		case shownText(old) == text:
			shown[open.Key()] = old
			others = append(others, open)
		default:
			changed = append(changed, open)
		}
	}

	var repeatAsks []domain.StatusLine
	if asksDue && live != nil {
		for key, previous := range shown {
			if questionDue(previous, idleFor) && !slices.ContainsFunc(live, func(line domain.StatusLine) bool {
				return line.Key() == key && blockingItem(line.Ask, live, h.spec.Member, now) != nil
			}) {
				shown[key] = shownDecision + shownText(previous)
			}
		}
		for _, line := range live {
			if questionDue(news.Shown[line.Key()], idleFor) && lineOf(status, line) == nil && lineOf(changed, line) == nil &&
				blockingItem(line.Ask, live, h.spec.Member, now) != nil {
				repeatAsks = append(repeatAsks, line)
			}
		}
	}
	repeatWords, repeatAsks, repeatErr := h.unjournaledReminders(ctx, wordsDue, repeatAsks)

	lines, noticeEnds := h.noticeLines(news.Notices, news.WordLines)
	repeats, repeatEnds := h.noticeLines(repeatWords, news.RepeatLines)
	if len(repeats) > 0 {
		lines = append(lines, l3OpenWordAgain)
	}
	wordStart := len(lines)
	lines = append(lines, repeats...)
	lines = append(lines, h.newsLines(domain.WaitInboxResult{AsOf: now, Summary: news.Lines})...)
	type shownLine struct {
		key  domain.ID
		text string
		end  int
	}
	var shownLines []shownLine
	blockers := live
	if blockers == nil {
		blockers = news.Open
	}
	for _, line := range slices.Concat(status, changed, repeatAsks) {
		key, text := line.Key(), decisionText(line, now)
		again := lineOf(repeatAsks, line) != nil
		open := lineOf(news.Open, line) != nil
		prefix := shownDecision
		if item := blockingItem(line.Ask, blockers, h.spec.Member, now); item != nil {
			prefix = shownQuestion
			if again || strings.HasPrefix(news.Shown[key], shownReminder) && shownText(news.Shown[key]) == text {
				prefix = shownReminder
			}
			if line.DossierID == "" {
				line.DossierID, line.Title, line.Handle = item.DossierID, item.Title, item.Handle
				line.Question = domain.Clip(strings.Join(strings.Fields(line.Ask.Question), " "), domain.ReasonMax)
			}
		}
		lines = append(lines, h.newsLines(domain.WaitInboxResult{AsOf: now, Status: []domain.StatusLine{line}})...)
		if open || again {
			shownLines = append(shownLines, shownLine{key, prefix + text, len(lines)})
		}
	}
	hasNews := len(lines) > 0
	others = slices.DeleteFunc(others, func(l domain.StatusLine) bool { return lineOf(repeatAsks, l) != nil })
	lines = append(lines, h.newsLines(domain.WaitInboxResult{AsOf: now, Open: others})...)
	readErr := errors.Join(settleErr, repeatErr)
	kept := 0
	if hasNews {
		if session == sessionIdle && h.sessionStatus(ctx) != sessionIdle {
			h.idleSince = time.Time{}
			return readErr
		}
		var wakeErr error
		kept, wakeErr = h.sendNewsWake(ctx, l3NewsHeader, lines)
		if wakeErr != nil {
			return errors.Join(readErr, wakeErr)
		}
	}
	for _, line := range shownLines {
		if line.end <= kept {
			shown[line.key] = line.text
		}
	}
	pending, told, partial := advanceWords(news.Notices, noticeEnds, kept, news.WordLines)
	next := l3News{Cursor: news.Cursor, Shown: shown, Notices: pending, WordLines: partial,
		Told: appendNew(news.Told, told), RepeatLines: news.RepeatLines}
	if wordsDue && repeatErr == nil {
		left, _, progress := advanceWords(repeatWords, repeatEnds, max(0, kept-wordStart), news.RepeatLines)
		next.Told, next.RepeatLines = told, progress
		for _, notice := range left {
			next.Told = appendNew(next.Told, []string{notice.Handle})
		}
	}
	if len(pending) > 0 {
		next.Since = news.Since
	}
	if !untold && !hasNews && !wordsDue && maps.Equal(news.Shown, next.Shown) {
		return readErr
	}
	h.news = &next
	return errors.Join(readErr, h.saveNews(next))
}

func (h *hostL3Supervisor) questionsDue(idle time.Duration) bool {
	for _, shown := range h.news.Shown {
		if questionDue(shown, idle) {
			return true
		}
	}
	return false
}

func (h *hostL3Supervisor) unjournaledReminders(ctx context.Context, wordsDue bool, asks []domain.StatusLine) ([]domain.WaitNotice, []domain.StatusLine, error) {
	ctx, cancel := context.WithTimeout(ctx, l3SettleTimeout)
	defer cancel()
	var words []domain.WaitNotice
	var wordsErr error
	if wordsDue {
		words, wordsErr = h.openWords(ctx)
		words = slices.DeleteFunc(words, func(w domain.WaitNotice) bool {
			return !slices.Contains(h.news.Told, w.Handle)
		})
	}
	if len(words)+len(asks) == 0 {
		return nil, nil, wordsErr
	}
	journal, err := h.journal(ctx)
	if err != nil {
		return nil, nil, errors.Join(wordsErr, fmt.Errorf("read hosted journal: %w", err))
	}
	words = slices.DeleteFunc(words, func(w domain.WaitNotice) bool {
		return kernel.JournalNames(journal.Content, w.Handle)
	})
	asks = slices.DeleteFunc(asks, func(l domain.StatusLine) bool {
		id := string(l.Ref)
		return kernel.JournalNames(journal.Content, id) || kernel.JournalNames(journal.Content, id[max(0, len(id)-8):])
	})
	return words, asks, wordsErr
}

// openWords reads from the brief what was said to the supervisor and is not closed.
func (h *hostL3Supervisor) openWords(ctx context.Context) ([]domain.WaitNotice, error) {
	text, err := h.brief(ctx)
	if err != nil {
		return nil, fmt.Errorf("render l3 brief: %w", err)
	}
	var brief struct {
		Words []domain.WaitNotice `json:"words"`
	}
	if err := json.Unmarshal([]byte(text), &brief); err != nil {
		return nil, fmt.Errorf("read l3 brief: %w", err)
	}
	return brief.Words, nil
}

func (h *hostL3Supervisor) sendNewsWake(ctx context.Context, header string, lines []string) (int, error) {
	suffix := ""
	if pays, _ := h.contextPays(); pays && h.spec.ContextPolicy != HostL3ContextOff {
		suffix = "\n" + contextPayHintMessage
	}
	message, kept := newsMessage(header, lines, suffix)
	if err := h.sendWake(ctx, message); err != nil {
		return 0, err
	}
	return kept, nil
}

// newsMessage puts the lines of newsLines under the header within the message limits and returns
// how many lines it kept.
func newsMessage(header string, lines []string, suffix string) (string, int) {
	kept, size := []string{header}, len(header)+len(suffix)
	maxLines := l3NewsMaxLines - strings.Count(suffix, "\n")
	count := len(lines)
	for i, line := range lines {
		rest := len(lines) - i
		footer := fmt.Sprintf("  %d more lines; see `teuet status` and `teuet l3 brief`", rest)
		room := l3NewsMaxBytes - size - 1
		if rest > 1 {
			room -= len(footer) + 1
		}
		if rest > 1 && len(kept) == maxLines-1 || room < len(line) && i > 0 {
			kept = append(kept, footer)
			count = i
			break
		}
		if room < len(line) {
			line = domain.Clip(line, room/4) // a rune has at most four bytes
		}
		kept, size = append(kept, line), size+len(line)+1
	}
	return strings.Join(kept, "\n") + suffix, count
}
