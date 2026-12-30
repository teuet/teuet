// Package cdp drives headless Chromium through its local debugging pipe in tests.
package cdp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// WaitTimeout is the single limit for waiting on a page condition or CDP call.
const WaitTimeout = testcmd.WaitTimeout

const (
	networkChanged = "net::ERR_NETWORK_CHANGED"
	loadRetryPause = 100 * time.Millisecond
)

// maxConcurrentBrowsers caps how many Chromium processes run at once in a test
// binary so parallel tests do not starve a busy host.
const maxConcurrentBrowsers = 4

func RequireChromium(t testing.TB) string {
	t.Helper()
	requireBrowserPlatform(t)
	// CI runners ship a browser that cannot launch cleanly (no sandbox, no D-Bus), so the
	// browser end-to-end tests are opt-in there: they run locally when Chromium is present
	// and skip under CI unless explicitly required.
	if os.Getenv("CI") != "" && os.Getenv("TEUET_REQUIRE_BROWSER") != "1" {
		t.Skip("browser tests skipped under CI; set TEUET_REQUIRE_BROWSER=1 to force")
	}
	if bin := strings.TrimSpace(os.Getenv("TEUET_CHROMIUM")); bin != "" {
		if info, err := os.Stat(bin); err == nil && !info.IsDir() {
			return bin
		}
	}
	home, _ := os.UserHomeDir()
	for _, pattern := range []string{
		"chromium_headless_shell*/chrome-headless-shell-linux*/chrome-headless-shell",
		"chromium*/chrome-linux*/chrome",
	} {
		matches, _ := filepath.Glob(filepath.Join(home, ".cache/ms-playwright", pattern))
		if len(matches) > 0 {
			return matches[len(matches)-1]
		}
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if bin, err := exec.LookPath(name); err == nil {
			return bin
		}
	}
	if os.Getenv("TEUET_REQUIRE_BROWSER") == "1" {
		t.Fatal("TEUET_REQUIRE_BROWSER=1 but Chromium is unavailable")
	}
	t.Skip("Chromium is unavailable")
	return ""
}

// browserProcess owns one headless Chromium process and its profile directory.
// At most one Page uses a browserProcess at a time; idle processes wait in the
// package pool for the next Start call in the same test binary.
type browserProcess struct {
	bin      string
	cmd      *exec.Cmd
	in, out  *os.File
	messages *bufio.Scanner
	profile  string
	logPath  string
	nextID   int
	exited   chan struct{}
	exitErr  error
}

var (
	poolMu       sync.Mutex
	idleBrowsers = map[string][]*browserProcess{}
	startedCount atomic.Int64

	slotsMu         sync.Mutex
	browserSlots    chan struct{}
	slotWaitTimeout = WaitTimeout
	activeBrowsers  = map[string]bool{}
)

func maxBrowsers() int {
	n := min(runtime.GOMAXPROCS(0), maxConcurrentBrowsers)
	if n < 1 {
		return 1
	}
	return n
}

func claimBrowserOwner(name string) error {
	if name == "" {
		return nil
	}
	slotsMu.Lock()
	defer slotsMu.Unlock()
	if activeBrowsers[name] {
		return fmt.Errorf("%s already holds an open browser; use a subtest before starting another", name)
	}
	for holder := range activeBrowsers {
		if strings.HasPrefix(name, holder+"/") {
			return fmt.Errorf("subtest %s cannot start a browser while parent %s holds one", name, holder)
		}
		if strings.HasPrefix(holder, name+"/") {
			return fmt.Errorf("%s cannot start a browser while subtest %s holds one", name, holder)
		}
	}
	activeBrowsers[name] = true
	return nil
}

func releaseBrowserOwner(name string) {
	if name == "" {
		return
	}
	slotsMu.Lock()
	delete(activeBrowsers, name)
	slotsMu.Unlock()
}

func acquireSlot(t testing.TB, ctx context.Context) (chan struct{}, error) {
	slotsMu.Lock()
	if browserSlots == nil {
		browserSlots = make(chan struct{}, maxBrowsers())
	}
	slots := browserSlots
	timeout := slotWaitTimeout
	slotsMu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return slots, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("%s could not acquire a browser slot within %s", t.Name(), timeout)
	}
}

func releaseSlot(slots chan struct{}) {
	<-slots
}

