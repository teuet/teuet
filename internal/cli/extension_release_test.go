package cli

import (
	"regexp"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestChangelog014Contracts(t *testing.T) {
	_, release, _ := strings.Cut(readRepoFile(t, "CHANGELOG.md"), "## [0.14.0]")
	release, _, _ = strings.Cut(release, "\n## ")
	changes, breaking, _ := strings.Cut(release, "### Breaking")
	breaking, _, _ = strings.Cut(breaking, "### Upgrade")
	for _, check := range []struct {
		name, section string
		want          []string
	}{
		{"node", breaking, []string{
			"`POST /node/receipt` accepts `commits`",
			"`" + domain.DeliveryCommitsField + "` on `" + string(domain.EventRunCompleted) + "`",
			"`POST /node/record-side-effect` accepts `Landing` with `height` and `added`",
			"`" + domain.LandingCountField + "` on `" + string(domain.EventSideEffectCommitted) + "`",
		}},
		{"efficiency", breaking, []string{
			"excludes an item if any run lacks a cost", "`coverage` counts items",
			"measured runs", "`PARTS FROM` before `SHARE OF WINDOW TOKENS`",
		}},
		{"board", breaking, []string{
			"`difference_unavailable` on lanes and key results",
			"within each key result", "Cancelled rows have no rank",
		}},
		{"resume", breaking, []string{
			"`host_l3.resume_args` omitted", "`--continue`", "`resume --last`",
			"empty list to start a fresh session",
		}},
		{"resources", changes, []string{
			"On Linux, short merges", "macOS and Windows workers report both as unavailable",
		}},
		{"compaction", changes, []string{
			"ready journal", "cache savings cover the rewrite", "nearly full", "missing usage or pricing",
		}},
	} {
		t.Run(check.name, func(t *testing.T) {
			for _, phrase := range check.want {
				if !strings.Contains(check.section, phrase) {
					t.Errorf("v0.14.0 notes missing %q", phrase)
				}
			}
		})
	}
	if strings.Contains(breaking, "landing_counts") {
		t.Error("landing_counts is not a receipt field")
	}
}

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
