package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// hostedProcTimeout bounds every external process inspection command (tmux, ps, lsof).
const hostedProcTimeout = 5 * time.Second

// hostedProcesses holds one tick's process-tree snapshot for a hosted L3 pane or child.
// Platform files populate it from /proc on Linux and from ps + lsof on macOS.
type hostedProcesses struct {
	pids         []int
	startTokenFn func(pid int) (string, bool)
	runsWaitFn   func(pid int) bool

	openFilesLoaded bool
	openFiles       []string
	loadOpenFiles   func() []string
}

func (p *hostedProcesses) empty() bool {
	return p == nil || len(p.pids) == 0
}

func (p *hostedProcesses) startToken(pid int) (string, bool) {
	if p == nil || p.startTokenFn == nil {
		return "", false
	}
	return p.startTokenFn(pid)
}

func (p *hostedProcesses) hasL3Wait() bool {
	if p == nil || p.runsWaitFn == nil {
		return false
	}
	return slices.ContainsFunc(p.pids, p.runsWaitFn)
}

func (p *hostedProcesses) files() []string {
	if p == nil {
		return nil
	}
	if !p.openFilesLoaded {
		p.openFilesLoaded = true
		if p.loadOpenFiles != nil {
			p.openFiles = p.loadOpenFiles()
		}
	}
	return p.openFiles
}

// inspectPaneProcesses returns the exact tmux pane PID and its descendants in
// breadth-first order.
func inspectPaneProcesses(ctx context.Context, member domain.ID) *hostedProcesses {
	cmdCtx, cancel := context.WithTimeout(ctx, hostedProcTimeout)
	defer cancel()
	out, err := tmuxCommand(cmdCtx, "display-message", "-p", "-t", "="+tmuxWindowName(member)+":", "#{pane_pid}").Output()
	if err != nil {
		return nil
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return nil
	}
	return inspectProcessTree(ctx, pid)
}

func normalizeStartToken(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// hasL3WaitArgs reports whether a process's own argv is a `teuet l3 wait` invocation.
func hasL3WaitArgs(args []string) bool {
	hasTeuet, hasL3, hasWait := false, false, false
	for _, a := range args {
		switch {
		case a == "teuet" || strings.HasSuffix(a, "/teuet"):
			hasTeuet = true
		case a == "l3":
			hasL3 = true
		case a == "wait":
			hasWait = true
		}
	}
	return hasTeuet && hasL3 && hasWait
}

type psProcess struct {
	pid   int
	ppid  int
	start string
	args  []string
}

// parsePSProcessTable parses `LC_ALL=C ps -axww -o pid=,ppid=,stat=,lstart=,command=` output.
func parsePSProcessTable(output string) map[int]psProcess {
	procs := map[int]psProcess{}
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		// Columns: pid ppid stat lstart(5 tokens: Dow Mon Day HH:MM:SS YYYY) [command...]
		if len(fields) < 8 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || pid <= 0 || ppid < 0 {
			continue
		}
		var start string
		var args []string
		if !strings.HasPrefix(fields[2], "Z") {
			start = strings.Join(fields[3:8], " ")
			args = fields[8:]
		}
		procs[pid] = psProcess{pid: pid, ppid: ppid, start: start, args: args}
	}
	return procs
}

// psProcessTree returns rootPID and its descendants in deterministic breadth-first order.
func psProcessTree(table map[int]psProcess, rootPID int) []int {
	if rootPID <= 0 {
		return nil
	}
	if _, ok := table[rootPID]; !ok {
		return nil
	}
	children := map[int][]int{}
	for pid, p := range table {
		if p.ppid != pid {
			children[p.ppid] = append(children[p.ppid], pid)
		}
	}
	for ppid := range children {
		slices.Sort(children[ppid])
	}
	pids := []int{rootPID}
	seen := map[int]bool{rootPID: true}
	for i := 0; i < len(pids); i++ {
		for _, child := range children[pids[i]] {
			if !seen[child] {
				pids = append(pids, child)
				seen[child] = true
			}
		}
	}
	return pids
}

func hostedProcessesFromPS(table map[int]psProcess, pids []int, loadFiles func() []string) *hostedProcesses {
	if len(pids) == 0 {
		return nil
	}
	return &hostedProcesses{
		pids: pids,
		startTokenFn: func(pid int) (string, bool) {
			p, ok := table[pid]
			if !ok || p.start == "" {
				return "", false
			}
			return p.start, true
		},
		runsWaitFn: func(pid int) bool {
			p, ok := table[pid]
			return ok && hasL3WaitArgs(p.args)
		},
		loadOpenFiles: loadFiles,
	}
}

// parseLsofOpenFiles extracts absolute open file descriptor paths from `lsof -nP -p ... -F fn`
// output, accepting only numeric FDs belonging to PIDs in pids.
func parseLsofOpenFiles(output string, pids map[int]bool) []string {
	var files []string
	seen := map[string]bool{}
	var ownPID, numericFD bool
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			pid, err := strconv.Atoi(line[1:])
			ownPID = err == nil && pids[pid]
			numericFD = false
		case 'f':
			numericFD = ownPID && isNumericFD(line[1:])
		case 'n':
			if !ownPID || !numericFD {
				continue
			}
			path := line[1:]
			if (strings.HasPrefix(path, "/") || filepath.IsAbs(path)) && !seen[path] {
				seen[path] = true
				files = append(files, path)
			}
		}
	}
	return files
}

func isNumericFD(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func lookupSystemTool(name, fallback string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	if fallback != "" {
		if _, err := os.Stat(fallback); err == nil {
			return fallback
		}
	}
	return name
}