func acquireBrowser(t testing.TB, ctx context.Context, bin string) (*browserProcess, chan struct{}) {
	t.Helper()
	name := t.Name()
	if err := claimBrowserOwner(name); err != nil {
		t.Fatalf("browser failed to start: %v", err)
	}
	slots, err := acquireSlot(t, ctx)
	if err != nil {
		releaseBrowserOwner(name)
		t.Fatalf("browser failed to start: %v", err)
	}
	for {
		poolMu.Lock()
		list := idleBrowsers[bin]
		if len(list) == 0 {
			poolMu.Unlock()
			break
		}
		proc := list[len(list)-1]
		idleBrowsers[bin] = list[:len(list)-1]
		poolMu.Unlock()
		if proc.hasExited() {
			proc.kill(nil)
			continue
		}
		return proc, slots
	}
	proc, err := startBrowser(bin)
	if err != nil {
		releaseSlot(slots)
		releaseBrowserOwner(name)
		t.Fatalf("browser failed to start (%s): %v", bin, err)
	}
	return proc, slots
}

func releaseBrowser(proc *browserProcess) {
	poolMu.Lock()
	idleBrowsers[proc.bin] = append(idleBrowsers[proc.bin], proc)
	poolMu.Unlock()
}

func startBrowser(bin string) (*browserProcess, error) {
	// Chrome reads NUL-delimited requests on fd 3 and writes responses on fd 4.
	chromeRead, send, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	receive, chromeWrite, err := os.Pipe()
	if err != nil {
		_ = chromeRead.Close()
		_ = send.Close()
		return nil, err
	}

	profile, err := os.MkdirTemp("", "teuet-cdp-*")
	if err != nil {
		_ = chromeRead.Close()
		_ = send.Close()
		_ = receive.Close()
		_ = chromeWrite.Close()
		return nil, err
	}
	logPath := filepath.Join(profile, "chrome.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		_ = chromeRead.Close()
		_ = send.Close()
		_ = receive.Close()
		_ = chromeWrite.Close()
		_ = os.RemoveAll(profile)
		return nil, err
	}

	// Run Chromium under a shell leader in its own process group. When the test binary
	// ends (normally, after a panic, or on timeout), the OS closes the debugging pipes,
	// Chromium exits on EOF, and the shell removes the profile directory without needing
	// a TestMain in any package.
	cmd := exec.Command("/bin/sh", "-c",
		`"$@"; st=$?; trap '' TERM; kill -TERM 0 2>/dev/null; rm -rf "$TEUET_CDP_PROFILE"; exit $st`,
		"cdp-browser", bin,
		"--headless", "--no-sandbox", "--disable-gpu",
		"--disable-dev-shm-usage", "--remote-debugging-pipe",
		"--disable-background-networking", "--disable-component-update", "--no-first-run",
		// Resolve loopback fixtures and the origin explicitly requested by the demo page.
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.*, EXCLUDE [::1], EXCLUDE localhost, EXCLUDE *.localhost, EXCLUDE challenges.cloudflare.com",
		"--user-data-dir="+profile, "about:blank",
	)
	cmd.Env = append(os.Environ(), "TEUET_CDP_PROFILE="+profile)
	cmd.ExtraFiles = []*os.File{chromeRead, chromeWrite}
	cmd.Stderr = logFile
	// Own process group: renderer/zygote children must die with Chrome, or they keep
	// writing into the profile while cleanup removes it.
	configureBrowserProcess(cmd)
	err = cmd.Start()
	_ = chromeRead.Close()
	_ = chromeWrite.Close()
	_ = logFile.Close()
	if err != nil {
		_ = send.Close()
		_ = receive.Close()
		_ = os.RemoveAll(profile)
		return nil, err
	}
	startedCount.Add(1)

	scan := bufio.NewScanner(receive)
	scan.Buffer(nil, 24<<20)
	scan.Split(func(data []byte, eof bool) (int, []byte, error) {
		if end := bytes.IndexByte(data, 0); end >= 0 {
			return end + 1, data[:end], nil
		}
		if eof && len(data) != 0 {
			return 0, nil, fmt.Errorf("unterminated CDP frame")
		}
		return 0, nil, nil
	})
	proc := &browserProcess{
		bin:      bin,
		cmd:      cmd,
		in:       send,
		out:      receive,
		messages: scan,
		profile:  profile,
		logPath:  logPath,
		exited:   make(chan struct{}),
	}
	go func() {
		proc.exitErr = cmd.Wait()
		close(proc.exited)
	}()
	return proc, nil
}

func (b *browserProcess) hasExited() bool {
	select {
	case <-b.exited:
		return true
	default:
		return false
	}
}

