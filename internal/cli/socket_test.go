package cli

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/testutil"
)

// writeJSON must not HTML-escape goal/brief text: a raw '<' or '&' in a dossier
// title is legitimate content for a CLI consumer, not markup (P2-6).
func TestWriteJSONDoesNotEscapeHTML(t *testing.T) {
	var buf strings.Builder
	if err := writeJSON(&buf, map[string]string{"title": "fix a<b && c"}); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "\\u003c") || strings.Contains(out, "&lt;") || strings.Contains(out, "\\u0026") {
		t.Fatalf("writeJSON HTML-escaped output: %q", out)
	}
	if !strings.Contains(out, "fix a<b && c") {
		t.Fatalf("writeJSON output missing literal text: %q", out)
	}
}

// The server side must not HTML-escape response bytes either: writeResult and
// writeResponse marshal through socket.go directly, upstream of any client-side
// re-encode (N1; round 1's P2-6 fix landed only in the now-redundant client path).
func TestSocketResponseDoesNotEscapeHTML(t *testing.T) {
	home := testutil.SocketDir(t)
	startCommandSocket(t, home, &operator{l0: &routes{}, actor: testActor, clock: fixedClock{}, git: &gitRoutes{}})
	client := &http.Client{Transport: unixTransport(home)}
	defer client.CloseIdleConnections()

	body := `{"args":["objective","add","--title","fix a<b && c"],"directory":"/fixture"}`
	res, err := client.Post("http://teuet/command", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	if strings.Contains(out, "\\u003c") || strings.Contains(out, "\\u0026") {
		t.Fatalf("socket response HTML-escaped: %q", out)
	}
	if !strings.Contains(out, "fix a<b && c") {
		t.Fatalf("socket response missing literal text: %q", out)
	}
}

func TestSocketLogsAResultItCannotEncode(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		writeResult(w, r, http.StatusOK, response{}, make(chan int), "could not encode command result")
	})
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/command", nil))
	if res.Code != http.StatusInternalServerError || strings.Count(logged.String(), "\n") != 1 ||
		!strings.Contains(logged.String(), "api: POST /command failed: ") {
		t.Fatalf("status = %d, log = %q, want 500 and one line", res.Code, logged.String())
	}
}
