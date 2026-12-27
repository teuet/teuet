package main

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/plugin"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

type rolloutUsage struct {
	runtimecli.Spend
	CacheRead *int64 `json:"cached_input_tokens"`
}

type rolloutRow struct {
	Type    string `json:"type"`
	Payload struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Name    string `json:"name"`
		CallID  string `json:"call_id"`
		Success bool   `json:"success"`
		Input   string `json:"input"`
		Item    struct {
			Type, Status string
			Changes      map[string]json.RawMessage
			Command      []string
			ExitCode     *int `json:"exit_code"`
		}
		Arguments string          `json:"arguments"`
		Output    json.RawMessage `json:"output"`
		Info      *struct {
			Last  rolloutUsage `json:"last_token_usage"`
			Total rolloutUsage `json:"total_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

type rolloutStep struct {
	through       int64 // run tokens through the model call that requested the action
	waits         bool
	uncertainWait bool
	actions       int
	wrote         bool
}

type rolloutCall struct {
	step       *rolloutStep
	name       string
	command    string
	session    *int64
	poll       bool
	cell       string
	scriptCall bool
	pollCell   bool
}

// codexRunUsage reads the appended part of a rollout. Offsets keep retained history out of
// step measurements, and cumulative counters distinguish repeated snapshots from new calls.
func codexRunUsage(path string, offset int64) plugin.Usage {
	data, err := os.ReadFile(path)
	if err != nil || offset < 0 || offset > int64(len(data)) {
		return plugin.Usage{}
	}
	current := &rolloutStep{}
	var steps []*rolloutStep
	var sizes []int64
	var usage plugin.Usage
	var previous, baseline int64
	valid := true
	sawResponses := false
	calls := map[string]rolloutCall{}
	running := map[int64]rolloutCall{}
	cells := map[string]bool{}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		history := offset > 0
		offset -= int64(len(line) + 1)
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 || (history && !bytes.Contains(line, []byte(`"token_count"`))) {
			continue
		}
		var row rolloutRow
		if json.Unmarshal(line, &row) != nil {
			valid = false
			continue
		}
		p := row.Payload
		sawResponses = sawResponses || (!history && row.Type == "response_item")
		switch {
		case row.Type == "event_msg" && p.Type == "token_count" && p.Info != nil:
			total, last := p.Info.Total.TotalTokens, p.Info.Last.TotalTokens
			if total == nil || last == nil || *last < 0 || *total < *last {
				valid = false
				continue
			}
			usage.Context = last
			if history {
				previous, baseline = *total, *total
				continue
			}
			if *total == previous {
				continue
			}
			if *total-previous != *last {
				valid = false
			}
			previous = *total
			current.through = *total - baseline
			steps = append(steps, current)
			sizes = append(sizes, *last)
			current = &rolloutStep{}
			usage.TokenParts = codexReportedUsage(p.Info.Total.Spend, p.Info.Total.CacheRead).TokenParts
		case !history && row.Type == "event_msg" && p.Type == "patch_apply_end" && p.Success:
			if call, ok := calls[p.CallID]; ok {
				call.step.wrote = true
			}
		case !history && row.Type == "event_msg" && p.Type == "item_completed" && p.Item.Status == "completed" && current.actions > 0:
			switch p.Item.Type {
			case "FileChange":
				current.wrote = current.wrote || len(p.Item.Changes) > 0
			case "CommandExecution":
				if p.Item.ExitCode != nil && *p.Item.ExitCode == 0 {
					current.wrote = current.wrote || writesLiteralFile(shellCommand(p.Item.Command))
				}
			}
		case history || row.Type != "response_item":
			continue
		case p.Type == "function_call" || p.Type == "custom_tool_call":
			var args struct {
				Command string  `json:"cmd"`
				Session *int64  `json:"session_id"`
				Chars   *string `json:"chars"`
				Cell    string  `json:"cell_id"`
			}
			current.actions++
			if p.Name == "wait" || p.Name == "sleep" || p.Name == "write_stdin" ||
				(p.Name == "exec" && strings.Contains(p.Input, "write_stdin")) {
				current.uncertainWait = true
			}
			if p.Type == "function_call" && json.Unmarshal([]byte(p.Arguments), &args) != nil {
				continue
			}
			if p.CallID != "" {
				call := rolloutCall{step: current, name: p.Name, command: args.Command, session: args.Session}
				call.poll = p.Name == "write_stdin" && args.Session != nil && running[*args.Session].step != nil && args.Chars != nil && *args.Chars == ""
				call.cell = args.Cell
				call.scriptCall = p.Name == "exec" && delegatedShell.MatchString(cellScript(p.Input))
				call.pollCell = p.Name == "exec" && delegatedPoll.MatchString(cellScript(p.Input))
				calls[p.CallID] = call
			}
		case p.Type == "function_call_output" || p.Type == "custom_tool_call_output":
			if call, ok := calls[p.CallID]; ok {
				output := rolloutOutput(p.Output)
				call.record(output, running)
				call.recordCell(output, cells)
				if call.name != "apply_patch" {
					delete(calls, p.CallID)
				}
			}
		case p.Type == "reasoning" || (p.Type == "message" && p.Role != "assistant"):
			continue
		default:
			current.actions++
		}
	}
	if !valid || len(steps) == 0 {
		return plugin.Usage{Context: usage.Context}
	}
	usage.Tokens = new(previous)
	usage.Turns = new(int64(len(steps)))
	var waiting int64
	waitKnown := true
	for i, step := range steps {
		if step.wrote && usage.BeforeFirstWrite == nil {
			usage.BeforeFirstWrite = new(step.through)
		}
		if step.actions == 1 {
			if step.waits {
				waiting += sizes[i]
			} else if step.uncertainWait {
				waitKnown = false
			}
		}
	}
	usage.StepUsage = runtimecli.StepSummary(sizes)
	if waiting > 0 || (waitKnown && sawResponses) {
		usage.WaitingTokens = &waiting
	}
	return usage
}

// Recognize simple commands with a literal file output redirection.
var shellFileWrite = regexp.MustCompile(`^(?:echo|printf|cat)(?: +(?:[[:alnum:]_./%+-]+|'[^'\r\n]*'|"[^"$\x60\\\r\n]*"))* *>>? *([[:alnum:]_./-]+) *$`)

func (c rolloutCall) record(output string, running map[int64]rolloutCall) {
	switch c.name {
	case "apply_patch":
		if _, result, ok := strings.Cut(output, "Output:\n"); ok {
			output = result
		}
		c.step.wrote = c.step.wrote || strings.HasPrefix(output, "Success. Updated the following files:\n")
	case "exec_command", "write_stdin":
		// Only the tool's status header counts. Command output may contain the same text.
		header, _, _ := strings.Cut(output, "\nOutput:\n")
		header, _, _ = strings.Cut(header, "\nFinal output:\n")
		origin := c
		if c.session != nil {
			origin = running[*c.session]
		}
		for _, line := range strings.Split(header, "\n") {
			if id, ok := strings.CutPrefix(line, "Process running with session ID "); ok {
				if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 && origin.step != nil {
					running[n] = origin
					c.step.waits = c.poll
				}
			}
			if strings.HasPrefix(line, "Process exited with code ") {
				c.step.waits = c.poll
				if c.session != nil {
					delete(running, *c.session)
				}
				if line == "Process exited with code 0" && origin.step != nil {
					origin.step.wrote = origin.step.wrote || writesLiteralFile(origin.command)
				}
			}
		}
	}
}

func shellCommand(argv []string) string {
	if len(argv) == 3 && (argv[1] == "-c" || argv[1] == "-lc") {
		return argv[2]
	}
	return ""
}

func writesLiteralFile(command string) bool {
	match := shellFileWrite.FindStringSubmatch(command)
	return match != nil && !strings.HasPrefix(match[1], "/dev/")
}

func rolloutOutput(raw json.RawMessage) string {
	var output string
	if json.Unmarshal(raw, &output) == nil {
		return output
	}
	var blocks []struct{ Text string }
	_ = json.Unmarshal(raw, &blocks)
	for _, block := range blocks {
		output += block.Text
	}
	return output
}

// Only a cell whose entire script delegates to a shell tool proves command-related waiting.
// Arbitrary JavaScript, including cells that mix tools, supplies no such evidence.
const jsScalar = `(?:"(?:[^"\\\r\n]|\\.)*"|'(?:[^'\\\r\n]|\\.)*'|-?[0-9]+(?:\.[0-9]+)?|true|false|null)`
const jsProperty = `(?:"[a-z_]+"|'[a-z_]+'|[a-z_]+)\s*:\s*` + jsScalar

var delegatedShell = regexp.MustCompile(`^text\(\s*await\s+tools\.(?:exec_command|write_stdin)\(\s*\{\s*(?:` + jsProperty + `\s*,\s*)*(?:` + jsProperty + `\s*)?\}\s*\)\s*\);?$`)

// A cell whose entire script is one write_stdin without input only polls.
const jsNumber = `["']?(?:session_id|yield_time_ms|max_output_tokens)["']?\s*:\s*[0-9]+`

var delegatedPoll = regexp.MustCompile(`^text\(\s*await\s+tools\.write_stdin\(\s*\{\s*(?:` + jsNumber + `\s*,\s*)*["']?chars["']?\s*:\s*(?:""|'')\s*(?:,\s*` + jsNumber + `\s*)*,?\s*\}\s*\)\s*\);?$`)

func cellScript(input string) string {
	input = strings.TrimSpace(input)
	if strings.HasPrefix(input, "// @exec:") {
		_, input, _ = strings.Cut(input, "\n")
	}
	return strings.TrimSpace(input)
}

func (c rolloutCall) recordCell(output string, cells map[string]bool) {
	if c.name != "exec" && (c.name != "wait" || c.cell == "") {
		return
	}
	header, _, _ := strings.Cut(output, "\n")
	id, running := strings.CutPrefix(header, "Script running with cell ID ")
	finished := header == "Script completed" || header == "Script failed"
	if running && id != "" {
		if c.name == "exec" {
			cells[id] = c.scriptCall
		}
		if c.cell == id {
			c.step.waits = cells[id]
		}
	}
	if c.pollCell && header == "Script completed" {
		// The tool's result names the command that still runs or its exit code.
		var result struct {
			Session *int64 `json:"session_id"`
			Exit    *int   `json:"exit_code"`
		}
		_, body, _ := strings.Cut(output, "\nOutput:\n")
		c.step.waits = json.Unmarshal([]byte(body), &result) == nil && (result.Session != nil || result.Exit != nil)
	}
	if finished && c.cell != "" {
		c.step.waits = cells[c.cell]
		delete(cells, c.cell)
	}
}
