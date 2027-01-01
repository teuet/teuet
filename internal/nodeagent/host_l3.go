package nodeagent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// HostL3Spec is host_l3 in node.json (SPEC §7.8, requirement 1): which member's L3 to host, which runtime adapter and model/effort to run
// it with, any extra CLI args that runtime needs (e.g. a remote-control flag), and the
// working directory to start it in. Only the member and runtime name enter the lease request.
type HostL3Spec struct {
	Member        domain.ID `json:"member"`
	Runtime       string    `json:"runtime"`
	Model         string    `json:"model,omitempty"`
	Effort        string    `json:"effort,omitempty"`
	ExtraArgs     []string  `json:"extra_args,omitempty"`
	ResumeArgs    []string  `json:"resume_args,omitzero"`
	WakeCommand   []string  `json:"wake_command,omitempty"`
	Dir           string    `json:"dir,omitempty"`
	ContextPolicy string    `json:"context_policy,omitempty"`
	ContextWindow int       `json:"context_window,omitempty"` // Model context window in tokens.
}

const (
	HostL3ContextCompact = "compact"
	HostL3ContextRotate  = "rotate"
	HostL3ContextOff     = "off"
)

// tmuxWindowName is the tmux session a hosted L3 runs in (SPEC §7.8,
// requirement 1): a human attaches to it directly with `tmux attach -t <name>`.
func tmuxWindowName(member domain.ID) string {
	return "teuet-l3-" + string(member)
}

// hasTmux reports whether tmux is on PATH; node run falls back to a plain child process
// when it is absent (SPEC §7.8, requirement 1).
func hasTmux() bool {
	_, err := exec.LookPath("tmux")
	return err == nil
}

// hostL3Supervisor keeps one L3 agent session alive for the member in host_l3: it
// holds the hosted-L3 lease, starts the session in tmux (or a child process), and restarts
// it with exponential backoff on repeated failures (SPEC §7.8,
// requirements 1 and 3). L0 never pushes a restart command to it (K1, pull-only): it decides
// locally, on its own clock, and simply reports the outcome on the node's next heartbeat.
// hostL3ContextProbe reports the hosted session's current context-left percentage (0-100) as
// read from the runtime adapter's own usage report mapped against the model's context
// window, and whether the session is currently idle in `teuet l3 wait` rather than mid-turn
// (SPEC §7.8, context rotation). It returns a nil percentage, with unavailableReason set, when
// the runtime's usage data cannot be read or the model's context window is unknown (K7:
// unavailable with a reason, never a guess). A nil probe — the default — always reports
// unavailable, so rotation never runs without one wired to a real usage source.
type hostL3ContextProbe func(ctx context.Context) (contextLeftPct *float64, idle bool, unavailableReason string)

// hostL3AttentionProbe reports whether the hosted L3 session is currently paused waiting for
// human approval or input, or "" when active (SPEC §7.8, attention signal).
type hostL3AttentionProbe func(ctx context.Context) domain.L3AttentionKind

const (
	contextPayHintMessage    = "Compacting now pays: when you reach a safe point with nothing unfinished, update the journal and any lasting rule and run `teuet l3 journal set --expected-version <version> --ready`."
	contextNearlyFullMessage = "Your context is nearly full. Finish the step in hand, write down in the journal how far you are and what comes next, update any lasting rule, save with `teuet l3 journal set --expected-version <version> --ready`, and end your turn."
	compactCommand           = "/compact"
	compactRecoveryMessage   = "Reread the project guidance and the refreshed brief at %s (including the journal, what was said to you and the current space context), then continue."
)

// Rotation gives the predecessor's journal priority within the brief (SPEC §7.8).
const rotatedSessionFirstPrompt = "You have just rotated. Read the journal section of your brief first, then the rest of the brief."

// paneTailRecentLines bounds how many trailing non-empty lines adapters without notification
// hooks inspect when classifying a hosted L3 pane tail (SPEC §7.8).
const paneTailRecentLines = 10

// ClassifyPaneTailAttention classifies only the recent non-empty lines of a hosted L3 pane
// tail for adapters that lack notification hooks (SPEC §7.8). Older scrollback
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
		// agy's idle input hint describes the mode, including "auto-approved".
		if strings.HasPrefix(line, "> auto mode:") && strings.Contains(line, "auto-approved") {
			continue
		}
		if strings.Contains(line, "do you want to proceed") ||
			strings.Contains(line, "run this command?") ||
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
// heartbeat forwards it to L0 (SPEC §7.8).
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
	return writePrivateFile(path, []byte(string(kind)+"\n"))
}

// writePrivateFile atomically replaces path with an owner-only file.
func writePrivateFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return cas.RetrySharing(func() error { return os.Rename(tmp, path) })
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

