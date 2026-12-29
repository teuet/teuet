package nodeagent

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

func isCodexRollout(path string) bool {
	name := filepath.Base(path)
	return strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl")
}

// Identify the rollout by the session process holding it open. A recently
// modified rollout in the user's sessions directory may belong to another agent.
func codexRolloutPath(pids []int) string {
	var path string
	for _, pid := range pids {
		dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		fds, _ := os.ReadDir(dir)
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil || !filepath.IsAbs(target) || !isCodexRollout(target) {
				continue
			}
			if path != "" && path != target {
				return ""
			}
			path = target
		}
	}
	return path
}

func readCodexRollout(path string) domain.HostedTokenUsage {
	usage := domain.HostedTokenUsage{Unavailable: "transcript_unavailable"}
	f, err := os.Open(path)
	if err != nil {
		return usage
	}
	defer f.Close()
	model := ""
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		var row struct {
			Type    string `json:"type"`
			Payload struct {
				ID, Model, Type string
				Info            *struct {
					Total struct {
						Input     *int64 `json:"input_tokens"`
						CacheRead *int64 `json:"cached_input_tokens"`
						Output    *int64 `json:"output_tokens"`
						Tokens    *int64 `json:"total_tokens"`
					} `json:"total_token_usage"`
				}
			}
		}
		if json.Unmarshal(scanner.Bytes(), &row) != nil {
			continue
		}
		p := row.Payload
		switch {
		case row.Type == "session_meta":
			usage.Session = p.ID
		case row.Type == "turn_context":
			model = p.Model
		case row.Type == "event_msg" && p.Type == "token_count" && p.Info != nil:
			total := p.Info.Total
			if total.Tokens == nil || *total.Tokens < 0 || usage.Tokens != nil && *total.Tokens <= *usage.Tokens {
				continue
			}
			// Codex reports cached reads inside the input count.
			var input *int64
			if total.Input != nil && total.CacheRead != nil && *total.Input >= *total.CacheRead && *total.CacheRead >= 0 {
				input = new(*total.Input - *total.CacheRead)
			}
			usage.Model, usage.Tokens = model, total.Tokens
			usage.TokenParts = domain.TokenParts{Input: input, CacheRead: total.CacheRead, Output: total.Output}
			usage.Unavailable = ""
		}
	}
	if scanner.Err() != nil {
		return domain.HostedTokenUsage{Session: usage.Session, Unavailable: "transcript_unavailable"}
	}
	return usage
}
