package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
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

func runPublisherCheck(ctx context.Context, check plugin.PublisherCheck, stdout, stderr io.Writer, jsonOut bool) error {
	if check.Publish {
		fmt.Fprintf(stderr, "This creates changes at %s under operation %s and withdraws them if the publisher can.\n", check.Target, check.OpID)
	}
	report, err := check.Run(ctx)
	if err != nil {
		return err
	}
	if err := writeOperationOutput(stdout, opResult{data: report, text: formatPublisherReport(report)}, jsonOut); err != nil {
		return err
	}
	for _, rule := range report.Rules {
		if rule.Status == plugin.RuleFailed {
			return errors.New("the publisher breaks the contract")
		}
	}
	return nil
}

func formatPublisherReport(report plugin.PublisherReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "operation %s\n", report.OpID)
	for _, rule := range report.Rules {
		fmt.Fprintf(&b, "%-11s  %s%s%s\n", strings.ReplaceAll(rule.Status, "_", " "), rule.Rule,
			pick(rule.Form == "", "", " ("+rule.Form+")"), pick(rule.Detail == "", "", ": "+rule.Detail))
	}
	for _, left := range report.Left {
		fmt.Fprintf(&b, "not cleaned up: %s\n", left)
	}
	return b.String()
}
