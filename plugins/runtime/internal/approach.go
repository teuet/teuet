package runtimecli

import (
	"strings"

	"github.com/teuet/teuet/internal/plugin"
)

// OutputEvent attaches the worker's approach to the adapter's final answer.
func OutputEvent(out string) plugin.Event {
	return plugin.Event{Output: out, Approach: extractApproach(out)}
}

// Use the last heading requested by the lease brief, or summarize an unsectioned answer.
const (
	approachHeading    = "Approach:"
	approachCap        = 2000
	approachSummaryCap = 600
)

func extractApproach(finalMessage string) string {
	trimmed := strings.TrimSpace(finalMessage)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, approachHeading); idx >= 0 {
		section := strings.TrimSpace(trimmed[idx+len(approachHeading):])
		return truncateRunes(section, approachCap)
	}
	return truncateRunes(trimmed, approachSummaryCap)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
