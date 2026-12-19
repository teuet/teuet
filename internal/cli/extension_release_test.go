package cli

import (
	"os"
	"regexp"
	"testing"
)

func TestUnmarkedContractsPinnedToRelease(t *testing.T) {
	guide, err := os.ReadFile("../../docs/EXTENSIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	release := Version
	if release == "dev" {
		// An unstamped test build uses the latest release recorded in the changelog.
		changelog, err := os.ReadFile("../../CHANGELOG.md")
		if err != nil {
			t.Fatal(err)
		}
		match := regexp.MustCompile(`(?m)^## \[([0-9]+\.[0-9]+\.[0-9]+)\] - `).FindSubmatch(changelog)
		if match == nil {
			t.Fatal("no release in CHANGELOG.md")
		}
		release = "v" + string(match[1])
	}
	pin := regexp.MustCompile("(?m)^Unmarked contracts are tested against teuet `([^`]+)`\\.$").FindSubmatch(guide)
	if pin == nil || string(pin[1]) != release {
		t.Fatalf("EXTENSIONS.md release pin = %q, want %q", pin, release)
	}
}
