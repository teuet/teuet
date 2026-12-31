package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const (
	sessionIdle = "idle"
	sessionBusy = "busy"
)

// sessionPayback holds the cache-read payback accounting since the last compaction (SPEC §7.8).
type sessionPayback struct {
	known       bool
	base        int64
	rewritten   int64
	rewritten1h int64
	excessRead  int64
	calls       int
	lastWorkAt  time.Time
}

type sessionReading struct {
	tokens, window           int
	reason, boundary, status string
	idle, deferRecovery      bool
	attention                domain.L3AttentionKind
	usage                    domain.HostedTokenUsage
	startedAt                time.Time
	payback                  sessionPayback
	file                     sessionFile
}

type sessionFile struct {
	path, vendor string
	read         func(string) sessionReading
}

func unavailableSession(id, reason string) sessionReading {
	return sessionReading{reason: reason, usage: domain.HostedTokenUsage{Session: id, Unavailable: reason}}
}

func (r sessionReading) contextLeft(window int) (*float64, string) {
	if window <= 0 {
		window = r.window
	}
	if window <= 0 {
		return nil, "context_window_undeclared"
	}
	if r.reason != "" {
		return nil, r.reason
	}
	pct := max(0, 100*(1-float64(r.tokens)/float64(window)))
	return &pct, ""
}

// Only files held open by the pane or its descendants identify a live session.
func paneSessionFiles(pids []int) (rollouts, locks map[string]bool) {
	rollouts, locks = map[string]bool{}, map[string]bool{}
	for _, pid := range pids {
		dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		fds, _ := os.ReadDir(dir)
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil || !filepath.IsAbs(target) {
				continue
			}
			if isCodexRollout(target) {
				rollouts[target] = true
			} else if isAgyPresence(target) {
				locks[target] = true
			}
		}
	}
	return rollouts, locks
}

// Detect the session from the pane processes independently of the launcher name.
func readHostedSession(pids []int) sessionReading {
	if len(pids) == 0 {
		return unavailableSession("", "pane_process_unavailable")
	}
	if home, err := os.UserHomeDir(); err == nil {
		root := filepath.Join(home, ".claude")
		if session, ok := claudeSession(root, pids); ok {
			return readHostedClaude(root, session, pids)
		}
	}
	rollouts, locks := paneSessionFiles(pids)
	if len(locks) > 0 {
		if len(locks) != 1 || len(rollouts) != 0 {
			return unavailableSession("", "session_registration_unavailable")
		}
		for lock := range locks {
			return readHostedAgy(lock)
		}
	}
	if len(rollouts) > 0 {
		path := codexRolloutPath(rollouts)
		if path == "" {
			return unavailableSession("", "rollout_unavailable")
		}
		r := readCodexRollout(path)
		r.file = sessionFile{path, "codex", readCodexRollout}
		return r
	}
	r := unavailableSession("", "session_registration_unavailable")
	if slices.ContainsFunc(pids, runsL3Wait) {
		r.status = sessionIdle
	}
	return r
}

func (r *sessionReading) compacted(boundary string) {
	r.boundary = boundary
	r.tokens, r.reason = 0, "compacted_usage_unavailable"
	r.payback = sessionPayback{calls: r.payback.calls, lastWorkAt: r.payback.lastWorkAt}
}

// Codex and agy use the first uncached input as rewrite cost and the first
// post-compaction call as the baseline for subsequent cached reads.
func (r *sessionReading) applyCall(tokens *int64, parts domain.TokenParts, firstCall bool) {
	r.payback.calls++
	if tokens == nil || *tokens <= 0 {
		r.tokens, r.reason = 0, "context_unavailable"
		r.payback.known = false
		return
	}
	r.tokens, r.reason = int(*tokens), ""
	if uncached := parts.Uncached(); firstCall && uncached != nil {
		r.payback.rewritten = *uncached
		r.payback.base = *uncached
		if r.boundary != "" {
			r.payback.base = *tokens
		}
		r.payback.known = true
	}
	if parts.CacheRead == nil || *parts.CacheRead < 0 {
		r.payback.known = false
	} else if r.payback.known {
		r.payback.excessRead += max(0, *parts.CacheRead-r.payback.base)
	}
}

func readHostedClaude(root string, session claudeSessionRegistration, pids []int) sessionReading {
	escape := strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`)
	matches, err := filepath.Glob(filepath.Join(escape.Replace(root), "projects", "*", escape.Replace(session.SessionID)+".jsonl"))
	r := unavailableSession(session.SessionID, "transcript_unavailable")
	waiting := slices.ContainsFunc(pids, runsL3Wait)
	if err == nil && len(matches) == 1 {
		r = readClaudeTranscript(matches[0])
		r.file = sessionFile{matches[0], "claude", readClaudeTranscript}
		r.usage.Session = session.SessionID
		r.idle = session.Status == sessionIdle || waiting
	}
	r.status = session.Status
	if r.status == "" && waiting {
		r.status = sessionIdle
	}
	return r
}

func hostedContextProbe(spec HostL3Spec, processes func(context.Context) []int, observe ...func(sessionReading)) hostL3ContextProbe {
	return func(ctx context.Context) (*float64, bool, string) {
		r := readHostedSession(processes(ctx))
		for _, report := range observe {
			report(r)
		}
		pct, reason := r.contextLeft(spec.ContextWindow)
		return pct, r.idle, reason
	}
}
