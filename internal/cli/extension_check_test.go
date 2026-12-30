package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestExtensionCheckShippedAdapters(t *testing.T) {
	for _, name := range []string{"agy", "claude", "codex", "grok"} {
		t.Run(name, func(t *testing.T) {
			command, err := testcmd.Build(t.TempDir(), name+"-adapter", "../../plugins/runtime/"+name)
			if err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			code := Run(t.Context(), []string{"extension", "check", "runtime", command, "--text"}, nil, &out, &stderr)
			if code != 0 || !strings.Contains(out.String(), "passed       the host accepts") || !strings.Contains(out.String(), "not checked  qualification") {
				t.Fatalf("exit %d: %s%s", code, &out, &stderr)
			}
		})
	}
}

func TestExtensionCheckCommand(t *testing.T) {
	examples := readContractExamples(t)
	rt := examples["Runtime adapter"]
	notify := examples["Notifier"]
	message := examples["Message verifier and verifier scripts"]
	reply := func(lines ...json.RawMessage) string {
		var script strings.Builder
		for _, line := range lines {
			fmt.Fprintf(&script, "printf '%%s\\n' '%s'\n", line)
		}
		return script.String()
	}
	request := func(e contractExample, lines ...json.RawMessage) string {
		return fmt.Sprintf("read -r line && test \"$line\" = '%s' || { echo '{\"kind\":\"unexpected\"}'; exit 1; }\n", e.Request) + reply(lines...)
	}
	for _, tc := range []struct {
		name, kind, script, failure string
	}{
		{"runtime", "runtime", reply(rt.Handshake), ""},
		{"notifier", "notifier", request(notify, notify.Handshake, notify.Failure), ""},
		{"bare reply", "notifier", request(notify, notify.Failure), ""},
		{"exit fallback", "notifier", "exit 0", ""},
		{"refusal", "message-verifier", request(message, message.Failure), ""},
		{"positive", "message-verifier", request(message, json.RawMessage(`{"verified":true}`)), ""},
		{"wrong version", "runtime", reply(rt.InvalidHandshake), "contract_version"},
		{"wrong kind", "runtime", reply(notify.Handshake), "expected kind"},
		{"wrong notifier kind", "notifier", reply(rt.Handshake), "expected kind"},
		{"wrong notifier version", "notifier", strings.Replace(reply(notify.Handshake), "1.0", "99.0", 1), "contract_version"},
		{"invalid verifier", "message-verifier", reply(notify.Handshake), "invalid message verifier reply"},
		{"hang", "runtime", "sleep 60", "time limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("TEUET_HOME", filepath.Join(dir, "ledger"))
			t.Setenv("TEUET_L3_SESSION", "session")
			command := "./extension.sh"
			script := `#!/bin/sh
touch scratch
test -z "$TEUET_HOME$TEUET_L3_SESSION" && test "$HOME" = "$TMPDIR" && test -f "$HOME/scratch" || exit 2
` + tc.script
			if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			code := Run(t.Context(), []string{"extension", "check", tc.kind, command, "--json"}, nil, &out, &stderr)
			var report plugin.CheckReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil || len(report.Rules) < 2 {
				t.Fatalf("exit %d: %s%s", code, &out, &stderr)
			}
			first := report.Rules[0]
			if tc.failure == "" {
				if code != 0 || first.Status != plugin.RulePassed {
					t.Fatalf("exit %d: %s%s", code, &out, &stderr)
				}
			} else if code != 1 || first.Status != plugin.RuleFailed || !strings.Contains(first.Detail, tc.failure) {
				t.Fatalf("exit %d: %s%s", code, &out, &stderr)
			}
			for _, rule := range report.Rules[1:] {
				if rule.Status != plugin.RuleNotChecked || rule.Detail == "" {
					t.Errorf("unexpected rule %+v", rule)
				}
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Errorf("files outside the check directory: %v, %v", entries, err)
			}
		})
	}
}
