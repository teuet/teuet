//go:build unix

// Package cdp drives headless Chromium through its local debugging pipe in tests.
package cdp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func RequireChromium(t testing.TB) string {
	t.Helper()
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

// Page is a single browser tab. Test actions are synchronous.
type Page struct {
	ctx            context.Context
	in, out        *os.File
	messages       *bufio.Scanner
	session        string
	id             int
	navigated      bool
	allowBootstrap bool
	errors         []string
	warnings       []string

	netMu  sync.Mutex
	netReq map[string]*netTiming // requestId -> timing, while in flight or finished
}

// netTiming is one network request's wall-clock span, in CDP's own timestamp units (seconds,
// monotonic within a session but not tied to any particular epoch -- only differences between
// them are meaningful).
type netTiming struct {
	url        string
	start, end float64
}

func Start(t testing.TB, ctx context.Context, bin string) *Page {
	t.Helper()
	// Chrome reads NUL-delimited requests on fd 3 and writes responses on fd 4.
	chromeRead, send, err := os.Pipe()
	check(t, err)
	defer chromeRead.Close()
	t.Cleanup(func() { _ = send.Close() })
	receive, chromeWrite, err := os.Pipe()
	check(t, err)
	defer chromeWrite.Close()
	t.Cleanup(func() { _ = receive.Close() })

	profile := t.TempDir()
	logPath := filepath.Join(profile, "chrome.log")
	log, err := os.Create(logPath)
	check(t, err)
	cmd := exec.CommandContext(ctx, bin, "--headless", "--no-sandbox", "--disable-gpu",
		"--disable-dev-shm-usage", "--remote-debugging-pipe", "--user-data-dir="+profile, "about:blank")
	cmd.ExtraFiles = []*os.File{chromeRead, chromeWrite}
	cmd.Stderr = log
	// Own process group: renderer/zygote children must die with Chrome, or they keep
	// writing into the profile while t.TempDir cleanup removes it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	_ = log.Close()
	check(t, err)
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		if t.Failed() {
			data, _ := os.ReadFile(logPath)
			t.Logf("Chromium stderr:\n%s", data[max(0, len(data)-2500):])
		}
	})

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
	page := &Page{ctx: ctx, in: send, out: receive, messages: scan}
	var target struct{ TargetID string }
	page.Call(t, "Target.createTarget", map[string]any{"url": "about:blank"}, &target)
	var session struct{ SessionID string }
	page.Call(t, "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &session)
	page.session = session.SessionID
	for _, method := range []string{"Runtime.enable", "Network.enable", "Log.enable"} {
		page.Call(t, method, nil, nil)
	}
	page.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false,
	}, nil)
	return page
}

func (p *Page) Call(t testing.TB, method string, params map[string]any, result any) {
	t.Helper()
	p.id++
	session := p.session
	if strings.HasPrefix(method, "Browser.") {
		session = ""
	}
	message := struct {
		ID      int            `json:"id"`
		Method  string         `json:"method"`
		Params  map[string]any `json:"params,omitempty"`
		Session string         `json:"sessionId,omitempty"`
	}{p.id, method, params, session}
	body, err := json.Marshal(message)
	check(t, err)
	check(t, p.ctx.Err())
	deadline := time.Now().Add(6 * time.Second)
	if limit, ok := p.ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	check(t, p.in.SetWriteDeadline(deadline))
	check(t, p.out.SetReadDeadline(deadline))
	_, err = p.in.Write(append(body, 0))
	check(t, err)
	for p.messages.Scan() {
		if len(p.messages.Bytes()) == 0 {
			continue
		}
		var response struct {
			ID     int
			Method string
			Result json.RawMessage
			Params json.RawMessage
			Error  *struct{ Message string }
		}
		check(t, json.Unmarshal(p.messages.Bytes(), &response))
		if response.ID != p.id {
			p.inspect(t, response.Method, response.Params)
			continue
		}
		if response.Error != nil {
			t.Fatalf("CDP %s: %s", method, response.Error.Message)
		}
		if result != nil {
			check(t, json.Unmarshal(response.Result, result))
		}
		return
	}
	t.Fatalf("CDP %s ended before a response: %v", method, p.messages.Err())
}

