package nodeagent

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestRotatedSessionGetsFixedFirstPrompt covers SPEC §7.8's requirement 5: a rotated session's
// first prompt is fixed text, distinct from a first-ever start's, instructing it to read its
// brief and journal, re-check live state and authority, and end its turn when idle — the
// same ritual regardless of which member or runtime is rotating.
func TestRotatedSessionGetsFixedFirstPrompt(t *testing.T) {
	sup := &hostL3Supervisor{spec: HostL3Spec{Member: domain.ID("alice"), Runtime: "claude"}}
	briefPath := filepath.Join("state", "l3-brief-alice.json")

	start, _ := sup.commandLine(briefPath, false)
	rotated, _ := sup.commandLine(briefPath, true)

	if start == rotated {
		t.Fatal("a rotated session's prompt must differ from a first-ever start's")
	}
	for _, prompt := range []string{start, rotated} {
		for _, want := range []string{briefPath, filepath.Join("state", "l3-guidance-alice.md"), "wins over", "AGENTS.md", "journal", "live state", "hold dispatch", "authorized and unpaused", "end your turn"} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("prompt = %q, want %q", prompt, want)
			}
		}
		if strings.Contains(prompt, "l3 wait") {
			t.Fatalf("prompt = %q, want no wait of its own", prompt)
		}
	}

	// The fixed text itself never varies by member or runtime: only the file paths and
	// runtime/model/extra-args prefix do.
	other := &hostL3Supervisor{spec: HostL3Spec{Member: domain.ID("bob"), Runtime: "hapi"}}
	otherRotated, _ := other.commandLine(briefPath, true)
	if !strings.Contains(otherRotated, rotatedSessionFirstPrompt) || !strings.Contains(otherRotated, "l3-guidance-bob.md") || strings.Contains(otherRotated, "l3-guidance-alice.md") {
		t.Fatalf("rotated prompt for a different member/runtime = %q, want the same fixed instruction text", otherRotated)
	}
}
