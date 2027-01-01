package nodeagent

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var agyLockName = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\.lock$`)

func isAgyPresence(path string) bool {
	dir := filepath.Dir(path)
	return filepath.Base(dir) == "presence" && filepath.Base(filepath.Dir(dir)) == "antigravity-cli" &&
		agyLockName.MatchString(filepath.Base(path))
}

// The embedded server holds the conversation's presence lock. The transcript
// ends with a model response even while tools are still running, so use the
// live summary for idle state and the full transcript for accounting.
func readHostedAgy(lock string) sessionReading {
	root := filepath.Dir(filepath.Dir(lock))
	id := strings.TrimSuffix(filepath.Base(lock), ".lock")
	dir := filepath.Join(root, "brain", id)
	r, steps := scanAgyTranscript(dir)
	r.file = sessionFile{dir, "agy", readAgyTranscript}
	r.status, r.attention = agyStatus(root, id, steps)
	r.idle = r.status == sessionIdle
	r.deferRecovery = !r.idle
	return r
}

func agyStatus(root, id string, steps int) (string, domain.L3AttentionKind) {
	dsn := url.URL{Scheme: "file", Path: filepath.Join(root, "conversation_summaries.db"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return "", ""
	}
	defer db.Close()
	var status string
	var active, waiting bool
	var recorded int
	err = db.QueryRow(`SELECT status, not_fully_idle, has_waiting_steps, step_count
		FROM conversation_summaries WHERE conversation_id = ?`, id).Scan(&status, &active, &waiting, &recorded)
	switch {
	case err != nil:
		return "", ""
	case waiting:
		return sessionBusy, domain.L3AttentionAwaitingInput
	case active || status == "CASCADE_RUN_STATUS_RUNNING":
		return sessionBusy, ""
	case recorded < steps:
		// A new user input can reach the transcript before the summary changes.
		return "", ""
	case status == "CASCADE_RUN_STATUS_IDLE":
		return sessionIdle, ""
	default:
		return "", ""
	}
}

type agyStep struct {
	Index         *int      `json:"step_index"`
	Created       time.Time `json:"created_at"`
	Type, Source  string
	Status, Model string
	Input         *int64            `json:"input_tokens"`
	Read          *int64            `json:"cache_read_tokens"`
	Output        *int64            `json:"output_tokens"`
	ToolCalls     []json.RawMessage `json:"tool_calls"`
}

func (s agyStep) tokens() *int64 {
	if s.Input == nil || s.Read == nil || s.Output == nil || *s.Input < 0 || *s.Read < 0 || *s.Output < 0 ||
		*s.Input > math.MaxInt64-*s.Read-*s.Output {
		return nil
	}
	return new(*s.Input + *s.Read + *s.Output)
}

func readAgyTranscript(dir string) sessionReading {
	r, _ := scanAgyTranscript(dir)
	return r
}

func scanAgyTranscript(dir string) (sessionReading, int) {
	id := filepath.Base(dir)
	r := unavailableSession(id, "transcript_unavailable")
	f, err := os.Open(filepath.Join(dir, ".system_generated", "logs", "transcript_full.jsonl"))
	if err != nil {
		return r, 0
	}
	defer f.Close()
	r.reason = "context_unavailable"
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	last, firstCall := -1, true
	var total int64
	var parts domain.TokenParts
	complete, moved, toolResult := true, false, false
	for scanner.Scan() {
		var s agyStep
		if json.Unmarshal(scanner.Bytes(), &s) != nil || s.Index == nil || *s.Index < 0 {
			return unavailableSession(id, "transcript_unavailable"), 0
		}
		if *s.Index <= last {
			continue
		}
		if *s.Index != last+1 {
			complete = false
			r.payback.known = false
		}
		last = *s.Index
		// A tool can write the marker after its creation. The first following
		// system message bounds its completion when the file time is no longer useful.
		if toolResult && s.Type == "SYSTEM_MESSAGE" && s.Created.After(r.movedAt) {
			r.movedAt = s.Created
		}
		// A finished step of the model without tool calls is a tool result or the end of a turn.
		moved = s.Source == "MODEL" && s.Status != "RUNNING" && len(s.ToolCalls) == 0
		toolResult = moved && s.Type != "PLANNER_RESPONSE"
		if moved {
			r.movedAt = s.Created
			if s.Type == "PLANNER_RESPONSE" {
				r.movedAt = s.Created.Add(time.Second) // Created is cut to the second, and the reply ends later.
			}
		}
		if last == 0 {
			r.startedAt = s.Created
		}
		if s.Type == "USER_INPUT" && s.Created.After(r.payback.lastWorkAt) {
			r.payback.lastWorkAt = s.Created
		}
		if s.Type == "CHECKPOINT" && s.Status == "DONE" {
			r.compacted(id + ":" + strconv.Itoa(last))
			firstCall = true
		}
		if s.Type != "PLANNER_RESPONSE" && s.Input == nil && s.Read == nil && s.Output == nil {
			continue
		}
		tokens := s.tokens()
		call := domain.TokenParts{Input: s.Input, CacheRead: s.Read, Output: s.Output}
		if s.Type == "PLANNER_RESPONSE" {
			r.applyCall(tokens, call, firstCall)
			firstCall = false
		}
		if tokens == nil || *tokens > math.MaxInt64-total {
			complete = false
			continue
		}
		if total == 0 {
			parts = call
		} else {
			parts = parts.Add(call)
		}
		total += *tokens
		if s.Model != "" {
			r.usage.Model = s.Model
		}
	}
	if scanner.Err() != nil {
		return unavailableSession(id, "transcript_unavailable"), 0
	}
	if complete && total > 0 {
		r.usage.Tokens, r.usage.TokenParts, r.usage.Unavailable = &total, parts, ""
	}
	// Steps carry the second they were created in, so the file tells when the last one ended.
	// Once another row follows, the file time belongs to that row.
	if info, err := f.Stat(); err == nil && moved {
		r.movedAt = info.ModTime()
	}
	return r, last + 1
}
