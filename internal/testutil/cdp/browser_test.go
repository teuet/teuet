//go:build unix

package cdp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/teuet/teuet/internal/testutil"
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
		ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitTimeout)
		defer cancel()
		page := Start(t, ctx, bin)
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
		ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitTimeout)
		defer cancel()
		page := Start(t, ctx, bin)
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
	mu       sync.Mutex
	failed   bool
	logs     []string
	cleanups []func()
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
		ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitTimeout)
		defer cancel()
		page := Start(t, ctx, bin)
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
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitTimeout)
	defer cancel()
	page := Start(t, ctx, bin)
	page.Navigate(t, srv.URL+"/")
	if _, exception := page.evaluate(t, `location.reload(), new Promise(() => {})`); exception == "" {
		t.Fatal("the call survived the navigation")
	}
	page.Wait(t, `document.title === "ok"`)
}
