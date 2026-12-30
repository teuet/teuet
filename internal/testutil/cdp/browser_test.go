//go:build unix

package cdp

import (
	"context"
	"fmt"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func drainIdleBrowsers() {
	poolMu.Lock()
	var procs []*browserProcess
	for bin, list := range idleBrowsers {
		procs = append(procs, list...)
		delete(idleBrowsers, bin)
	}
	poolMu.Unlock()
	for _, p := range procs {
		p.kill(nil)
	}
}

func TestBrowserIsReused(t *testing.T) {
	bin := RequireChromium(t)
	drainIdleBrowsers()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><html><body>ok</body></html>"))
	}))
	defer srv.Close()

	before := startedCount.Load()

	t.Run("first", func(t *testing.T) {
		page := Start(t, t.Context(), bin)
		page.Navigate(t, srv.URL+"/")
		page.Eval(t, `localStorage.setItem("owner", "alice"); document.cookie = "session=alice; path=/";`)
		if got := page.EvalString(t, `localStorage.getItem("owner")`); got != "alice" {
			t.Fatalf("first localStorage owner = %q, want alice", got)
		}
		if got := page.EvalString(t, `document.cookie`); !strings.Contains(got, "session=alice") {
			t.Fatalf("first document.cookie = %q, want session=alice", got)
		}
	})

	afterFirst := startedCount.Load()
	if afterFirst != before+1 {
		t.Fatalf("started processes after first test = %d, want %d", afterFirst-before, 1)
	}

	t.Run("second", func(t *testing.T) {
		page := Start(t, t.Context(), bin)
		page.Navigate(t, srv.URL+"/")
		if got := page.Eval(t, `localStorage.getItem("owner")`); got != nil {
			t.Fatalf("second test saw leaked localStorage owner = %v, want nil", got)
		}
		if got := page.EvalString(t, `document.cookie`); strings.Contains(got, "alice") {
			t.Fatalf("second test saw leaked cookie = %q, want empty", got)
		}
	})

	afterSecond := startedCount.Load()
	if afterSecond != before+1 {
		t.Fatalf("started processes after second test = %d, want %d (browser not reused)", afterSecond-before, 1)
	}
}

type probeTB struct {
	testing.TB
	name     string
	mu       sync.Mutex
	failed   bool
	logs     []string
	cleanups []func()
}

func (p *probeTB) Name() string {
	if p.name != "" {
		return p.name
	}
	return p.TB.Name()
}

func (p *probeTB) Helper() {}

func (p *probeTB) Cleanup(fn func()) {
	p.mu.Lock()
	p.cleanups = append(p.cleanups, fn)
	p.mu.Unlock()
}

func (p *probeTB) Fail() {
	p.mu.Lock()
	p.failed = true
	p.mu.Unlock()
}

func (p *probeTB) FailNow() {
	p.Fail()
	runtime.Goexit()
}

func (p *probeTB) Failed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failed
}

func (p *probeTB) Logf(format string, args ...any) {
	p.mu.Lock()
	p.logs = append(p.logs, fmt.Sprintf(format, args...))
	p.mu.Unlock()
}

func (p *probeTB) Fatal(args ...any) {
	p.Logf("%s", fmt.Sprint(args...))
	p.FailNow()
}

func (p *probeTB) Fatalf(format string, args ...any) {
	p.Logf(format, args...)
	p.FailNow()
}

func (p *probeTB) runCleanups() {
	for i := len(p.cleanups) - 1; i >= 0; i-- {
		p.cleanups[i]()
	}
}

func TestFailedBrowserIsNotReused(t *testing.T) {
	bin := RequireChromium(t)
	drainIdleBrowsers()

	before := startedCount.Load()

	ft := &probeTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithCancel(context.Background())
		page := Start(ft, ctx, bin)
		cancel()
		page.Eval(ft, "1")
	}()
	<-done
	ft.runCleanups()

	if !ft.Failed() {
		t.Fatal("expected cancelled-context page call to fail the test")
	}
	if !strings.Contains(strings.Join(ft.logs, "\n"), "Chromium stderr:") {
		t.Fatalf("expected Chromium stderr excerpt in failed test logs, got %v", ft.logs)
	}
	if got := startedCount.Load() - before; got != 1 {
		t.Fatalf("started processes after cancelled test = %d, want 1", got)
	}

	t.Run("next", func(t *testing.T) {
		page := Start(t, t.Context(), bin)
		if got := page.EvalInt(t, "1 + 1"); got != 2 {
			t.Fatalf("eval 1+1 = %d, want 2", got)
		}
	})

	if got := startedCount.Load() - before; got != 2 {
		t.Fatalf("started processes after next test = %d, want 2 (failed browser was reused)", got)
	}
}

// A page that loads another document during a call can be asked again.
func TestPageStaysUsableAfterNavigation(t *testing.T) {
	bin := RequireChromium(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><title>ok</title>"))
	}))
	defer srv.Close()
	page := Start(t, t.Context(), bin)
	page.Navigate(t, srv.URL+"/")
	if _, exception := page.evaluate(t, `location.reload(), new Promise(() => {})`); exception == "" {
		t.Fatal("the call survived the navigation")
	}
	page.Wait(t, `document.title === "ok"`)
}

func TestWaitTimeoutIsSingleBoundedLimit(t *testing.T) {
	if WaitTimeout < 30*time.Second || WaitTimeout >= 2*time.Minute {
		t.Fatalf("WaitTimeout = %s, want in [30s, 2m)", WaitTimeout)
	}
	if n := maxBrowsers(); n < 1 || n > maxConcurrentBrowsers {
		t.Fatalf("maxBrowsers() = %d, want in [1, %d]", n, maxConcurrentBrowsers)
	}
}

