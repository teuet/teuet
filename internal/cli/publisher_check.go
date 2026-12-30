package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/plugin"
)

func parsePublisherCheck(args []string) (plugin.PublisherCheck, outputMode, error) {
	p := newOperatorOptions("publisher check")
	p.maxPositional, p.positionalUsage = 1, "COMMAND"
	target := p.text("target", "external target the publisher is asked about")
	form := p.String("form", "", "check only this delivery form, commit or files (default: every form the publisher lists)")
	repository := p.String("repository", "", "local checkout whose HEAD published commits build on (needed to publish commits)")
	publish := p.Bool("publish", false, "also create, update and withdraw a change at the target")
	if err := p.parse(args); err != nil {
		return plugin.PublisherCheck{}, outputAuto, err
	}
	if len(p.positionals) != 1 {
		return plugin.PublisherCheck{}, outputAuto, errors.New("publisher check requires a publisher COMMAND")
	}
	if *form != "" && *form != plugin.DeliveryCommit && *form != plugin.DeliveryFiles {
		return plugin.PublisherCheck{}, outputAuto, fmt.Errorf("--form is commit or files, not %q", *form)
	}
	return plugin.PublisherCheck{Client: plugin.NewCommandPublisher(p.positionals[0]), Target: *target, Form: *form, Repository: *repository,
		OpID: "check-" + strings.ToLower(rand.Text()), Publish: *publish}, p.outputMode(), nil
}

func (c *invocation) publisherCheck(args []string) int {
	check, mode, err := parsePublisherCheck(args)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	return c.runCheck(mode, "publisher", func(ctx context.Context) (plugin.CheckReport, error) {
		if check.Publish {
			fmt.Fprintf(c.stderr, "This creates changes at %s under operation %s and withdraws them if the publisher can.\n", check.Target, check.OpID)
		}
		return check.Run(ctx)
	})
}

func (c *invocation) runCheck(mode outputMode, kind string, run func(context.Context) (plugin.CheckReport, error)) int {
	jsonOut, err := wantJSON(c.mode, mode, c.stdout)
	if err != nil {
		return printError(c.stderr, err, 2)
	}
	report, err := run(c.ctx)
	if err != nil {
		return printError(c.stderr, err, 1)
	}
	if err := writeOperationOutput(c.stdout, opResult{data: report, text: formatCheckReport(report)}, jsonOut); err != nil {
		return printError(c.stderr, err, 1)
	}
	for _, rule := range report.Rules {
		if rule.Status == plugin.RuleFailed {
			return printError(c.stderr, fmt.Errorf("the %s breaks the contract", kind), 1)
		}
	}
	return 0
}

func formatCheckReport(report plugin.CheckReport) string {
	var b strings.Builder
	if report.OpID != "" {
		fmt.Fprintf(&b, "operation %s\n", report.OpID)
	}
	for _, rule := range report.Rules {
		fmt.Fprintf(&b, "%-11s  %s%s%s\n", strings.ReplaceAll(rule.Status, "_", " "), rule.Rule,
			pick(rule.Form == "", "", " ("+rule.Form+")"), pick(rule.Detail == "", "", ": "+rule.Detail))
	}
	for _, left := range report.Left {
		fmt.Fprintf(&b, "not cleaned up: %s\n", left)
	}
	return b.String()
}
