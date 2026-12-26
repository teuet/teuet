package nodeagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// l3OpenWordDelay is how long a session is idle before an open word is said once more.
	l3OpenWordDelay = 10 * time.Minute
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
	Shown       map[domain.ID]string `json:"shown,omitempty"`        // open decisions as the session last saw them
	WordLines   map[string]int       `json:"word_lines,omitempty"`   // lines already sent of unfinished words
	RepeatLines map[string]int       `json:"repeat_lines,omitempty"` // lines already sent of unfinished repeats
}

func (n *l3News) untold() bool { return len(n.Notices)+len(n.Status)+len(n.Lines) > 0 }

// add merges a later answer, so that each thing is there once, in its latest state. A decision
// that is no longer open is left out, but not what else happened to its item, nor the audit
// findings that are left when the one that named their line is settled.
func (n *l3News) add(result domain.WaitInboxResult) {
	n.Notices = appendNew(n.Notices, result.Notices)
	n.Lines = appendNew(n.Lines, result.Summary)
	n.Events = appendNew(n.Events, result.Events)
	var status []domain.StatusLine
	for _, line := range n.Status {
		now := lineOf(result.Status, line)
		if now == nil {
			if now = lineOf(result.Open, line); now != nil {
				status = append(status, *now)
			}
		}
		switch {
		case now != nil && now.DossierID == line.DossierID:
		case now == nil && lineOf(n.Open, line) == nil:
			status = append(status, line)
		case slices.Contains(n.Events, line.DossierID):
			status = append(status, domain.StatusLine{DossierID: line.DossierID, Handle: line.Handle, Title: line.Title, Why: l3QuestionSettled, Since: line.Since})
		}
	}
	n.Status, n.Open = append(status, result.Status...), result.Open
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

// newsLines are the lines `teuet l3 wait` prints for result.
func (h *hostL3Supervisor) newsLines(result domain.WaitInboxResult) []string {
	text, _ := domain.RedactText(h.cfg.FormatL3News(result))
	text = strings.TrimRight(text, "\n")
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
func (h *hostL3Supervisor) settle(ctx context.Context) (l3News, error) {
	ctx, cancel := context.WithTimeout(ctx, l3SettleTimeout)
	defer cancel()
	news := *h.news
	var wordsErr, statusErr error
	if slices.ContainsFunc(news.Notices, toSupervisor) {
		var open []domain.WaitNotice
		if open, wordsErr = h.openWords(ctx); wordsErr == nil {
			news.Notices = slices.DeleteFunc(slices.Clone(news.Notices), func(n domain.WaitNotice) bool {
				return toSupervisor(n) && !slices.ContainsFunc(open, func(w domain.WaitNotice) bool { return w.Handle == n.Handle })
			})
		}
	}
	if len(news.Open)+len(news.Events) > 0 {
		var lines, open []domain.StatusLine
		if lines, statusErr = h.statusLines(ctx); statusErr == nil {
			for _, line := range lines {
				if line.WaitsForMember(h.spec.Member) && lineOf(news.Open, line) != nil {
					open = append(open, line)
				}
			}
			news.add(domain.WaitInboxResult{Open: open})
			for i, line := range news.Status {
				if now := lineOf(lines, line); now != nil && line.Why == l3QuestionSettled {
					news.Status[i] = *now
				}
			}
		}
	}
	return news, errors.Join(wordsErr, statusErr)
}

// tellNews sends what is kept and not settled as one message, or an open word once more. A
// working session is left alone, and so is one that the host sent a message in this tick or
// that may be compacting.
func (h *hostL3Supervisor) tellNews(ctx context.Context) error {
	now := h.now()
	if !h.news.untold() && len(h.news.Told) == 0 || !now.After(h.quietUntil) {
		return nil
	}
	var session string
	if h.sessionStatus != nil {
		session = h.sessionStatus(ctx)
	}
	idle := session == claudeIdle
	if !idle {
		h.idleSince = time.Time{}
	} else if h.idleSince.IsZero() {
		h.idleSince = now
	}
	if !h.news.untold() {
		if !idle || now.Sub(h.idleSince) < l3OpenWordDelay {
			return nil
		}
		return h.repeatOpenWords(ctx)
	}
	if session == "" { // unknown
		since := h.news.Since
		for _, at := range []time.Time{h.startedAt, h.quietUntil} {
			if at.After(since) {
				since = at
			}
		}
		idle = h.attentionKind != domain.L3AttentionAwaitingApproval && now.Sub(since) >= l3UnknownIdleDelay
	}
	if !idle {
		return nil
	}
	news, settleErr := h.settle(ctx)
	// An open decision the session already saw unchanged is not repeated unless its item has an
	// event of its own; a remark carries its own notice.
	status := slices.DeleteFunc(slices.Clone(news.Status), func(line domain.StatusLine) bool {
		open := lineOf(news.Open, line)
		text := decisionText(line, now)
		if open == nil || news.Shown[line.Key()] != text || decisionText(*open, now) != text {
			return false
		}
		return !slices.Contains(news.Events, line.DossierID)
	})
	// The limit cuts from the end: what persons said comes first, and the decisions, which can
	// come again, last.
	lines, noticeEnds := h.noticeLines(news.Notices, news.WordLines)
	lines = append(lines, h.newsLines(domain.WaitInboxResult{AsOf: now, Status: status, Summary: news.Lines})...)
	eventLines := len(lines)
	shown := map[domain.ID]string{}
	var others, changed []domain.StatusLine
	for _, open := range news.Open {
		if lineOf(status, open) != nil {
			shown[open.Key()] = decisionText(open, now)
			continue
		}
		others = append(others, open)
		if text := news.Shown[open.Key()]; text == decisionText(open, now) {
			shown[open.Key()] = text
		} else {
			changed = append(changed, open)
		}
	}
	lines = append(lines, h.newsLines(domain.WaitInboxResult{AsOf: now, Status: changed, Open: others})...)
	kept := 0
	if len(news.Notices)+len(status)+len(news.Lines)+len(changed) > 0 {
		var wakeErr error
		kept, wakeErr = h.sendNewsWake(ctx, l3NewsHeader, lines)
		if wakeErr != nil {
			return errors.Join(settleErr, wakeErr)
		}
	}
	if kept < eventLines { // some of the lines about items were cut
		for _, line := range status {
			delete(shown, line.Key())
		}
	}
	for _, open := range changed[:min(len(changed), max(0, kept-eventLines))] {
		shown[open.Key()] = decisionText(open, now)
	}
	pending, told, partial := advanceWords(news.Notices, noticeEnds, kept, news.WordLines)
	next := l3News{Cursor: news.Cursor, Shown: shown, Notices: pending, WordLines: partial,
		Told: appendNew(news.Told, told), RepeatLines: news.RepeatLines}
	if len(pending) > 0 {
		next.Since = news.Since
	}
	h.news = &next
	return errors.Join(settleErr, h.saveNews(next))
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

// repeatOpenWords says the told words once more that are neither closed nor named in the
// journal. After that only the brief lists them.
func (h *hostL3Supervisor) repeatOpenWords(ctx context.Context) error {
	open, err := h.openWords(ctx)
	if err != nil {
		return err
	}
	open = slices.DeleteFunc(open, func(w domain.WaitNotice) bool { return !slices.Contains(h.news.Told, w.Handle) })
	if len(open) > 0 {
		journal, err := h.journal(ctx)
		if err != nil {
			return fmt.Errorf("read hosted journal: %w", err)
		}
		open = slices.DeleteFunc(open, func(w domain.WaitNotice) bool { return kernel.JournalNames(journal.Content, w.Handle) })
	}
	next := l3News{Cursor: h.news.Cursor, Shown: h.news.Shown}
	if len(open) > 0 {
		lines, ends := h.noticeLines(open, h.news.RepeatLines)
		kept, err := h.sendNewsWake(ctx, l3OpenWordAgain, lines)
		if err != nil {
			return err
		}
		pending, _, partial := advanceWords(open, ends, kept, h.news.RepeatLines)
		next.RepeatLines = partial
		for _, notice := range pending {
			next.Told = append(next.Told, notice.Handle)
		}
	}
	h.news = &next
	return h.saveNews(next)
}

func (h *hostL3Supervisor) sendNewsWake(ctx context.Context, header string, lines []string) (int, error) {
	suffix, hinted := h.addContextPayHint(ctx, "")
	message, kept := newsMessage(header, lines, suffix)
	if err := h.sendWake(ctx, message); err != nil {
		return 0, err
	}
	h.payHintSent = h.payHintSent || hinted
	return kept, nil
}

// newsMessage puts redacted lines under the header within the message limits and returns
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
	text, _ := domain.RedactText(strings.Join(kept, "\n") + suffix)
	return text, count
}