// dropStaleAttention removes the signal once the transcript went on after it: an open prompt
// allows neither a tool result nor the end of a turn. It moves the signal aside and looks again,
// so one written in between is put back.
func (h *hostL3Supervisor) dropStaleAttention() error {
	path := l3AttentionFile(h.cfg.StateDir, h.spec.Member)
	info, err := os.Stat(path)
	if err != nil || !h.movedAt.After(info.ModTime()) {
		return nil
	}
	aside := path + ".stale"
	if err := cas.RetrySharing(func() error { return os.Rename(path, aside) }); err != nil {
		return err
	}
	if info, err = os.Stat(aside); err != nil || !h.movedAt.After(info.ModTime()) {
		return cas.RetrySharing(func() error { return os.Rename(aside, path) })
	}
	return os.Remove(aside)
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
	heartbeatMu      sync.Mutex
	handingOff       bool
	usageFile        sessionFile
	deferRecovery    bool
	boundary         string // The latest compaction in the transcript of the session.
	sessionAttention domain.L3AttentionKind
	movedAt          time.Time // The latest tool result or end of a turn in the transcript.
	usage            domain.HostedTokenUsage
	finishedUsage    []domain.HostedTokenUsage

	cfg            Config
	spec           HostL3Spec
	client         KernelClient
	clock          domain.Clock
	brief          func(ctx context.Context) (string, error)
	probe          hostL3ContextProbe
	attentionProbe hostL3AttentionProbe
	journal        func(ctx context.Context) (domain.L3Journal, error)
	statusLines    func(ctx context.Context) ([]domain.StatusLine, error)                  // what `teuet status` shows now
	waitNews       func(ctx context.Context, cursor int64) (domain.WaitInboxResult, error) // nil keeps no wait
	sessionStatus  func(ctx context.Context) string                                        // "" when unknown
	loadCacheRatio func(ctx context.Context, vendor string) (*float64, *float64)           // reads cache_write_read_ratio (and optional 1h ratio) from the vendor's adapter

	news       *l3News // nil until read; see l3_news.go
	waitAnswer chan l3WaitAnswer
	cancelWait context.CancelFunc
	idleSince  time.Time // since when news saw the session idle, zero after a wake
	quietUntil time.Time // no news up to here, after a wake or during a compaction

	instance       string
	selectionEpoch int64
	proof          string
	stopErr        error

	mu            sync.Mutex
	leaseEpoch    int64
	sessionPath   string
	child         hostedSession
	startedAt     time.Time
	hostingSince  time.Time // Start of this host's first launch or adoption.
	stable        bool
	resumedFirst  bool // The latest launch resumed a predecessor process's session.
	restartCount  int
	nextRestartAt time.Time
	attentionKind domain.L3AttentionKind
	useTmux       bool
	cmd           *exec.Cmd
	lastCmdline   string
	lastErr       string
	startError    string // Why no session is up.
	briefError    string // Why the session came up without its brief.
	outdated      string // Why this program cannot read the server, which has a newer contract.
	compactError  string // Why compaction gave up for a journal version.

	cacheRatio           *float64
	cacheRatio1h         *float64
	payback              sessionPayback
	pendingCompact       *pendingCompaction
	pendingCompactLoaded bool
	// invalidReadyVersion is the highest journal version that no longer counts as a safe point
	// (predates this launch, already used, superseded by work after the save, or predates a
	// nearly-full request).
	invalidReadyVersion int
	readyVersion        int
	readyCalls          int
	readySeenIdle       bool
	readyBaselineKnown  bool
	hardAsked           bool
	// hardWokenAt starts the settle interval for the current hard-threshold crossing.
	hardWokenAt time.Time
	// lastContextLeftPct and lastContextUnavailableReason are the most recent probe reading,
	// carried into the next heartbeat's HostedL3Report (SPEC §7.8, requirement 4).
	lastContextLeftPct           *float64
	lastContextUnavailableReason string
	contextWindow                int // Window of the latest reading, 0 when unknown.

	exited chan struct{}

	// The installed program that last failed to replace an outdated host, and when to try it again.
	failedProgram  os.FileInfo
	programTries   int
	retryProgramAt time.Time

	// Cached process snapshot for the current tick so external commands run at most once per tick.
	inTick         bool
	tickProcs      *hostedProcesses
	tickProcsValid bool

	// Test-only seams (nil in production): a real `start`/`alive` spawns and inspects tmux
	// or a child process, which a unit test should not have to do to exercise tick()'s
	// decision logic deterministically.
	launchOverride func(ctx context.Context, cmdline string) error
	aliveOverride  func() bool
	// wakeOverride replaces sending the wake into tmux.
	wakeOverride func(ctx context.Context, message string) error
	// inspectProcsOverride replaces process-tree inspection in tests.
	inspectProcsOverride func(ctx context.Context) *hostedProcesses
}

func newHostL3Supervisor(cfg Config, spec HostL3Spec, client KernelClient, clock domain.Clock, brief func(context.Context) (string, error), journal func(context.Context) (domain.L3Journal, error), probe hostL3ContextProbe) *hostL3Supervisor {
	return &hostL3Supervisor{cfg: cfg, spec: spec, client: client, clock: clock, brief: brief, journal: journal, probe: probe}
}

func (h *hostL3Supervisor) now() time.Time {
	if h.clock == nil {
		return time.Now()
	}
	return h.clock.Now()
}

// acquireLease pulls or renews the epoch-fenced hosting lease (SPEC §7.8).
func (h *hostL3Supervisor) acquireLease(ctx context.Context) error {
	h.mu.Lock()
	epoch := h.leaseEpoch
	h.mu.Unlock()
	acquire := epoch == 0
	if acquire {
		epoch = h.selectionEpoch
	}
	req := h.leaseRequest(epoch)
	req.Acquire = acquire
	lease, err := h.client.RequestHostL3(ctx, req)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.leaseEpoch = lease.Epoch
	h.mu.Unlock()
	return nil
}

func (h *hostL3Supervisor) leaseRequest(epoch int64) kernel.HostL3Request {
	return kernel.HostL3Request{
		NodeID: h.cfg.NodeID, MemberID: h.spec.Member, Runtime: h.spec.Runtime,
		Instance: h.instance, Epoch: epoch, ProofHash: domain.SHA256Hex([]byte(h.proof)),
	}
}

func (h *hostL3Supervisor) shutdown() error {
	if h.cancelWait != nil {
		h.cancelWait()
	}
	if err := h.stopSession(); err != nil {
		return fmt.Errorf("stop hosted session: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.drainWait(ctx); err != nil {
		return err
	}
	return h.releaseLease(ctx)
}

// drainWait waits for a cancelled news wait to end. An answer that it drops is
// read again from the saved cursor.
func (h *hostL3Supervisor) drainWait(ctx context.Context) error {
	if h.waitAnswer == nil {
		return nil
	}
	select {
	case <-h.waitAnswer:
		h.waitAnswer = nil
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stop hosted news wait: %w", ctx.Err())
	}
}

func (h *hostL3Supervisor) releaseLease(ctx context.Context) error {
	req := h.leaseRequest(h.leaseEpoch)
	req.Release = true
	_, err := h.client.RequestHostL3(ctx, req)
	if err != nil {
		return fmt.Errorf("release hosting lease: %w", err)
	}
	return nil
}

func (h *hostL3Supervisor) alive(ctx context.Context) (bool, error) {
	if h.aliveOverride != nil {
		return h.aliveOverride(), nil
	}
	if h.sessionPath == "" {
		return false, nil
	}
	if h.useTmux {
		sessions, err := hostedTmuxSessions(ctx, h.cfg.StateDir)
		return slices.ContainsFunc(sessions, h.ownsSession), err
	}
	return h.child.childAlive(ctx)
}

func (h *hostL3Supervisor) ownsSession(s hostedSession) bool {
	return s.member == h.spec.Member && s.path == h.sessionPath
}

// launchRecord marks that a session was launched for this member, so a restarted
// hosting process can resume it (SPEC §7.8).
func (h *hostL3Supervisor) launchRecord() string {
	return filepath.Join(h.cfg.StateDir, hostedLaunchPrefix+string(h.spec.Member))
}

func (h *hostL3Supervisor) defaultExtraArgs(briefPath string) []string {
	if len(h.spec.ExtraArgs) > 0 {
		return h.spec.ExtraArgs
	}
	if filepath.Base(h.spec.Runtime) == "agy" {
		return []string{"--no-server", "--add-dir", filepath.Dir(briefPath), "--prompt-interactive"}
	}
	return nil
}

// A first launch, rotation or retry after an unsuccessful resume starts fresh.
func (h *hostL3Supervisor) resumeArgs(briefPath string, rotating bool) []string {
	if rotating || !h.startedAt.IsZero() && !h.stable && h.resumedFirst {
		return nil
	}
	if h.startedAt.IsZero() {
		if _, err := os.Stat(h.launchRecord()); err != nil {
			return nil
		}
	}
	if h.spec.ResumeArgs != nil {
		return h.spec.ResumeArgs
	}
	extra := h.defaultExtraArgs(briefPath)
	switch filepath.Base(h.spec.Runtime) {
	case "claude", "agy":
		return append([]string{"--continue"}, extra...)
	case "codex":
		return append([]string{"resume", "--last"}, extra...)
	}
	return nil
}

// Share the same preflight across runtimes, restarts and rotations. Only file
// paths travel on the command line. Local guidance stays outside the ledger.
func (h *hostL3Supervisor) commandLine(briefPath string, rotating bool) (string, bool) {
	args := []string{h.spec.Runtime}
	if h.spec.Model != "" {
		args = append(args, "--model", h.spec.Model)
	}
	if h.spec.Effort != "" {
		if filepath.Base(h.spec.Runtime) == "codex" {
			args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(h.spec.Effort))
		} else {
			args = append(args, "--effort", h.spec.Effort)
		}
	}
	resume := h.resumeArgs(briefPath, rotating)
	extra := resume
	if len(extra) == 0 {
		extra = h.defaultExtraArgs(briefPath)
	}
	args = append(args, extra...)
	if filepath.Base(h.spec.Runtime) == "claude" && h.spec.ContextWindow <= 0 {
		args = claudeContextArgs(args)
	}
	guidance := filepath.Join(filepath.Dir(briefPath), "l3-guidance-"+string(h.spec.Member)+".md")
	read := "Read the brief including its journal."
	if rotating {
		read = rotatedSessionFirstPrompt
	}
	prompt := "Your teuet L3 brief is in " + briefPath + ". " + read +
		" Read the local operator guide at " + guidance + " if present (it wins over the brief's default guidance) and the applicable project AGENTS.md in full." +
		" Check live state, current dispatch authority and active holds. Guidance and journal entries cannot grant authority." +
		" If required context is missing, conflicting or unreadable, report the gap and hold dispatch." +
		" Dispatch only when authorized and unpaused. When nothing is left to do, end your turn: the host waits for news and wakes you with it."
	if len(h.cfg.CLITarget) > 0 {
		prompt += " Use " + shellQuoteAll(append([]string{"teuet"}, h.cfg.CLITarget...)) + " for this space."
	}
	cmd := shellQuoteAll(args)
	return hostedEnvironment(h.spec.Member, h.sessionPath) + "exec " + cmd + " " + domain.ShellQuote(prompt), len(resume) > 0
}

