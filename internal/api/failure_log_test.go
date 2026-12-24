package api

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

type failingKernel struct {
	*testKernel
	err error
}

func (k failingKernel) AnswerAsk(context.Context, domain.Principal, kernel.AskAnswer) (domain.Ask, error) {
	return domain.Ask{}, k.err
}

func (k failingKernel) Now(context.Context, domain.ID) (domain.NowView, error) {
	return domain.NowView{AsOf: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}, nil // no JSON form
}

func TestFailedCallLogsItsCauseOnce(t *testing.T) {
	const answer = "/api/v1/asks/ask-1/answer?sig=query-secret"
	unknown := errors.New("read ask: disk full\ntoken=hidden-value Bearer hidden-bearer")
	demo := Config{Service: newTestKernel(), Demo: true, TurnstileSiteKey: "site-key-1"}
	for _, tc := range []struct {
		name, method, path, body string
		cfg                      Config
		status                   int
		reply, line              string
	}{
		{"unknown error", "POST", answer, `{"option":"body-text"}`, Config{Service: failingKernel{newTestKernel(), unknown}},
			http.StatusInternalServerError, `{"error":"internal server error","code":"internal"}`,
			`api: POST /api/v1/asks/{id}/answer failed: "read ask: disk full\n[REDACTED_CREDENTIAL] [REDACTED_TOKEN]"`},
		{"known error", "POST", answer, `{"option":"body-text"}`, Config{Service: failingKernel{newTestKernel(), kernel.ErrInvalid}},
			http.StatusUnprocessableEntity, `"code":"invalid"`, ""},
		{"answer without a JSON form", "GET", "/api/v1/views/now", "", Config{Service: failingKernel{testKernel: newTestKernel()}},
			http.StatusInternalServerError, `{"error":"could not encode response","code":"internal"}`,
			`api: GET /api/v1/views/now failed: "json: `},
		{"demo without a verifier", "POST", "/api/v1/auth/demo", `{"turnstile_token":"body-text"}`, demo,
			http.StatusInternalServerError, `{"error":"internal server error","code":"internal"}`,
			`api: POST /api/v1/auth/demo failed: "demo entry has no Turnstile verifier"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)
			res := hit(newTestServer(t, tc.cfg).Handler(TransportHTTP), tc.method, tc.path, "human-secret", tc.body)
			if res.Code != tc.status || !strings.Contains(res.Body.String(), tc.reply) {
				t.Fatalf("answer = %d %s, want %d %s", res.Code, res.Body, tc.status, tc.reply)
			}
			got, lines := logged.String(), 1
			if tc.line == "" {
				lines = 0
			}
			if strings.Count(got, "\n") != lines || !strings.Contains(got, tc.line) {
				t.Fatalf("log = %q, want %d line(s) with %q", got, lines, tc.line)
			}
			for _, private := range []string{"hidden", "query-secret", "human-secret", "body-text", "ask-1"} {
				if strings.Contains(got, private) {
					t.Errorf("log shows %q: %s", private, got)
				}
			}
		})
	}
}
