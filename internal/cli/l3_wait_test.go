package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
)

// withShortWaitTuning shrinks the package-level knobs runL3Wait uses to split and retry, so tests
// run in milliseconds/low seconds instead of waiting out a real 50s poll or 1s backoff.
func withShortWaitTuning(t *testing.T, poll, backoff time.Duration) {
	t.Helper()
	prevPoll, prevBackoff := maxPollDuration, gatewayRetryBackoff
	maxPollDuration, gatewayRetryBackoff = poll, backoff
	t.Cleanup(func() { maxPollDuration, gatewayRetryBackoff = prevPoll, prevBackoff })
}

// jsonResult writes a successful (200) WaitInboxResult response.
func jsonResult(w http.ResponseWriter, res domain.WaitInboxResult) {
	res.ContractVersion = domain.ReadContractVersion
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// TestL3WaitLongTimeoutSplitsIntoShortPolls covers requirement 1: a --timeout much longer than a
// single poll is spent as several bounded long-poll requests, each holding for at most
// maxPollDuration, rather than one request that an intermediary gateway could cut off. The fake
// server holds every request for its requested ?timeout= and always reports TimedOut, so the
// call only returns once the whole --timeout budget is spent, by which point it must have made
// more than one request and exited with the distinct timeout status.
func TestL3WaitLongTimeoutSplitsIntoShortPolls(t *testing.T) {
	withShortWaitTuning(t, time.Second, time.Second)

	var requests int64
	var maxRequestedSeconds int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requests, 1)
		secs, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
		for {
			prev := atomic.LoadInt64(&maxRequestedSeconds)
			if int64(secs) <= prev || atomic.CompareAndSwapInt64(&maxRequestedSeconds, prev, int64(secs)) {
				break
			}
		}
		if secs > 0 {
			time.Sleep(time.Duration(secs) * time.Second)
		}
		jsonResult(w, domain.WaitInboxResult{Owner: "alice", Cursor: 7, TimedOut: true})
	}))
	defer server.Close()

	client, err := api.NewClient(api.ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := t.Context()
	cfg := waitConfig{Cursor: 0, Timeout: 3 * time.Second, Owner: "alice", Output: outputText}
	var stdout bytes.Buffer
	start := time.Now()
	err = runL3Wait(ctx, cfg, &stdout, false, client)
	elapsed := time.Since(start)

	if err != errWaitTimedOut {
		t.Fatalf("runL3Wait error = %v, want errWaitTimedOut", err)
	}
	got := atomic.LoadInt64(&requests)
	if got < 2 {
		t.Fatalf("made %d request(s) for a %v --timeout with a %v poll cap; want more than one", got, cfg.Timeout, maxPollDuration)
	}
	if max := atomic.LoadInt64(&maxRequestedSeconds); max > int64(maxPollDuration/time.Second) {
		t.Fatalf("a single request asked the server to hold for %ds, want at most %v", max, maxPollDuration)
	}
	// minPollDuration can shave up to one poll's worth off the end of the budget (a final sliver
	// too short to be worth another round trip), so allow for that without letting it run long.
	if elapsed < cfg.Timeout-maxPollDuration || elapsed > cfg.Timeout+maxPollDuration {
		t.Fatalf("returned after %v, want close to the %v --timeout budget spent", elapsed, cfg.Timeout)
	}
	if !bytes.Contains(stdout.Bytes(), []byte("timed out")) {
		t.Fatalf("stdout = %q, want a timeout message", stdout.String())
	}
}

