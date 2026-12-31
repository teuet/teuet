package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// InspectHostedL3 checks the session belonging to this home without sending it input.
func InspectHostedL3(ctx context.Context, stateDir string, member domain.ID) (live bool, attach string, awaitingInput bool) {
	if hasTmux() {
		sessions, _ := hostedTmuxSessions(ctx, stateDir)
		for _, session := range sessions {
			if session.member != member {
				continue
			}
			target := "=" + tmuxWindowName(member)
			out, err := capturePane(ctx, target+":")
			if err != nil {
				return false, "", false
			}
			return true, "tmux attach -t " + domain.ShellQuote(target),
				ReadL3Attention(stateDir, member) != "" || hostedStartupPrompt(out) ||
					ClassifyPaneTailAttention(strings.Split(out, "\n")) != ""
		}
	}
	child, err := recordedHostedChild(stateDir, member)
	if err != nil || child.path == "" {
		return false, "", false
	}
	live, _ = child.childAlive(ctx)
	return live, "", live && ReadL3Attention(stateDir, member) != ""
}

func hostedStartupPrompt(pane string) bool {
	var lines []string
	for line := range strings.SplitSeq(pane, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	pane = strings.ToLower(strings.Join(lines[max(0, len(lines)-paneTailRecentLines):], "\n"))
	for _, prompt := range []string{"do you trust", "trust this folder", "trust this directory",
		"select login method", "sign in with", "please log in", "accept the disclaimer", "press return to continue", "select a login method", "press enter to continue"} {
		if strings.Contains(pane, prompt) {
			return true
		}
	}
	return false
}

const hostedLaunchPrefix = "l3-launched-"
const hostedAuthorityPrefix = "l3-session-"
const hostedTmuxOption = "@teuet_l3"

type hostedSession struct {
	path   string
	member domain.ID
	tmuxID string
	pid    int
}

func hostedEnvironment(member domain.ID, path string) string {
	return "TEUET_HOST_L3_MEMBER=" + domain.ShellQuote(string(member)) +
		" TEUET_L3_SESSION=" + domain.ShellQuote(path) + " "
}

var hostedAuthorityName = regexp.MustCompile(`^` + hostedAuthorityPrefix + `[0-9]+$`)

func hostedTmuxSessions(ctx context.Context, stateDir string) ([]hostedSession, error) {
	// Without -u and a UTF-8 locale, tmux replaces tabs and non-ASCII characters with "_".
	out, err := tmuxCommand(ctx, "-u", "list-panes", "-a", "-F", "#{session_id}\t#{session_name}\t#{pane_pid}\t#{"+hostedTmuxOption+"}").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if tmuxServerAbsent(msg) {
			return nil, nil
		}
		return nil, fmt.Errorf("list tmux panes: %w: %s", err, msg)
	}
	var sessions []hostedSession
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.SplitN(line, "\t", 4)
		if len(fields) != 4 {
			continue
		}
		member, ok := strings.CutPrefix(fields[1], tmuxWindowName(""))
		if !ok || member == "" {
			continue
		}
		path := fields[3]
		name := filepath.Base(path)
		if path != "" && (!hostedAuthorityName.MatchString(name) || path != filepath.Join(stateDir, name)) {
			continue
		}
		pid, err := strconv.Atoi(fields[2])
		if err != nil || pid <= 0 {
			return nil, errors.New("tmux did not report the hosted pane's process ID")
		}
		if path == "" {
			path, err = hostedProcessAuthority(ctx, pid, stateDir, domain.ID(member))
			if err != nil {
				return nil, err
			}
		}
		if path != "" {
			sessions = append(sessions, hostedSession{path: path, member: domain.ID(member), tmuxID: fields[0], pid: pid})
		}
	}
	return sessions, nil
}

func tmuxServerAbsent(msg string) bool {
	return msg == "server exited unexpectedly" || msg == "lost server" ||
		strings.HasPrefix(msg, "no server running") ||
		strings.HasPrefix(msg, "error connecting to ") && strings.HasSuffix(msg, "(No such file or directory)")
}

func recordedHostedChild(stateDir string, member domain.ID) (hostedSession, error) {
	record, err := os.ReadFile(filepath.Join(stateDir, hostedLaunchPrefix+string(member)))
	if errors.Is(err, os.ErrNotExist) || err == nil && len(record) == 0 {
		return hostedSession{}, nil
	}
	if err != nil {
		return hostedSession{}, err
	}
	pidText, name, _ := strings.Cut(string(record), " ")
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 || !hostedAuthorityName.MatchString(name) {
		return hostedSession{}, fmt.Errorf("invalid hosted L3 launch record for %s", member)
	}
	return hostedSession{path: filepath.Join(stateDir, name), member: member, pid: pid}, nil
}

func (s hostedSession) childAlive(ctx context.Context) (bool, error) {
	path, err := hostedProcessAuthority(ctx, s.pid, filepath.Dir(s.path), s.member)
	return path != "" && path == s.path, err
}

