package docs

import (
	"strings"
	"testing"
)

func TestL3GuidanceConstraints(t *testing.T) {
	if L3Guidance == "" {
		t.Fatal("L3Guidance is empty; docs/L3.md is missing ## How to hand out work")
	}
	var bullets int
	for line := range strings.SplitSeq(L3Guidance, "\n") {
		if strings.HasPrefix(line, "- ") {
			bullets++
		}
	}
	if bullets == 0 || bullets > 10 {
		t.Errorf("L3Guidance has %d bullet points, want 1..10", bullets)
	}
	if words := len(strings.Fields(L3Guidance)); words > 250 {
		t.Errorf("L3Guidance has %d words, want at most 250", words)
	}
	lower := strings.ToLower(L3Guidance)
	for _, banned := range []string{"$", "%", "claude", "codex", "agy", "grok", "openai", "anthropic", "google"} {
		if strings.Contains(lower, banned) {
			t.Errorf("L3Guidance must not contain %q", banned)
		}
	}
	if !strings.Contains(L3Guidance, "l3-guidance-<member>.md") {
		t.Error("L3Guidance must state that l3-guidance-<member>.md wins over it")
	}
}
