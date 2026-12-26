package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

const (
	// deadmanStateFile is this machine's memory of what is wrong and what it reported, so that a
	// restarted watcher does not report it again. It is not part of the ledger (SPEC §1.3 K1).
	deadmanStateFile = "deadman-state.json"
	// deadmanInterval is how often a node with deadman_notifier checks the server.
	deadmanInterval = time.Minute
	// deadmanWait is how long a fault must last before it is reported.
	deadmanWait = 15 * time.Minute
	// deadmanCallTimeout ends a call to a server that accepts connections but does not answer.
	deadmanCallTimeout = 30 * time.Second
	// notifierBrokenThreshold is how many P0 pushes of the server must fail in a row before its
	// notify command counts as broken.
	notifierBrokenThreshold = 3
)

// The faults a watcher reports (SPEC §8.2).
const (
	faultServer  = "server"
	faultChannel = "notify_channel"
	faultDigest  = "daily_digest"
)

type deadmanAPI interface {
	Digests(ctx context.Context, kind string) ([]domain.Digest, error)
	RecordDeadmanAlert(ctx context.Context, req kernel.DeadmanAlertRequest) (domain.Alert, error)
	NotifierStatus(ctx context.Context) (domain.NotifierStatus, error)
}

type deadmanConfig struct {
	Target         targetOptions
	NotifierCmd    string
	NotifierArgs   []string
	Interval       time.Duration
	MaxUnreachable time.Duration
	Output         outputMode
}

func parseDeadmanArgs(args []string) (deadmanConfig, error) {
	p := newOperatorOptions("deadman")
	server := p.String("server", "", "remote team server URL")
	tokenFile := p.String("token-file", "", "private bearer token file")
	notifier := p.String("notifier", "", "command that tells you what is wrong (defaults to deadman_notifier in node.json)")
	notifierArgs := repeated(p, "notifier-arg", "argument passed to --notifier (repeatable)", nonempty[string])
	interval := p.Duration("interval", 0, "repeat the check at this interval (0 checks once and exits)")
	maxUnreachable := p.Duration("max-unreachable", deadmanWait, "how long a fault must last before it is reported")
	if err := p.parse(args); err != nil {
		return deadmanConfig{}, err
	}
	if *interval < 0 || *maxUnreachable < 0 {
		return deadmanConfig{}, errors.New("--interval and --max-unreachable must be nonnegative")
	}
	command := strings.TrimSpace(*notifier)
	if len(*notifierArgs) > 0 && command == "" {
		return deadmanConfig{}, errors.New("--notifier-arg requires --notifier")
	}
	return deadmanConfig{
		Target:      targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)},
		NotifierCmd: command, NotifierArgs: *notifierArgs, Interval: *interval, MaxUnreachable: *maxUnreachable, Output: p.outputMode(),
	}, nil
}

// deadmanFault is one entry of the state file. A fault that is over has no entry.
type deadmanFault struct {
	Since          time.Time `json:"since"`
	Reported       bool      `json:"reported"`
	LedgerPeriod   string    `json:"ledger_period,omitempty"`
	LedgerRecorded bool      `json:"ledger_recorded,omitempty"`
}

type deadmanFinding struct {
	Fault    string    `json:"fault"`
	Since    time.Time `json:"since"`
	Message  string    `json:"message"`
	Reported bool      `json:"reported"`
	// Unsent says why the notify command did not take a report that was due.
	Unsent string `json:"unsent,omitempty"`
}

type deadmanResult struct {
	CheckedAt time.Time        `json:"checked_at"`
	Findings  []deadmanFinding `json:"findings"`
}

// deadman watches the server from another machine and reports each fault once (SPEC §8.2).
type deadman struct {
	api       deadmanAPI
	notifier  plugin.Notifier
	clock     domain.Clock
	statePath string
	wait      time.Duration
	faults    map[string]deadmanFault
	// unsaved keeps faults in memory while the state file cannot be written.
	unsaved bool
}

func (d *deadman) check(ctx context.Context) (deadmanResult, error) {
	d.load()
	before := maps.Clone(d.faults)
	res := deadmanResult{Findings: []deadmanFinding{}}
	digests, status, err := d.ask(ctx)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	res.CheckedAt = d.clock.Now().UTC()
	down := !api.Answered(err)
	d.track(ctx, &res, faultServer, down, "The teuet server does not answer. Until it is back it starts no work and sends no messages.")
	switch {
	case down:
		// What the server did not say is unknown. An unreported fault has to last again after its
		// return, which also gives the server time to send a digest that fell due meanwhile.
		maps.DeleteFunc(d.faults, func(name string, f deadmanFault) bool { return name != faultServer && !f.Reported })
	case err == nil:
		broken := !status.Configured || status.ConsecutiveFailures >= notifierBrokenThreshold
		d.track(ctx, &res, faultChannel, broken, "The teuet server runs but cannot send messages: its notify command is not set or keeps failing.")
		message := "The teuet server runs but delivered no daily digest for more than a day."
		d.track(ctx, &res, faultDigest, !broken && !inbox.DigestDelivered(digests, res.CheckedAt), message)
		if fault, present := d.faults[faultDigest]; present && !fault.LedgerRecorded &&
			(fault.LedgerPeriod != "" || fault.Reported || res.CheckedAt.Sub(fault.Since) >= d.wait) {
			if fault.LedgerPeriod == "" {
				dueAt := res.CheckedAt
				if before[faultDigest].Reported {
					// Older state files only kept local delivery. Retry the original due day.
					dueAt = fault.Since.Add(d.wait)
				}
				fault.LedgerPeriod = dueAt.Format(time.DateOnly)
			}
			err = d.recordMissingDigest(ctx, fault.LedgerPeriod, message)
			fault.LedgerRecorded = err == nil
			d.faults[faultDigest] = fault
		}
	}
	if d.unsaved || !maps.Equal(before, d.faults) {
		saveErr := d.save()
		d.unsaved = saveErr != nil
		err = errors.Join(err, saveErr)
	}
	return res, err
}