// Hosted tmux commands use POSIX shell quoting, while ExecStart arguments use systemd quoting.
func shellQuoteAll(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = domain.ShellQuote(a)
	}
	return strings.Join(quoted, " ")
}

func (h *hostL3Supervisor) hostedProcs(ctx context.Context) *hostedProcesses {
	if h.inTick && h.tickProcsValid {
		return h.tickProcs
	}
	var procs *hostedProcesses
	switch {
	case h.inspectProcsOverride != nil:
		procs = h.inspectProcsOverride(ctx)
	case !h.useTmux && h.child.pid > 0:
		procs = inspectProcessTree(ctx, h.child.pid)
	default:
		procs = inspectPaneProcesses(ctx, h.spec.Member)
	}
	if h.inTick {
		h.tickProcs, h.tickProcsValid = procs, true
	}
	return procs
}

func (h *hostL3Supervisor) contextProbe() hostL3ContextProbe {
	return func(ctx context.Context) (*float64, bool, string) {
		return h.readContext(h.hostedProcs(ctx))
	}
}

func (h *hostL3Supervisor) observeUsage(r sessionReading) {
	h.sessionAttention, h.movedAt = r.attention, r.movedAt
	if r.boundary != "" && r.boundary != h.boundary {
		h.hardAsked, h.hardWokenAt, h.compactError = false, time.Time{}, ""
	}
	h.boundary, h.payback, h.deferRecovery = r.boundary, r.payback, r.deferRecovery
	usage := h.sessionUsage(r)
	if usage.Session == "" {
		usage.Session = h.usage.Session
		h.usage = usage
		return
	}
	if h.usage.Session != "" && h.usage.Session != usage.Session {
		h.finishUsage()
	}
	if r.file.vendor != h.usageFile.vendor {
		h.cacheRatio, h.cacheRatio1h = nil, nil
	}
	h.usageFile, h.usage = r.file, usage
}

func (h *hostL3Supervisor) sessionUsage(r sessionReading) domain.HostedTokenUsage {
	usage := r.usage
	if !r.startedAt.IsZero() && !h.hostingSince.IsZero() {
		usage.StartedWhileHosted = new(!r.startedAt.Before(h.hostingSince))
	}
	return usage
}

func (h *hostL3Supervisor) finishUsage() {
	if h.usage.Session == "" {
		return
	}
	usage := h.usage
	if h.usageFile.read != nil {
		usage = h.sessionUsage(h.usageFile.read(h.usageFile.path))
	}
	usage.Session, usage.Final = h.usage.Session, true
	h.finishedUsage = append(h.finishedUsage, usage)
	h.usageFile, h.usage = sessionFile{}, domain.HostedTokenUsage{}
}

// Retire the old path before another launch, including after an ambiguous start.
func (h *hostL3Supervisor) stopSession() error {
	if h.sessionPath == "" {
		return nil
	}
	// A replacement can adopt the live runtime and refresh this same path.
	if data, err := os.ReadFile(h.sessionPath); err == nil && string(data) != h.sessionAuthority() {
		return errors.New("hosted session authority changed")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	child := h.child
	if h.useTmux {
		sessions, err := hostedTmuxSessions(ctx, h.cfg.StateDir)
		if err != nil {
			return err
		}
		// A remembered process group can outlive the pane. Session IDs
		// are only valid on the tmux server that issued them.
		child.tmuxID = ""
		if i := slices.IndexFunc(sessions, h.ownsSession); i >= 0 {
			child = sessions[i]
		}
	}
	if h.cmd != nil {
		if err := stopHostedGroup(ctx, h.cmd.Process.Pid); err != nil {
			return err
		}
		select {
		case <-h.exited:
		case <-ctx.Done():
			return ctx.Err()
		}
		h.cmd = nil
	} else if child.tmuxID != "" || !h.useTmux && child.pid != 0 {
		if _, err := child.end(ctx); err != nil {
			return err
		}
	} else if child.pid != 0 && !processAlive(child.pid) {
		if err := stopHostedGroup(ctx, child.pid); err != nil {
			return err
		}
	}
	h.child = hostedSession{}
	h.finishUsage()
	if err := removeHostedAuthority(h.sessionPath); err != nil {
		return err
	}
	h.sessionPath = ""
	return nil
}

func (h *hostL3Supervisor) briefPath() string {
	return filepath.Join(h.cfg.StateDir, "l3-brief-"+string(h.spec.Member)+".json")
}

func (h *hostL3Supervisor) writeBrief(ctx context.Context) (string, error) {
	brief, briefPath := "", h.briefPath()
	if h.brief != nil {
		b, err := h.brief(ctx)
		if err != nil {
			return briefPath, fmt.Errorf("render l3 brief: %w", err)
		}
		brief = b
	}
	if err := os.MkdirAll(h.cfg.StateDir, 0o700); err != nil {
		return briefPath, fmt.Errorf("write l3 brief: %w", err)
	}
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		return briefPath, fmt.Errorf("write l3 brief: %w", err)
	}
	return briefPath, nil
}

