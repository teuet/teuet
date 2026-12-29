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

const hostedLaunchPrefix = "l3-launched-"
const hostedAuthorityPrefix = "l3-session-"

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

var hostedAuthorityName = regexp.MustCompile(`l3-session-[0-9]+`)

func hostedTmuxSessions(ctx context.Context, stateDir string) ([]hostedSession, error) {
	// Without -u and a UTF-8 locale, tmux replaces tabs and non-ASCII characters with "_".
	out, err := tmuxCommand(ctx, "-u", "list-panes", "-a", "-F", "#{session_id}\t#{session_name}\t#{pane_pid}").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if tmuxServerAbsent(msg) {
			return nil, nil
		}
		return nil, fmt.Errorf("list tmux panes: %w: %s", err, msg)
	}
	var sessions []hostedSession
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			continue
		}
		member, ok := strings.CutPrefix(fields[1], tmuxWindowName(""))
		if !ok || member == "" {
			continue
		}
		pid, err := strconv.Atoi(fields[2])
		if err != nil || pid <= 0 {
			return nil, errors.New("tmux did not report the hosted pane's process ID")
		}
		path, err := hostedProcessAuthority(ctx, pid, stateDir, domain.ID(member))
		if err != nil {
			return nil, err
		}
		if path != "" {
			sessions = append(sessions, hostedSession{path: path, member: domain.ID(member), tmuxID: fields[0], pid: pid})
		}
	}
	return sessions, nil
}

func tmuxServerAbsent(msg string) bool {
	return strings.HasPrefix(msg, "no server running") ||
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
	if err != nil || pid <= 0 || name == "" || hostedAuthorityName.FindString(name) != name {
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
	return waitHostedProcessAuthority(ctx, stateDir, member, func(ctx context.Context) ([]byte, error) {
		return readHostedProcess(ctx, pid)
	})
}

func waitHostedProcessAuthority(ctx context.Context, stateDir string, member domain.ID, read func(context.Context) ([]byte, error)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		out, err := read(ctx)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			return "", err
		}
		path, starting := parseHostedProcess(string(out), stateDir, member)
		if !starting {
			return path, nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("inspect hosted session %s during startup: %w", tmuxWindowName(member), ctx.Err())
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

func parseHostedProcess(command, stateDir string, member domain.ID) (path string, starting bool) {
	command = strings.TrimSpace(command)
	// With no command line during exec, ps prints the process name in brackets.
	if _, rest, ok := strings.Cut(command, "]"); ok && strings.HasPrefix(command, "[") && (rest == "" || strings.HasPrefix(rest, " ")) {
		return "", true
	}
	program, args, _ := strings.Cut(command, " ")
	program = filepath.Base(program)
	// A forked pane still displays the tmux server's command line until exec.
	if program == "tmux" || program == "tmux:" {
		return "", true
	}

	prefix := filepath.Join(stateDir, hostedAuthorityPrefix)
	if program == "bash" && strings.HasPrefix(args, "-lc TEUET_HOST_L3_MEMBER=") {
		launch := strings.TrimSuffix(hostedEnvironment(member, prefix), "' ")
		match := regexp.MustCompile(`^-lc ` + regexp.QuoteMeta(launch) + `([0-9]+)' exec `).FindStringSubmatch(args)
		if match != nil {
			return prefix + match[1], false
		}
		return "", false
	}
	const envEnd = `(?: [^ =]+=|$)`
	memberEnv := regexp.MustCompile(` TEUET_HOST_L3_MEMBER=` + regexp.QuoteMeta(string(member)) + envEnd)
	if !memberEnv.MatchString(command) {
		return "", false
	}
	match := regexp.MustCompile(` TEUET_L3_SESSION=` + regexp.QuoteMeta(prefix) + `([0-9]+)` + envEnd).FindStringSubmatch(command)
	if match == nil {
		return "", false
	}
	return prefix + match[1], false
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
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ended, err
	}
	return ended, nil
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