func hostedProcessAuthority(ctx context.Context, pid int, stateDir string, member domain.ID) (string, error) {
	if pid == 0 {
		return "", nil
	}
	return inspectHostedProcess(ctx, stateDir, member, func(ctx context.Context) ([]byte, error) {
		return readHostedProcess(ctx, pid)
	}, func() bool { return processAlive(pid) })
}

func inspectHostedProcess(ctx context.Context, stateDir string, member domain.ID, read func(context.Context) ([]byte, error), alive func() bool) (string, error) {
	for pass := 0; ; pass++ {
		out, err := read(ctx)
		if err != nil {
			return "", err
		}
		path := parseHostedProcess(string(out), stateDir, member)
		if path != "" || pass == 1 || !alive() {
			return path, nil
		}
		// During exec, ps can show the new command before it sees its environment.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// On macOS 27, ps eww shows the user's own programs' environments, including
// hardened-runtime builds, but hides those of system programs like /bin/bash
// and /bin/sleep. Before exec, the login shell has the quoted path in its args.
func readHostedProcess(ctx context.Context, pid int) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ps", "eww", "-p", strconv.Itoa(pid), "-o", "command=")
	locale := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		locale = "en_US.UTF-8"
	}
	cmd.Env = append(cmd.Environ(), "LC_ALL="+locale)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 && !processAlive(pid) {
			return nil, nil // ps found no matching process
		}
		return nil, fmt.Errorf("inspect hosted process: %w", err)
	}
	return out, nil
}

func parseHostedProcess(command, stateDir string, member domain.ID) string {
	command = strings.TrimSpace(command)
	program, args, _ := strings.Cut(command, " ")

	prefix := filepath.Join(stateDir, hostedAuthorityPrefix)
	if filepath.Base(program) == "bash" && strings.HasPrefix(args, "-lc TEUET_HOST_L3_MEMBER=") {
		launch := strings.TrimSuffix(hostedEnvironment(member, prefix), "' ")
		match := regexp.MustCompile(`^-lc ` + regexp.QuoteMeta(launch) + `([0-9]+)' exec `).FindStringSubmatch(args)
		if match != nil {
			return prefix + match[1]
		}
		return ""
	}
	const envEnd = `(?: [^ =]+=|$)`
	memberEnv := regexp.MustCompile(` TEUET_HOST_L3_MEMBER=` + regexp.QuoteMeta(string(member)) + envEnd)
	if !memberEnv.MatchString(command) {
		return ""
	}
	match := regexp.MustCompile(` TEUET_L3_SESSION=` + regexp.QuoteMeta(prefix) + `([0-9]+)` + envEnd).FindStringSubmatch(command)
	if match == nil {
		return ""
	}
	return prefix + match[1]
}

func (s hostedSession) end(ctx context.Context) (bool, error) {
	ended := false
	if s.tmuxID != "" {
		if err := stopHostedGroup(ctx, s.pid); err != nil {
			return false, err
		}
		if out, err := tmuxCommand(ctx, "kill-session", "-t", s.tmuxID).CombinedOutput(); err != nil {
			if msg := strings.TrimSpace(string(out)); !strings.HasPrefix(msg, "can't find session:") && !tmuxServerAbsent(msg) {
				return false, fmt.Errorf("end tmux session: %w: %s", err, out)
			}
		}
		ended = true
	} else {
		live, err := s.childAlive(ctx)
		if err != nil {
			return false, err
		}
		if live {
			if err := stopHostedGroup(ctx, s.pid); err != nil {
				return false, err
			}
			ended = true
		}
	}
	return ended, removeHostedAuthority(s.path)
}

func removeHostedAuthority(path string) error {
	_ = os.Remove(path + ".context")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// EndHostedL3 ends sessions tied to the specified node state directory.
func EndHostedL3(ctx context.Context, stateDir string) (bool, error) {
	sessions, err := hostedTmuxSessions(ctx, stateDir)
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		return false, err
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for _, entry := range entries {
		member, ok := strings.CutPrefix(entry.Name(), hostedLaunchPrefix)
		if !ok || strings.HasSuffix(member, ".tmp") {
			continue
		}
		child, err := recordedHostedChild(stateDir, domain.ID(member))
		if err != nil {
			return false, err
		}
		if child.pid != 0 {
			sessions = append(sessions, child)
		}
	}
	ended := false
	for _, s := range sessions {
		stopped, err := s.end(ctx)
		ended = ended || stopped
		if err != nil {
			return ended, err
		}
	}
	return ended, nil
}

// A reparented zombie may retain its group until reaped, but cannot write.
func hostedGroupRunning(ctx context.Context, pgid int) (bool, error) {
	out, err := exec.CommandContext(ctx, "ps", "-ax", "-o", "pgid=,stat=").Output()
	if err != nil {
		return false, fmt.Errorf("inspect hosted process group: %w", err)
	}
	group := strconv.Itoa(pgid)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == group && !strings.HasPrefix(fields[1], "Z") {
			return true, nil
		}
	}
	return false, nil
}
