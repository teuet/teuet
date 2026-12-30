package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	if path, found := codexRolloutPath(pids); found {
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