func (b *browserProcess) waitExit() (error, bool) {
	select {
	case <-b.exited:
		return b.exitErr, true
	case <-time.After(time.Second):
		return nil, false
	}
}

func formatExit(err error) string {
	if err == nil {
		return "exited with status 0"
	}
	return err.Error()
}

func (b *browserProcess) pipeError(method string, err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		if b.hasExited() {
			return fmt.Errorf("browser died during CDP %s: %s", method, formatExit(b.exitErr))
		}
		return fmt.Errorf("browser did not respond to CDP %s within %s", method, WaitTimeout)
	}
	if exitErr, exited := b.waitExit(); exited {
		return fmt.Errorf("browser died during CDP %s: %s", method, formatExit(exitErr))
	}
	if err != nil {
		return fmt.Errorf("browser died during CDP %s: %w", method, err)
	}
	return fmt.Errorf("browser died during CDP %s: debugging pipe closed", method)
}

func (b *browserProcess) kill(t testing.TB) {
	_ = b.in.Close()
	_ = b.out.Close()
	killBrowserProcess(b.cmd)
	<-b.exited
	if t != nil && t.Failed() {
		data, _ := os.ReadFile(b.logPath)
		t.Logf("Chromium stderr:\n%s", data[max(0, len(data)-2500):])
	}
	_ = os.RemoveAll(b.profile)
}

func (b *browserProcess) roundTrip(ctx context.Context, session, method string, params map[string]any, result any, onEvent func(session, method string, params json.RawMessage)) error {
	b.nextID++
	id := b.nextID
	message := struct {
		ID      int            `json:"id"`
		Method  string         `json:"method"`
		Params  map[string]any `json:"params,omitempty"`
		Session string         `json:"sessionId,omitempty"`
	}{id, method, params, session}
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		now := time.Now()
		_ = b.in.SetWriteDeadline(now)
		_ = b.out.SetReadDeadline(now)
	})
	defer stop()

	deadline := time.Now().Add(WaitTimeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := b.in.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if err := b.out.SetReadDeadline(deadline); err != nil {
		return err
	}
	if _, err := b.in.Write(append(body, 0)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return b.pipeError(method, err)
	}
	for b.messages.Scan() {
		if len(b.messages.Bytes()) == 0 {
			continue
		}
		var response struct {
			ID        int
			SessionID string `json:"sessionId"`
			Method    string
			Result    json.RawMessage
			Params    json.RawMessage
			Error     *struct{ Message string }
		}
		if err := json.Unmarshal(b.messages.Bytes(), &response); err != nil {
			return err
		}
		if response.ID != id {
			if onEvent != nil {
				onEvent(response.SessionID, response.Method, response.Params)
			}
			continue
		}
		if response.Error != nil {
			return fmt.Errorf("CDP %s: %s", method, response.Error.Message)
		}
		if result != nil {
			if err := json.Unmarshal(response.Result, result); err != nil {
				return err
			}
		}
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return b.pipeError(method, b.messages.Err())
}

// Page is a single browser tab. Test actions are synchronous.
type Page struct {
	ctx            context.Context
	mu             sync.Mutex
	proc           *browserProcess
	owner          string
	slots          chan struct{}
	browserContext string
	session        string
	inCall         bool
	broken         bool
	disposed       bool
	disposeErr     error
	stopAfter      func() bool
	navigated      bool
	allowBootstrap bool
	errors         []string
	warnings       []string
	loadAddress    string
	loadRetries    int
	loadStarted    time.Time
	loadTimeout    time.Duration // zero means WaitTimeout
	retryPause     time.Duration // zero means loadRetryPause
	loadLogStart   int
	loadSequence   int
	loadErr        loadFailure
	abandoningLoad bool
	interrupted    bool

	netMu  sync.Mutex
	netReq map[string]*netTiming // requestId -> timing, while in flight or finished
}

// netTiming is one network request's wall-clock span, in CDP's own timestamp units (seconds,
// monotonic within a session but not tied to any particular epoch -- only differences between
// them are meaningful).
type netTiming struct {
	url        string
	start, end float64
	bytes      int
	load       int
}

func Start(t testing.TB, ctx context.Context, bin string) *Page {
	requireBrowserPlatform(t)
	t.Helper()
	proc, slots := acquireBrowser(t, ctx, bin)
	page := &Page{ctx: ctx, proc: proc, owner: t.Name(), slots: slots}
	// Dispose the browser context as soon as ctx is cancelled (for example by a test's
	// defer cancel() running before defer srv.Close()), so open SSE connections close
	// before httptest.Server.Close waits on them. The browser process stays owned by
	// this Page until t.Cleanup decides whether to reuse or kill it.
	page.stopAfter = context.AfterFunc(ctx, page.onContextDone)
	t.Cleanup(func() { page.close(t) })

	startCall := func(method string, params map[string]any, result any) {
		t.Helper()
		if err := page.call(t, method, params, result); err != nil {
			t.Fatalf("browser failed to start (%s): %v", bin, err)
		}
	}

	var bc struct{ BrowserContextID string }
	startCall("Target.createBrowserContext", nil, &bc)
	page.mu.Lock()
	page.browserContext = bc.BrowserContextID
	page.mu.Unlock()

	var target struct{ TargetID string }
	startCall("Target.createTarget", map[string]any{
		"url":              "about:blank",
		"browserContextId": bc.BrowserContextID,
	}, &target)
	var session struct{ SessionID string }
	startCall("Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &session)
	page.session = session.SessionID
	for _, method := range []string{"Runtime.enable", "Network.enable", "Log.enable"} {
		startCall(method, nil, nil)
	}
	startCall("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false,
	}, nil)
	return page
}

func (p *Page) onContextDone() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.proc == nil || p.disposed {
		return
	}
	if p.inCall {
		p.broken = true
		now := time.Now()
		_ = p.proc.in.SetWriteDeadline(now)
		_ = p.proc.out.SetReadDeadline(now)
		return
	}
	if p.browserContext == "" {
		return
	}
	disposeCtx, cancel := context.WithTimeout(context.Background(), WaitTimeout)
	err := p.proc.roundTrip(disposeCtx, "", "Target.disposeBrowserContext", map[string]any{
		"browserContextId": p.browserContext,
	}, nil, nil)
	cancel()
	p.disposed = true
	if err != nil {
		p.disposeErr = err
		killBrowserProcess(p.proc.cmd)
	}
}

