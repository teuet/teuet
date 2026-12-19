package runtime_test

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/plugin"
)

//go:embed codex/testdata/final.jsonl
var codexStream string

//go:embed agy/testdata/final.jsonl
var agyStream string

//go:embed grok/testdata/fake-grok.sh
var grokCLI string

func TestEveryAdapterEmitsApproach(t *testing.T) {
	replay := func(stream string) string {
		return "#!/bin/sh\ncat >/dev/null\ncat <<'EOF'\n" + stream + "EOF\n"
	}
	for _, tc := range []struct{ name, script, summary string }{
		{"claude", replay(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.01,"result":"ok"}
`), "ok"},
		{"codex", replay(codexStream), "ok"},
		{"agy", replay(agyStream), "ok"},
		{"grok", grokCLI, "Done."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			adapter := filepath.Join(dir, "adapter")
			if out, err := exec.Command("go", "build", "-o", adapter, "./"+tc.name).CombinedOutput(); err != nil {
				t.Fatalf("build: %v: %s", err, out)
			}
			rt, err := plugin.NewHost().StartRuntime(t.Context(), adapter)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			bin := filepath.Join(dir, tc.name)
			req := plugin.StartRequest{CWD: dir, Env: map[string]string{"TEUET_" + strings.ToUpper(tc.name) + "_BIN": bin}}
			for _, msg := range []struct{ output, approach string }{
				{tc.summary, tc.summary},
				{"Done.\nApproach:\nReused the parser.", "Reused the parser."},
			} {
				script := strings.ReplaceAll(tc.script, `"`+tc.summary, `"`+strings.ReplaceAll(msg.output, "\n", `\n`))
				if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				var got plugin.Event
				err := rt.Start(t.Context(), req, func(ev plugin.Event) error {
					if ev.Output != "" {
						got = ev
					}
					return nil
				})
				if err != nil || got.Output != msg.output || got.Approach != msg.approach {
					t.Errorf("Start: %v, output %q, approach %q, want %q and %q", err, got.Output, got.Approach, msg.output, msg.approach)
				}
			}
		})
	}
}

// probeOnlyFakeCLI is one fake vendor CLI per adapter for TestProbeNeverStartsAModelTurn: it
// answers --help and each adapter's own confirmed read-only subcommand (claude "auth status",
// codex "exec --help"/resume-argv "--help"/"login status", agy "usage") and otherwise records
// the call to $RECORD_FILE and exits nonzero rather than acting on it — most importantly, it
// never answers a prompt turn (-p/--print, exec without --help, a stream-json turn, or a
// prompt on stdin).
var probeOnlyFakeCLI = map[string]string{
	"claude": `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "Usage: claude -p --session-id ID --resume ID --model M --effort E --permission-mode MODE --add-dir DIR --output-format F --verbose"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo '{"loggedIn":true}'
  exit 0
fi
echo "$@" >> "$RECORD_FILE"
exit 1
`,
	"codex": `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "--help" ]; then
    echo "Usage: codex exec --json -C DIR --sandbox MODE --add-dir DIR -m MODEL -c KEY=VAL --skip-git-repo-check resume SESSION -"
    exit 0
  fi
done
if [ "$1" = "login" ] && [ "$2" = "status" ]; then
  echo "Logged in using ChatGPT"
  exit 0
fi
if [ "$#" = 2 ] && [ "$1" = "app-server" ] && [ "$2" = "--stdio" ]; then
  exit 1 # The quota source can be unavailable after successful login.
fi
echo "$@" >> "$RECORD_FILE"
exit 1
`,
	"agy": `#!/bin/sh
if [ "$1" = "--help" ]; then
  cat <<'EOF'
Usage: agy [OPTIONS]
  --output-format <FORMAT>
  --model <MODEL>
  --mode <MODE>
  --dangerously-skip-permissions
  --add-dir <DIR>
  -p, --prompt <PROMPT>
  --conversation <ID>
EOF
  exit 0
fi
if [ "$1" = "usage" ]; then
  printf 'Claude and GPT models\tFive Hour Limit Remaining\t90%%\t2026-12-20T00:30:20Z\n'
  exit 0
fi
echo "$@" >> "$RECORD_FILE"
exit 1
`,
	"grok": `#!/bin/sh
if [ "$1" = "--help" ]; then
  cat <<'EOF'
Usage: grok [OPTIONS] [PROMPT]... [COMMAND]
      --add-dir <DIR>
      --always-approve
      --cwd <CWD>
  -m, --model <MODEL>
      --output-format <OUTPUT_FORMAT>  [possible values: plain, json, streaming-json]
      --prompt-file <PATH>
  -r, --resume [<SESSION_ID_OR_TITLE>]
      --reasoning-effort <EFFORT>  [aliases: --effort]
  -s, --session-id <SESSION_ID>
EOF
  exit 0
fi
echo "$@" >> "$RECORD_FILE"
exit 1
`,
}

// TestProbeNeverStartsAModelTurn pins dossier id-23EOEEXZ43R4372C6G3IG6HVAZ requirement 1 and
// the owner's SPEC §8.1/§12.2 note: a probe is a read-only health/quota read and never starts
// a model turn, for every adapter. It reuses TestEveryAdapterEmitsApproach's
// build-and-StartRuntime loop, points TEUET_<NAME>_BIN at a fake CLI that answers only --help
// and each adapter's confirmed read-only subcommand, and fails if Probe ever reaches any other
// invocation (recorded to a file the fake CLI appends to on anything else).
func TestProbeNeverStartsAModelTurn(t *testing.T) {
	for name, script := range probeOnlyFakeCLI {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			adapter := filepath.Join(dir, "adapter")
			if out, err := exec.Command("go", "build", "-o", adapter, "./"+name).CombinedOutput(); err != nil {
				t.Fatalf("build: %v: %s", err, out)
			}
			rt, err := plugin.NewHost().StartRuntime(t.Context(), adapter)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()

			bin := filepath.Join(dir, name)
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(dir, "record")
			env := map[string]string{
				"TEUET_" + strings.ToUpper(name) + "_BIN": bin,
				"RECORD_FILE": record,
			}
			if name == "claude" {
				// An empty HOME means no real credentials file to read and so no network
				// call either, exactly like the adapter's own tests.
				env["HOME"] = filepath.Join(dir, "empty-home")
			}

			resp, err := rt.Probe(t.Context(), plugin.ProbeRequest{Env: env})
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if !resp.OK || resp.Error != nil {
				t.Fatalf("Probe() = %+v, want a healthy probe from this fake CLI's read-only answers", resp)
			}
			if recorded, readErr := os.ReadFile(record); readErr == nil && len(recorded) > 0 {
				t.Fatalf("probe reached a non-read-only invocation: %q", recorded)
			}
		})
	}
}
