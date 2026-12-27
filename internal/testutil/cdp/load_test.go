//go:build unix

package cdp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPageLoadFailures(t *testing.T) {
	const (
		docBytes   = 1200
		assetBytes = 3400
	)
	for _, tc := range []struct {
		name, resource, reason string
		drops, attempts        int
		late, fail, limit      bool
		timeout, pause         time.Duration
	}{
		{name: "document", resource: "Document", reason: "net::ERR_NETWORK_CHANGED", drops: 1, attempts: 2, pause: time.Millisecond},
		{name: "script", resource: "Script", reason: "net::ERR_NETWORK_CHANGED", drops: 1, attempts: 2, pause: time.Millisecond},
		{name: "late stylesheet", resource: "Stylesheet", reason: "net::ERR_NETWORK_CHANGED", late: true, drops: 1, attempts: 2, pause: time.Millisecond},
		{name: "late fetch", resource: "Fetch", reason: "net::ERR_NETWORK_CHANGED", late: true, drops: 1, attempts: 2, pause: time.Millisecond},
		{name: "many drops then success", resource: "Script", reason: "net::ERR_NETWORK_CHANGED", drops: 6, attempts: 7, pause: time.Millisecond},
		{name: "drops until limit", resource: "Script", reason: "net::ERR_NETWORK_CHANGED", drops: 1000, fail: true, limit: true, timeout: 80 * time.Millisecond, pause: 5 * time.Millisecond},
		{name: "other net error", resource: "Script", reason: "net::ERR_CONNECTION_RESET", drops: 1, attempts: 1, fail: true, pause: time.Millisecond},
		{name: "HTTP error", resource: "Stylesheet", reason: "HTTP 404", drops: 1, attempts: 1, fail: true, pause: time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const address = "http://127.0.0.1:12345/"
			resource := address
			if tc.resource != "Document" {
				resource += "asset"
			}
			var attempts atomic.Int32
			evaluations := 0
			blank := false
			page := pageWithCDP(t, func(method, url string, emit func(string)) string {
				attempt := int(attempts.Load())
				switch method {
				case "Page.navigate":
					blank = url == "about:blank"
					if blank {
						if attempt == 1 && tc.reason == "net::ERR_NETWORK_CHANGED" {
							emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"queued","timestamp":1.5,"request":{"url":%q}}}`, address+"queued"))
							emit(`{"method":"Network.dataReceived","params":{"requestId":"queued","encodedDataLength":500}}`)
							emit(`{"method":"Network.loadingFailed","params":{"requestId":"queued","type":"Script","errorText":"net::ERR_NETWORK_CHANGED"}}`)
						}
						return "{}"
					}
					attempt = int(attempts.Add(1))
					evaluations = 0
					docID := fmt.Sprintf("doc-%d", attempt)
					emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":%q,"timestamp":%d.0,"request":{"url":%q}}}`, docID, attempt, address))
					if attempt <= tc.drops && tc.resource == "Document" {
						emit(fmt.Sprintf(`{"method":"Network.dataReceived","params":{"requestId":%q,"encodedDataLength":333}}`, docID))
						return fmt.Sprintf(`{"errorText":%q}`, tc.reason)
					}
					emit(fmt.Sprintf(`{"method":"Network.loadingFinished","params":{"requestId":%q,"timestamp":%d.1,"encodedDataLength":%d}}`, docID, attempt, docBytes))
				case "Runtime.evaluate":
					if blank {
						return `{"result":{"value":true}}`
					}
					evaluations++
					assetID := fmt.Sprintf("asset-%d", attempt)
					if attempt <= tc.drops && ((!tc.late && evaluations == 1) || (tc.late && evaluations == 2)) {
						emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":%q,"timestamp":%d.2,"request":{"url":%q}}}`, assetID, attempt, resource))
						emit(fmt.Sprintf(`{"method":"Network.dataReceived","params":{"requestId":%q,"encodedDataLength":777}}`, assetID))
						if tc.reason == "HTTP 404" {
							emit(fmt.Sprintf(`{"method":"Network.responseReceived","params":{"requestId":%q,"type":%q,"response":{"url":%q,"status":404}}}`, assetID, tc.resource, resource))
						} else {
							emit(fmt.Sprintf(`{"method":"Network.loadingFailed","params":{"requestId":%q,"type":%q,"errorText":%q}}`, assetID, tc.resource, tc.reason))
							emit(fmt.Sprintf(`{"method":"Log.entryAdded","params":{"entry":{"level":"error","url":%q,"text":%q}}}`, resource, tc.reason))
						}
					} else if attempt > tc.drops && evaluations == 1 {
						emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":%q,"timestamp":%d.2,"request":{"url":%q}}}`, assetID, attempt, address+"asset"))
						emit(fmt.Sprintf(`{"method":"Network.loadingFinished","params":{"requestId":%q,"timestamp":%d.3,"encodedDataLength":%d}}`, assetID, attempt, assetBytes))
					}
					return `{"result":{"value":true}}`
				}
				return "{}"
			})
			page.loadTimeout = tc.timeout
			page.retryPause = tc.pause
			probe := &probeTB{TB: t}
			done := make(chan struct{})
			go func() {
				defer close(done)
				page.Navigate(probe, address)
				page.Wait(probe, "window.ready")
				if !tc.fail {
					page.AssertClean(probe)
					requests, totalBytes := page.NetworkTransfer(probe)
					if requests != 2 || totalBytes != docBytes+assetBytes {
						probe.Fatalf("transfer = (%d requests, %d bytes), want (2, %d)", requests, totalBytes, docBytes+assetBytes)
					}
					if got := len(page.NetworkRequests(probe)); got != 2 {
						probe.Fatalf("network requests = %d, want 2", got)
					}
				}
			}()
			<-done

			msg := strings.Join(probe.logs, "\n")
			got := int(attempts.Load())
			if probe.Failed() != tc.fail {
				t.Fatalf("failed=%v (loaded %d time(s)), want failed=%v: %s", probe.Failed(), got, tc.fail, msg)
			}
			if tc.limit {
				if got < 1 {
					t.Fatalf("loaded %d time(s), want at least 1", got)
				}
				for _, want := range []string{resource, tc.reason, "host network kept changing", fmt.Sprintf("%d time", got), " in "} {
					if !strings.Contains(msg, want) {
						t.Fatalf("limit failure missing %q: %s", want, msg)
					}
				}
				if strings.Contains(msg, "timed out") {
					t.Fatalf("limit failure should not report page timeout: %s", msg)
				}
				return
			}
			if got != tc.attempts {
				t.Fatalf("loaded %d time(s), want %d: %s", got, tc.attempts, msg)
			}
			if tc.fail {
				want := fmt.Sprintf("load %s: %s", resource, tc.reason)
				if msg != want {
					t.Fatalf("failure = %q, want %q", msg, want)
				}
			}
		})
	}
}