func (p *Page) inspect(t testing.TB, method string, params json.RawMessage) {
	t.Helper()
	var event struct {
		Type      string
		Canceled  bool
		RequestID string `json:"requestId"`
		Timestamp float64
		Request   struct{ URL string }
		Response  struct {
			URL    string
			Status int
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
		"Network.requestWillBeSent", "Network.loadingFinished":
		check(t, json.Unmarshal(params, &event))
		switch method {
		case "Runtime.consoleAPICalled":
			if event.Type == "error" {
				p.errors = append(p.errors, "console.error: "+string(params))
			}
		case "Log.entryAdded":
			if event.Entry.Level == "error" &&
				!(p.bootstrapUnauthorized(event.Entry.URL) && strings.Contains(event.Entry.Text, "401")) &&
				!demoConfigProbe(event.Entry.URL) {
				p.errors = append(p.errors, event.Entry.Text+" ("+event.Entry.URL+")")
			}
			if event.Entry.Level == "warning" {
				p.warnings = append(p.warnings, event.Entry.Text+" ("+event.Entry.URL+")")
			}
		case "Network.responseReceived":
			if event.Response.Status >= 400 && !strings.HasSuffix(event.Response.URL, "/favicon.ico") &&
				!(event.Response.Status == http.StatusUnauthorized && p.bootstrapUnauthorized(event.Response.URL)) &&
				!demoConfigProbe(event.Response.URL) {
				p.errors = append(p.errors, fmt.Sprintf("HTTP %d from %s", event.Response.Status, event.Response.URL))
			}
		case "Network.loadingFailed":
			if !event.Canceled {
				p.errors = append(p.errors, "failed browser request: "+string(params))
			}
		case "Network.requestWillBeSent":
			p.netMu.Lock()
			if p.netReq == nil {
				p.netReq = map[string]*netTiming{}
			}
			p.netReq[event.RequestID] = &netTiming{url: event.Request.URL, start: event.Timestamp}
			p.netMu.Unlock()
		case "Network.loadingFinished":
			p.netMu.Lock()
			if rq := p.netReq[event.RequestID]; rq != nil {
				rq.end = event.Timestamp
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
	// Reload the document even when the new route changes only the hash.
	if p.navigated {
		p.navigate(t, "about:blank")
	}
	p.navigate(t, address)
	p.navigated = true
}

func (p *Page) navigate(t testing.TB, address string) {
	t.Helper()
	var nav struct{ ErrorText string }
	p.Call(t, "Page.navigate", map[string]any{"url": address}, &nav)
	if nav.ErrorText != "" {
		t.Fatalf("navigate to %s: %s", address, nav.ErrorText)
	}
	// The portal may rewrite the hash (legacy routes redirect), so only the document must match.
	p.Wait(t, fmt.Sprintf("location.href.split('#')[0] === %s.split('#')[0] && document.readyState === 'complete'", jsString(address)))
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
	p.Call(t, "Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true,
	}, &response)
	if details := response.ExceptionDetails; details != nil {
		return nil, details.Text + " " + details.Exception.Description
	}
	return response.Result.Value, ""
}

func (p *Page) Eval(t testing.TB, expr string) any {
	t.Helper()
	value, exception := p.evaluate(t, expr)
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

// WaitTimeout bounds every polling wait in this package (Wait and its callers
// WaitSelector, Click, and navigate). It must tolerate a worker host running
// several test suites at once, not just an idle machine, so waits that would
// pass quickly on an idle host still pass under load; a passing condition
// still returns as soon as it holds, so this only raises the ceiling for
// slow hosts, not the typical run time.
var WaitTimeout = 30 * time.Second

func (p *Page) Wait(t testing.TB, expr string) {
	t.Helper()
	deadline := time.Now().Add(WaitTimeout)
	var exception string
	for time.Now().Before(deadline) {
		var value any
		value, exception = p.evaluate(t, "Boolean("+expr+")")
		if value == true {
			return
		}
		time.Sleep(50 * time.Millisecond)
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
	if len(raw) < 1024 || size.Width != 1280 || size.Height != 900 {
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
