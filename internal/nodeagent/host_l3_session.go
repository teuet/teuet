package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
var tmuxCommandEscapes = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", "`", "\\`")

// Match the original pane command, including the profile's authority path, so
// sessions launched before an upgrade can be identified as well.
func hostedTmuxSessions(ctx context.Context, stateDir string) ([]hostedSession, error) {
	if !hasTmux() {
		return nil, nil
	}
	// Without -u and a UTF-8 locale, tmux replaces tabs and non-ASCII characters with "_".
	out, err := tmuxCommand(ctx, "-u", "list-panes", "-a", "-F", "#{session_id}\t#{session_name}\t#{pane_pid}\t#{pane_start_command}").CombinedOutput()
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
		if !ok {
			continue
		}
		env := hostedEnvironment(domain.ID(member), filepath.Join(stateDir, hostedAuthorityPrefix))
		prefix := "bash -lc \"" + tmuxCommandEscapes.Replace(strings.TrimSuffix(env, "' "))
		cmd, ok := strings.CutPrefix(fields[3], prefix)
		if !ok {
			continue
		}
		number, rest, _ := strings.Cut(cmd, "'")
		name := hostedAuthorityPrefix + number
		if hostedAuthorityName.FindString(name) == name && strings.HasPrefix(rest, " exec ") {
			pid, err := strconv.Atoi(fields[2])
			if err != nil || pid <= 0 {
				return nil, errors.New("tmux did not report the hosted pane's process ID")
			}
			sessions = append(sessions, hostedSession{path: filepath.Join(stateDir, name), member: domain.ID(member), tmuxID: fields[0], pid: pid})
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
	if s.pid == 0 {
		return false, nil
	}
	// The runtime inherits the unique authority path. Check it before treating
	// a recorded PID as ours, since the OS may have reused the number.
	out, err := exec.CommandContext(ctx, "ps", "eww", "-p", strconv.Itoa(s.pid), "-o", "command=").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
			return false, nil // ps found no matching process
		}
		return false, fmt.Errorf("inspect hosted child: %w", err)
	}
	return strings.Contains(strings.TrimSpace(string(out))+" ", " TEUET_L3_SESSION="+s.path+" "), nil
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
	if err != nil {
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
