package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

const (
	// Keep the silence limit in sync with runSilentLimit in internal/nodeagent/agent.go.
	codexRunSilentMinutes = 20
	codexExecWait         = 15 * time.Minute
	codexCommandLimit     = 800 * time.Second
	codexStartWait        = 30 * time.Second
	codexPollWait         = 5 * time.Minute
)

func codexWaitInstructions() string {
	return fmt.Sprintf(`Waiting for commands. Every step re-reads the whole history. Run any command that may take more than a few seconds (tests, builds, comparisons) in one exec call that returns only when it has ended. Make the // @exec directive the first line of the script. Without it, the tool can return a running cell after 30 seconds even if the script has a write_stdin loop. Keep that loop in the same script:
// @exec: {"yield_time_ms": %d}
let r = await tools.exec_command({cmd: "log=$(mktemp \"${TMPDIR:?set TMPDIR}/codex-command.XXXXXX\") || exit 1; trap 'rm -f \"$log\"' EXIT; timeout %d YOUR_COMMAND > \"$log\" 2>&1; rc=$?; tail -40 \"$log\"; exit $rc", yield_time_ms: %d, max_output_tokens: 3000});
let out = r.output;
while (r.session_id) {
  r = await tools.write_stdin({session_id: r.session_id, chars: "", yield_time_ms: %d, max_output_tokens: 3000});
  out += r.output;
}
text(out.slice(-6000) + "\nexit " + r.exit_code);
Use your own log file and a command time limit. This example uses a POSIX shell. Use the equivalent timeout and redirection in your shell. A run without activity for %d minutes is ended, so split work that might take longer. Never use yield_time_ms 1000 or call wait or sleep to check on a running command. For several independent commands, start them in one script and wait for all with Promise.all.`, codexExecWait.Milliseconds(), int(codexCommandLimit/time.Second), codexStartWait.Milliseconds(), codexPollWait.Milliseconds(), codexRunSilentMinutes)
}

// Codex replaces scalar -c values. Ask Codex to resolve the existing
// configuration in the work directory before appending our instructions.
func codexInstructionOverride(ctx context.Context, dir, bin string, env []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cwd, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	workingDir, err := json.Marshal(cwd)
	if err != nil {
		return "", err
	}

	var response struct {
		Config *struct {
			DeveloperInstructions string `json:"developer_instructions"`
		} `json:"config"`
	}
	err = plugin.ExchangeDetachedCommand(ctx, dir, env, func(stdin io.WriteCloser, stdout io.Reader) error {
		lines := bufio.NewScanner(stdout)
		lines.Buffer(nil, 4<<20) // config/read returns the entire effective config
		if err := initializeCodexRPC(stdin, lines); err != nil {
			return err
		}
		if _, err := io.WriteString(stdin, `{"id":2,"method":"config/read","params":{"cwd":`+string(workingDir)+`}}`+"\n"); err != nil {
			return err
		}
		raw, err := readCodexRPCResult(lines, "2")
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &response)
	}, bin, "app-server", "--listen", "stdio://")
	if err != nil {
		return "", err
	}
	if response.Config == nil {
		return "", errors.New("missing Codex config")
	}
	instructions := codexWaitInstructions()
	if own := response.Config.DeveloperInstructions; own != "" {
		instructions = own + "\n\n" + instructions
	}
	// A JSON string uses TOML's basic-string escapes and keeps newlines and
	// quotes in one argv entry, including through the Windows npm shim.
	quoted, err := json.Marshal(instructions)
	return "developer_instructions=" + string(quoted), err
}
