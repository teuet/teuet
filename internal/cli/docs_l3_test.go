package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/nodeagent"
)

func TestL3DocsCommandsParse(t *testing.T) {
	for _, command := range extractTeuetCommands(readRepoFile(t, "docs/L3.md")) {
		sub, args := splitRootAndSub(tokenizeShellWords(command))
		var err error
		switch sub {
		case "join":
			replaced := slices.Clone(args)
			for i, a := range replaced {
				if a == "$server" {
					replaced[i] = "https://team.invalid"
				}
			}
			_, err = parseJoinArgs(replaced, "linux")
		case "node run":
			cfg, parseErr := parseNodeRunArgs(args)
			if parseErr != nil {
				t.Fatalf("%s: %v", command, parseErr)
			}
			if !cfg.Hosting {
				t.Fatalf("%s does not host", command)
			}
		case "l3 status", "l3 switch", "l3 renew":
			_, _, err = parseL3Control(strings.TrimPrefix(sub, "l3 "), args)
		case "l3 wait":
			_, err = parseL3WaitArgs(args)
		case "l3 journal", "l3 brief", "rule":
			if redirect := slices.Index(args, "<"); redirect >= 0 {
				args = args[:redirect]
			}
			_, err = parseOperatorInput(append(strings.Fields(sub), args...), strings.NewReader("Review progress."))
		default:
			t.Errorf("unexpected command %q", command)
		}
		if err != nil {
			t.Errorf("%s: %v", command, err)
		}
	}
}

func TestL3DocsHostExampleParses(t *testing.T) {
	_, rest, _ := strings.Cut(readRepoFile(t, "docs/L3.md"), "```json\n")
	example, _, ok := strings.Cut(rest, "```")
	cfg, err := nodeagent.ParseNodeConfig([]byte(example))
	if !ok || err != nil || cfg.HostL3 == nil {
		t.Fatalf("host example = %+v, %v", cfg.HostL3, err)
	}
	for _, key := range []string{"member", "runtime", "extra_args", "resume_args", "dir", "context_policy", "context_window", "wake_command"} {
		if !strings.Contains(example, `"`+key+`"`) {
			t.Errorf("host example is missing %q", key)
		}
	}
}

func TestL3DocsCoverHostedAndStandalone(t *testing.T) {
	doc := readRepoFile(t, "docs/L3.md")
	_, hosted, ok := strings.Cut(doc, "\n## Hosted\n")
	if !ok {
		t.Fatal("missing hosted walkthrough")
	}
	hosted, standalone, ok := strings.Cut(hosted, "\n## Standalone\n")
	if !ok {
		t.Fatal("missing standalone walkthrough")
	}
	standalone, transfer, ok := strings.Cut(standalone, "\n## Move between modes\n")
	if !ok || strings.TrimSpace(transfer) == "" {
		t.Fatal("missing mode change instructions")
	}
	for _, section := range []struct {
		doc  string
		want []string
	}{
		{hosted, []string{"node run", "--host-l3", "l3 switch --mode hosted", "tmux attach", "TEUET_L3_SESSION"}},
		{standalone, []string{"l3 switch --mode manual", "--new-session", "l3 brief", "l3 renew",
			"l3 wait --cursor-file", "l3 journal set", "l3 journal show", "l3-guidance-<member>.md"}},
		{readRepoFile(t, "docs/SETUP.md"), []string{"(L3.md)"}},
		{doc, []string{"(SPEC.md#78-the-supervisors-session)"}},
	} {
		for _, want := range section.want {
			if !strings.Contains(section.doc, want) {
				t.Errorf("missing %q from its documented section", want)
			}
		}
	}
}