func (p *Page) close(t testing.TB) {
	if p.stopAfter != nil {
		p.stopAfter()
	}
	p.mu.Lock()
	proc := p.proc
	p.proc = nil
	owner := p.owner
	slots := p.slots
	p.slots = nil
	broken := p.broken || p.disposeErr != nil
	disposed := p.disposed
	bc := p.browserContext
	p.mu.Unlock()
	if proc == nil {
		return
	}
	defer func() {
		releaseBrowserOwner(owner)
		if slots != nil {
			releaseSlot(slots)
		}
	}()
	if t.Failed() || broken || errors.Is(p.ctx.Err(), context.DeadlineExceeded) || bc == "" || proc.hasExited() {
		proc.kill(t)
		return
	}
	if !disposed {
		disposeCtx, cancel := context.WithTimeout(context.Background(), WaitTimeout)
		err := proc.roundTrip(disposeCtx, "", "Target.disposeBrowserContext", map[string]any{
			"browserContextId": bc,
		}, nil, nil)
		cancel()
		if err != nil {
			proc.kill(t)
			return
		}
	}
	releaseBrowser(proc)
}

func (p *Page) Call(t testing.TB, method string, params map[string]any, result any) {
	t.Helper()
	p.endLoad(t)
	if err := p.call(t, method, params, result); err != nil {
		t.Fatal(err)
	}
	p.checkLoad(t)
}

func (p *Page) call(t testing.TB, method string, params map[string]any, result any) error {
	t.Helper()
	p.mu.Lock()
	if p.proc == nil || p.broken || p.disposed {
		p.broken = true
		p.mu.Unlock()
		if err := p.ctx.Err(); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("CDP %s: page is closed", method)
	}
	if err := p.ctx.Err(); err != nil {
		p.broken = true
		p.mu.Unlock()
		t.Fatal(err)
	}
	proc := p.proc
	bc := p.browserContext
	p.inCall = true
	p.mu.Unlock()

	session := p.session
	if strings.HasPrefix(method, "Browser.") || strings.HasPrefix(method, "Target.") {
		session = ""
	}
	if method == "Browser.setDownloadBehavior" && bc != "" {
		if _, ok := params["browserContextId"]; !ok {
			scoped := make(map[string]any, len(params)+1)
			for k, v := range params {
				scoped[k] = v
			}
			scoped["browserContextId"] = bc
			params = scoped
		}
	}
	err := proc.roundTrip(p.ctx, session, method, params, result, func(evSession, evMethod string, evParams json.RawMessage) {
		if evSession == "" || evSession == p.session {
			p.inspect(t, evMethod, evParams)
		}
	})

	p.mu.Lock()
	p.inCall = false
	if err != nil && !navigated(err) {
		p.broken = true
	}
	p.mu.Unlock()
	return err
}