func (d *deadman) ask(ctx context.Context) (digests []domain.Digest, status domain.NotifierStatus, err error) {
	ctx, cancel := context.WithTimeout(ctx, deadmanCallTimeout)
	defer cancel()
	if digests, err = d.api.Digests(ctx, inbox.DigestDaily); err == nil {
		status, err = d.api.NotifierStatus(ctx)
	}
	return digests, status, err
}

// track opens or ends one fault. A report that the notify command does not take stays due.
func (d *deadman) track(ctx context.Context, res *deadmanResult, name string, present bool, message string) {
	if !present {
		delete(d.faults, name)
		return
	}
	fault, known := d.faults[name]
	if !known {
		fault.Since = res.CheckedAt
	}
	finding := deadmanFinding{Fault: name, Since: fault.Since, Message: message}
	due := !fault.Reported && res.CheckedAt.Sub(fault.Since) >= d.wait
	if due {
		fault.Reported, finding.Unsent = d.notify(ctx, fmt.Sprintf("%s Since %s.", message, fault.Since.Format(time.RFC3339)))
	}
	finding.Reported = fault.Reported
	d.faults[name] = fault
	res.Findings = append(res.Findings, finding)
}

func (d *deadman) notify(ctx context.Context, text string) (sent bool, unsent string) {
	ctx, cancel := context.WithTimeout(ctx, deadmanCallTimeout)
	defer cancel()
	res, err := d.notifier.Notify(ctx, plugin.NotifyRequest{Tier: domain.InboxP0, Text: text})
	switch {
	case err != nil:
		return false, redactedError(err).Error()
	case !res.Accepted && res.Reason == "":
		return false, "refused without a reason"
	}
	return res.Accepted, res.Reason
}

func (d *deadman) recordMissingDigest(ctx context.Context, period, message string) error {
	ctx, cancel := context.WithTimeout(ctx, deadmanCallTimeout)
	defer cancel()
	_, err := d.api.RecordDeadmanAlert(ctx, kernel.DeadmanAlertRequest{PeriodKey: period, Message: message})
	return err
}

// load reads the state file before every check, because processes of one home share it. A missing
// or damaged file means that nothing was wrong.
func (d *deadman) load() {
	if d.unsaved {
		return
	}
	d.faults = nil
	if data, err := os.ReadFile(d.statePath); err != nil || json.Unmarshal(data, &d.faults) != nil || d.faults == nil {
		d.faults = make(map[string]deadmanFault)
	}
}

func (d *deadman) save() error {
	data, err := json.Marshal(d.faults)
	if err != nil {
		return err
	}
	return writePrivateLine(d.statePath, string(data))
}

// run checks once, or at every interval until ctx ends. A failed check does not end the watch.
func (d *deadman) run(ctx context.Context, interval time.Duration, show func(deadmanResult) error) error {
	for {
		res, err := d.check(ctx)
		if ctx.Err() != nil {
			return nil
		}
		showErr := show(res)
		if interval == 0 {
			return errors.Join(err, showErr)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// watchServer runs the watcher inside a node. The log says when a report was not delivered.
func watchServer(ctx context.Context, home, command string, client deadmanAPI, stderr io.Writer) {
	d := &deadman{api: client, notifier: plugin.NewCommandNotifier(command), clock: wallClock{},
		statePath: filepath.Join(home, deadmanStateFile), wait: deadmanWait}
	_ = d.run(ctx, deadmanInterval, func(res deadmanResult) error {
		for _, f := range res.Findings {
			if f.Unsent != "" {
				fmt.Fprintf(stderr, "teuet node run: deadman_notifier did not deliver %q: %s\n", f.Message, f.Unsent)
			}
		}
		return nil
	})
}

func formatDeadmanResult(res deadmanResult) string {
	if len(res.Findings) == 0 {
		return "deadman ok: the server answers\n"
	}
	var out strings.Builder
	for _, f := range res.Findings {
		state := "not reported yet"
		if f.Reported {
			state = "reported"
		} else if f.Unsent != "" {
			state = "not delivered: " + f.Unsent
		}
		fmt.Fprintf(&out, "deadman %s since %s (%s): %s\n", f.Fault, f.Since.Format(time.RFC3339), state, f.Message)
	}
	return out.String()
}
