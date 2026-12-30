package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// startDemoWithDeps is startDemo (demo_test.go) generalized to a caller-supplied watchDeps, so
// tests can override demoRefresh or count calls into sqliteReadOnly while still exercising the
// same startup path (demoServe over --listen 127.0.0.1:0, address discovered via deps.listen).
func startDemoWithDeps(t *testing.T, home string, deps watchDeps) (string, func()) {
	t.Helper()
	cfg, err := parseWatchArgs("serve", []string{"--demo", "--listen", "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	addrCh := make(chan string, 1)
	deps.listen = func(network, address string) (net.Listener, error) {
		l, err := net.Listen(network, address)
		if err == nil {
			addrCh <- l.Addr().String()
		}
		return l, err
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var serveErr error
	go func() {
		defer close(done)
		serveErr = demoServe(ctx, home, cfg, io.Discard, deps)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		<-done
		if serveErr != nil && !errors.Is(serveErr, context.Canceled) {
			t.Errorf("demoServe: %v", serveErr)
		}
	})
	t.Cleanup(stop)

	var addr string
	select {
	case <-done:
		t.Fatalf("demoServe exited at startup: %v", serveErr)
	case addr = <-addrCh:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("demoServe did not start")
	}

	return "http://" + addr, stop
}

// seedLedger initializes a fresh ledger under home and writes a single objective titled title,
// exactly as TestDemoModeNeverWritesTheLedger seeds its ledger.
func seedLedger(t *testing.T, home, title string) {
	t.Helper()
	if err := initialize(t.Context(), home, testActor.ID, store.OpenSQLite); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ledgerName)
	db, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ids := localIDs{testActor.ID}
	svc := kernel.New(db, fixedClock{}, ids, kernel.Config{}, nil, nil)
	if _, err := svc.CreateObjective(t.Context(), testActor, title, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// demoClient authenticates as the anonymous demo viewer (POST /api/v1/auth/demo) and returns a
// client that carries the resulting session cookie, exactly as TestDemoViewsUseSnapshotClock does.
func demoClient(t *testing.T, base string) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: testcmd.WaitTimeout}
	res, err := client.Post(base+"/api/v1/auth/demo", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("POST /api/v1/auth/demo: got %d: %s", res.StatusCode, body)
	}
	return client
}

// goalsBody fetches /api/v1/views/goals and returns its raw body, so tests can look for an
// objective title without depending on the exact JSON shape.
func goalsBody(t *testing.T, client *http.Client, base string) string {
	t.Helper()
	res, err := client.Get(base + "/api/v1/views/goals")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/views/goals: got %d: %s", res.StatusCode, body)
	}
	return string(body)
}

// countingSQLiteReadOnly wraps store.OpenSQLiteReadOnly to let a test assert exactly how many
// times demoServe reopened the ledger file.
func countingSQLiteReadOnly(n *atomic.Int32) func(context.Context, string) (store.Database, error) {
	return func(ctx context.Context, path string) (store.Database, error) {
		n.Add(1)
		return store.OpenSQLiteReadOnly(ctx, path)
	}
}

// replaceLedger simulates the ops refresh (docs/DEPLOY.md demo section): it writes home's
// ledger's new bytes to a temporary file in the same directory, then atomically renames it over
// the live ledger path, exactly as the refresh does, without ever restarting demoServe.
func replaceLedger(t *testing.T, home string, newBytes []byte) {
	t.Helper()
	path := filepath.Join(home, ledgerName)
	tmp := path + ".refresh"
	if err := os.WriteFile(tmp, newBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// TestDemoServeSwapsToReplacedLedgerWithoutRestart pins requirement 1 (and 2: the snapshot clock
// moves with the swap): replacing the ledger file under a running `teuet serve --demo` makes it
// notice — without demoServe ever returning — reopen a new read-only connection, and serve the
// replaced data; no request made throughout, including the ones racing the swap, ever fails.
func TestDemoServeSwapsToReplacedLedgerWithoutRestart(t *testing.T) {
	requireTestServer(t)
	before, after := t.TempDir(), t.TempDir()
	seedLedger(t, before, "Objective before refresh")
	seedLedger(t, after, "Objective after refresh")
	afterBytes, err := os.ReadFile(filepath.Join(after, ledgerName))
	if err != nil {
		t.Fatal(err)
	}

	var opens atomic.Int32
	deps := defaultWatchDeps()
	deps.sqliteReadOnly = countingSQLiteReadOnly(&opens)
	deps.demoRefresh = time.Millisecond

	base, stop := startDemoWithDeps(t, before, deps)
	client := demoClient(t, base)

	if body := goalsBody(t, client, base); !strings.Contains(body, "Objective before refresh") {
		t.Fatalf("goals before refresh: %s", body)
	}

	// Hammer the server with concurrent requests spanning the rename, so any request dropped
	// during the swap — not just one made safely after it — fails the test.
	hammerCtx, cancelHammer := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() { cancelHammer(); wg.Wait() }()
	failures := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-hammerCtx.Done():
					return
				default:
				}
				req, err := http.NewRequestWithContext(hammerCtx, http.MethodGet, base+"/api/v1/views/goals", nil)
				if err != nil {
					failures <- err.Error()
					return
				}
				res, err := client.Do(req)
				if err != nil {
					if hammerCtx.Err() == nil {
						failures <- err.Error()
					}
					return
				}
				res.Body.Close()
				if res.StatusCode != http.StatusOK {
					failures <- res.Status
					return
				}
			}
		}()
	}

	replaceLedger(t, before, afterBytes)

	deadline := time.Now().Add(testcmd.WaitTimeout)
	var body string
	for time.Now().Before(deadline) {
		body = goalsBody(t, client, base)
		if strings.Contains(body, "Objective after refresh") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelHammer()
	wg.Wait()
	select {
	case f := <-failures:
		t.Fatalf("a request failed during the swap: %s", f)
	default:
	}
	if !strings.Contains(body, "Objective after refresh") {
		t.Fatalf("demoServe never swapped to the replaced ledger; last goals body: %s", body)
	}
	if strings.Contains(body, "Objective before refresh") {
		t.Fatalf("goals still served the old ledger's objective: %s", body)
	}

	stop()
	if got := opens.Load(); got != 2 {
		t.Errorf("sqliteReadOnly opens = %d, want 2 (initial + one swap)", got)
	}
}

// TestDemoServeIgnoresUnchangedLedger pins requirement: an unchanged ledger file never causes
// demoServe to reopen it, whether the check is driven by the periodic ticker or by a request —
// only a replaced file (TestDemoServeSwapsToReplacedLedgerWithoutRestart) does.
func TestDemoServeIgnoresUnchangedLedger(t *testing.T) {
	requireTestServer(t)
	home := t.TempDir()
	seedLedger(t, home, "Stable objective")

	var opens atomic.Int32
	deps := defaultWatchDeps()
	deps.sqliteReadOnly = countingSQLiteReadOnly(&opens)
	deps.demoRefresh = time.Millisecond

	base, stop := startDemoWithDeps(t, home, deps)
	client := demoClient(t, base)

	// Serve repeated requests against the same generation.
	for range 20 {
		if body := goalsBody(t, client, base); !strings.Contains(body, "Stable objective") {
			t.Fatalf("goals: %s", body)
		}
	}

	stop()
	if got := opens.Load(); got != 1 {
		t.Errorf("sqliteReadOnly opens = %d, want 1 (no reopen of an unchanged ledger)", got)
	}
}
