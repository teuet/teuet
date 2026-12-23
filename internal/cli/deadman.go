package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/notify"
	"github.com/teuet/teuet/internal/plugin"
)

// notifierBrokenThreshold is N in "its last N pushes failed": once the push channel L0 last
// recorded has failed this many times in a row, the deadman treats it as broken and pages
// through the local notifier itself (SPEC §7.4, §1.3 K7).
const notifierBrokenThreshold = 3

// deadmanStateFile is the node-local file (not the ledger, SPEC §1.3 K1) a deadman check uses to
// remember a sustained L0 outage across ticks and across process restarts.
const deadmanStateFile = "deadman-state.json"

type deadmanAPI interface {
	Digests(ctx context.Context, kind string) ([]domain.Digest, error)
	RecordDeadmanAlert(ctx context.Context, req kernel.DeadmanAlertRequest) (domain.Alert, error)
	// NotifierStatus is the notifier status L0 last recorded: whether a push channel is
	// configured at all, and how many of its most recent P0 pushes failed in a row.
	NotifierStatus(ctx context.Context) (domain.NotifierStatus, error)
}

type deadmanConfig struct {
	Target         targetOptions
	Schedule       string
	Grace          time.Duration
	Period         string
	Addressee      domain.ID
	NotifierCmd    string
	NotifierArgs   []string
	Interval       time.Duration
	MaxUnreachable time.Duration
	Output         outputMode
}

type deadmanResult struct {
	PeriodKey        string     `json:"period_key"`
	Status           string     `json:"status"`
	CheckedAt        time.Time  `json:"checked_at"`
	Deadline         time.Time  `json:"deadline"`
	DigestFound      bool       `json:"digest_found"`
	DigestID         *domain.ID `json:"digest_id,omitempty"`
	AlertID          *domain.ID `json:"alert_id,omitempty"`
	WatcherReachable bool       `json:"watcher_reachable"`
	NotifierSent     bool       `json:"notifier_sent"`
	NotifierReason   string     `json:"notifier_reason,omitempty"`
	Message          string     `json:"message,omitempty"`
}

func parseDeadmanArgs(args []string) (deadmanConfig, error) {
	p := newOperatorOptions("deadman")
	server := p.String("server", "", "remote team server URL")
	tokenFile := p.String("token-file", "", "private bearer token file")
	schedule := p.String("schedule", "00:00", "scheduled daily digest UTC time (HH:MM)")
	grace := p.Duration("grace", inbox.DeadmanGrace, "grace duration after scheduled time before alerting")
	period := p.String("period", "", "UTC date period key (YYYY-MM-DD, defaults to today UTC)")
	addressee := p.String("addressee", "", "human addressee ID (defaults to local owner)")
	notifier := p.String("notifier", "", "secondary notifier executable path for missed-digest alarms")
	notifierArgs := repeated(p, "notifier-arg", "argument passed to --notifier (repeatable)", nonempty[string])
	interval := p.Duration("interval", 0, "optional repeat check interval (0 checks once and exits)")
	maxUnreachable := p.Duration("max-unreachable", 15*time.Minute, "how long the L0 API must fail continuously before the deadman pages its local notifier")
	if err := p.parse(args); err != nil {
		return deadmanConfig{}, err
	}
	sched, per, notif := strings.TrimSpace(*schedule), strings.TrimSpace(*period), strings.TrimSpace(*notifier)
	if _, _, err := parseUTCHHMM(sched); err != nil {
		return deadmanConfig{}, err
	}
	if *grace < 0 || *interval < 0 || *maxUnreachable < 0 {
		return deadmanConfig{}, errors.New("--grace, --interval, and --max-unreachable must be nonnegative")
	}
	if per != "" {
		if _, err := time.Parse("2006-01-02", per); err != nil {
			return deadmanConfig{}, errors.New("--period must be a UTC date in YYYY-MM-DD format")
		}
	}
	if len(*notifierArgs) > 0 && notif == "" {
		return deadmanConfig{}, errors.New("--notifier-arg requires --notifier")
	}
	return deadmanConfig{
		Target: targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)}, Schedule: sched, Grace: *grace, Period: per, Addressee: domain.ID(strings.TrimSpace(*addressee)),
		NotifierCmd: notif, NotifierArgs: *notifierArgs, Interval: *interval, MaxUnreachable: *maxUnreachable, Output: p.outputMode(),
	}, nil
}

func parseUTCHHMM(raw string) (int, int, error) {
	hStr, mStr, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok {
		return 0, 0, errors.New("--schedule must be in HH:MM UTC format")
	}
	h, errH := strconv.Atoi(hStr)
	m, errM := strconv.Atoi(mStr)
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, errors.New("--schedule must be a valid 24-hour UTC time (HH:MM)")
	}
	return h, m, nil
}