func TestNetworkChangedAfterLoadAndOnRetryIgnored(t *testing.T) {
	const address = "http://127.0.0.1:12345/"
	for _, tc := range []struct {
		name   string
		reason string
		fail   bool
	}{
		{name: "network changed after first paint", reason: networkChanged, fail: false},
		{name: "other error after first paint still fails", reason: "net::ERR_CONNECTION_RESET", fail: true},
		{name: "other log error quoting the reason still fails", reason: "other failure (net::ERR_NETWORK_CHANGED)", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			evaluations := 0
			blank := false
			page := pageWithCDP(t, func(method, url string, emit func(string)) string {
				attempt := int(attempts.Load())
				switch method {
				case "Page.navigate":
					blank = url == "about:blank"
					if blank {
						return "{}"
					}
					attempt = int(attempts.Add(1))
					evaluations = 0
					docID := fmt.Sprintf("doc-%d", attempt)
					emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":%q,"timestamp":%d.0,"request":{"url":%q}}}`, docID, attempt, address))
					if attempt == 1 {
						emit(fmt.Sprintf(`{"method":"Network.loadingFailed","params":{"requestId":%q,"type":"Script","errorText":%q}}`, docID, networkChanged))
						return "{}"
					}
					emit(fmt.Sprintf(`{"method":"Network.loadingFinished","params":{"requestId":%q,"timestamp":%d.1,"encodedDataLength":1200}}`, docID, attempt))
					if attempt == 3 {
						emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"replacement","timestamp":3.2,"request":{"url":%q}}}`, address+"asset"))
						emit(`{"method":"Network.loadingFinished","params":{"requestId":"replacement","timestamp":3.3,"encodedDataLength":600}}`)
					}
				case "Runtime.evaluate":
					if blank {
						return `{"result":{"value":true}}`
					}
					evaluations++
					if attempt == 2 && evaluations == 1 {
						// Late Log.entryAdded from the abandoned first attempt arrives on attempt 2.
						emit(fmt.Sprintf(`{"method":"Log.entryAdded","params":{"entry":{"level":"error","url":%q,"text":"Failed to load resource: %s"}}}`, address+"old", networkChanged))
					}
					if attempt == 2 && evaluations == 3 {
						// After Wait (first paint) has completed, an asset request drops.
						emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"asset-drop","timestamp":3.0,"request":{"url":%q}}}`, address+"asset"))
						emit(`{"method":"Network.dataReceived","params":{"requestId":"asset-drop","encodedDataLength":444}}`)
						if !strings.HasPrefix(tc.reason, "other failure") {
							emit(fmt.Sprintf(`{"method":"Network.loadingFailed","params":{"requestId":"asset-drop","type":"Fetch","errorText":%q}}`, tc.reason))
						}
						emit(fmt.Sprintf(`{"method":"Log.entryAdded","params":{"entry":{"level":"error","url":%q,"text":"Failed to load resource: %s"}}}`, address+"asset", tc.reason))
					}
					return `{"result":{"value":true}}`
				}
				return "{}"
			})
			page.retryPause = time.Millisecond
			probe := &probeTB{TB: t}
			done := make(chan struct{})
			go func() {
				defer close(done)
				requests, totalBytes := page.MeasureNetworkTransfer(probe, address, "window.ready")
				if !tc.fail && (requests != 2 || totalBytes != 1800) {
					probe.Fatalf("transfer = (%d requests, %d bytes), want (2, 1800)", requests, totalBytes)
				}
			}()
			<-done

			wantAttempts := int32(3)
			if tc.fail {
				wantAttempts = 2
			}
			if got := attempts.Load(); got != wantAttempts {
				t.Errorf("navigations = %d, want %d", got, wantAttempts)
			}
			msg := strings.Join(probe.logs, "\n")
			if probe.Failed() != tc.fail {
				t.Fatalf("failed=%v, want %v: %s", probe.Failed(), tc.fail, msg)
			}
			if tc.fail && !strings.Contains(msg, tc.reason) {
				t.Fatalf("failure = %q, want %q", msg, tc.reason)
			}
		})
	}
}