// navigated reports that the page loaded another document during the call; it stays usable.
func navigated(err error) bool {
	return strings.Contains(err.Error(), "Inspected target navigated or closed")
}

func (p *Page) inspect(t testing.TB, method string, params json.RawMessage) {
	t.Helper()
	var event struct {
		Type              string
		Canceled          bool
		ErrorText         string
		BlockedReason     string
		RequestID         string `json:"requestId"`
		Timestamp         float64
		EncodedDataLength int
		Request           struct{ URL string }
		Response          struct {
			URL               string
			Status            int
			EncodedDataLength int
		}
		Entry struct {
			Level string
			Text  string
			URL   string
		}
	}
	switch method {
	case "Runtime.exceptionThrown":
		p.errors = append(p.errors, "uncaught JavaScript exception: "+string(params))
	case "Runtime.consoleAPICalled", "Log.entryAdded", "Network.responseReceived", "Network.loadingFailed",
		"Network.requestWillBeSent", "Network.dataReceived", "Network.loadingFinished":
		check(t, json.Unmarshal(params, &event))
		switch method {
		case "Runtime.consoleAPICalled":
			if event.Type == "error" {
				p.errors = append(p.errors, "console.error: "+string(params))
			}
		case "Log.entryAdded":
			if event.Entry.Level == "error" &&
				event.Entry.Text != networkChanged &&
				event.Entry.Text != "Failed to load resource: "+networkChanged &&
				!(p.bootstrapUnauthorized(event.Entry.URL) && strings.Contains(event.Entry.Text, "401")) &&
				!demoConfigProbe(event.Entry.URL) {
				p.errors = append(p.errors, event.Entry.Text+" ("+event.Entry.URL+")")
			}
			if event.Entry.Level == "warning" {
				p.warnings = append(p.warnings, event.Entry.Text+" ("+event.Entry.URL+")")
			}
		case "Network.responseReceived":
			p.netMu.Lock()
			if rq := p.netReq[event.RequestID]; rq != nil {
				rq.bytes += event.Response.EncodedDataLength
			}
			p.netMu.Unlock()
			if event.Response.Status >= 400 && !strings.HasSuffix(event.Response.URL, "/favicon.ico") &&
				!(event.Response.Status == http.StatusUnauthorized && p.bootstrapUnauthorized(event.Response.URL)) &&
				!demoConfigProbe(event.Response.URL) {
				reason := fmt.Sprintf("HTTP %d", event.Response.Status)
				resource := event.Type
				// The portal uses a conflict on a deferred bundle to initiate its own reload.
				if event.Response.Status == http.StatusConflict && resource == "Script" {
					if u, err := url.Parse(event.Response.URL); err == nil && strings.HasSuffix(u.Path, ".js") && u.Query().Has("bundle") {
						resource = ""
					}
				}
				p.recordLoadFailure(resource, event.Response.URL, reason)
			}
		case "Network.loadingFailed":
			if !event.Canceled {
				address := event.RequestID
				p.netMu.Lock()
				if rq := p.netReq[event.RequestID]; rq != nil {
					address = rq.url
					if event.ErrorText == networkChanged {
						if rq.load == p.loadSequence && !p.abandoningLoad {
							p.interrupted = true
						}
						delete(p.netReq, event.RequestID)
					}
				}
				p.netMu.Unlock()
				resource := event.Type
				if event.BlockedReason == "inspector" {
					// Network.setBlockedURLs lets a caller exercise the page's error handling.
					resource = ""
				}
				p.recordLoadFailure(resource, address, event.ErrorText)
			}
		case "Network.requestWillBeSent":
			p.netMu.Lock()
			if p.netReq == nil {
				p.netReq = map[string]*netTiming{}
			}
			p.netReq[event.RequestID] = &netTiming{url: event.Request.URL, start: event.Timestamp, load: p.loadSequence}
			p.netMu.Unlock()
		case "Network.dataReceived":
			p.netMu.Lock()
			if rq := p.netReq[event.RequestID]; rq != nil {
				rq.bytes += event.EncodedDataLength
			}
			p.netMu.Unlock()
		case "Network.loadingFinished":
			p.netMu.Lock()
			if rq := p.netReq[event.RequestID]; rq != nil {
				rq.end = event.Timestamp
				rq.bytes = event.EncodedDataLength
			}
			p.netMu.Unlock()
		}
	}
}

