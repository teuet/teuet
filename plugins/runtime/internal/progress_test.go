package runtimecli

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

func TestOpenCommandKeepsReportingProgress(t *testing.T) {
	var got []string
	tick := make(chan time.Time)
	p := NewProgress(func(ev plugin.Event) error {
		got = append(got, ev.Progress)
		return nil
	}, tick)
	// An unbuffered send returns once the loop is idle again, so two sends
	// guarantee the first tick was handled.
	fire := func() { tick <- time.Time{}; tick <- time.Time{} }

	fire()
	if len(got) != 0 {
		t.Fatalf("progress with nothing open: %q", got)
	}
	_ = p.Row("item.started command_execution: make", []string{"c1"}, nil)
	fire()
	if n := len(got); n != 3 || !strings.HasPrefix(got[1], "still running") {
		t.Fatalf("progress while open = %q", got)
	}
	_ = p.Row("item.completed command_execution: make", nil, []string{"c1"})
	before := len(got)
	fire()
	p.Close()
	if len(got) != before {
		t.Fatalf("progress after completion: %q", got[before:])
	}
}

func TestProgressTextCutsToLimit(t *testing.T) {
	text := ProgressText("tool_use", "a\n"+strings.Repeat("é", 200))
	if len(text) > 200 || strings.Contains(text, "\n") || !strings.HasPrefix(text, "tool_use: a é") {
		t.Fatalf("text = %q (%d bytes)", text, len(text))
	}
}
