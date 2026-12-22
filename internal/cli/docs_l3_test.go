package cli

import (
	"encoding/json"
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
		case "node run":
			cfg, parseErr := parseNodeRunArgs(args)
			if parseErr != nil {
				t.Fatalf("%s: %v", command, parseErr)
			}
			hostFlag := slices.Index(args, "--host-l3")
			if cfg.HostL3 == nil || hostFlag < 0 {
				t.Fatalf("missing host spec in %s", command)
			}
			raw := args[hostFlag+1]
			// The CLI accepts unknown JSON keys. Catch misspelled fields in the example.
			decoder := json.NewDecoder(strings.NewReader(raw))
			decoder.DisallowUnknownFields()
			err = decoder.Decode(new(nodeagent.HostL3Spec))
			var fields map[string]json.RawMessage
			if decodeErr := json.Unmarshal([]byte(raw), &fields); decodeErr != nil {
				t.Fatal(decodeErr)
			}
			for _, key := range []string{"member", "runtime", "extra_args", "resume_args", "dir", "context_policy", "context_window", "wake_command"} {
				if _, ok := fields[key]; !ok {
					t.Errorf("host spec is missing %q", key)
				}
			}
		case "l3 status", "l3 switch", "l3 renew":
			_, _, err = parseL3Control(strings.TrimPrefix(sub, "l3 "), args)
		case "l3 wait":
			_, err = parseL3WaitArgs(args)
		case "l3 journal", "l3 brief":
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
			"l3 wait --cursor-file", "l3 journal set", "l3 journal show"}},
		{readRepoFile(t, "docs/SETUP.md"), []string{"(L3.md)"}},
		{doc, []string{"(SPEC.md#83-leases-and-fencing-epochs)"}},
	} {
		for _, want := range section.want {
			if !strings.Contains(section.doc, want) {
				t.Errorf("missing %q from its documented section", want)
			}
		}
	}
}