// TestL3WaitRetriesGatewayErrorsWithinBudget covers requirement 2: a transient gateway error
// (HTTP 524, as Cloudflare returns when a long poll outlasts its own idle timeout) is retried
// inside the --timeout budget rather than surfaced as a CLI error, so a wait that eventually
// gets a real answer from the server still succeeds.
func TestL3WaitRetriesGatewayErrorsWithinBudget(t *testing.T) {
	withShortWaitTuning(t, 2*time.Second, 20*time.Millisecond)

	var requests int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&requests, 1)
		if n <= 2 {
			// Simulate Cloudflare's 524 (and a plain 502) cutting the long poll off before the
			// server itself ever replied.
			if n == 1 {
				w.WriteHeader(524)
			} else {
				w.WriteHeader(http.StatusBadGateway)
			}
			return
		}
		jsonResult(w, domain.WaitInboxResult{
			Owner: "alice", Cursor: 9, TimedOut: false,
			Asks:   []domain.Ask{{ID: "ask-1", Kind: "clarify", Question: "which repo?"}},
			Status: []domain.StatusLine{{Group: domain.StatusNeedsYou, Ref: "ask-1", Title: "which repo?", Why: "ask", Next: "answer"}},
		})
	}))
	defer server.Close()

	client, err := api.NewClient(api.ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := t.Context()
	cfg := waitConfig{Cursor: 0, Timeout: 5 * time.Second, Owner: "alice", Output: outputText}
	var stdout bytes.Buffer
	start := time.Now()
	err = runL3Wait(ctx, cfg, &stdout, false, client)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("runL3Wait error = %v, want nil (the gateway errors should retry, not surface)", err)
	}
	if got := atomic.LoadInt64(&requests); got != 3 {
		t.Fatalf("made %d request(s), want exactly 3 (two gateway failures, then the real reply)", got)
	}
	if elapsed >= cfg.Timeout {
		t.Fatalf("took %v to succeed, want well under the %v --timeout budget it never needed to exhaust", elapsed, cfg.Timeout)
	}
	if !bytes.Contains(stdout.Bytes(), []byte("which repo?")) {
		t.Fatalf("stdout = %q, want the delivered ask", stdout.String())
	}
}

func TestL3WaitFormatsNoticesInTextAndJSON(t *testing.T) {
	at := time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)
	res := domain.WaitInboxResult{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            at,
		Owner:           "alice",
		Cursor:          42,
		Count:           2,
		Notices: []domain.WaitNotice{
			{
				Kind:      "remark",
				DossierID: "id-item1",
				Handle:    "O1.KR1.W1",
				Author:    domain.Principal{ID: "bob", Kind: domain.PrincipalHuman},
				Text:      "watch the retry loop",
				At:        at,
			},
			{
				Kind:      "transfer",
				DossierID: "id-item2",
				Handle:    "O1.KR1.W2",
				Author:    domain.Principal{ID: "bob", Kind: domain.PrincipalHuman},
				Text:      "handing over ownership",
				At:        at,
			},
		},
	}

	var textBuf bytes.Buffer
	if err := writeWaitResult(&textBuf, res, false); err != nil {
		t.Fatalf("writeWaitResult text: %v", err)
	}
	text := textBuf.String()
	for _, want := range []string{"remark O1.KR1.W1 from bob: watch the retry loop", "transfer O1.KR1.W2 from bob: handing over ownership"} {
		if !bytes.Contains([]byte(text), []byte(want)) {
			t.Fatalf("text output %q missing %q", text, want)
		}
	}

	var jsonBuf bytes.Buffer
	if err := writeWaitResult(&jsonBuf, res, true); err != nil {
		t.Fatalf("writeWaitResult json: %v", err)
	}
	var decoded domain.WaitInboxResult
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if decoded.Count != 2 || len(decoded.Notices) != 2 || decoded.Notices[0].Text != "watch the retry loop" || decoded.Notices[1].Kind != "transfer" {
		t.Fatalf("decoded notices = %+v", decoded.Notices)
	}
}

func TestFormatWaitResultSummaryAndEfficiencyActions(t *testing.T) {
	text := formatWaitResult(domain.WaitInboxResult{
		Owner: "alice", Cursor: 12, Count: 2,
		Summary: []string{"settled (merge_conflict (replayed)): 1 — Add login [12345678]", "closed: Ad-hoc script [87654321] — confirmed"},
		Status:  []domain.StatusLine{{DossierID: "item-one", Title: "One", Why: "parked"}},
		Open:    []domain.StatusLine{{DossierID: "item-one", Title: "One", Why: "parked"}, {Ref: "alert-two", Title: "Two", Why: "alert"}},
	})
	for _, want := range []string{"Summary (2):", "One [item-one]  parked", "not repeated here: 1; `teuet status`", "settled (merge_conflict (replayed))", "closed: Ad-hoc script"} {
		if !bytes.Contains([]byte(text), []byte(want)) {
			t.Fatalf("formatWaitResult missing %q:\n%s", want, text)
		}
	}
	eff := formatEfficiencyView(domain.EfficiencyView{
		Actions: []domain.ActionCounts{
			{Kind: "order", Supervisor: 2, L2: 1, Rules: 0},
			{Kind: "replay", Supervisor: 0, L2: 1, Rules: 3},
		},
	})
	for _, want := range []string{"Actions", "KIND", "SUPERVISOR", "order", "replay"} {
		if !bytes.Contains([]byte(eff), []byte(want)) {
			t.Fatalf("formatEfficiencyView missing %q:\n%s", want, eff)
		}
	}
}
