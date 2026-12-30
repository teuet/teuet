package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// watchedServer is a teuet server as a watcher on another machine sees it.
type watchedServer struct {
	http   *httptest.Server
	broken http.HandlerFunc // answers instead of the server while set
	status domain.NotifierStatus
	digest time.Time // when the last delivered daily digest was sent
	alerts int
}

func newWatchedServer(t *testing.T) *watchedServer {
	s := &watchedServer{status: domain.NotifierStatus{Configured: true}}
	s.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.broken != nil {
			s.broken(w, r)
			return
		}
		var result any = s.status
		switch r.URL.Path {
		case "/deadman/digests":
			result = []domain.Digest{{ID: "digest", Kind: "daily", Delivered: true, SentAt: s.digest}}
		case "/deadman/alert":
			s.alerts++
			result = domain.Alert{ID: "alert"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	}))
	t.Cleanup(s.http.Close)
	return s
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// deadmanDrill checks the server once a minute, each time with a new watcher as after a restart.
type deadmanDrill struct {
	t      *testing.T
	server *watchedServer
	home   string
	inbox  string // each report is one line, written by the notify command
	refuse bool
	at     time.Time
}

func newDeadmanDrill(t *testing.T) *deadmanDrill {
	x := &deadmanDrill{t: t, server: newWatchedServer(t), home: t.TempDir(), inbox: filepath.Join(t.TempDir(), "inbox"), at: testTime}
	if err := os.Chmod(x.home, 0o700); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *deadmanDrill) Now() time.Time { return x.at }

func (x *deadmanDrill) minutes(n int) {
	x.t.Helper()
	client, err := api.NewClient(api.ClientConfig{BaseURL: x.server.http.URL, Token: "node-token"})
	if err != nil {
		x.t.Fatal(err)
	}
	command := `cat >> "$1"`
	if x.refuse {
		command = `cat >/dev/null; echo '{"accepted":false,"reason":"offline"}'`
	}
	for range n {
		d := &deadman{api: client, notifier: plugin.NewCommandNotifier("sh", "-c", command, "notify", x.inbox), clock: x,
			statePath: filepath.Join(x.home, deadmanStateFile), wait: deadmanWait}
		_, _ = d.check(x.t.Context())
		x.at = x.at.Add(time.Minute)
	}
}

