package nodeagent

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func isCodexRollout(path string) bool {
	name := filepath.Base(path)
	return strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl")
}

// Only consider rollouts actually held open by pane processes. When several are
// open, one must declare the CLI source and the others must declare subagent sources.
func codexRolloutPath(pids []int) (path string, found bool) {
	paths := map[string]bool{}
	for _, pid := range pids {
		dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		fds, _ := os.ReadDir(dir)
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err == nil && filepath.IsAbs(target) && isCodexRollout(target) {
				paths[target] = true
			}
		}
	}
	var root string
	for path := range paths {
		cli, subagent := codexRolloutSource(path)
		switch {
		case subagent:
			continue
		case root != "" || (!cli && len(paths) > 1):
			return "", true
		default:
			root = path
		}
	}
	return root, len(paths) > 0
}

func codexRolloutSource(path string) (cli, subagent bool) {
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	var row struct {
		Type    string
		Payload struct {
			Source json.RawMessage
		}
	}
	if json.NewDecoder(f).Decode(&row) != nil || row.Type != "session_meta" {
		return false, false
	}
	var source map[string]json.RawMessage
	_ = json.Unmarshal(row.Payload.Source, &source)
	return string(row.Payload.Source) == `"cli"`, len(source["subagent"]) > 0
}

type codexRolloutUsage struct {
	Input      *int64 `json:"input_tokens"`
	CacheWrite *int64 `json:"cache_write_input_tokens"`
	CacheRead  *int64 `json:"cached_input_tokens"`
	Output     *int64 `json:"output_tokens"`
	Tokens     *int64 `json:"total_tokens"`
}

func (u codexRolloutUsage) parts() domain.TokenParts {
	return domain.CachedInputParts(u.Input, u.CacheWrite, u.CacheRead, u.Output)
}

func readCodexRollout(path string) sessionReading {
	r := unavailableSession("", "transcript_unavailable")
	f, err := os.Open(path)
	if err != nil {
		return r
	}
	defer f.Close()
	r.reason = "context_unavailable"
	var model, turn string
	var previousTotal *int64
	firstCall := true
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for line := 1; scanner.Scan(); line++ {
		var row struct {
			Type      string
			Timestamp string
			Payload   struct {
				ID, Model, Type, Timestamp string
				TurnID                     string `json:"turn_id"`
				Info                       *struct {
					Total  codexRolloutUsage `json:"total_token_usage"`
					Last   codexRolloutUsage `json:"last_token_usage"`
					Window int               `json:"model_context_window"`
				}
			}
		}
		if json.Unmarshal(scanner.Bytes(), &row) != nil {
			continue
		}
		p := row.Payload
		switch {
		case row.Type == "session_meta":
			if r.usage.Session == "" {
				started := p.Timestamp
				if started == "" {
					started = row.Timestamp
				}
				r.startedAt, _ = time.Parse(time.RFC3339Nano, started)
			}
			r.usage.Session = p.ID
		case row.Type == "turn_context":
			model = p.Model
		case row.Type == "compacted":
			r.boundary = filepath.Base(path) + ":" + strconv.Itoa(line)
			r.tokens, r.reason = 0, "compacted_usage_unavailable"
			r.payback.known, r.payback.base, r.payback.rewritten, r.payback.excessRead = false, 0, 0, 0
			firstCall = true
		case row.Type == "event_msg":
			switch p.Type {
			case "task_started":
				turn, r.status = p.TurnID, sessionBusy
				if at, err := time.Parse(time.RFC3339Nano, row.Timestamp); err == nil && at.After(r.payback.lastWorkAt) {
					r.payback.lastWorkAt = at
				}
			case "task_complete", "turn_aborted":
				if turn == "" || p.TurnID == "" || p.TurnID == turn {
					turn, r.status = "", sessionIdle
				}
			case "token_count":
				if p.Info == nil {
					continue
				}
				if p.Info.Window > 0 {
					r.window = p.Info.Window
				}
				total := p.Info.Total
				advanced := total.Tokens != nil && *total.Tokens >= 0 && (r.usage.Tokens == nil || *total.Tokens > *r.usage.Tokens)
				if advanced {
					r.usage.Model, r.usage.Tokens = model, total.Tokens
					r.usage.TokenParts, r.usage.Unavailable = total.parts(), ""
				}
				duplicate := total.Tokens != nil && previousTotal != nil && *total.Tokens == *previousTotal
				if total.Tokens != nil {
					previousTotal = total.Tokens
				}
				if duplicate {
					continue
				}
				last := p.Info.Last
				if advanced || last.Tokens != nil && *last.Tokens > 0 {
					r.applyCodexCall(last, firstCall)
					firstCall = false
				}
			}
		}
	}
	if scanner.Err() != nil {
		return unavailableSession(r.usage.Session, "transcript_unavailable")
	}
	r.idle = r.status == sessionIdle
	r.deferRecovery = !r.idle
	return r
}

// applyCodexCall only receives new calls. Repeated cumulative snapshots can
// describe the context reset itself, before any model call used the new context.
func (r *sessionReading) applyCodexCall(last codexRolloutUsage, firstCall bool) {
	r.payback.calls++
	if last.Tokens == nil || *last.Tokens <= 0 {
		r.tokens, r.reason = 0, "context_unavailable"
		r.payback.known = false
		return
	}
	r.tokens, r.reason = int(*last.Tokens), ""
	parts := last.parts()
	if uncached := parts.Uncached(); firstCall && uncached != nil {
		r.payback.rewritten = *uncached
		r.payback.base = *uncached
		if r.boundary != "" {
			r.payback.base = *last.Tokens
		}
		r.payback.known = true
	}
	if parts.CacheRead == nil || *parts.CacheRead < 0 {
		r.payback.known = false
	} else if r.payback.known {
		r.payback.excessRead += max(0, *parts.CacheRead-r.payback.base)
	}
}
