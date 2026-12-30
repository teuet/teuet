package main

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// Captured account/rateLimits/read response from the installed CLI. The replay
// exercises parseCodexQuota through Probe.
//
//go:embed testdata/rate-limits.json
var codexQuotaCapture string

func TestCodexQuotaReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		windows     []string
		remaining   []float64
		reset       int64
	}{
		{"captured weekly primary", codexQuotaCapture, []string{"weekly"}, []float64{100}, 1798285276},
		{"all keyed windows, with a model limit", `{"id":2,"result":{
			"rateLimits":{"limitId":"codex","primary":{"usedPercent":10,"windowDurationMins":10080}},
			"rateLimitsByLimitId":{
			"codex":{"limitId":"codex","primary":{"usedPercent":10,"windowDurationMins":10080,"resetsAt":1798285276},
			"secondary":{"usedPercent":68.25,"windowDurationMins":300}},
			"gpt-example":{"limitId":"gpt-example","primary":{"usedPercent":90,"windowDurationMins":10080}},
			"other":{"limitId":"other","primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":"invalid"}}}}}`,
			[]string{"weekly", "5h", "weekly gpt-example", "5h other"}, []float64{90, 31.75, 10, 0}, 1798285276},
		{"flat snapshot skips invalid window", `{"id":2,"result":{"rateLimits":{"limitId":"codex",
			"primary":{"usedPercent":"100","windowDurationMins":300,"resetsAt":1798285400},
			"secondary":{"usedPercent":29,"windowDurationMins":10080,"resetsAt":1798285276}}}}`,
			[]string{"weekly"}, []float64{71}, 1798285276},
		{"exhausted", `{"id":2,"result":{"rateLimits":{"limitId":"codex",
			"primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1798285300}}}}`,
			[]string{"5h"}, []float64{0}, 1798285300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, pid := probeCodexQuota(t, tc.reply, "")
			if !resp.OK || resp.Error != nil || resp.QuotaUnavailable != "" || len(resp.Windows) != len(tc.windows) {
				t.Fatalf("Probe() = %+v, want %d measured windows", resp, len(tc.windows))
			}
			for i, w := range resp.Windows {
				if w.Name != tc.windows[i] || w.RemainingPercent == nil || *w.RemainingPercent != tc.remaining[i] || w.Informational != (w.Name == "5h other") {
					t.Errorf("window %d = %+v, want %s at %g%%", i, w, tc.windows[i], tc.remaining[i])
				}
			}
			if reset := resp.Windows[0].ResetsAt; reset == nil || !reset.Equal(time.Unix(tc.reset, 0)) {
				t.Errorf("first window reset = %v, want %d", reset, tc.reset)
			}
			assertCodexQuotaProcessReaped(t, pid)
		})
	}
}

func TestCodexQuotaUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, reply, mode, reason string
	}{
		{"malformed", `{"id":2,`, "", plugin.QuotaUnexpectedShape},
		{"missing limit ID", `{"id":2,"result":{"rateLimits":{"primary":{"usedPercent":0,"windowDurationMins":300}}}}`, "", plugin.QuotaUnexpectedShape},
		{"missing usage", `{"id":2,"result":{"rateLimits":{"limitId":"codex","primary":{"windowDurationMins":300}}}}`, "", plugin.QuotaUnexpectedShape},
		{"RPC failure", `{"id":2,"error":{"code":-32000,"message":"Rate limits unavailable"}}`, "", plugin.QuotaSourceUnavailable},
		{"expired quota budget", "", "expired", plugin.QuotaSourceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, pid := probeCodexQuota(t, tc.reply, tc.mode)
			if !resp.OK || resp.Error != nil || resp.QuotaUnavailable != tc.reason ||
				resp.RemainingPercent != nil || resp.RemainingUnits != nil || resp.CapacityUnits != nil ||
				resp.ResetsAt != nil || resp.Window != "" || len(resp.Windows) != 0 {
				t.Fatalf("Probe() = %+v, want auth success with %q and no quota data", resp, tc.reason)
			}
			if tc.mode != "expired" {
				assertCodexQuotaProcessReaped(t, pid)
			}
		})
	}
	t.Run("cancel a stalled quota RPC", func(t *testing.T) {
		resp, pid := probeCodexQuota(t, "", "stall")
		if !resp.OK || resp.QuotaUnavailable != plugin.QuotaSourceUnavailable {
			t.Fatalf("quota read = %+v, want auth success and unavailable quota", resp)
		}
		assertCodexQuotaProcessReaped(t, pid)
	})
	t.Run("login failure skips quota", func(t *testing.T) {
		resp, _ := probeCodexQuota(t, "", "logged-out")
		if resp.OK || resp.Error == nil || resp.Error.Class != plugin.ErrorAuth || resp.QuotaUnavailable != "" {
			t.Fatalf("Probe() = %+v, want auth failure", resp)
		}
	})
}

