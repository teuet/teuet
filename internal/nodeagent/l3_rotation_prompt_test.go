package nodeagent

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestRotatedSessionGetsFixedFirstPrompt covers SPEC §8.3's requirement 5: a rotated session's
// first prompt is fixed text, distinct from a first-ever start's, instructing it to read its
// brief and journal, re-check live state, continue dispatch, and resume `teuet l3 wait` — the
// same ritual regardless of which member or runtime is rotating.
func TestRotatedSessionGetsFixedFirstPrompt(t *testing.T) {
	sup := &hostL3Supervisor{spec: HostL3Spec{Member: domain.ID("alice"), Runtime: "claude"}}
	briefPath := filepath.Join("state", "l3-brief-alice.json")

	start := sup.commandLine(briefPath, false)
	rotated := sup.commandLine(briefPath, true)

	if start == rotated {
		t.Fatal("a rotated session's prompt must differ from a first-ever start's")
	}
	for _, want := range []string{"read", "brief", "journal", "live state", "dispatch", "teuet l3 wait"} {
		if !strings.Contains(strings.ToLower(rotated), strings.ToLower(want)) {
			t.Fatalf("rotated prompt = %q, want it to mention %q", rotated, want)
		}
	}
	if !strings.Contains(rotated, briefPath) {
		t.Fatalf("rotated prompt = %q, want it to point at the brief file %s", rotated, briefPath)
	}

	// The fixed text itself never varies by member or runtime: only the brief path and
	// runtime/model/extra-args prefix do.
	other := &hostL3Supervisor{spec: HostL3Spec{Member: domain.ID("bob"), Runtime: "hapi"}}
	otherRotated := other.commandLine(briefPath, true)
	if !strings.Contains(otherRotated, rotatedSessionFirstPrompt) {
		t.Fatalf("rotated prompt for a different member/runtime = %q, want the same fixed instruction text", otherRotated)
	}
}