func TestBrowserFailureNamesStartupFailure(t *testing.T) {
	badBin := filepath.Join(t.TempDir(), "fake-browser")
	if err := os.WriteFile(badBin, []byte("#!/bin/sh\necho 'boom' >&2\nexit 17\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	ft := &probeTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Start(ft, t.Context(), badBin)
	}()
	<-done
	ft.runCleanups()

	if !ft.Failed() {
		t.Fatal("expected broken browser binary to fail Start")
	}
	msg := strings.Join(ft.logs, "\n")
	if !strings.Contains(msg, "browser failed to start") {
		t.Fatalf("startup failure did not name browser startup: %s", msg)
	}
	if strings.Contains(msg, "timed out waiting for") {
		t.Fatalf("startup failure misreported as page timeout: %s", msg)
	}
}

func TestBrowserFailureNamesBrowserDeath(t *testing.T) {
	bin := RequireChromium(t)
	drainIdleBrowsers()

	ft := &probeTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		page := Start(ft, t.Context(), bin)
		_ = syscall.Kill(-page.proc.cmd.Process.Pid, syscall.SIGKILL)
		page.Wait(ft, "false")
	}()
	<-done
	ft.runCleanups()

	if !ft.Failed() {
		t.Fatal("expected killed browser to fail Wait")
	}
	msg := strings.Join(ft.logs, "\n")
	if !strings.Contains(msg, "browser died") {
		t.Fatalf("death failure did not name browser death: %s", msg)
	}
	if strings.Contains(msg, "timed out waiting for") {
		t.Fatalf("death failure misreported as page timeout: %s", msg)
	}
}

func TestWrongPageFailsWithoutBrowserBlame(t *testing.T) {
	bin := RequireChromium(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><title>wrong</title>"))
	}))
	defer srv.Close()

	ft := &probeTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		page := Start(ft, t.Context(), bin)
		page.Navigate(ft, srv.URL+"/")
		page.wait(ft, `document.title === "right"`, 150*time.Millisecond)
	}()
	<-done
	ft.runCleanups()

	if !ft.Failed() {
		t.Fatal("expected wrong page condition to fail")
	}
	msg := strings.Join(ft.logs, "\n")
	if !strings.Contains(msg, `timed out waiting for document.title === "right"`) {
		t.Fatalf("wrong page failure missing expected message: %s", msg)
	}
	if strings.Contains(msg, "browser died") || strings.Contains(msg, "browser failed to start") {
		t.Fatalf("wrong page blamed browser: %s", msg)
	}
}

func withBrowserSlots(t *testing.T, limit int, timeout time.Duration) {
	t.Helper()
	slotsMu.Lock()
	prevSlots := browserSlots
	prevTimeout := slotWaitTimeout
	browserSlots = make(chan struct{}, limit)
	slotWaitTimeout = timeout
	slotsMu.Unlock()
	t.Cleanup(func() {
		slotsMu.Lock()
		browserSlots = prevSlots
		slotWaitTimeout = prevTimeout
		slotsMu.Unlock()
	})
}

func TestSecondBrowserInSameTestOrSubtestFailsInsteadOfDeadlocking(t *testing.T) {
	const childEnv = "TEUET_CDP_TEST_PARALLEL_CHILD"
	bin := RequireChromium(t)
	if os.Getenv(childEnv) == "1" {
		t.Cleanup(drainIdleBrowsers)
		t.Run("peers", func(t *testing.T) {
			withBrowserSlots(t, 2, 5*time.Second)
			var started sync.WaitGroup
			started.Add(2)
			for _, name := range []string{"first", "second"} {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					func() {
						defer started.Done()
						Start(t, t.Context(), bin)
					}()
					started.Wait()
					Start(t, t.Context(), bin)
				})
			}
		})
		t.Run("parent", func(t *testing.T) {
			withBrowserSlots(t, 1, 5*time.Second)
			Start(t, t.Context(), bin)
			t.Run("child", func(t *testing.T) {
				t.Parallel()
				Start(t, t.Context(), bin)
			})
		})
		return
	}

	// Use a separate test process so real subtests can fail and share a small parallel limit.
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.parallel=2")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	output, err := cmd.CombinedOutput()
	if status, ok := err.(*exec.ExitError); !ok || status.ExitCode() != 1 {
		t.Fatalf("expected test failures, got %v:\n%s", err, output)
	}
	for _, want := range []string{
		t.Name() + "/peers/first already holds an open browser",
		t.Name() + "/peers/second already holds an open browser",
		"subtest " + t.Name() + "/parent/child cannot start a browser while parent " + t.Name() + "/parent holds one",
	} {
		if !strings.Contains(string(output), want) {
			t.Fatalf("missing failure %q:\n%s", want, output)
		}
	}
}

func TestBrowserSlotWaitTimesOutWithTestName(t *testing.T) {
	bin := RequireChromium(t)
	drainIdleBrowsers()
	withBrowserSlots(t, 1, 150*time.Millisecond)

	holder := &probeTB{TB: t, name: "TestHolder"}
	defer holder.runCleanups()
	_ = Start(holder, t.Context(), bin)

	waiter := &probeTB{TB: t, name: "TestWaiter/blocked"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer waiter.runCleanups()
		_ = Start(waiter, t.Context(), bin)
	}()
	<-done

	if !waiter.Failed() {
		t.Fatal("expected blocked waiter to fail after bounded slot wait")
	}
	msg := strings.Join(waiter.logs, "\n")
	for _, want := range []string{"browser failed to start", "TestWaiter/blocked", "browser slot"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("slot timeout message %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "timed out waiting for") {
		t.Fatalf("slot timeout misreported as page timeout: %s", msg)
	}
}
