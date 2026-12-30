package plugin

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
)

// Outcomes of one contract rule.
const (
	RulePassed     = "passed"
	RuleFailed     = "failed"
	RuleNotChecked = "not_checked"
)

// RuleResult is one line of the report. Detail says what was expected and what came,
// or why the rule was not checked.
type RuleResult struct {
	Rule   string `json:"rule"`
	Form   string `json:"form,omitempty"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// CheckReport is the result of a check. OpID and Left describe publisher operations.
type CheckReport struct {
	OpID  string       `json:"op_id,omitempty"`
	Rules []RuleResult `json:"rules"`
	Left  []string     `json:"left,omitzero"`
}

// notChecked is the reason a rule could not be shown.
type notChecked string

func (n notChecked) Error() string { return string(n) }

// Check runs one rule and records its result.
func (r *CheckReport) Check(name, form string, run func() error) RuleResult {
	result := RuleResult{Rule: name, Form: form, Status: RulePassed}
	if err := run(); err != nil {
		if err == context.DeadlineExceeded {
			err = errors.New("the program did not respond within the time limit")
		}
		result.Status, result.Detail = RuleFailed, oneLine(err.Error())
		var skipped notChecked
		if errors.As(err, &skipped) {
			result.Status = RuleNotChecked
		}
	}
	r.Rules = append(r.Rules, result)
	return result
}

func (r *CheckReport) Skip(name, form, reason string) {
	r.Rules = append(r.Rules, RuleResult{name, form, RuleNotChecked, reason})
}

func (r *CheckReport) CheckRuntime(ctx context.Context, dir string, env []string, command string) {
	r.Check("the host accepts the runtime handshake", "", func() error {
		rt, err := (&host{}).startRuntime(ctx, dir, env, command)
		if err != nil {
			return err
		}
		return rt.Close()
	})
	r.Skip("probe and account access", "", "needs a vendor account")
	r.Skip("qualification, runs and session operations", "", "need a model and a working checkout")
}

func (r *CheckReport) CheckNotifier(ctx context.Context, dir string, env []string, command string) {
	r.Check("the notifier returns a result the host can use", "", func() error {
		n := commandNotifier{command: command}
		_, err := n.notify(ctx, dir, env, NotifyRequest{Recipient: "alice", Tier: domain.InboxP0, Text: "Review Ask"})
		return err
	})
	r.Skip("delivery to the intended recipient", "", "needs a real destination and account")
}

// oneLine makes text from outside safe to print as part of a line.
func oneLine(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return ' '
	}, compactMessage(s))
	return strings.Join(strings.Fields(s), " ")
}
