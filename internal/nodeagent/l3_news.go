package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

const (
	// l3UnknownIdleDelay is how long news waits when nothing says whether the session is idle.
	l3UnknownIdleDelay = 2 * time.Minute
	// l3OpenWordDelay is how long a session is idle before an open word is said once more.
	l3OpenWordDelay = 10 * time.Minute
	l3NewsMaxLines  = 60
	l3NewsMaxBytes  = 12 << 10 // tmux refuses a command above 16 KiB
	l3NewsHeader    = "News for you, kept by your host until you were idle. Act on it, then end your turn:"
	l3OpenWordAgain = "Said to you and still open. Deal with it, then close it with `teuet say --close <handle> \"<where it went>\"` or name the handle in the journal:"
)

// l3News is what the host keeps for its session across restarts, in one file so that the
// cursor and the news before it cannot disagree (SPEC §8.3).
type l3News struct {
	Cursor  int64               `json:"cursor"`
	Since   time.Time           `json:"since,omitzero"` // when the oldest untold news arrived
	Notices []domain.WaitNotice `json:"notices,omitempty"`
	Lines   []string            `json:"lines,omitempty"`
	Told    []string            `json:"told,omitempty"` // handles of words told once
}

func (n *l3News) untold() bool { return len(n.Notices)+len(n.Lines) > 0 }

type l3WaitAnswer struct {
	result domain.WaitInboxResult
	err    error
}

// tendNews keeps a wait of the member open and tells the session what came once it is idle.
func (h *hostL3Supervisor) tendNews(ctx context.Context) error {
	if h.waitNews == nil {
		return nil
	}
	if h.news == nil {
		if err := h.loadNews(); err != nil {
			return err
		}
	}
	return errors.Join(h.gatherNews(ctx), h.tellNews(ctx))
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
		next.Notices = append(slices.Clone(next.Notices), result.Notices...)
		result.Notices = nil
		next.Lines = append(slices.Clone(next.Lines), h.newsLines(result)...)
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
	text := strings.TrimRight(h.cfg.FormatL3News(result), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// tellNews sends what is kept as one message, or an open word once more. A working session is
// left alone, and so is one that the host sent a message in this tick or that may be compacting.
func (h *hostL3Supervisor) tellNews(ctx context.Context) error {
	now := h.now()
	if !h.news.untold() && len(h.news.Told) == 0 || !now.After(h.quietUntil) {
		return nil
	}
	status := h.sessionStatus(ctx)
	idle := status == claudeIdle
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
	if status == "" { // unknown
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
	// What persons said comes first, so that the limit never cuts it before the rest.
	lines := append(h.newsLines(domain.WaitInboxResult{Notices: h.news.Notices}), h.news.Lines...)
	if err := h.sendWake(ctx, newsMessage(l3NewsHeader, lines)); err != nil {
		return err
	}
	told := slices.Clone(h.news.Told)
	for _, n := range h.news.Notices {
		if n.DossierID == "" && n.Handle != "" { // a word to the supervisor
			told = append(told, n.Handle)
		}
	}
	h.news = &l3News{Cursor: h.news.Cursor, Told: told}
	return h.saveNews(*h.news)
}

// repeatOpenWords says the told words once more that are neither closed nor named in the
// journal. After that only the brief lists them.
func (h *hostL3Supervisor) repeatOpenWords(ctx context.Context) error {
	text, err := h.brief(ctx)
	if err != nil {
		return fmt.Errorf("render l3 brief: %w", err)
	}
	var brief struct {
		Words []domain.WaitNotice `json:"words"`
	}
	if err := json.Unmarshal([]byte(text), &brief); err != nil {
		return fmt.Errorf("read l3 brief: %w", err)
	}
	open := slices.DeleteFunc(brief.Words, func(w domain.WaitNotice) bool { return !slices.Contains(h.news.Told, w.Handle) })
	if len(open) > 0 {
		journal, err := h.journal(ctx)
		if err != nil {
			return fmt.Errorf("read hosted journal: %w", err)
		}
		open = slices.DeleteFunc(open, func(w domain.WaitNotice) bool { return kernel.JournalNames(journal.Content, w.Handle) })
	}
	if len(open) > 0 {
		if err := h.sendWake(ctx, newsMessage(l3OpenWordAgain, h.newsLines(domain.WaitInboxResult{Notices: open}))); err != nil {
			return err
		}
	}
	h.news = &l3News{Cursor: h.news.Cursor}
	return h.saveNews(*h.news)
}

// newsMessage puts lines under header, without secrets and within the limits of a message.
func newsMessage(header string, lines []string) string {
	text, _ := domain.RedactText(strings.Join(lines, "\n"))
	lines = strings.Split(text, "\n")
	kept, size := []string{header}, len(header)
	for i, line := range lines {
		rest := len(lines) - i
		room := l3NewsMaxBytes - size
		if rest > 1 && len(kept) == l3NewsMaxLines-1 || room < len(line) && i > 0 {
			kept = append(kept, fmt.Sprintf("  %d more lines; see `teuet status` and `teuet l3 brief`", rest))
			break
		}
		if room < len(line) {
			line = domain.Clip(line, room/4) // a rune has at most four bytes
		}
		kept, size = append(kept, line), size+len(line)+1
	}
	return strings.Join(kept, "\n")
}
