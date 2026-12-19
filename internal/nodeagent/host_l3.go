package nodeagent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// HostL3Spec is `teuet node run --host-l3`'s JSON argument (SPEC §8.3,
// requirement 1): which member's L3 to host, which runtime adapter and model/effort to run
// it with, any extra CLI args that runtime needs (e.g. a remote-control flag), and the
// working directory to start it in. None of this ever reaches L0 (K5, pull-only): the node
// only ever reports the lease request and heartbeat facts defined on HostedL3Lease/
// HostedL3Heartbeat.
type HostL3Spec struct {
	Member    domain.ID `json:"member"`
	Runtime   string    `json:"runtime"`
	Model     string    `json:"model,omitempty"`
	Effort    string    `json:"effort,omitempty"`
	ExtraArgs []string  `json:"extra_args,omitempty"`
	Dir       string    `json:"dir,omitempty"`
}

// tmuxWindowName is the tmux session a hosted L3 runs in (SPEC §8.3,
// requirement 1): a human attaches to it directly with `tmux attach -t <name>`.
func tmuxWindowName(member domain.ID) string {
	return "teuet-l3-" + string(member)
}

// hasTmux reports whether tmux is on PATH; node run falls back to a plain child process
// when it is absent (SPEC §8.3, requirement 1).
func hasTmux() bool {
	_, err := exec.LookPath("tmux")
	return err == nil
}

// hostL3Supervisor keeps one L3 agent session alive for the node's --host-l3 member: it
// holds the hosted-L3 lease, starts the session in tmux (or a child process), and restarts
// it as a fresh session with exponential backoff when it exits or goes silent (SPEC §8.3,
// requirements 1 and 3). L0 never pushes a restart command to it (K1, pull-only): it decides
// locally, on its own clock, and simply reports the outcome on the node's next heartbeat.
// hostL3ContextProbe reports the hosted session's current context-left percentage (0-100) as
// read from the runtime adapter's own usage report mapped against the model's context
// window, and whether the session is currently idle in `teuet l3 wait` rather than mid-turn
// (SPEC §8.3, context rotation). It returns a nil percentage, with unavailableReason set, when
// the runtime's usage data cannot be read or the model's context window is unknown (K7:
// unavailable with a reason, never a guess). A nil probe — the default — always reports
// unavailable, so rotation never runs without one wired to a real usage source.
type hostL3ContextProbe func(ctx context.Context) (contextLeftPct *float64, idle bool, unavailableReason string)

// hostL3AttentionProbe reports whether the hosted L3 session is currently paused waiting for
// human approval or input, or "" when active (SPEC §8.3, attention signal).
type hostL3AttentionProbe func(ctx context.Context) domain.L3AttentionKind

// softRotationPrepareMessage is the fixed message a node sends into an idle hosted session
// once the soft rotation threshold is crossed (SPEC §8.3, requirement 3): always
// the same text, never model-generated, so the ritual is the same for every member and every
// run.
const softRotationPrepareMessage = "Your context is running low; prepare to rotate. Run `teuet l3 journal set --ready` with your status vs goals, ordered todos, decisions and owner directions, and lessons, then resume `teuet l3 wait`."

// rotatedSessionFirstPrompt is the fixed instruction a rotated session's first prompt carries,
// appended after pointing it at its brief file (SPEC §8.3, requirement 5): read
// the brief and journal, re-check live state, continue dispatch, resume `l3 wait`. The same
// ritual applies whether or not the session happens to be hosted (SPEC §8.3).
const rotatedSessionFirstPrompt = "\n\nYou have just rotated. Read the journal section of your brief first, then the rest of the brief, re-check live state, continue dispatch, then resume your `teuet l3 wait` loop."

// paneTailRecentLines bounds how many trailing non-empty lines adapters without notification
// hooks inspect when classifying a hosted L3 pane tail (SPEC §8.3).
const paneTailRecentLines = 10

// ClassifyPaneTailAttention classifies only the recent non-empty lines of a hosted L3 pane
// tail for adapters that lack notification hooks (SPEC §8.3). Older scrollback
// beyond paneTailRecentLines is ignored so a past prompt never triggers a false signal.
func ClassifyPaneTailAttention(lines []string) domain.L3AttentionKind {
	recent := make([]string, 0, paneTailRecentLines)
	for i := len(lines) - 1; i >= 0 && len(recent) < paneTailRecentLines; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		recent = append(recent, strings.ToLower(line))
	}
	for _, line := range recent {
		if strings.Contains(line, "do you want to proceed") ||
			strings.Contains(line, "allow once") ||
			strings.Contains(line, "allow always") ||
			strings.Contains(line, "permission") ||
			strings.Contains(line, "approve") ||
			strings.Contains(line, "[y/n]") ||
			strings.Contains(line, "(y/n)") ||
			strings.Contains(line, "yes / no") {
			return domain.L3AttentionAwaitingApproval
		}
	}
	for _, line := range recent {
		if strings.Contains(line, "waiting for input") ||
			strings.Contains(line, "input required") ||
			strings.Contains(line, "enter your") ||
			strings.Contains(line, "press enter") {
			return domain.L3AttentionAwaitingInput
		}
	}
	return ""
}