func (x *deadmanDrill) reports(step string, want ...string) {
	x.t.Helper()
	data, err := os.ReadFile(x.inbox)
	if err != nil && !os.IsNotExist(err) {
		x.t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(data) == 0 {
		lines = nil
	}
	if len(lines) != len(want) {
		x.t.Fatalf("%s: %d reports, want %d:\n%s", step, len(lines), len(want), data)
	}
	for i, line := range lines {
		var req plugin.NotifyRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil || req.Tier != domain.InboxP0 || !strings.Contains(req.Text, want[i]) {
			x.t.Fatalf("%s: report %s, want P0 with %q", step, line, want[i])
		}
	}
}

func TestDeadmanReportsEachOutageOnce(t *testing.T) {
	const gone = "does not answer"
	proxy := answer(http.StatusBadGateway, "<html>bad gateway</html>")
	x := newDeadmanDrill(t)
	x.server.digest = x.at
	x.minutes(5)
	x.reports("server up")

	x.server.broken = proxy
	x.minutes(15)
	x.reports("before the set time")
	x.minutes(1)
	x.reports("after the set time", gone)
	x.minutes(26 * 60)
	x.reports("a longer outage, past the time of a digest", gone)

	x.server.broken = nil
	x.minutes(5)
	x.server.digest = x.at
	x.minutes(60)
	x.reports("server back", gone)

	x.server.broken = proxy
	x.minutes(10)
	x.server.broken = nil
	x.minutes(1)
	x.server.broken = proxy
	x.minutes(10)
	x.reports("two short outages", gone)
	x.server.http.Close()
	x.minutes(60)
	x.reports("a new outage", gone, gone)
}

func TestDeadmanRepeatsAnUndeliveredReport(t *testing.T) {
	x := newDeadmanDrill(t)
	x.server.http.Close()
	x.refuse = true
	x.minutes(20)
	x.reports("refused")
	x.refuse = false
	x.minutes(20)
	x.reports("accepted", "does not answer")
}

func TestDeadmanReportsOtherFaultsOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		set    func(*watchedServer)
		want   []string
		alerts int
	}{
		{name: "no notify command on the server", set: func(s *watchedServer) { s.status.Configured = false }, want: []string{"cannot send messages"}},
		{name: "pushes keep failing", set: func(s *watchedServer) { s.status.ConsecutiveFailures = 3 }, want: []string{"cannot send messages"}},
		{name: "no daily digest", set: func(s *watchedServer) { s.digest = testTime.Add(-25 * time.Hour) }, want: []string{"no daily digest"}, alerts: 1},
		{name: "a digest of another time zone", set: func(s *watchedServer) { s.digest = testTime.Add(-20 * time.Hour) }},
		{name: "a refused token is an answer", set: func(s *watchedServer) {
			s.broken = answer(http.StatusUnauthorized, `{"error":"no","code":"unauthorized"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newDeadmanDrill(t)
			x.server.digest = x.at
			tc.set(x.server)
			x.minutes(120)
			x.reports("two hours", tc.want...)
			if x.server.alerts != tc.alerts {
				t.Fatalf("%d alerts in the ledger, want %d", x.server.alerts, tc.alerts)
			}
		})
	}
}

// A machine that cannot write its state file still reports an outage once.
func TestDeadmanWithoutAStateFile(t *testing.T) {
	x := newDeadmanDrill(t)
	x.server.http.Close()
	client, err := api.NewClient(api.ClientConfig{BaseURL: x.server.http.URL})
	if err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(x.home, "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d := &deadman{api: client, notifier: plugin.NewCommandNotifier("sh", "-c", `cat >> "$1"`, "notify", x.inbox), clock: x,
		statePath: filepath.Join(blocked, deadmanStateFile), wait: deadmanWait}
	for range 40 {
		if _, err := d.check(t.Context()); err == nil {
			t.Fatal("a check of a missing server succeeded")
		}
		x.at = x.at.Add(time.Minute)
	}
	x.reports("no state file", "does not answer")
}

const testOutageInbox = "TEUET_TEST_OUTAGE_INBOX"

// deadman_notifier takes only a command. The test executable reads its inbox path from the environment.
func outageCommand(t *testing.T, inbox string) string {
	t.Helper()
	t.Setenv(testOutageInbox, inbox)
	return testExecutable(t)
}

func runTestOutageNotifier(inbox string) int {
	payload, err := io.ReadAll(os.Stdin)
	if err == nil {
		err = writeAtomicFile(inbox, payload, false)
	}
	if err != nil {
		return 1
	}
	return 0
}

func TestNodeRunReportsAnOutage(t *testing.T) {
	x := newDeadmanDrill(t)
	x.server.http.Close()
	home, cfg := nodeConfigFixture(t, `{"deadman_notifier":`+strconv.Quote(outageCommand(t, x.inbox))+`}`)
	cfg.Target.server = x.server.http.URL
	// The server was already gone when the previous process of this node ended.
	if err := writePrivateLine(filepath.Join(home, deadmanStateFile), `{"server":{"since":"2026-01-01T00:00:00Z","reported":false}}`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- runNodeAgent(ctx, home, cfg, io.Discard, defaultNodeRunDeps())
	}()
	defer func() { cancel(); <-done }()
	for {
		if _, err := os.Stat(x.inbox); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the node ended without a report: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
	x.reports("node run", "Since 2026-01-01T00:00:00Z")
}

func TestDeadmanCommand(t *testing.T) {
	x := newDeadmanDrill(t)
	home, cfg := nodeConfigFixture(t, `{"deadman_notifier":`+strconv.Quote(outageCommand(t, x.inbox))+`}`)
	x.server.digest = time.Now()
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := Run(t.Context(), append([]string{"--home", home, "deadman", "--server", x.server.http.URL, "--token-file", cfg.Target.tokenFile}, args...), nil, &out, &out)
		return code, out.String()
	}
	if code, out := run("--text"); code != 0 || !strings.Contains(out, "deadman ok") {
		t.Fatalf("server up: %d, %s", code, out)
	}
	x.server.http.Close()
	if code, out := run("--text"); code == 0 || !strings.Contains(out, "not reported yet") {
		t.Fatalf("server just gone: %d, %s", code, out)
	}
	if code, out := run("--json", "--max-unreachable", "0"); code == 0 || !strings.Contains(out, `"reported": true`) {
		t.Fatalf("server gone: %d, %s", code, out)
	}
	x.reports("command", "does not answer")
	for _, args := range [][]string{{"--interval", "-1s"}, {"--max-unreachable", "-1s"}, {"--notifier-arg", "x"}} {
		if code, out := run(args...); code != 2 {
			t.Errorf("deadman %v = %d, %s", args, code, out)
		}
	}
}

func TestDeadmanRetriesLedgerAlertAfterLocalDelivery(t *testing.T) {
	x := newDeadmanDrill(t)
	x.at = time.Date(2026, time.January, 1, 23, 44, 0, 0, time.UTC)
	x.server.digest = x.at.Add(-26 * time.Hour)
	var periods []string
	serve := x.server.http.Config.Handler
	x.server.http.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/deadman/alert" {
			var req struct{ PeriodKey string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			periods = append(periods, req.PeriodKey)
			if len(periods) == 1 {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		serve.ServeHTTP(w, r)
	})

	x.minutes(20)
	x.reports("local delivery across watcher restarts", "no daily digest")
	if x.server.alerts != 1 || len(periods) != 2 || periods[0] != "2026-01-01" || periods[1] != periods[0] {
		t.Fatalf("ledger alerts=%d, attempt periods=%v", x.server.alerts, periods)
	}
}
