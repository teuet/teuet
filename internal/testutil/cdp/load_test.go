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
)

func TestPageLoadFailures(t *testing.T) {
	for _, tc := range []struct {
		name, resource, reason string
		drops, attempts        int
		late, fail             bool
	}{
		{name: "document", resource: "Document", reason: "net::ERR_NETWORK_CHANGED", drops: 1, attempts: 2},
		{name: "script", resource: "Script", reason: "net::ERR_NETWORK_CHANGED", drops: 1, attempts: 2},
		{name: "late stylesheet", resource: "Stylesheet", reason: "net::ERR_NETWORK_CHANGED", late: true, drops: 1, attempts: 2},
		{name: "exhausted", resource: "Script", reason: "net::ERR_NETWORK_CHANGED", drops: 8, attempts: 3, fail: true},
		{name: "other net error", resource: "Script", reason: "net::ERR_CONNECTION_RESET", drops: 1, attempts: 1, fail: true},
		{name: "HTTP error", resource: "Stylesheet", reason: "HTTP 404", drops: 1, attempts: 1, fail: true},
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
				switch method {
				case "Page.navigate":
					blank = url == "about:blank"
					if blank {
						if attempts.Load() == 1 && tc.reason == "net::ERR_NETWORK_CHANGED" {
							emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"queued","request":{"url":%q}}}`, address+"queued"))
							emit(`{"method":"Network.loadingFailed","params":{"requestId":"queued","type":"Script","errorText":"net::ERR_NETWORK_CHANGED"}}`)
						}
						return "{}"
					}
					attempts.Add(1)
					evaluations = 0
					if int(attempts.Load()) <= tc.drops && tc.resource == "Document" {
						return fmt.Sprintf(`{"errorText":%q}`, tc.reason)
					}
				case "Runtime.evaluate":
					if blank {
						return `{"result":{"value":true}}`
					}
					evaluations++
					if int(attempts.Load()) <= tc.drops && ((!tc.late && evaluations == 1) || (tc.late && evaluations == 2)) {
						emit(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"asset","request":{"url":%q}}}`, resource))
						if tc.reason == "HTTP 404" {
							emit(fmt.Sprintf(`{"method":"Network.responseReceived","params":{"requestId":"asset","type":%q,"response":{"url":%q,"status":404}}}`, tc.resource, resource))
						} else {
							emit(fmt.Sprintf(`{"method":"Network.loadingFailed","params":{"requestId":"asset","type":%q,"errorText":%q}}`, tc.resource, tc.reason))
							emit(fmt.Sprintf(`{"method":"Log.entryAdded","params":{"entry":{"level":"error","url":%q,"text":%q}}}`, resource, tc.reason))
						}
					}
					return `{"result":{"value":true}}`
				}
				return "{}"
			})
			probe := &probeTB{TB: t}
			done := make(chan struct{})
			go func() {
				defer close(done)
				page.Navigate(probe, address)
				page.Wait(probe, "window.ready")
				if !tc.fail {
					page.AssertClean(probe)
					if requests, _ := page.NetworkTransfer(probe); requests != 0 {
						probe.Fatalf("abandoned requests in the page's transfer count: %d", requests)
					}
				}
			}()
			<-done

			msg := strings.Join(probe.logs, "\n")
			if got := int(attempts.Load()); probe.Failed() != tc.fail || got != tc.attempts {
				t.Fatalf("failed=%v and loaded %d time(s), want failed=%v and %d load(s): %s", probe.Failed(), got, tc.fail, tc.attempts, msg)
			}
			if tc.fail && (!strings.Contains(msg, resource) || !strings.Contains(msg, tc.reason) || strings.Contains(msg, "timed out")) {
				t.Fatalf("failure should name %s and %s: %s", resource, tc.reason, msg)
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
