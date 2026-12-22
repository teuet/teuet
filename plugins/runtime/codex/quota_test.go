package main

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// Captured account/rateLimits/read response from the installed CLI. The replay
// exercises parseCodexQuota through Probe.
//
//go:embed testdata/rate-limits.json
var codexQuotaCapture string

func TestCodexQuotaReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     string
		window    string
		remaining float64
		units     int
		reset     int64
	}{
		{"captured weekly primary", codexQuotaCapture, "weekly", 100, 10000, 1798285276},
		{"tightest codex window", `{"id":2,"result":{"rateLimitsByLimitId":{
			"codex":{"limitId":"codex","primary":{"usedPercent":10,"windowDurationMins":10080,"resetsAt":1798285276},
			"secondary":{"usedPercent":68.25,"windowDurationMins":300,"resetsAt":1798285300}},
			"other":{"limitId":"other","primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1798285400}}}}}`,
			"5h", 31.75, 3175, 1798285300},
		{"flat snapshot skips invalid window", `{"id":2,"result":{"rateLimits":{"limitId":"codex",
			"primary":{"usedPercent":"100","windowDurationMins":300,"resetsAt":1798285400},
			"secondary":{"usedPercent":29,"windowDurationMins":10080,"resetsAt":1798285276}}}}`,
			"weekly", 71, 7100, 1798285276},
		{"exhausted", `{"id":2,"result":{"rateLimits":{"limitId":"codex",
			"primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1798285300}}}}`,
			"5h", 0, 0, 1798285300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, pid := probeCodexQuota(t, tc.reply, "")
			if !resp.OK || resp.Error != nil || resp.QuotaUnavailable != "" {
				t.Fatalf("Probe() = %+v, want successful quota read", resp)
			}
			if resp.Window != tc.window || resp.ResetsAt == nil || *resp.ResetsAt != time.Unix(tc.reset, 0).UTC() ||
				resp.RemainingPercent == nil || *resp.RemainingPercent != tc.remaining ||
				resp.RemainingUnits == nil || *resp.RemainingUnits != tc.units ||
				resp.CapacityUnits == nil || *resp.CapacityUnits != 10000 {
				t.Fatalf("Probe() = %+v, want %s, reset %d, %g%%, %d/10000", resp, tc.window, tc.reset, tc.remaining, tc.units)
			}
			at := time.Unix(tc.reset-60, 0).UTC()
			decision := broker.New(nil).ClassifyProbe(domain.PoolSnapshot{
				Circuit: domain.CircuitOpen, RetryAt: resp.ResetsAt,
			}, broker.ProbeInput{
				OK: resp.OK, At: at, RemainingUnits: resp.RemainingUnits, CapacityUnits: resp.CapacityUnits,
			})
			if decision.CircuitClosed != (tc.units > 0) {
				t.Fatalf("circuit closed = %t with %d units and a future hold", decision.CircuitClosed, tc.units)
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
		{"missing codex limit", `{"id":2,"result":{"rateLimitsByLimitId":{"other":{"limitId":"other","primary":{"usedPercent":0,"windowDurationMins":300}}},"rateLimits":{"limitId":"other","primary":{"usedPercent":0,"windowDurationMins":300}}}}`, "", plugin.QuotaUnexpectedShape},
		{"missing usage", `{"id":2,"result":{"rateLimits":{"limitId":"codex","primary":{"windowDurationMins":300}}}}`, "", plugin.QuotaUnexpectedShape},
		{"RPC failure", `{"id":2,"error":{"code":-32000,"message":"Rate limits unavailable"}}`, "", plugin.QuotaSourceUnavailable},
		{"stalled server", "", "stall", plugin.QuotaSourceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, pid := probeCodexQuota(t, tc.reply, tc.mode)
			if !resp.OK || resp.Error != nil || resp.QuotaUnavailable != tc.reason ||
				resp.RemainingPercent != nil || resp.RemainingUnits != nil || resp.CapacityUnits != nil ||
				resp.ResetsAt != nil || resp.Window != "" {
				t.Fatalf("Probe() = %+v, want auth success with %q and no quota data", resp, tc.reason)
			}
			assertCodexQuotaProcessReaped(t, pid)
		})
	}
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
printf '%s\n' "$$" > "$TEST_PID"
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
	ctx, cancel := context.WithTimeout(t.Context(), 2*codexQuotaTimeout)
	defer cancel()
	adapter := &codexAdapter{binary: bin}
	if mode == "stall" {
		// Long enough for the script to record its PID before the timeout kills it.
		adapter.quotaTimeout = time.Second
	}
	resp, err := adapter.Probe(ctx, plugin.ProbeRequest{Env: map[string]string{
		"TEST_REPLY": strings.ReplaceAll(strings.TrimSpace(reply), "\n", " "), "TEST_MODE": mode,
		"TEST_PID": pidFile, "TEST_VIOLATION": violations,
	}})
	if err != nil {
		t.Fatalf("Probe() error: %v", err)
	}
	if data, err := os.ReadFile(violations); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fake Codex reported a protocol violation: %s (%v)", data, err)
	}
	pid, err := os.ReadFile(pidFile)
	if mode == "logged-out" {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("app-server ran after a login failure: %q (%v)", pid, err)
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
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Release()
	if err := proc.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("fake Codex PID %d was not reaped: %v", pid, err)
	}
}
