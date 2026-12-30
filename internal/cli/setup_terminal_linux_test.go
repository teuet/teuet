package cli

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/teuet/teuet/internal/nodeagent"
)

// typedAnswers returns a terminal on which text is typed.
func typedAnswers(t *testing.T, text string) *os.File {
	t.Helper()
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo terminal: %v", err)
	}
	t.Cleanup(func() { keyboard.Close() })
	if err := unix.IoctlSetPointerInt(int(keyboard.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(keyboard.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close() })
	if _, err := keyboard.WriteString(text); err != nil {
		t.Fatal(err)
	}
	return terminal
}

func TestMistypedAnswerLeavesServeTeamOff(t *testing.T) {
	server, invite := joinTestServer(t)
	home := t.TempDir()
	discover := joinDiscover(func(spec nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: spec, Qualified: true}
	})
	var out, stderr bytes.Buffer
	if code := runCLI(t.Context(), []string{"--home", home, "join", server, "--token-file", invite(), "--member", "alice", "--no-service",
		"--runtime", "claude=teuet-runtime-claude", "--host-l3", "no"}, &out, &stderr, dialCommand, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	for _, command := range [][]string{{"setup"}, {"join", "--no-service"}} {
		args := append([]string{"--home", home}, command...)
		stderr.Reset()
		code := Run(t.Context(), append(args, "--serve-team", "yes", "--host-l3", "no"), typedAnswers(t, "2o\n"), &out, &stderr)
		if code == 0 || !bytes.Contains(stderr.Bytes(), []byte("use a percentage")) {
			t.Fatalf("%v with a mistyped reserve exited %d, stderr=%q", command, code, &stderr)
		}
		if report := decodeSetup(t, invokeSetup(t, home, nil, "--json")); report.ServeTeam == nil || *report.ServeTeam {
			t.Fatalf("%v with a mistyped reserve changed the sharing: %+v", command, report)
		}
	}
}