// writeMissingBrief leaves the reason in the place of the brief, where the session looks first.
func (h *hostL3Supervisor) writeMissingBrief() error {
	data, err := json.Marshal(map[string]string{
		"brief_unavailable": h.briefError,
		"next":              "Ask for the brief yourself with `teuet l3 brief --json`. The host tries again and tells you when this file holds it.",
	})
	if err != nil {
		return err
	}
	return writePrivateFile(h.briefPath(), data)
}

// problemText is err as one short line without secrets, "" for none.
func problemText(err error) string {
	if err == nil {
		return ""
	}
	text, _ := domain.RedactText(err.Error())
	return domain.Clip(strings.Join(strings.Fields(text), " "), domain.ReasonMax)
}

func (h *hostL3Supervisor) problem() string {
	switch {
	case h.startError != "":
		return "no session is up: " + h.startError
	case h.outdated != "":
		return domain.Clip(domain.HostL3Deaf+": "+h.outdated, domain.ReasonMax)
	case h.briefError != "":
		return "the session has no brief: " + h.briefError
	case h.compactError != "":
		return h.compactError
	}
	return ""
}

func (h *hostL3Supervisor) start(ctx context.Context, rotating bool) (err error) {
	briefPath, err := h.writeBrief(ctx)
	if err != nil && rotating {
		return err // the session that is up knows more than a new one without a brief
	}
	defer func() { h.startError = problemText(err) }()
	if h.briefError = problemText(err); err != nil {
		if err := h.writeMissingBrief(); err != nil {
			return fmt.Errorf("write l3 brief: %w", err)
		}
	}
	if err := h.stopSession(); err != nil {
		return err
	}
	var adopted hostedSession
	if h.startedAt.IsZero() && h.launchOverride == nil {
		adopted, err = h.findSession(ctx)
		if err != nil {
			return err
		}
	}
	path := adopted.path
	if path == "" {
		file, err := os.CreateTemp(h.cfg.StateDir, hostedAuthorityPrefix+"*")
		if err != nil {
			return err
		}
		path = file.Name()
		if err := file.Close(); err != nil {
			_ = os.Remove(path)
			return err
		}
	}
	if err := writePrivateFile(path, []byte(h.sessionAuthority())); err != nil {
		if adopted.path == "" {
			_ = os.Remove(path)
		}
		return err
	}
	h.sessionPath = path
	defer func() {
		if err != nil {
			err = errors.Join(err, h.stopSession())
		}
	}()
	baselineVersion, baselineKnown := 0, true
	if h.journal != nil {
		if j, jerr := h.journal(ctx); jerr == nil {
			baselineVersion = j.Version
		} else {
			baselineKnown = false
		}
	}
	cmdline, resumed := h.commandLine(briefPath, rotating)
	resumedFirst := h.startedAt.IsZero() && adopted.path == "" && resumed
	name := tmuxWindowName(h.spec.Member)
	h.mu.Lock()
	h.lastCmdline = cmdline
	h.mu.Unlock()
	starting := h.now()
	if adopted.path != "" {
		h.mu.Lock()
		h.useTmux = adopted.tmuxID != ""
		h.mu.Unlock()
		h.child = adopted
	} else if h.launchOverride != nil {
		if err := h.launchOverride(ctx, cmdline); err != nil {
			return err
		}
	} else {
		useTmux := hasTmux()
		h.mu.Lock()
		h.useTmux = useTmux
		h.mu.Unlock()
		if useTmux {
			args := []string{"new-session", "-d", "-P", "-F", "#{pane_pid}", "-s", name}
			if h.spec.Dir != "" {
				args = append(args, "-c", h.spec.Dir)
			}
			args = append(args, "bash", "-lc", cmdline, ";", "set-option", "-t", "="+name+":", hostedTmuxOption, path)
			out, err := tmuxCommand(ctx, args...).Output()
			if err != nil {
				return fmt.Errorf("start tmux session %s: %w", name, err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
			if err != nil || pid <= 0 {
				return errors.New("tmux did not return the hosted pane's process ID")
			}
			h.child = hostedSession{pid: pid}
		} else {
			// A detached context: the session must outlive this one heartbeat-cycle call.
			cmd := exec.Command("bash", "-lc", cmdline)
			cmd.Dir = h.spec.Dir
			isolateHostedChild(cmd)
			if err := cmd.Start(); err != nil {
				return fmt.Errorf("start hosted l3 process: %w", err)
			}
			exited := make(chan struct{})
			h.exited, h.cmd = exited, cmd
			h.child = hostedSession{path: path, member: h.spec.Member, pid: cmd.Process.Pid}
			go func() {
				_ = cmd.Wait()
				close(exited)
			}()
		}
	}
	if rotating {
		h.pendingCompactLoaded = true
		h.clearPendingCompact()
		h.compactError = ""
	} else {
		h.loadPendingCompact()
		if h.pendingCompact != nil && baselineKnown && h.pendingCompact.Version < baselineVersion {
			h.clearPendingCompact()
		}
		if adopted.path == "" && h.launchOverride == nil {
			h.compactError = ""
		}
	}
	h.mu.Lock()
	h.startedAt = h.now()
	if h.hostingSince.IsZero() {
		h.hostingSince = starting
	}
	h.stable = false
	h.resumedFirst = resumedFirst
	h.attentionKind = ""
	h.payback = sessionPayback{}
	if h.pendingCompact != nil && baselineKnown && h.pendingCompact.Version == baselineVersion {
		h.invalidReadyVersion = max(h.invalidReadyVersion, baselineVersion-1)
	} else {
		h.invalidReadyVersion = max(h.invalidReadyVersion, baselineVersion)
	}
	h.readyVersion, h.readyCalls, h.readySeenIdle = 0, 0, false
	h.readyBaselineKnown = baselineKnown
	h.hardAsked = false
	h.hardWokenAt = time.Time{}
	h.mu.Unlock()
	_ = ClearL3Attention(h.cfg.StateDir, h.spec.Member)
	var record []byte
	if h.child.pid != 0 && !h.useTmux {
		record = []byte(strconv.Itoa(h.child.pid) + " " + filepath.Base(path))
	}
	if err := writePrivateFile(h.launchRecord(), record); err != nil {
		h.logError(fmt.Errorf("record l3 launch: %w", err))
	}
	return nil
}

func (h *hostL3Supervisor) sessionAuthority() string {
	return fmt.Sprintf("%d.%s", h.leaseEpoch, h.proof)
}

func (h *hostL3Supervisor) findSession(ctx context.Context) (hostedSession, error) {
	sessions, err := hostedTmuxSessions(ctx, h.cfg.StateDir)
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		return hostedSession{}, err
	}
	if i := slices.IndexFunc(sessions, func(s hostedSession) bool { return s.member == h.spec.Member }); i >= 0 {
		return sessions[i], nil
	}
	child, err := recordedHostedChild(h.cfg.StateDir, h.spec.Member)
	if err != nil {
		return hostedSession{}, err
	}
	if alive, err := child.childAlive(ctx); !alive {
		return hostedSession{}, err
	}
	return child, nil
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
	// The end of a manual lease moves with each renewal and makes no other error.
	same := strings.Join(slices.DeleteFunc(strings.Fields(msg), func(word string) bool {
		_, err := time.Parse(time.RFC3339, word)
		return err == nil
	}), " ")
	if same == h.lastErr {
		h.mu.Unlock()
		return
	}
	h.lastErr = same
	w := h.cfg.Stderr
	h.mu.Unlock()
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, "teuet node run: host-l3 %s: %s\n", h.spec.Member, msg)
}