func checkDeadman(ctx context.Context, client deadmanAPI, notifier plugin.Notifier, clock domain.Clock, cfg deadmanConfig) (deadmanResult, error) {
	if clock == nil {
		clock = wallClock{}
	}
	now := clock.Now().UTC()
	periodKey := cmp.Or(cfg.Period, now.Format("2006-01-02"))
	day, err := time.Parse("2006-01-02", periodKey)
	if err != nil {
		return deadmanResult{}, err
	}
	hour, minute, err := parseUTCHHMM(cfg.Schedule)
	if err != nil {
		return deadmanResult{}, err
	}
	deadline := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, time.UTC).Add(cfg.Grace)
	res := deadmanResult{PeriodKey: periodKey, CheckedAt: now, Deadline: deadline}

	digests, err := client.Digests(ctx, "daily")
	if err != nil {
		res.WatcherReachable = false
		if !now.Before(deadline) {
			res.Status = "alerted"
			res.Message = fmt.Sprintf("deadman alarm: watcher unreachable and daily digest %s missing past %s", periodKey, deadline.Format(time.RFC3339))
			res.NotifierSent, res.NotifierReason = sendDeadmanNotification(ctx, notifier, res.Message, cfg.Addressee)
		}
		return res, err
	}
	res.WatcherReachable = true

	for _, d := range digests {
		if d.Kind == "daily" && d.PeriodKey == periodKey && d.Delivered &&
			(cfg.Addressee == "" || d.Addressee == cfg.Addressee) {
			id := d.ID
			res.Status = "ok"
			res.DigestFound = true
			res.DigestID = &id
			return res, nil
		}
	}

	if now.Before(deadline) {
		res.Status = "pending"
		res.Message = fmt.Sprintf("daily digest %s not yet due (deadline %s)", periodKey, deadline.Format(time.RFC3339))
		return res, nil
	}

	res.Status = "alerted"
	res.Message = fmt.Sprintf("deadman alarm: daily digest %s missing past %s", periodKey, deadline.Format(time.RFC3339))
	res.NotifierSent, res.NotifierReason = sendDeadmanNotification(ctx, notifier, res.Message, cfg.Addressee)

	alert, err := client.RecordDeadmanAlert(ctx, kernel.DeadmanAlertRequest{
		PeriodKey: periodKey,
		Addressee: cfg.Addressee,
		Message:   res.Message,
	})
	if err != nil {
		return res, err
	}
	id := alert.ID
	res.AlertID = &id
	return res, nil
}

func sendDeadmanNotification(ctx context.Context, notifier plugin.Notifier, text string, recipient domain.ID) (bool, string) {
	if notifier == nil {
		return false, "notifier_unconfigured"
	}
	nr, err := notifier.Notify(ctx, plugin.NotifyRequest{Tier: domain.InboxP0, Text: text, Recipient: recipient})
	if err != nil {
		return false, err.Error()
	}
	return nr.Accepted, nr.Reason
}

// checkDeadmanGuards watches over the two channels the daily-digest check itself depends on
// (SPEC §7.4, §1.3 K7): sustained L0 unreachability and a broken primary notifier. Both page
// through the local notifier only, never the ledger (K1) — the outage half keeps its memory in
// statePath so a sustained outage pages exactly once, keyed by when it started, and recovery is
// silent; the notifier-health half asks L0 fresh every reachable tick, so it needs none of its own.
func checkDeadmanGuards(ctx context.Context, client deadmanAPI, notifier plugin.Notifier, statePath string, maxUnreachable time.Duration, reachable bool, now time.Time) {
	prior, _ := notify.LoadOutageState(statePath)
	alarm := notify.EvaluateOutage(prior, reachable, now, maxUnreachable)
	if alarm.Fire {
		msg := fmt.Sprintf("deadman alarm: L0 API unreachable since %s (over %s)", alarm.Since.UTC().Format(time.RFC3339), maxUnreachable)
		sendDeadmanNotification(ctx, notifier, msg, "")
	}
	_ = notify.SaveOutageState(statePath, alarm.State)
	if !reachable {
		return
	}
	status, err := client.NotifierStatus(ctx)
	if err != nil {
		return
	}
	if !status.Configured || status.ConsecutiveFailures >= notifierBrokenThreshold {
		sendDeadmanNotification(ctx, notifier, `deadman alarm: paging channel broken (primary notifier unconfigured or repeatedly failing)`, "")
	}
}

func runDeadman(ctx context.Context, cfg deadmanConfig, stdout io.Writer, jsonOut bool, client deadmanAPI, notifier plugin.Notifier, clock domain.Clock, statePath string) error {
	if notifier == nil && cfg.NotifierCmd != "" {
		notifier = plugin.NewCommandNotifier(cfg.NotifierCmd, cfg.NotifierArgs...)
	}
	runOnce := func() error {
		res, err := checkDeadman(ctx, client, notifier, clock, cfg)
		if !res.CheckedAt.IsZero() {
			checkDeadmanGuards(ctx, client, notifier, statePath, cfg.MaxUnreachable, res.WatcherReachable, res.CheckedAt)
		}
		if res.Status != "" {
			if writeErr := writeDeadmanResult(stdout, res, jsonOut); writeErr != nil && err == nil {
				return writeErr
			}
		}
		return err
	}
	if cfg.Interval == 0 {
		return runOnce()
	}
	if err := runOnce(); err != nil && ctx.Err() != nil {
		return nil
	}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = runOnce()
		}
	}
}

func writeDeadmanResult(w io.Writer, res deadmanResult, jsonOut bool) error {
	if jsonOut {
		return writeJSON(w, res)
	}
	_, err := io.WriteString(w, formatDeadmanResult(res))
	return err
}

func formatDeadmanResult(res deadmanResult) string {
	switch res.Status {
	case "ok":
		id := ""
		if res.DigestID != nil {
			id = " " + shortID(*res.DigestID)
		}
		return fmt.Sprintf("deadman ok: daily digest%s observed for %s\n", id, res.PeriodKey)
	case "pending":
		return fmt.Sprintf("deadman pending: daily digest for %s not yet past deadline %s\n", res.PeriodKey, res.Deadline.UTC().Format(time.RFC3339))
	default:
		extra := ""
		if res.AlertID != nil {
			extra += " alert=" + shortID(*res.AlertID)
		}
		if res.NotifierSent {
			extra += " notifier=delivered"
		} else if res.NotifierReason != "" {
			extra += fmt.Sprintf(" notifier=unavailable(%s)", res.NotifierReason)
		}
		return fmt.Sprintf("deadman alerted: daily digest missing for %s%s\n", res.PeriodKey, extra)
	}
}
