package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type commandNotifier struct {
	command string
	args    []string
}

// NewCommandNotifier constructs the Phase 1 local-command notifier.
func NewCommandNotifier(command string, args ...string) Notifier {
	return &commandNotifier{command: strings.TrimSpace(command), args: slices.Clone(args)}
}

func (n *commandNotifier) Notify(ctx context.Context, req NotifyRequest) (NotifyResult, error) {
	return n.notify(ctx, "", nil, req)
}

func (n *commandNotifier) notify(ctx context.Context, dir string, env []string, req NotifyRequest) (NotifyResult, error) {
	if err := ctx.Err(); err != nil {
		return NotifyResult{Reason: err.Error()}, err
	}
	if n.command == "" {
		return NotifyResult{Reason: "notifier_unconfigured"}, nil
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return NotifyResult{}, fmt.Errorf("marshal notify request: %w", err)
	}
	env = MergeEnv(env, map[string]string{"TEUET_NOTIFY_TIER": string(req.Tier)})
	cmdRes, runErr := RunDetachedCommand(ctx, dir, env, append(payload, '\n'), 1<<20, n.command, n.args...)
	if ctx.Err() != nil {
		return NotifyResult{Reason: ctx.Err().Error()}, ctx.Err()
	}

	if res, ok, err := parseNotifyOutput(cmdRes.Stdout); err != nil {
		return NotifyResult{Reason: err.Error()}, err
	} else if ok {
		res.Reason = compactMessage(res.Reason)
		return res, nil
	}
	if runErr == nil && cmdRes.ExitCode == 0 {
		return NotifyResult{Accepted: true}, nil
	}
	if cmdRes.ExitCode < 0 && runErr != nil {
		return NotifyResult{Reason: runErr.Error()}, runErr
	}
	reason := cmp.Or(strings.TrimSpace(cmdRes.Stderr), strings.TrimSpace(cmdRes.Stdout), fmt.Sprintf("notifier exited with code %d", cmdRes.ExitCode))
	return NotifyResult{Reason: compactMessage(reason)}, nil
}

func parseNotifyOutput(stdout string) (NotifyResult, bool, error) {
	var lines []string
	for line := range strings.SplitSeq(stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return NotifyResult{}, false, nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal([]byte(lines[0]), &raw) != nil {
		return NotifyResult{}, false, nil
	}
	if _, hasKind := raw["kind"]; hasKind || raw["contract_version"] != nil {
		var hs Handshake
		if err := json.Unmarshal([]byte(lines[0]), &hs); err != nil {
			return NotifyResult{}, false, fmt.Errorf("%w: %v", ErrBadHandshake, err)
		}
		if err := ValidateHandshake(hs, KindNotifier); err != nil {
			return NotifyResult{}, false, err
		}
		if len(lines) < 2 {
			return NotifyResult{}, false, fmt.Errorf("%w: missing notify result line", ErrBadHandshake)
		}
		var nr NotifyResult
		if err := json.Unmarshal([]byte(lines[1]), &nr); err != nil {
			return NotifyResult{}, false, fmt.Errorf("%w: decode notify result: %v", ErrBadHandshake, err)
		}
		return nr, true, nil
	}
	if _, hasAccepted := raw["accepted"]; hasAccepted {
		var nr NotifyResult
		if json.Unmarshal([]byte(lines[0]), &nr) == nil {
			return nr, true, nil
		}
	}
	return NotifyResult{}, false, nil
}
