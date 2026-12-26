package cli

import (
	"regexp"
	"testing"
)

func TestUnmarkedContractsPinnedToRelease(t *testing.T) {
	guide := readRepoFile(t, "docs/EXTENSIONS.md")
	release := Version
	if release == "dev" {
		// An unstamped test build uses the latest release recorded in the changelog.
		changelog := readRepoFile(t, "CHANGELOG.md")
		match := regexp.MustCompile(`(?m)^## \[([0-9]+\.[0-9]+\.[0-9]+)\] - `).FindStringSubmatch(changelog)
		if match == nil {
			t.Fatal("no release in CHANGELOG.md")
		}
		release = "v" + match[1]
	}
	for _, pattern := range []string{
		"(?m)^Unmarked contracts are tested against teuet `([^`]+)`\\.$",
		"(?m)^  Pin teuet `([^`]+)` for this contract\\.",
	} {
		pin := regexp.MustCompile(pattern).FindStringSubmatch(guide)
		if pin == nil || pin[1] != release {
			t.Errorf("EXTENSIONS.md release pin for %q = %q, want %q", pattern, pin, release)
		}
	}
}
