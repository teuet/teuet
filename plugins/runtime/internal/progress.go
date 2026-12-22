package runtimecli

import (
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/plugin"
)

// progressLimit bounds one Progress line in bytes.
const progressLimit = 200

// Progress serializes an adapter's events and, once a minute while a command or
// tool call is open, reports a Progress line so a long quiet build counts as
// activity. The stream callback and the ticker share one lock, so calls to the
// wrapped emit never overlap.
type Progress struct {
	mu    sync.Mutex
	emit  func(plugin.Event) error
	err   error
	open  map[string]struct{}
	stop  chan struct{}
	ended sync.WaitGroup
}

// Ticks returns the production tick channel for NewProgress and its stop function.
func Ticks() (<-chan time.Time, func()) {
	t := time.NewTicker(time.Minute)
	return t.C, t.Stop
}

// NewProgress starts the open-call reporter; each value on tick reports once.
// Close it before the adapter returns.
func NewProgress(emit func(plugin.Event) error, tick <-chan time.Time) *Progress {
	p := &Progress{emit: emit, open: map[string]struct{}{}, stop: make(chan struct{})}
	p.ended.Add(1)
	go func() {
		defer p.ended.Done()
		for {
			select {
			case <-p.stop:
				return
			case <-tick:
				p.mu.Lock()
				if n := len(p.open); n > 0 && p.err == nil {
					p.err = p.emit(plugin.Event{Progress: "still running: " + strconv.Itoa(n) + " open"})
				}
				p.mu.Unlock()
			}
		}
	}()
	return p
}

// Emit forwards ev, or returns the error an earlier emit reported.
func (p *Progress) Emit(ev plugin.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil {
		p.err = p.emit(ev)
	}
	return p.err
}

// Row records the calls a stream row opened and closed, then reports its
// Progress text unless empty.
func (p *Progress) Row(text string, opened, closed []string) error {
	p.mu.Lock()
	for _, id := range opened {
		p.open[id] = struct{}{}
	}
	for _, id := range closed {
		delete(p.open, id)
	}
	p.mu.Unlock()
	if text == "" {
		return nil
	}
	return p.Emit(plugin.Event{Progress: text})
}

// Close stops the ticker goroutine and waits for it.
func (p *Progress) Close() {
	close(p.stop)
	p.ended.Wait()
}

// ProgressText names a row kind and an optional detail on one line of at most
// 200 bytes. Callers pass a command or tool name, never its output.
func ProgressText(kind, detail string) string {
	text := kind
	if detail = strings.Join(strings.Fields(detail), " "); detail != "" {
		text += ": " + detail
	}
	if len(text) > progressLimit {
		text = text[:progressLimit]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}