// pageWithCDP stands in for Chromium on the same NUL-delimited debugging pipe.
func pageWithCDP(t *testing.T, reply func(string, string, func(string)) string) *Page {
	t.Helper()
	readRequests, send, err := os.Pipe()
	check(t, err)
	receive, writeResponses, err := os.Pipe()
	if err != nil {
		_ = readRequests.Close()
		_ = send.Close()
	}
	check(t, err)
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = send.Close()
		_ = receive.Close()
		<-done
	})
	go func() {
		defer close(done)
		defer readRequests.Close()
		defer writeResponses.Close()
		requests := bufio.NewReader(readRequests)
		emit := func(message string) { _, _ = writeResponses.WriteString(message + "\x00") }
		for {
			frame, err := requests.ReadBytes(0)
			if err != nil {
				return
			}
			var request struct {
				ID     int
				Method string
				Params struct{ URL string }
			}
			if err := json.Unmarshal(frame[:len(frame)-1], &request); err != nil {
				t.Error(err)
				return
			}
			result := reply(request.Method, request.Params.URL, emit)
			emit(fmt.Sprintf(`{"id":%d,"result":%s}`, request.ID, result))
		}
	}()
	messages := bufio.NewScanner(receive)
	messages.Split(func(data []byte, _ bool) (int, []byte, error) {
		if pos := bytes.IndexByte(data, 0); pos >= 0 {
			return pos + 1, data[:pos], nil
		}
		return 0, nil, nil
	})
	return &Page{ctx: t.Context(), proc: &browserProcess{in: send, out: receive, messages: messages}}
}
