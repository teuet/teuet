package runtimecli

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

func TestOpenCommandKeepsReportingProgress(t *testing.T) {
	events := make(chan string, 8)
	tick := make(chan time.Time)
	p := NewProgress(func(ev plugin.Event) error {
		events <- ev.Progress
		return nil
	}, tick)
	tick <- time.Time{}
	p.Close()
	close(events)
	for got := range events {
		t.Fatalf("progress with nothing open: %q", got)
	}

	events = make(chan string, 8)
	tick = make(chan time.Time)
	p = NewProgress(func(ev plugin.Event) error {
		events <- ev.Progress
		return nil
	}, tick)
	_ = p.Row("item.started command_execution: make", []string{"c1"}, nil)
	if got := <-events; got != "item.started command_execution: make" {
		t.Fatalf("first event = %q, want item.started", got)
	}
	tick <- time.Time{}
	if got := <-events; !strings.HasPrefix(got, "still running") {
		t.Fatalf("progress while open = %q", got)
	}
	_ = p.Row("item.completed command_execution: make", nil, []string{"c1"})
	if got := <-events; got != "item.completed command_execution: make" {
		t.Fatalf("completion event = %q, want item.completed", got)
	}
	tick <- time.Time{}
	p.Close()
	close(events)
	for got := range events {
		t.Fatalf("progress after completion: %q", got)
	}
}

func TestProgressTextCutsToLimit(t *testing.T) {
	text := ProgressText("tool_use", "a\n"+strings.Repeat("é", 200))
	if len(text) > 200 || strings.Contains(text, "\n") || !strings.HasPrefix(text, "tool_use: a é") {
		t.Fatalf("text = %q (%d bytes)", text, len(text))
	}
}