func l3AttentionFile(stateDir string, member domain.ID) string {
	if stateDir == "" || member == "" {
		return ""
	}
	safe := strings.ReplaceAll(string(member), string(filepath.Separator), "_")
	return filepath.Join(stateDir, "l3-attention-"+safe+".txt")
}

// WriteL3Attention records a hosted L3 attention signal from the session's notification hook
// (`teuet l3 attention --kind ...`) in a node-local 0600 file so the hosting node's next
// heartbeat forwards it to L0 (SPEC §8.3).
func WriteL3Attention(stateDir string, member domain.ID, kind domain.L3AttentionKind) error {
	if !kind.Valid() {
		return fmt.Errorf("invalid attention kind %q", kind)
	}
	path := l3AttentionFile(stateDir, member)
	if path == "" {
		return fmt.Errorf("state directory and member ID are required")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(string(kind)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ClearL3Attention removes any pending node-local attention signal for member.
func ClearL3Attention(stateDir string, member domain.ID) error {
	path := l3AttentionFile(stateDir, member)
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ReadL3Attention reads the node-local attention signal for member, returning "" when absent
// or unrecognized.
func ReadL3Attention(stateDir string, member domain.ID) domain.L3AttentionKind {
	path := l3AttentionFile(stateDir, member)
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	kind := domain.L3AttentionKind(strings.TrimSpace(string(data)))
	if !kind.Valid() {
		return ""
	}
	return kind
}

type hostL3Supervisor struct {
	cfg            Config
	spec           HostL3Spec
	client         KernelClient
	clock          domain.Clock
	brief          func(ctx context.Context) (string, error)
	probe          hostL3ContextProbe
	attentionProbe hostL3AttentionProbe
	// journalReady reports whether the member's latest stored journal artifact is marked
	// ready (SPEC §8.3, requirement 3): the soft-rotation handshake's gate. A nil
	// journalReady (the default when no real check is wired) always reports not ready, so a
	// soft rotation never completes without one; the hard threshold still rotates regardless.
	journalReady func(ctx context.Context) (bool, error)

	mu            sync.Mutex
	leaseEpoch    int64
	sessionID     string
	startedAt     time.Time
	restartCount  int
	nextRestartAt time.Time
	attentionKind domain.L3AttentionKind
	useTmux       bool
	cmd           *exec.Cmd
	lastCmdline   string
	lastErr       string
	// lastRotatedAt is this session's most recent orderly context rotation, tracked locally
	// (SPEC §8.3, requirement 3): the soft-rotation interval gate reads it
	// directly rather than round-tripping to L0, the same convention as nextRestartAt.
	lastRotatedAt time.Time
	// softWoken marks that this session has already been sent softRotationPrepareMessage
	// since the soft threshold was last crossed (requirement 3), so the fixed
	// wake message is sent once per crossing rather than on every tick.
	softWoken bool
	// lastContextLeftPct and lastContextUnavailableReason are the most recent probe reading,
	// carried into the next heartbeat's HostedL3Report (SPEC §8.3, requirement 4).
	lastContextLeftPct           *float64
	lastContextUnavailableReason string

	exited atomic.Bool

	// Test-only seams (nil in production): a real `start`/`alive` spawns and inspects tmux
	// or a child process, which a unit test should not have to do to exercise tick()'s
	// decision logic deterministically.
	launchOverride func(ctx context.Context, cmdline string) error
	aliveOverride  func() bool
	// wakeOverride replaces sending softRotationPrepareMessage into a real tmux session
	// (requirement 3); nil in production.
	wakeOverride func(ctx context.Context, message string) error
}

func newHostL3Supervisor(cfg Config, spec HostL3Spec, client KernelClient, clock domain.Clock, brief func(context.Context) (string, error), journalReady func(context.Context) (bool, error), probe hostL3ContextProbe) *hostL3Supervisor {
	return &hostL3Supervisor{cfg: cfg, spec: spec, client: client, clock: clock, brief: brief, journalReady: journalReady, probe: probe}
}

func (h *hostL3Supervisor) now() time.Time {
	if h.clock == nil {
		return time.Now()
	}
	return h.clock.Now()
}

// acquireLease asks L0 for the epoch-fenced hosting lease (SPEC §8.3,
// requirement 2), called once at startup and again on every tick to keep it renewed. A
// refusal (another node already hosts this member) is returned to the caller unchanged so
// `node run --host-l3` fails loudly at startup instead of silently fighting another host.
func (h *hostL3Supervisor) acquireLease(ctx context.Context) error {
	lease, err := h.client.RequestHostL3(ctx, kernel.HostL3Request{NodeID: h.cfg.NodeID, MemberID: h.spec.Member})
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.leaseEpoch = lease.Epoch
	h.mu.Unlock()
	return nil
}

// alive reports whether the hosted session is still running: tmux's own liveness for the
// tmux path, or the tracked child process's exit state for the fallback.
func (h *hostL3Supervisor) alive() bool {
	if h.aliveOverride != nil {
		return h.aliveOverride()
	}
	h.mu.Lock()
	useTmux := h.useTmux
	started := !h.startedAt.IsZero()
	h.mu.Unlock()
	if !started {
		return false
	}
	if useTmux {
		return exec.Command("tmux", "has-session", "-t", tmuxWindowName(h.spec.Member)).Run() == nil
	}
	return !h.exited.Load()
}

// commandLine builds the shell command the session starts with: the L3 brief as its opening
// input, followed by the instruction to loop on `teuet l3 wait` once idle (SPEC §8.3, requirement 1). The runtime adapter, model, effort, and any extra CLI args (e.g.
// a remote-control flag) come from the --host-l3 spec. A rotation (SPEC §8.3,
// requirement 1) starts a fresh session the same way, but with the brief followed by the
// instruction to resume the `l3 wait` loop it was already running, rather than the ordinary
// "when you have nothing else to do" framing a first-ever start uses.
func (h *hostL3Supervisor) commandLine(briefPath string, rotating bool) string {
	args := []string{h.spec.Runtime}
	if h.spec.Model != "" {
		args = append(args, "--model", h.spec.Model)
	}
	if h.spec.Effort != "" {
		args = append(args, "--effort", h.spec.Effort)
	}
	args = append(args, h.spec.ExtraArgs...)
	suffix := "\n\nWhen you have nothing else to do, run `teuet l3 wait` and keep looping on it."
	if rotating {
		suffix = rotatedSessionFirstPrompt
	}
	// The brief (tens of KB of JSON) goes in a file, not on the command line: tmux rejects a
	// new-session command that large, and the session silently never starts.
	prompt := "Your teuet L3 brief is in " + briefPath + ". Read it first." + suffix
	cmd := shellQuoteAll(args)
	envPrefix := "TEUET_HOST_L3_MEMBER=" + domain.ShellQuote(string(h.spec.Member)) + " "
	return envPrefix + cmd + " " + domain.ShellQuote(prompt)
}

func shellQuoteAll(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = domain.ShellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// start launches a fresh hosted session with the latest L3 brief, killing any stale tmux
// session of the same name first so a restart is idempotent (SPEC §8.3). Both crash
// restarts and context rotations start a fresh session (durable memory lives in the ledger's
// L3 brief); rotating only changes the rendered prompt's closing instruction (commandLine).
func (h *hostL3Supervisor) start(ctx context.Context, rotating bool) error {
	brief := ""
	if h.brief != nil {
		b, err := h.brief(ctx)
		if err != nil {
			return fmt.Errorf("render l3 brief: %w", err)
		}
		brief = b
	}
	briefPath := filepath.Join(h.cfg.StateDir, "l3-brief-"+string(h.spec.Member)+".json")
	if err := os.MkdirAll(h.cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("write l3 brief: %w", err)
	}
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		return fmt.Errorf("write l3 brief: %w", err)
	}
	cmdline := h.commandLine(briefPath, rotating)
	name := tmuxWindowName(h.spec.Member)
	h.mu.Lock()
	h.lastCmdline = cmdline
	h.mu.Unlock()
	if h.launchOverride != nil {
		if err := h.launchOverride(ctx, cmdline); err != nil {
			return err
		}
	} else {
		useTmux := hasTmux()
		h.mu.Lock()
		h.useTmux = useTmux
		h.mu.Unlock()
		if useTmux {
			_ = exec.Command("tmux", "kill-session", "-t", name).Run()
			args := []string{"new-session", "-d", "-s", name}
			if h.spec.Dir != "" {
				args = append(args, "-c", h.spec.Dir)
			}
			args = append(args, "bash", "-lc", cmdline)
			if err := exec.CommandContext(ctx, "tmux", args...).Run(); err != nil {
				return fmt.Errorf("start tmux session %s: %w", name, err)
			}
		} else {
			// A detached context: the session must outlive this one heartbeat-cycle call.
			cmd := exec.Command("bash", "-lc", cmdline)
			cmd.Dir = h.spec.Dir
			if err := cmd.Start(); err != nil {
				return fmt.Errorf("start hosted l3 process: %w", err)
			}
			h.exited.Store(false)
			h.mu.Lock()
			h.cmd = cmd
			h.mu.Unlock()
			go func() {
				_ = cmd.Wait()
				h.exited.Store(true)
			}()
		}
	}
	h.mu.Lock()
	h.startedAt = h.now()
	h.attentionKind = ""
	h.sessionID = name
	// Every fresh session — the first-ever start and every later rotation alike — resets the
	// soft-rotation interval clock (SPEC §8.3, requirement 3): a session just
	// started is never immediately nudged to hand off again. rotateFresh additionally resets
	// softWoken on an actual rotation.
	h.lastRotatedAt = h.now()
	h.mu.Unlock()
	_ = ClearL3Attention(h.cfg.StateDir, h.spec.Member)
	return nil
}

// logError writes a hosted-L3 tick error to stderr once per distinct consecutive error
// message, clearing the remembered error once a tick succeeds so a later recurrence logs.
func (h *hostL3Supervisor) logError(err error) {
	h.mu.Lock()
	if err == nil {
		h.lastErr = ""
		h.mu.Unlock()
		return
	}
	msg, _ := domain.RedactText(err.Error())
	if msg == h.lastErr {
		h.mu.Unlock()
		return
	}
	h.lastErr = msg
	w := h.cfg.Stderr
	h.mu.Unlock()
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, "teuet node run: host-l3 %s: %s\n", h.spec.Member, msg)
}

// sampleAttention reads the hosted session's current attention signal without ever typing
// into or injecting input to the session (SPEC §8.3): first an injected probe
// (tests), then the node-local hook file written by `teuet l3 attention`, and finally — for
// tmux-hosted adapters without hooks — recent-line pane-tail classification.
func (h *hostL3Supervisor) sampleAttention(ctx context.Context) domain.L3AttentionKind {
	if h.attentionProbe != nil {
		return h.attentionProbe(ctx)
	}
	if kind := ReadL3Attention(h.cfg.StateDir, h.spec.Member); kind != "" {
		return kind
	}
	h.mu.Lock()
	useTmux := h.useTmux
	h.mu.Unlock()
	if !useTmux || h.spec.Runtime == "claude" {
		return ""
	}
	out, err := exec.CommandContext(ctx, "tmux", "capture-pane", "-p", "-t", tmuxWindowName(h.spec.Member), "-S", fmt.Sprintf("-%d", paneTailRecentLines)).Output()
	if err != nil {
		return ""
	}
	return ClassifyPaneTailAttention(strings.Split(string(out), "\n"))
}

// wakeForRotation sends the fixed softRotationPrepareMessage into the still-active, idle
// session once per soft-threshold crossing (SPEC §8.3, requirement 3): a tmux
// send-keys for a tmux-hosted session, or wakeOverride in a test. It never fires more than
// once per crossing (softWoken), and never while the session is not idle — tick only calls it
// once ShouldRotateHostedL3Soft has already required idle.
func (h *hostL3Supervisor) wakeForRotation(ctx context.Context) {
	h.mu.Lock()
	if h.softWoken {
		h.mu.Unlock()
		return
	}
	h.softWoken = true
	useTmux := h.useTmux
	h.mu.Unlock()
	if h.wakeOverride != nil {
		_ = h.wakeOverride(ctx, softRotationPrepareMessage)
		return
	}
	if !useTmux {
		return
	}
	name := tmuxWindowName(h.spec.Member)
	_ = exec.CommandContext(ctx, "tmux", "send-keys", "-t", name, softRotationPrepareMessage, "Enter").Run()
}

// rotateFresh ends the current session and starts a fresh one carrying the latest brief and
// journal. start() itself records the fresh session's start as this session's most recent
// rotation for the soft-rotation interval gate (SPEC §8.3, requirement 3);
// rotateFresh only resets softWoken for the next crossing.
func (h *hostL3Supervisor) rotateFresh(ctx context.Context) error {
	err := h.start(ctx, true)
	h.mu.Lock()
	h.softWoken = false
	h.mu.Unlock()
	return err
}

// checkJournalReady reports whether the member's latest stored journal is marked ready (SPEC
// §8.3, requirement 3), treating any error (including none ever set) as not
// ready: a soft rotation's handshake only completes on a positive answer.
func (h *hostL3Supervisor) checkJournalReady(ctx context.Context) bool {
	if h.journalReady == nil {
		return false
	}
	ready, err := h.journalReady(ctx)
	return err == nil && ready
}

// tick is the per-heartbeat-cycle check: acquire/renew the lease, start the session if it has
// never run, restart it as a fresh session with the latest L3 brief once it has exited and the
// local backoff deadline has passed, or — while it is still alive and idle in `teuet l3 wait`
// — apply the context rotation ritual (SPEC §8.3, requirements 1 and 3): at or
// below the hard threshold, rotate immediately using the latest journal whether or not it was
// ever marked ready; at or below the soft threshold (and at least HostL3SoftRotateMinInterval
// since the session's last rotation), wake the session with the fixed prepare-rotation message
// and only actually rotate once its latest journal is ready. Neither ever fires mid-turn or on
// an unknown context window (K7). restartAttempted/restartOK/rotated, when true, feed the
// node's next heartbeat report; L0 is never consulted before attempting either (K1) — the node
// decides on its own clock using kernel.ShouldRotateHostedL3Soft/Hard, the same pure rules L0
// would apply.
func (h *hostL3Supervisor) tick(ctx context.Context) (restartAttempted, restartOK, rotated bool, err error) {
	if err := h.acquireLease(ctx); err != nil {
		return false, false, false, err
	}
	h.mu.Lock()
	never := h.startedAt.IsZero()
	h.mu.Unlock()
	if never {
		return false, false, false, h.start(ctx, false)
	}
	if h.alive() {
		if h.probe != nil {
			pct, idle, reason := h.probe(ctx)
			h.mu.Lock()
			h.lastContextLeftPct, h.lastContextUnavailableReason = pct, reason
			h.mu.Unlock()
			if kernel.ShouldRotateHostedL3Hard(pct, idle) {
				startErr := h.rotateFresh(ctx)
				return false, false, startErr == nil, startErr
			}
			h.mu.Lock()
			since := h.now().Sub(h.lastRotatedAt)
			h.mu.Unlock()
			if kernel.ShouldRotateHostedL3Soft(pct, idle, since) {
				h.mu.Lock()
				woken := h.softWoken
				h.mu.Unlock()
				// The prepare-rotation wake must actually have happened for this crossing
				// before a ready journal completes the rotation (SPEC §8.3, requirement 3):
				// otherwise a journal left ready from a prior session would rotate this one
				// the instant the threshold is crossed, skipping the handshake entirely.
				if woken && h.checkJournalReady(ctx) {
					startErr := h.rotateFresh(ctx)
					return false, false, startErr == nil, startErr
				}
				h.wakeForRotation(ctx)
			}
		}
		att := h.sampleAttention(ctx)
		h.mu.Lock()
		h.attentionKind = att
		h.mu.Unlock()
		return false, false, false, nil
	}
	h.mu.Lock()
	h.attentionKind = ""
	due := h.nextRestartAt.IsZero() || !h.now().Before(h.nextRestartAt)
	h.mu.Unlock()
	if !due {
		return false, false, false, nil
	}
	startErr := h.start(ctx, false)
	ok := startErr == nil && h.alive()
	h.mu.Lock()
	if ok {
		h.restartCount, h.nextRestartAt = 0, time.Time{}
	} else {
		h.restartCount++
		h.nextRestartAt = h.now().Add(kernel.HostL3Backoff(h.restartCount))
	}
	h.mu.Unlock()
	return true, ok, false, startErr
}

// report builds this heartbeat's HostedL3Report for the node's ordinary Heartbeat call
// (SPEC §8.3, requirements 1-2): session id,
// whether the node observed it exited, the last restart attempt's outcome, if any, and
// whether this heartbeat's action was a context rotation rather than a crash restart.
func (h *hostL3Supervisor) report(restartAttempted, restartOK, rotated bool) domain.HostedL3Report {
	h.mu.Lock()
	sessionID, epoch, attention := h.sessionID, h.leaseEpoch, h.attentionKind
	pct, reason := h.lastContextLeftPct, h.lastContextUnavailableReason
	h.mu.Unlock()
	return domain.HostedL3Report{
		MemberID: h.spec.Member, Epoch: epoch, SessionID: sessionID, Exited: !h.alive(),
		RestartAttempted: restartAttempted, RestartOK: restartOK, Rotated: rotated,
		AttentionKind: attention, ContextLeftPct: pct, ContextUnavailableReason: reason,
	}
}
