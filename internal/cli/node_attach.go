package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

// nodeRunsReport is `teuet node runs`' JSON shape: one row per run this node is
// currently executing, sorted oldest first (SPEC; dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ).
type nodeRunsReport struct {
	Runs []nodeagent.ActiveRun `json:"runs"`
}

func parseNodeRunsArgs(args []string) error {
	p := newOptions("node runs")
	return p.parse(args)
}

// runNodeRuns lists the runs this node is currently executing (dossier handle, role,
// runtime, and age), reading the node-local active-run list a running `node run`
// process maintains — a separate CLI invocation cannot reach its memory directly.
func runNodeRuns(stateDir string, stdout io.Writer, jsonOut bool, now time.Time) error {
	runs, err := nodeagent.ListActiveRuns(stateDir)
	if err != nil {
		return err
	}
	slices.SortFunc(runs, func(a, b nodeagent.ActiveRun) int { return a.LeasedAt.Compare(b.LeasedAt) })
	if jsonOut {
		return writeJSON(stdout, nodeRunsReport{Runs: runs})
	}
	if len(runs) == 0 {
		_, err := fmt.Fprintln(stdout, "no active runs on this node")
		return err
	}
	for _, r := range runs {
		if _, err := fmt.Fprintln(stdout, formatActiveRun(r, now)); err != nil {
			return err
		}
	}
	return nil
}

func formatActiveRun(r nodeagent.ActiveRun, now time.Time) string {
	working := now.Sub(r.LeasedAt)
	if working < 0 {
		working = 0
	}
	return fmt.Sprintf("%s  dossier %s  %s  %s  working %s", shortID(r.RunID), shortID(r.DossierID), r.Role, r.Runtime, working.Round(time.Second))
}

type nodeAttachConfig struct {
	RunID domain.ID
	All   bool
	Tmux  bool
}

func parseNodeAttachArgs(args []string) (nodeAttachConfig, error) {
	p := newOptions("node attach")
	p.maxPositional = 1
	p.positionalUsage = "[run]"
	all := p.Bool("all", false, "open one tmux window per active run on this node (requires --tmux)")
	tmux := p.Bool("tmux", false, "open the attached run in a named tmux window teuet:<run> instead of this terminal")
	if err := p.parse(args); err != nil {
		return nodeAttachConfig{}, err
	}
	cfg := nodeAttachConfig{All: *all, Tmux: *tmux}
	switch {
	case cfg.All && len(p.positionals) > 0:
		return nodeAttachConfig{}, errors.New("node attach --all takes no run argument")
	case cfg.All && !cfg.Tmux:
		return nodeAttachConfig{}, errors.New("node attach --all requires --tmux")
	case !cfg.All && len(p.positionals) != 1:
		return nodeAttachConfig{}, errors.New("usage: teuet node attach <run> [--tmux], or teuet node attach --all --tmux")
	}
	if !cfg.All {
		cfg.RunID = domain.ID(strings.TrimSpace(p.positionals[0]))
	}
	return cfg, nil
}

// sayFunc sends one line of attach input as a `teuet say` note to dossierID (SPEC
// §2.7): the attributed, audited, live-message path, never the
// runtime's own stdin.
type sayFunc func(ctx context.Context, dossierID domain.ID, text string) error

// sayThroughOperator builds the sayFunc `teuet node attach` sends every typed line
// through: the exact command path `teuet say <dossier> <text>` itself uses, local
// Unix socket or remote server depending on target, so attach input is attributed,
// audited, and delivered via the live-message path like any other `say` (dossier
// id-SIDWNWIYLIMY7PIE2QH4MKX4NZ).
func sayThroughOperator(home string, target clientTarget, dial commandDialer) sayFunc {
	return func(ctx context.Context, dossierID domain.ID, text string) error {
		args := []string{"say", string(dossierID), text}
		if target.BaseURL != "" || target.Token != "" {
			parsed, err := parseOperator(args)
			if err != nil {
				return err
			}
			return runRemoteOperator(ctx, target, parsed, io.Discard, false, dial)
		}
		return call(ctx, home, args, io.Discard, false)
	}
}