func probeCodexQuota(t *testing.T, reply, mode string) (plugin.ProbeResponse, string) {
	t.Helper()
	dir := t.TempDir()
	bin := writeScript(t, dir, "codex", `#!/bin/sh
fail() {
  printf 'unexpected command or request: %s\n' "$*" > "$TEST_VIOLATION"
  exit 1
}
case "$1 $2" in
  'exec --help') echo 'Usage: --json -C --sandbox -m -c --add-dir --skip-git-repo-check'; exit 0 ;;
  'login status')
    if [ "$TEST_MODE" = logged-out ]; then
      echo 'Not logged in' >&2
      exit 1
    fi
    echo 'Logged in using ChatGPT' >&2
    exit 0
    ;;
  'app-server --stdio') ;;
  'exec --json')
    for arg in "$@"; do
      [ "$arg" != --help ] || exit 0
    done
    fail "$@"
    ;;
  *) fail "$@" ;;
esac
[ "$#" = 2 ] && [ "$TEST_MODE" != logged-out ] || fail "$@"
IFS= read -r line && [ "$line" = '{"id":1,"method":"initialize","params":{"clientInfo":{"name":"teuet","version":"1.0"}}}' ] || fail "$line"
printf '%s\n' '{"method":"server/notice","params":{}}' '{"id":1,"result":{}}'
IFS= read -r line && [ "$line" = '{"method":"initialized"}' ] || fail "$line"
IFS= read -r line && [ "$line" = '{"id":2,"method":"account/rateLimits/read"}' ] || fail "$line"
if [ -r "/proc/$$/winpid" ]; then
  cat "/proc/$$/winpid" > "$TEST_PID"
else
  printf '%s\n' "$$" > "$TEST_PID"
fi
if [ "$TEST_MODE" = stall ]; then
  exec sleep 60
fi
printf '%s\n' '{"method":"account/rateLimits/updated","params":{}}' '{"id":3,"error":{"code":-32000}}' "$TEST_REPLY"
if IFS= read -r line; then
  fail "$line"
fi
`)
	pidFile, violations := filepath.Join(dir, "pid"), filepath.Join(dir, "violations")
	// The outer deadline is a watchdog. A quota timeout must preserve auth success
	// while this parent context is still active.
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	adapter := &codexAdapter{binary: bin}
	env := map[string]string{
		"TEST_REPLY": strings.ReplaceAll(strings.TrimSpace(reply), "\n", " "), "TEST_MODE": mode,
		"TEST_PID": pidFile, "TEST_VIOLATION": violations,
	}
	models := []string{"gpt-example"}
	var resp plugin.ProbeResponse
	var err error
	switch mode {
	case "stall":
		adapter.quotaTimeout = testcmd.WaitTimeout
		quotaCtx, stop := context.WithCancel(ctx)
		resp.OK = true
		done := make(chan struct{})
		go func() {
			defer close(done)
			adapter.applyCodexUsage(quotaCtx, dir, bin, plugin.MergeEnv(nil, env), models, &resp)
		}()
		defer func() { stop(); <-done }()
		if err := testcmd.WaitFor(ctx, func() bool {
			raw, err := os.ReadFile(pidFile)
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			return err == nil && parseErr == nil && pid > 0
		}); err != nil {
			t.Fatalf("app-server did not receive quota request: %v", err)
		}
		stop()
		<-done
	case "expired":
		adapter.quotaTimeout = -time.Nanosecond
		resp, err = adapter.Probe(ctx, plugin.ProbeRequest{Models: models, Env: env})
	default:
		resp, err = adapter.Probe(ctx, plugin.ProbeRequest{Models: models, Env: env})
	}
	if err != nil {
		t.Fatalf("Probe() error: %v", err)
	}
	if data, err := os.ReadFile(violations); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fake Codex reported a protocol violation: %s (%v)", data, err)
	}
	pid, err := os.ReadFile(pidFile)
	if mode == "logged-out" || mode == "expired" {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("app-server ran in %s case: %q (%v)", mode, pid, err)
		}
	} else if err != nil {
		t.Fatalf("fake Codex did not receive the quota request: %v", err)
	}
	return resp, strings.TrimSpace(string(pid))
}

func assertCodexQuotaProcessReaped(t *testing.T, pidText string) {
	t.Helper()
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		t.Fatalf("invalid fake Codex PID %q", pidText)
	}
	if !testutil.ProcessGone(pid) {
		t.Fatalf("fake Codex PID %d was not reaped", pid)
	}
}
