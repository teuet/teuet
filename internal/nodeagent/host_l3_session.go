package nodeagent

import (
	"cmp"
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
		path, err := hostedProcessAuthority(ctx, pid, stateDir)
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
	path, err := hostedProcessAuthority(ctx, s.pid, filepath.Dir(s.path))
	return path != "" && path == s.path, err
}

// On macOS 27, ps eww shows the user's own programs' environments, including
// hardened-runtime builds, but hides those of system programs like /bin/bash
// and /bin/sleep. Before exec, the login shell has the quoted path in its args.
func hostedProcessAuthority(ctx context.Context, pid int, stateDir string) (string, error) {
	if pid == 0 {
		return "", nil
	}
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
			return "", nil // ps found no matching process
		}
		return "", fmt.Errorf("inspect hosted process: %w", err)
	}
	prefix := filepath.Join(stateDir, hostedAuthorityPrefix)
	quoted := strings.TrimSuffix(domain.ShellQuote(prefix), "'")
	match := regexp.MustCompile(` TEUET_L3_SESSION=(?:` + regexp.QuoteMeta(prefix) + `([0-9]+)(?: [^ =]+=|$)|` +
		regexp.QuoteMeta(quoted) + `([0-9]+)' exec )`).FindStringSubmatch(strings.TrimSpace(string(out)))
	if match == nil {
		return "", nil
	}
	return prefix + cmp.Or(match[1], match[2]), nil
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
