package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

const ownProgramBrief = `{"cursor":7}`

// TestMain lets the test binary stand in for teuet, since a host runs its own program. Without
// this, a command of the host would run the whole suite again.
func TestMain(m *testing.M) {
	if len(os.Args) == 1 || strings.HasPrefix(os.Args[1], "-test.") {
		testcmd.IsolateGitConfig()
		code := m.Run()
		_ = os.RemoveAll(fakePublisherDir)
		os.Exit(code)
	}
	switch args := os.Args[1:]; {
	case args[0] == "host":
		os.Exit(hostForTest(args[1]))
	case args[0] == "wake-tui":
		os.Exit(wakeTUIForTest(args[1:]))
	case slices.Equal(args, strings.Fields("--home /host l3 brief --json --owner alice")):
		fmt.Print(ownProgramBrief)
	case args[0] == "scoped-test" && len(args) == 2:
		fmt.Printf("own-teuet %s %s\n", args[0], args[1])
	default:
		os.Exit(2)
	}
}

// hostForTest is a host whose program file changes while it runs, before it asks for the brief.
func hostForTest(change string) int {
	stateDir, err := os.MkdirTemp("", "teuet-host-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(stateDir)
	a := New(Config{CLITarget: []string{"--home", "/host"}, StateDir: stateDir, Stderr: os.Stderr,
		NodeConfig: NodeConfig{HostL3: &HostL3Spec{Member: "alice", Runtime: "claude"}}},
		&fakeKernelClient{}, nil, nil, nil, nil, nil).(*agent)
	exe, err := os.Executable()
	if err == nil && change != "kept" {
		err = os.Remove(exe)
	}
	if err == nil && change == "replaced" {
		err = os.WriteFile(exe, []byte("#!/bin/sh\nexit 64\n"), 0o700)
	}
	if err == nil {
		var brief string
		brief, err = a.hostL3.brief(context.Background())
		fmt.Print(brief)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// TestHostRunsItsOwnProgram is also the probe that CI runs on macOS, where the host has no
// link to its running program and keeps a copy.
func TestHostRunsItsOwnProgram(t *testing.T) {
	t.Setenv("PATH", filepath.Dir(fakeTeuet(t, "exit 64"))+string(filepath.ListSeparator)+os.Getenv("PATH"))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"kept", "replaced", "removed"} {
		t.Run(change, func(t *testing.T) {
			program := filepath.Join(t.TempDir(), "teuet-host")
			if err := copyFile(self, program); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), program, "host", change).CombinedOutput()
			if err != nil || string(out) != ownProgramBrief {
				t.Fatalf("brief = %q, %v", out, err)
			}
		})
	}
}

func TestSessionStartsWithoutItsBrief(t *testing.T) {
	h := newNewsHost(t)
	render := h.brief
	h.startedAt, h.news = time.Time{}, nil // the first start of a new host
	if err := os.Remove(h.newsPath()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	launches := 0
	h.launchOverride = func(context.Context, string) error { launches++; return nil }
	h.brief = func(context.Context) (string, error) { return "", errors.New("exit status 64:\nunknown option --home") }

	if err := h.tick(); err != nil || launches != 1 {
		t.Fatalf("launches = %d, %v", launches, err)
	}
	const reason = "render l3 brief: exit status 64: unknown option --home"
	data, err := os.ReadFile(h.briefPath())
	if err != nil || !strings.Contains(string(data), reason) || !strings.Contains(string(data), "teuet l3 brief") {
		t.Fatalf("brief file = %s, %v", data, err)
	}
	if err := h.tick(); err == nil || !strings.Contains(err.Error(), "exit status 64") {
		t.Fatalf("second try = %v", err)
	}
	r := h.report(false, false, false)
	if r.Problem != "the session has no brief: "+reason || r.Exited {
		t.Fatalf("report = %+v", r)
	}
	h.woken()

	h.brief = render
	h.ticks(time.Minute)
	if r := h.report(false, false, false); r.Problem != "" {
		t.Fatalf("problem after the repair = %q", r.Problem)
	}
	h.woken([]string{"Read the brief file named in your startup prompt, including its journal."})
	h.say("say-1", "Hold")
	h.ticks(time.Minute)
	h.woken([]string{"say-1: Hold"})
}

func TestRotationWaitsForTheBrief(t *testing.T) {
	pct := 60.0
	h := newTestHostL3Supervisor(t, func(context.Context) (*float64, bool, string) { return &pct, true, "" })
	h.journal = func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Version: 1, Ready: true}, nil }
	h.cacheRatio = new(12.5)
	h.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
	h.launchOverride = func(context.Context, string) error { t.Fatal("rotated without a brief"); return nil }
	h.brief = func(context.Context) (string, error) { return "", errors.New("exit status 64") }
	if _, _, rotated, err := h.tick(t.Context()); err == nil || rotated {
		t.Fatalf("rotated = %t, %v", rotated, err)
	}
	if got := h.problem(); got != "" {
		t.Fatalf("problem of a session that is up = %q", got)
	}
}

func TestReportSaysWhyNoSessionIsUp(t *testing.T) {
	clock := &movingClock{at: baseTime}
	h := newTestHostL3SupervisorWithClock(t, clock, nil, nil, "off")
	live := false
	var launchErr error
	h.aliveOverride = func() bool { return live }
	h.launchOverride = func(context.Context, string) error { live = launchErr == nil; return launchErr }
	tick := func(after time.Duration, want string) {
		t.Helper()
		clock.at = clock.at.Add(after)
		_, _, _, _ = h.tick(t.Context())
		if got := h.report(false, false, false).Problem; got != want {
			t.Fatalf("problem = %q, want %q", got, want)
		}
	}
	const ended = "no session is up: the session ended soon after it was started"
	tick(time.Minute, ended)
	tick(time.Minute, ended) // while the host waits to try again
	launchErr = errors.New("start tmux: password=hunter2hunter2")
	redacted, _ := domain.RedactText(launchErr.Error())
	tick(5*time.Minute, "no session is up: "+redacted)
	launchErr = nil
	tick(time.Hour, "")
}
