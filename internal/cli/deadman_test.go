package cli

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/notify"
	"github.com/teuet/teuet/internal/plugin"
)

// fakeDeadmanAPI is a minimal deadmanAPI double: no socket, no kernel, just the three reads/writes
// checkDeadman and checkDeadmanGuards use.
type fakeDeadmanAPI struct {
	digestsErr     error
	digests        []domain.Digest
	notifierStatus domain.NotifierStatus
	notifierErr    error
	alerts         []kernel.DeadmanAlertRequest
}

func (f *fakeDeadmanAPI) Digests(context.Context, string) ([]domain.Digest, error) {
	if f.digestsErr != nil {
		return nil, f.digestsErr
	}
	return f.digests, nil
}

func (f *fakeDeadmanAPI) RecordDeadmanAlert(_ context.Context, req kernel.DeadmanAlertRequest) (domain.Alert, error) {
	f.alerts = append(f.alerts, req)
	return domain.Alert{ID: "id-alert-0000test0001"}, nil
}

func (f *fakeDeadmanAPI) NotifierStatus(context.Context) (domain.NotifierStatus, error) {
	return f.notifierStatus, f.notifierErr
}

// fakeLocalNotifier records every push sent through the node's own local notifier command.
type fakeLocalNotifier struct {
	calls []plugin.NotifyRequest
}

func (n *fakeLocalNotifier) Notify(_ context.Context, req plugin.NotifyRequest) (plugin.NotifyResult, error) {
	n.calls = append(n.calls, req)
	return plugin.NotifyResult{Accepted: true}, nil
}

// movableClock is a domain.Clock whose Now() the test advances explicitly, so a sustained-outage
// check can be exercised minute by minute without a real sleep.
type movableClock struct{ at time.Time }

func (c *movableClock) Now() time.Time { return c.at }

// noInterferenceConfig schedules the daily-digest deadline far past every tick these tests take,
// so the pre-existing "digest missing past deadline" alarm never fires and only the new
// sustained-unreachable and notifier-health guards are under test.
func noInterferenceConfig(maxUnreachable time.Duration) deadmanConfig {
	return deadmanConfig{Schedule: "23:59", Grace: 0, MaxUnreachable: maxUnreachable}
}

// tickDeadmanGuards runs exactly what runDeadman's loop runs once per tick: the existing
// daily-digest check, then the two new guards folded over its reachability result. checkDeadman's
// own error return (set whenever the API is unreachable) is not a test failure here: it is the
// condition the sustained-unreachable guard exists to watch.
func tickDeadmanGuards(client deadmanAPI, notifier plugin.Notifier, statePath string, cfg deadmanConfig, clk domain.Clock) {
	res, _ := checkDeadman(context.Background(), client, notifier, clk, cfg)
	checkDeadmanGuards(context.Background(), client, notifier, statePath, cfg.MaxUnreachable, res.WatcherReachable, res.CheckedAt)
}

func TestDeadmanAlarmsOnceAfterSustainedUnreachable(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), deadmanStateFile)
	client := &fakeDeadmanAPI{digestsErr: errors.New("connection refused"), notifierStatus: domain.NotifierStatus{Configured: true}}
	notifier := &fakeLocalNotifier{}
	clk := &movableClock{at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	cfg := noInterferenceConfig(15 * time.Minute)

	// 16 checks a minute apart: unreachable from minute 0 through minute 15.
	for i := 0; i < 16; i++ {
		tickDeadmanGuards(client, notifier, statePath, cfg, clk)
		clk.at = clk.at.Add(time.Minute)
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("want exactly 1 P0 push once unreachable past --max-unreachable, got %d: %+v", len(notifier.calls), notifier.calls)
	}
	if notifier.calls[0].Tier != domain.InboxP0 {
		t.Fatalf("want P0 tier, got %q", notifier.calls[0].Tier)
	}

	// Further failing checks, still in the same outage, send nothing more.
	for i := 0; i < 5; i++ {
		tickDeadmanGuards(client, notifier, statePath, cfg, clk)
		clk.at = clk.at.Add(time.Minute)
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("want still exactly 1 push while the same outage continues, got %d", len(notifier.calls))
	}

	// A reachable check clears the state silently: no recovery push.
	client.digestsErr = nil
	tickDeadmanGuards(client, notifier, statePath, cfg, clk)
	if len(notifier.calls) != 1 {
		t.Fatalf("recovery must stay silent, got %d calls: %+v", len(notifier.calls), notifier.calls)
	}
	state, err := notify.LoadOutageState(statePath)
	if err != nil {
		t.Fatalf("LoadOutageState: %v", err)
	}
	if state.UnreachableSince != nil {
		t.Fatalf("recovery must clear the outage state, got %+v", state)
	}
}

func TestDeadmanUnreachableBelowThresholdIsSilent(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), deadmanStateFile)
	client := &fakeDeadmanAPI{digestsErr: errors.New("connection refused")}
	notifier := &fakeLocalNotifier{}
	clk := &movableClock{at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	cfg := noInterferenceConfig(15 * time.Minute)

	// 11 checks a minute apart: unreachable from minute 0 through minute 10 only.
	for i := 0; i <= 10; i++ {
		tickDeadmanGuards(client, notifier, statePath, cfg, clk)
		clk.at = clk.at.Add(time.Minute)
	}
	if len(notifier.calls) != 0 {
		t.Fatalf("want no push while unreachable stays below --max-unreachable, got %d: %+v", len(notifier.calls), notifier.calls)
	}
}

func TestDeadmanReportsBrokenPrimaryNotifier(t *testing.T) {
	cases := []struct {
		name   string
		status domain.NotifierStatus
	}{
		{"unconfigured", domain.NotifierStatus{Configured: false}},
		{"three consecutive failures", domain.NotifierStatus{Configured: true, ConsecutiveFailures: 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), deadmanStateFile)
			client := &fakeDeadmanAPI{notifierStatus: tc.status}
			notifier := &fakeLocalNotifier{}
			clk := &movableClock{at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
			cfg := noInterferenceConfig(15 * time.Minute)

			res, err := checkDeadman(context.Background(), client, notifier, clk, cfg)
			if err != nil {
				t.Fatalf("checkDeadman: %v", err)
			}
			checkDeadmanGuards(context.Background(), client, notifier, statePath, cfg.MaxUnreachable, res.WatcherReachable, res.CheckedAt)

			if len(notifier.calls) != 1 {
				t.Fatalf("want exactly one local P0 push for a broken primary notifier, got %d: %+v", len(notifier.calls), notifier.calls)
			}
			if notifier.calls[0].Tier != domain.InboxP0 {
				t.Fatalf("want P0 tier, got %q", notifier.calls[0].Tier)
			}
		})
	}
}