// attachInputLoop reads lines from in until EOF or ctx cancellation, sending each
// nonempty one to say as a live note on dossierID. A line starting with '?' is a
// question; it is sent exactly like any other note (any reply rides the run's
// ordinary event stream, so attach shows it inline simply by continuing to tail that
// stream — SPEC). It never writes to the runtime's own stdin.
func attachInputLoop(ctx context.Context, in io.Reader, out io.Writer, dossierID domain.ID, say sayFunc) error {
	scanner := bufio.NewScanner(in)
	lines := make(chan string)
	go func() {
		defer close(lines)
		for ctx.Err() == nil && scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		var line string
		select {
		case <-ctx.Done():
			return ctx.Err()
		case next, ok := <-lines:
			if !ok {
				return scanner.Err()
			}
			line = next
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if err := say(ctx, dossierID, line); err != nil {
			fmt.Fprintf(out, "teuet node attach: say: %s\n", redactedError(err))
		}
	}
}

// attachPoll is FollowRunStream's poll interval for a real `teuet node attach`.
const attachPoll = 500 * time.Millisecond

// runNodeAttach implements `teuet node attach <run> [--tmux]` and `--all --tmux`
// (SPEC; dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ): attach is strictly an observer on
// the run's node-local event stream — it never sends input to the runtime and never
// writes the ledger directly, keeping no L0 surface (K1). Input instead rides the
// `teuet say` live-message path via attachInputLoop.
func runNodeAttach(ctx context.Context, home string, target clientTarget, dial commandDialer, cfg nodeAttachConfig, stdin io.Reader, stdout, stderr io.Writer) error {
	stateDir := filepath.Join(home, stateName)
	if cfg.All {
		runs, err := nodeagent.ListActiveRuns(stateDir)
		if err != nil {
			return err
		}
		if len(runs) == 0 {
			fmt.Fprintln(stderr, "teuet node attach --all: no active runs on this node")
			return nil
		}
		for _, r := range runs {
			if err := openAttachTmuxWindow(r.RunID); err != nil {
				return fmt.Errorf("open tmux window for run %s: %w", shortID(r.RunID), err)
			}
		}
		return nil
	}

	runs, err := nodeagent.ListActiveRuns(stateDir)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(runs, func(r nodeagent.ActiveRun) bool { return r.RunID == cfg.RunID })
	if idx < 0 {
		return fmt.Errorf("run %s is not active on this node", cfg.RunID)
	}
	run := runs[idx]

	if cfg.Tmux {
		return openAttachTmuxWindow(run.RunID)
	}

	lock, holder, err := acquireAttachInput(stateDir, run.RunID)
	if err != nil {
		return fmt.Errorf("node attach: claim input for run %s: %w", run.RunID, err)
	}
	if lock == nil {
		fmt.Fprintf(stderr, "teuet node attach: input refused for run %s: held by PID %s (read-only)\n", run.RunID, holder)
		return nodeagent.FollowRunStream(ctx, stateDir, run.RunID, stdout, attachPoll)
	}

	say := sayThroughOperator(home, target, dial)
	followCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	followDone := make(chan error, 1)
	go func() {
		err := nodeagent.FollowRunStream(followCtx, stateDir, run.RunID, stdout, attachPoll)
		cancel()
		followDone <- err
	}()

	inputErr := attachInputLoop(followCtx, stdin, stderr, run.DossierID, say)
	lock.Close()
	if inputErr != nil && !errors.Is(inputErr, followCtx.Err()) {
		fmt.Fprintf(stderr, "teuet node attach: input: %s\n", redactedError(inputErr))
	}
	return <-followDone
}

func acquireAttachInput(stateDir string, runID domain.ID) (*os.File, string, error) {
	// Serialize acquisition and PID publication so a read-only attach can name
	// the holder even when it arrives while that holder is starting.
	dir, err := os.Open(stateDir)
	if err != nil {
		return nil, "", err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return nil, "", err
	}
	path := filepath.Join(stateDir, "attach-"+url.PathEscape(string(runID))+".lock")
	lock, err := openPrivate(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, "", err
	}
	acquired, err := tryFileLock(lock)
	if err != nil {
		lock.Close()
		return nil, "", err
	}
	if !acquired {
		pid, err := io.ReadAll(lock)
		lock.Close()
		return nil, string(pid), err
	}
	if err := lock.Truncate(0); err != nil {
		lock.Close()
		return nil, "", err
	}
	if _, err := fmt.Fprint(lock, os.Getpid()); err != nil {
		lock.Close()
		return nil, "", err
	}
	return lock, "", nil
}

// openAttachTmuxWindow opens runID's `teuet node attach` in a named tmux window
// `teuet:<run>` (SPEC; dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ), creating the `teuet`
// session first if it does not already exist, so a person can keep a wall of runs
// open across multiple attach sessions.
func openAttachTmuxWindow(runID domain.ID) error {
	window := shortID(runID)
	exe, err := os.Executable()
	if err != nil {
		exe = "teuet"
	}
	attachCmd := fmt.Sprintf("%s node attach %s", domain.ShellQuote(exe), domain.ShellQuote(string(runID)))
	if err := exec.Command("tmux", "has-session", "-t", "teuet").Run(); err != nil {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", "teuet", "-n", window, attachCmd).CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if out, err := exec.Command("tmux", "new-window", "-t", "teuet", "-n", window, attachCmd).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