// NetworkRequest is one request's observed wall-clock span, relative to the earliest request this
// page has recorded since the last ResetNetwork call (so Start == 0 names whichever request began
// the page's own network timeline, typically the navigated document).
type NetworkRequest struct {
	URL        string
	Start, End time.Duration
}

// ResetNetwork discards every request recorded so far. Call before Navigate when a test wants a
// clean timeline for the page it is about to load, rather than one still carrying a prior page's
// in-flight requests (the Network domain is enabled once for the page's whole lifetime, not reset
// per navigation).
func (p *Page) ResetNetwork() {
	p.netMu.Lock()
	defer p.netMu.Unlock()
	p.netReq = map[string]*netTiming{}
}

// NetworkRequests returns every request recorded so far whose URL, with any ?query stripped, ends
// in one of suffixes (an empty suffixes matches every request), ordered by start time. A request
// CDP never reported loadingFinished for (still in flight, or the page navigated away before it
// settled) is skipped: there is no end time to report for it.
func (p *Page) NetworkRequests(t testing.TB, suffixes ...string) []NetworkRequest {
	t.Helper()
	p.Eval(t, "true") // Read pending events before reading the timeline.
	p.netMu.Lock()
	defer p.netMu.Unlock()
	var origin float64
	first := true
	var out []NetworkRequest
	for _, rq := range p.netReq {
		if rq.end == 0 {
			continue
		}
		if first || rq.start < origin {
			origin = rq.start
			first = false
		}
	}
	for _, rq := range p.netReq {
		if rq.end == 0 {
			continue
		}
		path := rq.url
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
		matched := len(suffixes) == 0
		for _, suffix := range suffixes {
			if strings.HasSuffix(path, suffix) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		out = append(out, NetworkRequest{
			URL:   rq.url,
			Start: time.Duration((rq.start - origin) * float64(time.Second)),
			End:   time.Duration((rq.end - origin) * float64(time.Second)),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out
}

// NetworkTransfer counts requests started and encoded bytes received, including open streams.
func (p *Page) NetworkTransfer(t testing.TB) (requests, bytes int) {
	t.Helper()
	p.Eval(t, "true")
	p.netMu.Lock()
	defer p.netMu.Unlock()
	for _, rq := range p.netReq {
		requests++
		bytes += rq.bytes
	}
	return requests, bytes
}

// MeasureNetworkTransfer measures a fresh navigation after the page reaches ready.
func (p *Page) MeasureNetworkTransfer(t testing.TB, address, ready string) (requests, bytes int) {
	t.Helper()
	deadline := time.Now().Add(p.loadLimit())
	for {
		p.ResetNetwork()
		p.Navigate(t, address)
		p.Wait(t, ready)
		requests, bytes = p.NetworkTransfer(t)
		p.AssertClean(t)
		if !p.interrupted {
			return requests, bytes
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("measure %s: host network kept changing (%s)", address, networkChanged)
		}
	}
}

// AllowBootstrap401 lets the anonymous shell probe authenticated endpoints until sign-in.
func (p *Page) AllowBootstrap401(allow bool) {
	p.allowBootstrap = allow
}

// demoConfigProbe is the shell's unauthenticated capability check (app.js's loadDemoConfig,
// SPEC §14.4): every page load asks GET /api/v1/auth/demo/config whether the server is running
// `teuet serve --demo`, and a 404 from a fixture that never wires up demo mode is the expected,
// harmless answer, not a bug for a test to catch.
func demoConfigProbe(address string) bool {
	return strings.HasSuffix(address, "/api/v1/auth/demo/config")
}

func (p *Page) bootstrapUnauthorized(address string) bool {
	if !p.allowBootstrap {
		return false
	}
	for _, path := range []string{"/api/v1/auth/me", "/api/v1/health", "/api/v1/events/stream", "/api/v1/views/attention", "/api/v1/views/board"} {
		if strings.HasSuffix(address, path) {
			return true
		}
	}
	return false
}

func (p *Page) AssertClean(t testing.TB) {
	t.Helper()
	p.Eval(t, "true") // Read pending events before checking the log.
	if len(p.errors) != 0 {
		t.Fatalf("browser recorded %d error(s):\n%s", len(p.errors), strings.Join(p.errors, "\n"))
	}
}

func (p *Page) ResetErrors() {
	p.errors = nil
	p.loadLogStart = 0
}

// Warnings returns every console warning (CDP Log.entryAdded at level "warning") recorded since
// the page started, such as Chrome's "was preloaded ... but not used" diagnostic. Unlike
// AssertClean's error tracking, nothing here is pre-filtered: a caller that cares about warnings
// decides for itself which, if any, are expected.
func (p *Page) Warnings(t testing.TB) []string {
	t.Helper()
	p.Eval(t, "true") // Read pending events before returning the log.
	return append([]string(nil), p.warnings...)
}

func (p *Page) Navigate(t testing.TB, address string) {
	t.Helper()
	p.endLoad(t)
	p.loadAddress = address
	p.loadRetries = 0
	p.loadStarted = time.Now()
	p.loadPage(t, p.loadStarted.Add(p.loadLimit()))
}

type loadFailure struct{ address, reason string }

func (p *Page) recordLoadFailure(resource, address, reason string) {
	if reason == networkChanged {
		if !p.abandoningLoad && p.loadAddress != "" && (p.loadErr.reason == "" || p.loadErr.reason == networkChanged) {
			p.loadErr = loadFailure{address, reason}
		}
		return
	}
	// The demo page owns failures from the Turnstile script and its iframe.
	if strings.HasPrefix(address, "https://challenges.cloudflare.com/") {
		resource = ""
	}
	switch resource {
	case "Document", "Script", "Stylesheet":
		// A permanent error takes precedence if both arrive in the same CDP call.
		if p.loadErr.reason == "" || p.loadErr.reason == networkChanged {
			p.loadErr = loadFailure{address, reason}
		}
	default:
		p.errors = append(p.errors, fmt.Sprintf("%s from %s", reason, address))
	}
}

func (p *Page) endLoad(t testing.TB) {
	t.Helper()
	p.loadAddress = ""
	p.checkLoad(t)
}

func (p *Page) checkLoad(t testing.TB) {
	t.Helper()
	if p.loadErr.reason != "" {
		t.Fatalf("load %s: %s", p.loadErr.address, p.loadErr.reason)
	}
}

func (p *Page) loadLimit() time.Duration {
	if p.loadTimeout > 0 {
		return p.loadTimeout
	}
	return WaitTimeout
}

func (p *Page) loadPause() time.Duration {
	if p.retryPause > 0 {
		return p.retryPause
	}
	return loadRetryPause
}

func (p *Page) retryLoad(t testing.TB, deadline time.Time) {
	t.Helper()
	if p.loadAddress == "" || p.loadErr.reason != networkChanged {
		p.checkLoad(t)
		return
	}
	p.loadRetries++
	remaining := time.Until(deadline)
	if remaining <= 0 {
		p.failNetworkChanged(t)
	}
	timer := time.NewTimer(min(p.loadPause(), remaining))
	select {
	case <-p.ctx.Done():
		timer.Stop()
		t.Fatal(p.ctx.Err())
	case <-timer.C:
	}
	if !time.Now().Before(deadline) {
		p.failNetworkChanged(t)
	}
	p.loadErr = loadFailure{}
}

func (p *Page) failNetworkChanged(t testing.TB) {
	t.Helper()
	elapsed := time.Since(p.loadStarted)
	if elapsed >= time.Second {
		elapsed = elapsed.Round(100 * time.Millisecond)
	} else {
		elapsed = elapsed.Round(time.Millisecond)
	}
	times := "times"
	if p.loadRetries == 1 {
		times = "time"
	}
	t.Fatalf("load %s: host network kept changing (%s, %d %s in %s)",
		p.loadErr.address, p.loadErr.reason, p.loadRetries, times, elapsed)
}

func (p *Page) loadPage(t testing.TB, deadline time.Time) {
	t.Helper()
	for {
		// Force a fresh document even when the URL changes only in its hash.
		if p.navigated {
			p.abandoningLoad = true
			p.navigate(t, "about:blank", deadline)
			p.abandoningLoad = false
			p.checkLoad(t)
		}
		if p.loadRetries != 0 {
			// Measure the page under test without traffic and console errors
			// from the abandoned copy.
			p.errors = p.errors[:p.loadLogStart]
			p.netMu.Lock()
			for id, request := range p.netReq {
				if request.load == p.loadSequence {
					delete(p.netReq, id)
				}
			}
			p.netMu.Unlock()
		}
		p.loadLogStart = len(p.errors)
		p.loadSequence++
		p.interrupted = false
		p.navigated = true
		p.navigate(t, p.loadAddress, deadline)
		if p.loadErr.reason == "" {
			return
		}
		p.retryLoad(t, deadline)
	}
}

func (p *Page) navigate(t testing.TB, address string, deadline time.Time) {
	t.Helper()
	var nav struct{ ErrorText string }
	check(t, p.call(t, "Page.navigate", map[string]any{"url": address}, &nav))
	if nav.ErrorText != "" {
		p.recordLoadFailure("Document", address, nav.ErrorText)
	}
	// The portal may rewrite the hash (legacy routes redirect), so only the document must match.
	p.waitUntil(t, fmt.Sprintf("location.href.split('#')[0] === %s.split('#')[0] && document.readyState === 'complete'", jsString(address)), deadline)
}

func (p *Page) evaluate(t testing.TB, expr string) (any, string) {
	t.Helper()
	var response struct {
		Result           struct{ Value any }
		ExceptionDetails *struct {
			Text      string
			Exception struct{ Description string }
		}
	}
	if err := p.call(t, "Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true,
	}, &response); err != nil {
		if navigated(err) {
			return nil, err.Error()
		}
		t.Fatal(err)
	}
	if details := response.ExceptionDetails; details != nil {
		return nil, details.Text + " " + details.Exception.Description
	}
	return response.Result.Value, ""
}

func (p *Page) Eval(t testing.TB, expr string) any {
	t.Helper()
	p.endLoad(t)
	value, exception := p.evaluate(t, expr)
	p.checkLoad(t)
	if exception != "" {
		t.Fatalf("eval %q: %s", expr, exception)
	}
	return value
}

func (p *Page) EvalString(t testing.TB, expr string) string {
	t.Helper()
	if value := p.Eval(t, expr); value != nil {
		return fmt.Sprint(value)
	}
	return ""
}

func (p *Page) EvalInt(t testing.TB, expr string) int {
	t.Helper()
	value := p.Eval(t, expr)
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("eval %q returned %T, want number", expr, value)
	}
	return int(number)
}

func (p *Page) Wait(t testing.TB, expr string) {
	t.Helper()
	p.wait(t, expr, p.loadLimit())
}

func (p *Page) wait(t testing.TB, expr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		p.waitUntil(t, expr, deadline)
		if p.loadErr.reason == "" {
			// The first readiness check can observe async startup imports.
			// Subsequent actions and waits must keep the document's state.
			p.endLoad(t)
			return
		}
		p.retryLoad(t, deadline)
		p.loadPage(t, deadline)
	}
}

func (p *Page) waitUntil(t testing.TB, expr string, deadline time.Time) {
	t.Helper()
	if p.loadErr.reason != "" {
		return
	}
	var exception string
	for {
		var value any
		value, exception = p.evaluate(t, "Boolean("+expr+")")
		if value == true || p.loadErr.reason != "" {
			return
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-p.ctx.Done():
			t.Fatal(p.ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	if exception != "" {
		t.Fatalf("timed out waiting for %s: %s", expr, exception)
	}
	t.Fatalf("timed out waiting for %s", expr)
}

func (p *Page) WaitSelector(t testing.TB, selector string) {
	t.Helper()
	p.Wait(t, "document.querySelector("+jsString(selector)+")")
}

func (p *Page) Click(t testing.TB, selector string) {
	t.Helper()
	element := "document.querySelector(" + jsString(selector) + ")"
	p.Wait(t, element+" && !"+element+".disabled")
	p.Eval(t, element+".click()")
}

func (p *Page) SetInput(t testing.TB, selector, value string) {
	t.Helper()
	p.Eval(t, fmt.Sprintf(`(() => {
		const input = document.querySelector(%s);
		input.value = %s;
		input.dispatchEvent(new Event("input", {bubbles: true}));
		input.dispatchEvent(new Event("change", {bubbles: true}));
	})()`, jsString(selector), jsString(value)))
}

func (p *Page) Screenshot(t testing.TB) []byte {
	t.Helper()
	var response struct{ Data string }
	p.Call(t, "Page.captureScreenshot", map[string]any{"format": "png"}, &response)
	raw, err := base64.StdEncoding.DecodeString(response.Data)
	check(t, err)
	size, err := png.DecodeConfig(bytes.NewReader(raw))
	check(t, err)
	if len(raw) < 1024 || size.Width <= 0 || size.Height <= 0 {
		t.Fatalf("invalid screenshot: %dx%d, %d bytes", size.Width, size.Height, len(raw))
	}
	return raw
}

func jsString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