// sampleAttention reads the hosted session's current attention signal without ever typing
// into or injecting input to the session (SPEC §7.8): first an injected probe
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
	if !useTmux {
		return ""
	}
	out, err := capturePane(ctx, "="+tmuxWindowName(h.spec.Member)+":")
	if err != nil {
		return ""
	}
	if hostedStartupPrompt(out) {
		return domain.L3AttentionAwaitingInput
	}
	if h.spec.Runtime == "claude" {
		return ""
	}
	return ClassifyPaneTailAttention(strings.Split(out, "\n"))
}

// sendWake sends a message to the session and holds news back until the session has taken it.
func (h *hostL3Supervisor) sendWake(ctx context.Context, message string) error {
	h.quietUntil = h.now() // A failed delivery may still have reached the pane.
	if err := h.deliverWake(ctx, message); err != nil {
		return err
	}
	if message != compactCommand {
		h.expireReady()
	}
	h.idleSince, h.quietUntil = time.Time{}, h.now()
	if message == compactCommand {
		h.quietUntil = h.quietUntil.Add(kernel.HostL3CompactFallbackDelay)
	}
	return nil
}

const (
	wakePollInterval  = 50 * time.Millisecond
	wakeClearWait     = 50 * time.Millisecond
	wakePasteWait     = 2 * time.Second
	wakePasteSettle   = 150 * time.Millisecond
	wakeEnterWait     = 600 * time.Millisecond
	wakeEnterAttempts = 3
)

func (h *hostL3Supervisor) deliverWake(ctx context.Context, message string) error {
	if h.wakeOverride != nil {
		return h.wakeOverride(ctx, message)
	}
	if wake := h.spec.WakeCommand; len(wake) > 0 {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		args := append(append([]string(nil), wake[1:]...), message)
		cmd := exec.CommandContext(ctx, wake[0], args...)
		cmd.Dir = h.spec.Dir
		cmd.Env = append(cmd.Environ(), "TEUET_HOST_L3_MEMBER="+string(h.spec.Member), "TEUET_L3_SESSION="+h.sessionPath)
		return cmd.Run()
	}
	h.mu.Lock()
	useTmux := h.useTmux
	h.mu.Unlock()
	if !useTmux {
		return fmt.Errorf("a wake requires a tmux session")
	}
	name := "=" + tmuxWindowName(h.spec.Member) + ":"
	if err := tmuxCommand(ctx, "send-keys", "-t", name, "C-u").Run(); err != nil {
		return fmt.Errorf("send wake: %w", err)
	}
	if err := sleepCtx(ctx, wakeClearWait); err != nil {
		return fmt.Errorf("send wake: %w", err)
	}
	before, err := capturePane(ctx, name)
	if err != nil {
		return fmt.Errorf("send wake: %w", err)
	}
	buf := "teuet-wake-" + string(h.spec.Member)
	load := tmuxCommand(ctx, "load-buffer", "-b", buf, "-")
	load.Stdin = strings.NewReader(message)
	if err := load.Run(); err != nil {
		return fmt.Errorf("send wake: load buffer: %w", err)
	}
	if err := tmuxCommand(ctx, "paste-buffer", "-d", "-p", "-b", buf, "-t", name).Run(); err != nil {
		_ = tmuxCommand(context.Background(), "delete-buffer", "-b", buf).Run()
		return fmt.Errorf("send wake: paste buffer: %w", err)
	}
	pasted, err := waitPanePasted(ctx, name, before)
	if err != nil {
		return fmt.Errorf("send wake: %w", err)
	}
	mark, ok := findPastedInput(before, pasted, message)
	if !ok {
		return fmt.Errorf("send wake: pasted text did not appear in pane")
	}
	for range wakeEnterAttempts {
		if err := tmuxCommand(ctx, "send-keys", "-t", name, "Enter").Run(); err != nil {
			return fmt.Errorf("send wake: %w", err)
		}
		cleared, err := waitInputCleared(ctx, name, mark)
		if err != nil {
			return fmt.Errorf("send wake: %w", err)
		}
		if cleared {
			return nil
		}
	}
	return fmt.Errorf("send wake: message stayed in input line")
}

type paneInputMark struct {
	line       string
	fromBottom int
}

func capturePane(ctx context.Context, target string) (string, error) {
	out, err := tmuxCommand(ctx, "capture-pane", "-p", "-t", target).Output()
	return string(out), err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func waitPanePasted(ctx context.Context, target, before string) (string, error) {
	deadline := time.Now().Add(wakePasteWait)
	last, changed := before, false
	var stableSince time.Time
	for {
		if err := sleepCtx(ctx, wakePollInterval); err != nil {
			return "", err
		}
		cur, err := capturePane(ctx, target)
		if err != nil {
			return "", err
		}
		now := time.Now()
		if cur != last {
			last, changed, stableSince = cur, true, now
		} else if changed && now.Sub(stableSince) >= wakePasteSettle {
			return cur, nil
		}
		if now.After(deadline) {
			return cur, nil
		}
	}
}

func waitInputCleared(ctx context.Context, target string, mark paneInputMark) (bool, error) {
	deadline := time.Now().Add(wakeEnterWait)
	for {
		if err := sleepCtx(ctx, wakePollInterval); err != nil {
			return false, err
		}
		cur, err := capturePane(ctx, target)
		if err != nil {
			return false, err
		}
		if !inputStillPresent(cur, mark) {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
	}
}

func paneNonEmptyLines(pane string) []string {
	var out []string
	for line := range strings.SplitSeq(pane, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func lineFromBottom(lines []string, fromBottom int) string {
	idx := len(lines) - 1 - fromBottom
	if idx < 0 || idx >= len(lines) {
		return ""
	}
	return lines[idx]
}

const pastedTextMarker = "[Pasted text"

func wakeSnippets(message string) []string {
	out := []string{pastedTextMarker}
	for line := range strings.SplitSeq(message, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > 24 {
			line = string(r[:24])
		}
		out = append(out, line)
	}
	return out
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// findPastedInput locates the pasted message in the pane after paste-buffer so the host can
// check whether Enter submitted it without mistaking scrollback or status-bar lines for input.
func findPastedInput(before, pasted, message string) (paneInputMark, bool) {
	bLines := paneNonEmptyLines(before)
	pLines := paneNonEmptyLines(pasted)
	if len(pLines) == 0 {
		return paneInputMark{}, false
	}
	same := pasted == before
	snippets := wakeSnippets(message)
	for i := len(pLines) - 1; i >= 0; i-- {
		fromBottom := len(pLines) - 1 - i
		if !same && lineFromBottom(bLines, fromBottom) == pLines[i] {
			continue
		}
		if containsAny(pLines[i], snippets) {
			return paneInputMark{line: pLines[i], fromBottom: fromBottom}, true
		}
	}
	if same {
		return paneInputMark{}, false
	}
	for i := len(pLines) - 1; i >= 0; i-- {
		fromBottom := len(pLines) - 1 - i
		if lineFromBottom(bLines, fromBottom) != pLines[i] {
			return paneInputMark{line: pLines[i], fromBottom: fromBottom}, true
		}
	}
	return paneInputMark{}, false
}

func inputStillPresent(pane string, mark paneInputMark) bool {
	cur := lineFromBottom(paneNonEmptyLines(pane), mark.fromBottom)
	if cur == mark.line {
		return true
	}
	return strings.Contains(mark.line, pastedTextMarker) && strings.Contains(cur, pastedTextMarker)
}

// rotateFresh starts a fresh session carrying the latest brief and journal.
func (h *hostL3Supervisor) rotateFresh(ctx context.Context) error {
	return h.start(ctx, true)
}

// ensureCacheRatio retries until the prices needed for payback are available.
func (h *hostL3Supervisor) ensureCacheRatio(ctx context.Context) {
	missingDefault := h.cacheRatio == nil || *h.cacheRatio <= 0
	missing1h := h.payback.rewritten1h > 0 && (h.cacheRatio1h == nil || *h.cacheRatio1h <= 0)
	if h.loadCacheRatio == nil || (!missingDefault && !missing1h) {
		return
	}
	r, r1h := h.loadCacheRatio(ctx, h.usageFile.vendor)
	if r != nil && *r > 0 {
		h.cacheRatio = r
	}
	if r1h != nil && *r1h > 0 {
		h.cacheRatio1h = r1h
	}
}

// contextPays reports whether compacting now pays based on excess cached reads since the last
// compaction and the vendor adapter's cache write-to-read cost ratios (SPEC §7.8).
func (h *hostL3Supervisor) contextPays() (bool, string) {
	if h.cacheRatio == nil || *h.cacheRatio <= 0 {
		return false, "cache_ratio_unavailable"
	}
	if !h.payback.known || h.payback.rewritten+h.payback.rewritten1h <= 0 {
		return false, "cache_usage_unavailable"
	}
	var cost float64
	if h.payback.rewritten > 0 {
		cost += float64(h.payback.rewritten) * (*h.cacheRatio)
	}
	if h.payback.rewritten1h > 0 {
		if h.cacheRatio1h == nil || *h.cacheRatio1h <= 0 {
			return false, "cache_ratio_unavailable"
		}
		cost += float64(h.payback.rewritten1h) * (*h.cacheRatio1h)
	}
	return float64(h.payback.excessRead) >= cost, ""
}

func (h *hostL3Supervisor) expireReady() {
	if h.readyVersion > 0 {
		h.invalidReadyVersion = max(h.invalidReadyVersion, h.readyVersion)
		h.readyVersion = 0
		h.readyCalls = 0
		h.readySeenIdle = false
	}
}

// wakeAfterCompaction tells the session once per compaction, whoever started it, to read the
// refreshed brief and go on. The file keeps the last one told for a restarted host.
func (h *hostL3Supervisor) wakeAfterCompaction(ctx context.Context) error {
	if h.boundary == "" || h.deferRecovery || h.spec.ContextPolicy == HostL3ContextOff {
		return nil
	}
	record := filepath.Join(h.cfg.StateDir, "l3-compacted-"+string(h.spec.Member))
	told, err := os.ReadFile(record)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if string(told) == h.boundary {
		return nil
	}
	briefPath, err := h.writeBrief(ctx)
	if err != nil {
		return err
	}
	if err := h.sendWake(ctx, fmt.Sprintf(compactRecoveryMessage, briefPath)); err != nil {
		return err
	}
	return writePrivateFile(record, []byte(h.boundary))
}

func (h *hostL3Supervisor) observeJournal(journal domain.L3Journal, idle bool) bool {
	if !h.readyBaselineKnown {
		h.invalidReadyVersion = max(h.invalidReadyVersion, journal.Version)
		h.readyBaselineKnown = true
	}
	if journal.Ready && !journal.CreatedAt.IsZero() && !h.payback.lastWorkAt.IsZero() && h.payback.lastWorkAt.After(journal.CreatedAt) {
		h.invalidReadyVersion = max(h.invalidReadyVersion, journal.Version)
	}
	safe := journal.Ready && journal.Version > h.invalidReadyVersion
	if safe {
		if h.readyVersion != journal.Version {
			h.readyVersion = journal.Version
			h.readyCalls = h.payback.calls
			h.readySeenIdle = idle
		} else if idle {
			h.readySeenIdle = true
		}
	} else {
		h.expireReady()
	}
	return safe
}

// pendingCompaction tracks an in-flight /compact request until the session's own record shows
// a compaction boundary, new work supersedes it, or two tries pass without compaction (SPEC §7.8).
type pendingCompaction struct {
	Version    int       `json:"version"`
	Boundary   string    `json:"boundary,omitempty"`
	Session    string    `json:"session,omitempty"`
	Attempts   int       `json:"attempts"`
	Calls      int       `json:"calls"`
	LastWorkAt time.Time `json:"last_work_at,omitzero"`
	IdleSince  time.Time `json:"idle_since,omitzero"`
}

func (h *hostL3Supervisor) compactPath() string {
	if h.cfg.StateDir == "" || h.spec.Member == "" {
		return ""
	}
	return filepath.Join(h.cfg.StateDir, "l3-compact-"+string(h.spec.Member)+".json")
}

func (h *hostL3Supervisor) loadPendingCompact() {
	if h.pendingCompactLoaded {
		return
	}
	h.pendingCompactLoaded = true
	data, err := os.ReadFile(h.compactPath())
	if err != nil {
		return
	}
	var p pendingCompaction
	if json.Unmarshal(data, &p) == nil && p.Version > 0 && p.Attempts > 0 {
		h.pendingCompact = &p
	}
}

func (h *hostL3Supervisor) savePendingCompact() {
	path := h.compactPath()
	if path == "" || h.pendingCompact == nil {
		return
	}
	data, err := json.Marshal(h.pendingCompact)
	if err == nil {
		err = writePrivateFile(path, data)
	}
	if err != nil {
		h.logError(fmt.Errorf("record pending compaction: %w", err))
	}
}

func (h *hostL3Supervisor) clearPendingCompact() {
	h.pendingCompact = nil
	if path := h.compactPath(); path != "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			h.logError(fmt.Errorf("clear pending compaction: %w", err))
		}
	}
}

func (h *hostL3Supervisor) endPendingCompact(compacted bool) {
	if p := h.pendingCompact; p != nil {
		h.invalidReadyVersion = max(h.invalidReadyVersion, p.Version)
		h.readyBaselineKnown = true
	}
	h.readyVersion, h.readyCalls, h.readySeenIdle = 0, 0, false
	if compacted {
		h.hardAsked, h.hardWokenAt, h.compactError = false, time.Time{}, ""
	}
	h.clearPendingCompact()
}

func (h *hostL3Supervisor) giveUpPendingCompact(p *pendingCompaction) {
	msg := fmt.Sprintf("compaction did not happen for journal v%d after two tries", p.Version)
	h.compactError = msg
	h.endPendingCompact(false)
	h.logError(errors.New(msg))
}

func (h *hostL3Supervisor) reconcilePendingCompact() bool {
	p := h.pendingCompact
	if p == nil {
		return false
	}
	if h.spec.ContextPolicy == HostL3ContextOff ||
		(p.Session != "" && h.usage.Session != "" && h.usage.Session != p.Session) {
		h.endPendingCompact(false)
		return false
	}
	if h.boundary != "" && h.boundary != p.Boundary {
		h.endPendingCompact(true)
		return true
	}
	return false
}

func (h *hostL3Supervisor) tendPendingCompact(ctx context.Context, idle bool) (bool, error) {
	p := h.pendingCompact
	if !idle {
		if !p.IdleSince.IsZero() {
			p.IdleSince = time.Time{}
			h.savePendingCompact()
		}
		if journal, err := h.journal(ctx); err == nil && (!journal.Ready || journal.Version != p.Version) {
			h.endPendingCompact(false)
			return false, nil
		}
		return true, nil
	}
	now := h.now()
	if p.IdleSince.IsZero() {
		p.IdleSince = now
		h.savePendingCompact()
	}
	waited := now.Sub(p.IdleSince) >= kernel.HostL3CompactFallbackDelay
	journal, err := h.journal(ctx)
	if err != nil {
		if waited {
			h.giveUpPendingCompact(p)
		}
		return true, fmt.Errorf("read hosted journal: %w", err)
	}
	if !journal.Ready || journal.Version != p.Version || h.payback.calls > p.Calls || h.payback.lastWorkAt.After(p.LastWorkAt) {
		h.endPendingCompact(false)
		return false, nil
	}
	if !waited {
		return true, nil
	}
	pct2, idle2, _ := h.probe(ctx)
	if h.reconcilePendingCompact() {
		return true, nil
	}
	if !idle2 {
		p.IdleSince = time.Time{}
		h.savePendingCompact()
		return true, nil
	}
	if h.payback.calls > p.Calls || h.payback.lastWorkAt.After(p.LastWorkAt) {
		h.endPendingCompact(false)
		return false, nil
	}
	if p.Attempts >= 2 {
		h.giveUpPendingCompact(p)
		return true, nil
	}
	if err := h.sendWake(ctx, compactCommand); err != nil {
		return true, err
	}
	p.Attempts++
	p.IdleSince = h.now()
	h.savePendingCompact()
	if h.nearlyFull(pct2) {
		h.hardWokenAt = p.IdleSince
	}
	return true, nil
}

// nearlyFull reports whether a known reading has reached the threshold for the session's window.
func (h *hostL3Supervisor) nearlyFull(pct *float64) bool {
	return pct != nil && *pct <= kernel.HostL3NearlyFullPct(h.contextWindow)
}

// shouldRotate applies the configured context policy to a live session (SPEC §7.8): compact or
// rotate only when the supervisor saved a ready journal for this idle window AND compacting pays,
// or after a new ready save following the nearly-full warning.
func (h *hostL3Supervisor) shouldRotate(ctx context.Context, pct *float64, idle bool) (bool, error) {
	policy := h.spec.ContextPolicy
	if policy == HostL3ContextOff {
		return false, nil
	}
	h.loadPendingCompact()
	h.reconcilePendingCompact()
	if h.pendingCompact == nil && h.readyVersion > 0 && ((h.readySeenIdle && !idle) || h.payback.calls > h.readyCalls) {
		h.expireReady()
	}
	hard := h.nearlyFull(pct)
	if pct != nil && !hard {
		h.hardAsked = false
		h.hardWokenAt = time.Time{}
	}
	pays, _ := h.contextPays()
	if hard && idle && !h.hardWokenAt.IsZero() {
		return h.now().Sub(h.hardWokenAt) >= kernel.HostL3CompactFallbackDelay, nil
	}
	if h.journal == nil {
		if h.pendingCompact != nil {
			h.endPendingCompact(false)
		}
		return false, nil
	}
	if h.pendingCompact != nil {
		handled, err := h.tendPendingCompact(ctx, idle)
		if handled || err != nil {
			return false, err
		}
	}
	if !idle {
		if hard && !h.hardAsked {
			journal, err := h.journal(ctx)
			if err != nil {
				return false, fmt.Errorf("read hosted journal: %w", err)
			}
			if err := h.sendWake(ctx, contextNearlyFullMessage); err != nil {
				return false, err
			}
			h.hardAsked = true
			h.invalidReadyVersion = max(h.invalidReadyVersion, journal.Version)
			return false, nil
		}
		if journal, err := h.journal(ctx); err == nil {
			h.observeJournal(journal, false)
		}
		return false, nil
	}
	journal, err := h.journal(ctx)
	if err != nil {
		return false, fmt.Errorf("read hosted journal: %w", err)
	}
	safe := h.observeJournal(journal, true)
	if hard && !h.hardAsked && !(pays && safe) {
		if err := h.sendWake(ctx, contextNearlyFullMessage); err != nil {
			return false, err
		}
		h.hardAsked = true
		h.invalidReadyVersion = max(h.invalidReadyVersion, journal.Version)
		return false, nil
	}
	if !safe || (!pays && !(hard && h.hardAsked)) {
		return false, nil
	}
	pct2, idle2, _ := h.probe(ctx)
	if !idle2 || (h.readyVersion > 0 && h.payback.calls > h.readyCalls) ||
		(!journal.CreatedAt.IsZero() && !h.payback.lastWorkAt.IsZero() && h.payback.lastWorkAt.After(journal.CreatedAt)) {
		h.expireReady()
		return false, nil
	}
	pays2, _ := h.contextPays()
	hard2 := h.nearlyFull(pct2)
	if !pays2 && !(hard2 && h.hardAsked) {
		return false, nil
	}
	if policy == HostL3ContextRotate {
		h.invalidReadyVersion = max(h.invalidReadyVersion, journal.Version)
		h.readyVersion, h.readyCalls, h.readySeenIdle = 0, 0, false
		return true, nil
	}
	if err := h.sendWake(ctx, compactCommand); err != nil {
		return false, err
	}
	now := h.now()
	h.compactError = ""
	lastWork := h.payback.lastWorkAt
	if journal.CreatedAt.After(lastWork) {
		lastWork = journal.CreatedAt
	}
	h.pendingCompact = &pendingCompaction{
		Version:    journal.Version,
		Boundary:   h.boundary,
		Session:    h.usage.Session,
		Attempts:   1,
		Calls:      h.payback.calls,
		LastWorkAt: lastWork,
		IdleSince:  now,
	}
	h.savePendingCompact()
	if hard2 {
		h.hardWokenAt = now
	}
	return false, nil
}

// tick renews the lease, keeps the session running, and applies the context policy
// to each live probe reading. The next heartbeat reports restarts and rotations.
func (h *hostL3Supervisor) tick(ctx context.Context) (restartAttempted, restartOK, rotated bool, err error) {
	h.inTick, h.tickProcs, h.tickProcsValid = true, nil, false
	defer func() {
		h.inTick, h.tickProcs, h.tickProcsValid = false, nil, false
	}()
	if h.stopErr != nil {
		return false, false, false, nil
	}
	if strings.ContainsAny(string(h.spec.Member), ".:") {
		return false, false, false, fmt.Errorf("hosted L3 member %q cannot contain tmux target separators '.' or ':'", h.spec.Member)
	}
	if err := h.acquireLease(ctx); err != nil {
		if h.leaseEpoch == 0 && (errors.Is(err, kernel.ErrStaleEpoch) || errors.Is(err, kernel.ErrHostL3LeaseHeld)) {
			h.instance = "" // Observe the current selection before the next pull.
		}
		if h.leaseEpoch > 0 && (errors.Is(err, kernel.ErrStaleEpoch) || errors.Is(err, kernel.ErrHostL3LeaseHeld) || errors.Is(err, kernel.ErrForbidden)) {
			// Keep the session's epoch for reporting its final usage.
			if h.cancelWait != nil {
				h.cancelWait()
			}
			if h.startedAt.IsZero() {
				// The lease ended before this process adopted the session it continues.
				session, findErr := h.findSession(ctx)
				err = errors.Join(err, findErr)
				h.child, h.sessionPath, h.useTmux = session, session.path, session.tmuxID != ""
			}
			stopErr := h.stopSession()
			if stopErr == nil && len(h.cfg.Runtimes) == 0 && !errors.Is(err, kernel.ErrForbidden) {
				if errors.Is(err, kernel.ErrStaleEpoch) {
					err = fmt.Errorf("the selection or its holder changed, so the session ended and the host registers again: %w", err)
				}
				// Keep the old grant for final usage until the heartbeat succeeds.
				h.instance, h.stopErr = "", err
				h.mu.Lock()
				h.startedAt, h.nextRestartAt, h.restartCount = time.Time{}, time.Time{}, 0
				h.proof = rand.Text() + rand.Text()
				h.mu.Unlock()
				return false, false, false, err
			}
			h.stopErr = fmt.Errorf("hosting stopped: %w", errors.Join(err, stopErr))
			return false, false, false, h.stopErr
		}
		return false, false, false, err
	}
	if h.startedAt.IsZero() {
		return false, false, false, h.start(ctx, false)
	}
	now := h.now()
	if now.Before(h.nextRestartAt) {
		return false, false, false, nil
	}
	waiting := !h.nextRestartAt.IsZero()
	live, err := h.alive(ctx)
	if err != nil {
		return false, false, false, err
	}
	if !waiting && live {
		if now.Sub(h.startedAt) >= 10*time.Minute {
			h.stable = true
			h.restartCount = 0
		}
		var reason string
		var pct *float64
		var idle bool
		if h.probe != nil {
			pct, idle, reason = h.probe(ctx)
		}
		staleErr := h.dropStaleAttention()
		att := h.sampleAttention(ctx)
		if h.probe != nil {
			if att == "" {
				att = h.sessionAttention
			}
			h.loadPendingCompact()
			h.reconcilePendingCompact()
			h.ensureCacheRatio(ctx)
			_, payReason := h.contextPays()
			h.mu.Lock()
			h.lastContextLeftPct, h.lastContextUnavailableReason = pct, cmp.Or(reason, payReason)
			h.mu.Unlock()
			if att == "" {
				wakeErr := h.wakeAfterCompaction(ctx)
				var rotate bool
				rotate, err = h.shouldRotate(ctx, pct, idle)
				err = errors.Join(wakeErr, err)
				if rotate {
					startErr := h.rotateFresh(ctx)
					return false, false, startErr == nil, startErr
				}
			}
		}
		if att == "" && h.spec.Runtime == "claude" && now.Sub(h.startedAt) >= 2*time.Minute {
			switch reason {
			case "session_registration_unavailable", "transcript_unavailable":
				att = domain.L3AttentionAwaitingInput
			}
		}
		h.mu.Lock()
		h.attentionKind = att
		h.mu.Unlock()
		return false, false, false, errors.Join(staleErr, err, h.tendNews(ctx))
	}
	h.attentionKind = ""
	if h.stable || waiting || h.retryFresh() {
		h.nextRestartAt = time.Time{}
		err = h.start(ctx, false)
		if err == nil {
			live, err = h.alive(ctx)
			if live || err != nil {
				return !waiting && live, !waiting && live, false, err
			}
		}
	}
	err = errors.Join(err, h.stopSession())
	h.startError = cmp.Or(problemText(err), "the session ended soon after it was started")
	h.restartCount++
	h.nextRestartAt = h.now().Add(kernel.HostL3Backoff(h.restartCount))
	return true, false, false, err
}

// A launch record can outlive the conversation. Try a fresh launch once
// before counting a failed default resume that never registered a session.
func (h *hostL3Supervisor) retryFresh() bool {
	return h.resumedFirst && !h.stable && h.spec.ResumeArgs == nil && h.usage.Session == ""
}

// report builds this heartbeat's HostedL3Report for the node's ordinary Heartbeat call
// (SPEC §7.8, requirements 1-2): session id,
// whether the node observed it exited, the last restart attempt's outcome, if any, and
// whether this heartbeat's action was a context rotation rather than a crash restart.
func (h *hostL3Supervisor) report(restartAttempted, restartOK, rotated bool) domain.HostedL3Report {
	h.mu.Lock()
	epoch, attention := h.leaseEpoch, h.attentionKind
	pct, reason := h.lastContextLeftPct, h.lastContextUnavailableReason
	h.mu.Unlock()
	// L0 clears the streak on any healthy report. Keep reporting unavailable
	// during backoff and until the replacement has stayed up for ten minutes.
	recovering := h.restartCount > 0
	usage := append([]domain.HostedTokenUsage{}, h.finishedUsage...)
	if h.stopErr != nil {
		if len(usage) == 0 {
			return domain.HostedL3Report{}
		}
		return domain.HostedL3Report{MemberID: h.spec.Member, Epoch: epoch, Usage: usage}
	}
	if h.usage.Session != "" {
		usage = append(usage, h.usage)
	}
	// The runtime registration identifies the session even without token counts.
	live, err := h.alive(context.Background())
	return domain.HostedL3Report{
		Usage: usage, MemberID: h.spec.Member, Epoch: epoch, SessionID: h.usage.Session,
		Exited:           recovering || err == nil && !live && !h.retryFresh(),
		RestartAttempted: restartAttempted, RestartOK: restartOK, Rotated: rotated && !recovering,
		AttentionKind: attention, ContextLeftPct: pct, ContextUnavailableReason: reason,
		Problem: h.problem(),
	}
}
