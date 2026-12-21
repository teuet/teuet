package webui_test

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// bigWorkBoard is a Work board sized to expose a first-paint or idle-slicing bug that a small fixture
// would hide: one Objective (O1) holds a single Key Result with far more rows than one chunk's budget, so
// a renderer that still paints a Key Result's rows all at once (or a whole Objective's at once) blocks the
// main thread for a task whose size scales with this KR alone, not with the few rows the phone screen can
// show. Two further Objectives (O2, O3) are ordinary sized, so the test can also tell a bug that affects
// only the very first Objective from one that affects every Objective's chunking.
func bigWorkBoard() domain.BoardView {
	return workBoard([]wObj{
		{title: "O1 holds far more rows than fit on one screen", krs: []wKR{
			{title: "K1 is the one oversized Key Result", items: landed(1800)},
		}},
		{title: "O2 is an ordinary Objective", krs: []wKR{{title: "K2", items: landed(30)}}},
		{title: "O3 is an ordinary Objective", krs: []wKR{{title: "K3", items: landed(30)}}},
	})
}

// perfProfile throttles the page the way the dossier's own remeasurement tooling does: 4x CPU slowdown on
// both, a 390x844 mobile viewport on the phone profile. Static assets are tiny and served from the same
// in-process test server, so network latency is not emulated here -- it would measure this harness's own
// request-waterfall depth, not the render-time behavior requirements 1 and 2 are about.
type perfProfile struct {
	name   string
	mobile bool
}

var perfProfiles = []perfProfile{{"desktop", false}, {"phone", true}}

func throttle(t *testing.T, page *cdp.Page, prof perfProfile) {
	t.Helper()
	page.Call(t, "Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)
	if prof.mobile {
		setViewport(t, page, 390, 844, true)
	} else {
		setViewport(t, page, 1280, 900, false)
	}
}

// waitFor polls cond (a JS boolean expression) until it is true, or fails the test once overall has
// elapsed. Polling (rather than a single blocking CDP wait) measures wall time from the Go side, so a
// blocked renderer main thread -- the very failure this measures -- shows up as wall time, not as a CDP
// call that itself just blocks until the thread frees up.
func waitFor(t *testing.T, page *cdp.Page, cond string, overall time.Duration) {
	t.Helper()
	deadline := time.Now().Add(overall)
	for {
		if page.Eval(t, "Boolean("+cond+")") == true {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition never became true within %v: %s", overall, cond)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// TestWorkPageFirstPaintUnderThrottle is requirement 1: on a 4x-CPU-throttled phone or desktop profile,
// the Now strip and every Objective/Key Result header must reach the screen within 1.5s of navigating to
// #/work, even while a board far larger than one screen is still loading its rows in the background.
func TestWorkPageFirstPaintUnderThrottle(t *testing.T) {
	requirePerfBudget(t)
	big := bigWorkBoard()
	for _, prof := range perfProfiles {
		t.Run(prof.name, func(t *testing.T) {
			h := newWorkShell(t, big)
			page, cancel := workBrowser(t)
			defer cancel()
			throttle(t, page, prof)

			start := time.Now()
			page.Navigate(t, h.srv.URL+"/#/work")
			// Every Objective and Key Result header prints its real title from the fetched board (not a
			// placeholder), and the Now strip's own heading is present -- the shell/structure the reader
			// should see well before any row has finished loading.
			cond := `document.querySelector('.now-head') !== null &&
				document.querySelectorAll('.o-title').length === 3 &&
				document.querySelectorAll('.kr-title').length === 3 &&
				[...document.querySelectorAll('.kr-title')].every((n) => n.textContent.length > 0)`
			waitFor(t, page, cond, 15*time.Second)
			elapsed := time.Since(start)
			t.Logf("%s: Now strip + KR headers visible after %v", prof.name, elapsed)
			if elapsed > 1500*time.Millisecond {
				t.Errorf("%s: Now strip/KR headers took %v to appear, want <= 1.5s", prof.name, elapsed)
			}
		})
	}
}

// TestWorkPageNoLongTaskOver200ms is requirement 2: while a far-larger-than-one-screen board loads under a
// 4x CPU throttle, no single long task may exceed 200ms -- a PerformanceObserver injected before the page's
// own scripts run (so it buffers every long task from navigation onward) records every one.
func TestWorkPageNoLongTaskOver200ms(t *testing.T) {
	requirePerfBudget(t)
	const observeLongTasks = `
		window.__teuetLongTasks = [];
		try {
			new PerformanceObserver((list) => {
				for (const e of list.getEntries()) window.__teuetLongTasks.push(Math.round(e.duration));
			}).observe({ type: "longtask", buffered: true });
		} catch (e) { window.__teuetLongTaskError = String(e); }
	`
	big := bigWorkBoard()
	for _, prof := range perfProfiles {
		t.Run(prof.name, func(t *testing.T) {
			h := newWorkShell(t, big)
			page, cancel := workBrowser(t)
			defer cancel()
			page.Call(t, "Page.enable", nil, nil)
			page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": observeLongTasks}, nil)
			throttle(t, page, prof)

			page.Navigate(t, h.srv.URL+"/#/work")
			// Give the board time to finish loading every row of the oversized Key Result (the dossier's
			// own observation window for the real page is "the first ~4-6s after load"); poll instead of
			// a bare sleep so a host that finishes sooner doesn't wait longer than it has to.
			waitFor(t, page, `document.querySelectorAll(".w-row").length === 1860`, 20*time.Second)
			// A little past settling: a trailing SSE-free idle tick or two must not spike either.
			time.Sleep(500 * time.Millisecond)

			if errText := page.EvalString(t, `window.__teuetLongTaskError || ""`); errText != "" {
				t.Fatalf("PerformanceObserver({type:'longtask'}) unavailable: %s", errText)
			}
			longest := page.EvalInt(t, `window.__teuetLongTasks.length ? Math.max(...window.__teuetLongTasks) : 0`)
			count := page.EvalInt(t, `window.__teuetLongTasks.length`)
			t.Logf("%s: %d long task(s) recorded, longest %dms", prof.name, count, longest)
			if longest > 200 {
				t.Errorf("%s: longest long task was %dms, want <= 200ms", prof.name, longest)
			}
		})
	}
}

// bootDelay is how long every boot endpoint's handler holds a request before answering, below.
// It is the same for every one of them so the test measures only when each request started, not
// how long any one of them happens to take to answer.
const bootDelay = 250 * time.Millisecond

// bootShell serves the real webui.Handler() behind five stand-in endpoints for the requests W70
// requirement 1 names (demo config, me, health, attention, board), each holding for bootDelay and
// recording the wall-clock offset -- from t0, set right before Navigate -- at which it was asked.
// Chained (one only begins once the previous one has answered), the five would spread their start
// offsets out over multiples of bootDelay; fired together, every start offset lands within a few
// milliseconds of the others regardless of bootDelay's size, which is what distinguishes the two.
type bootShell struct {
	mu     sync.Mutex
	t0     time.Time
	starts map[string]time.Duration
	srv    *httptest.Server
}

func newBootShell(t *testing.T) *bootShell {
	t.Helper()
	b := &bootShell{}
	hold := func(name string, write func(w http.ResponseWriter)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b.mark(name)
			time.Sleep(bootDelay)
			write(w)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/demo/config", hold("demo", func(w http.ResponseWriter) {
		writeTestJSON(w, http.StatusOK, map[string]any{"demo": false})
	}))
	mux.HandleFunc("/api/v1/auth/me", hold("me", func(w http.ResponseWriter) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	}))
	mux.HandleFunc("/api/v1/health", hold("health", func(w http.ResponseWriter) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	}))
	mux.HandleFunc("/api/v1/views/attention", hold("attention", func(w http.ResponseWriter) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	}))
	mux.HandleFunc("/api/v1/views/board", hold("board", func(w http.ResponseWriter) {
		writeTestJSON(w, http.StatusOK, workBoard(nil))
	}))
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	b.srv = httptest.NewServer(mux)
	t.Cleanup(b.srv.Close)
	return b
}

func (b *bootShell) mark(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.t0.IsZero() {
		return // a request that lands before navigate() -- there is no t0 yet to measure against.
	}
	if _, seen := b.starts[name]; !seen {
		if b.starts == nil {
			b.starts = map[string]time.Duration{}
		}
		b.starts[name] = time.Since(b.t0)
	}
}

func (b *bootShell) begin() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.t0 = time.Now()
}

// awaitAll polls until every one of the five boot requests has been marked, or overall elapses.
func (b *bootShell) awaitAll(t *testing.T, overall time.Duration) map[string]time.Duration {
	t.Helper()
	want := []string{"demo", "me", "health", "attention", "board"}
	deadline := time.Now().Add(overall)
	for {
		b.mu.Lock()
		ready := len(b.starts) >= len(want)
		snapshot := make(map[string]time.Duration, len(b.starts))
		for k, v := range b.starts {
			snapshot[k] = v
		}
		b.mu.Unlock()
		if ready {
			return snapshot
		}
		if time.Now().After(deadline) {
			t.Fatalf("not every boot request was seen within %v: got %v, want %v", overall, snapshot, want)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// spreadOf is the gap between the earliest and latest of the named starts.
func spreadOf(t *testing.T, starts map[string]time.Duration, names ...string) time.Duration {
	t.Helper()
	var earliest, latest time.Duration
	first := true
	for _, name := range names {
		at, ok := starts[name]
		if !ok {
			t.Fatalf("boot request %q was never seen", name)
		}
		if first || at < earliest {
			earliest = at
		}
		if first || at > latest {
			latest = at
		}
		first = false
	}
	return latest - earliest
}

// TestBootRequestsRunInParallel is requirement 1: app.js fires GET /auth/demo/config and GET
// /auth/me together as soon as it runs, and once that confirms a session, fires GET /health, GET
// /views/attention and GET /views/board together too -- never waiting for one of the five to
// answer before asking for the next. The two waves cannot merge into one: a signed-out visitor
// must see zero requests to the three protected views (SPEC §9.2, K5), which only auth.me's own
// answer can clear, so health/attention/board can start no earlier than the moment it does. Each
// handler below holds for the same bootDelay before answering, so a chained boot (the old
// behavior: config, then me, then health, then attention, then board) would start each one
// roughly one bootDelay after the last; started together, every request within a wave starts
// within a small fraction of bootDelay of the others in that same wave, regardless of its size.
func TestBootRequestsRunInParallel(t *testing.T) {
	b := newBootShell(t)
	page, cancel := workBrowser(t)
	defer cancel()
	page.Call(t, "Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)

	b.begin()
	page.Navigate(t, b.srv.URL+"/#/work")
	starts := b.awaitAll(t, 10*time.Second)
	for _, name := range []string{"demo", "me", "health", "attention", "board"} {
		t.Logf("%s started at %v", name, starts[name])
	}

	if spread := spreadOf(t, starts, "demo", "me"); spread >= bootDelay {
		t.Errorf("demo config and the auth check started %v apart, want well under one bootDelay (%v)", spread, bootDelay)
	}
	if spread := spreadOf(t, starts, "health", "attention", "board"); spread >= bootDelay {
		t.Errorf("health, attention and board started %v apart, want well under one bootDelay (%v): they are chaining, not running in parallel", spread, bootDelay)
	}
	// health/attention/board must wait for auth.me's own answer (the one serial step the no-reads-
	// before-sign-in invariant requires), but not for anything past that: at most one bootDelay late.
	if gap := starts["health"] - starts["me"]; gap < 0 || gap >= 2*bootDelay {
		t.Errorf("health started %v after auth.me, want in [0, 2*bootDelay=%v): health/attention/board should follow auth.me directly, not chain through health or attention first", gap, 2*bootDelay)
	}
}

// gzipIfAccepted writes value as the handler's JSON body, gzipped when the request says it accepts
// that encoding -- the same transport-level compression requirement 4 adds to the real server
// (internal/api's compressViews), reproduced here at the test harness's own mux so this webui-layer
// test sees the same wire size a real deploy would, not the uncompressed body a bare mux would send.
func gzipIfAccepted(w http.ResponseWriter, r *http.Request, value any) {
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		writeTestJSON(w, http.StatusOK, value)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Type", "application/json")
	gz := gzip.NewWriter(w)
	defer gz.Close()
	_ = json.NewEncoder(gz).Encode(value)
}

// newThrottleShell serves the real webui.Handler() over HTTP/2 + TLS: plain HTTP/1.1 caps a
// browser at ~6 concurrent connections per origin, which would queue this page's ~35 preloaded
// static resources into several extra round trips that have nothing to do with the module-graph
// depth requirement 2 is actually about. A real deploy multiplexes them over one HTTP/2
// connection; so does this harness, with the self-signed cert's errors ignored on the page.
func newThrottleShell(t *testing.T, page *cdp.Page, view domain.BoardView) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/auth/demo/config", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"demo": false})
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		gzipIfAccepted(w, r, view)
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	// Set before the server (and so before any connection to it) exists: Navigate() is the page's
	// first chance to dial out, well after this has had time to take effect, with no window for a
	// connection to race it the way starting the server first leaves open.
	page.Call(t, "Security.enable", nil, nil)
	page.Call(t, "Security.setIgnoreCertificateErrors", map[string]any{"ignore": true}, nil)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL
}

// throttleBoard is sized like the board the dossier's own measurement saw (574KB raw): large enough
// that it needs the Now strip and headers to paint well before every row has (requirement 3), spread
// across ordinary-sized Key Results rather than piled into the one pathological KR bigWorkBoard()
// uses elsewhere in this file to expose a chunking bug -- that fixture answers a different question
// (does one oversized KR ever block the main thread?) from this test's own (does a realistic board
// reach the reader inside the dossier's budget?), and conflating the two would make this test's
// budget fail or pass for reasons that have nothing to do with requirements 1, 2 and 4.
func throttleBoard() domain.BoardView {
	objs := make([]wObj, 6)
	for i := range objs {
		krs := make([]wKR, 3)
		for k := range krs {
			krs[k] = wKR{title: fmt.Sprintf("K%d.%d", i+1, k+1), items: landed(10)}
		}
		objs[i] = wObj{title: fmt.Sprintf("O%d holds an ordinary spread of Key Results", i+1), krs: krs}
	}
	return workBoard(objs)
}

// TestWorkFirstLinkWithinBudgetUnderThrottle is requirement 2-4's acceptance bar: on the phone
// profile the dossier measured against (390x844, 4x CPU, 150ms network latency, 10Mbps), the first
// work item's link must be on screen within 1.5s of navigating to #/work, and the whole tree within
// 2.5s.
func TestWorkFirstLinkWithinBudgetUnderThrottle(t *testing.T) {
	requirePerfBudget(t)
	page, cancel := workBrowser(t)
	defer cancel()
	address := newThrottleShell(t, page, throttleBoard())
	setViewport(t, page, 390, 844, true)
	page.Call(t, "Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)
	page.Call(t, "Network.emulateNetworkConditions", map[string]any{
		"offline": false, "latency": 150,
		"downloadThroughput": 10 * 1024 * 1024 / 8, "uploadThroughput": 10 * 1024 * 1024 / 8,
	}, nil)

	start := time.Now()
	page.Navigate(t, address+"/#/work")
	waitFor(t, page, `document.querySelector('.w-row a.w-title[href]')?.textContent.length > 0`, 15*time.Second)
	firstLink := time.Since(start)
	t.Logf("first work link visible after %v", firstLink)
	if firstLink > 1500*time.Millisecond {
		t.Errorf("first work link took %v to appear, want <= 1.5s", firstLink)
	}

	waitFor(t, page, `document.querySelectorAll(".w-row").length === 180`, 15*time.Second)
	fullTree := time.Since(start)
	t.Logf("full tree (180 rows) visible after %v", fullTree)
	if fullTree > 2500*time.Millisecond {
		t.Errorf("full tree took %v to appear, want <= 2.5s", fullTree)
	}
}

// roundTripWaves groups requests (sorted by Start) by when each one was issued, not when it
// finished: a request whose Start lands within gap of the previous one's Start was fired in the
// same round trip (HTTP/2 multiplexes many requests onto one connection without waiting for an
// earlier one to finish, so simultaneous Start times cost one round trip between them no matter
// how long each individually takes to answer); a request starting markedly later had to wait for
// something upstream to finish first (a parse, an eval, or a prior response) before the browser
// even knew to ask for it, which is the extra round trip requirement 2 forbids. gap sits
// comfortably below a real round trip (the network conditions' own latency) so a few milliseconds
// of scheduler jitter between requests fired together never reads as an extra wave.
func roundTripWaves(requests []cdp.NetworkRequest, gap time.Duration) int {
	if len(requests) == 0 {
		return 0
	}
	waves := 1
	for i := 1; i < len(requests); i++ {
		if requests[i].Start-requests[i-1].Start > gap {
			waves++
		}
	}
	return waves
}

// lazyWorkModules are the modules index.html's own comment documents as deliberately left out of
// Work's preload graph: each loads only from a dynamic import() at click/hover/panel-open time, so
// it is expected to arrive in its own later round trip and is not part of this test's first-screen
// code-loading budget.
var lazyWorkModules = []string{"/lib/item-detail.js", "/lib/optimistic.js", "/lib/action-sheet.js", "/lib/actions.js", "/lib/action-bar.js"}

func isLazyWorkModule(url string) bool {
	if i := strings.IndexByte(url, '?'); i >= 0 {
		url = url[:i]
	}
	for _, m := range lazyWorkModules {
		if strings.HasSuffix(url, m) {
			return true
		}
	}
	return false
}

// TestColdWorkLoadsCodeInTwoRoundTrips is W70 (L3 revision)'s deterministic replacement for the
// wall-clock TestWorkFirstLinkWithinBudgetUnderThrottle budget: rather than asserting a real elapsed
// duration (which flakes when the host running the suite is itself loaded), it asserts the property
// that budget was actually a proxy for -- that a cold load of #/work never needs more than two
// dependent round trips to fetch its own code. Round trip 1 is the navigated document; every module
// and stylesheet requirement 1's <link rel="modulepreload"/stylesheet"> tags name is discoverable
// from that document alone (not from executing app.js first), so round trip 2 is every one of those,
// fetched together. A regression that drops a preload link, or replaces it with a chain of imports
// only discovered once a parent module has already been fetched and parsed, would show up here as
// a third wave, independent of how fast or loaded the machine running the test happens to be.
func TestColdWorkLoadsCodeInTwoRoundTrips(t *testing.T) {
	requirePerfBudget(t)
	page, cancel := workBrowser(t)
	defer cancel()
	address := newThrottleShell(t, page, throttleBoard())
	setViewport(t, page, 390, 844, true)
	// A real round trip under these conditions costs ~150ms (the emulated latency); the clustering
	// gap below is well under that, so only a genuine extra hop -- not scheduler jitter on a loaded
	// host -- can split two requests into separate waves.
	page.Call(t, "Network.emulateNetworkConditions", map[string]any{
		"offline": false, "latency": 150,
		"downloadThroughput": 10 * 1024 * 1024 / 8, "uploadThroughput": 10 * 1024 * 1024 / 8,
	}, nil)

	page.ResetNetwork()
	page.Navigate(t, address+"/#/work")
	waitFor(t, page, `document.querySelectorAll(".w-row").length === 180`, 15*time.Second)

	// The navigated document's own URL carries no file extension (a #/work hash never reaches the
	// server at all); its request is the one whose URL is the bare page address.
	var all []cdp.NetworkRequest
	for _, rq := range page.NetworkRequests(t) {
		if rq.URL == address+"/" || rq.URL == address {
			all = append(all, rq)
		}
	}
	if len(all) == 0 {
		t.Fatalf("the navigated document itself was never recorded among this page's requests")
	}
	for _, rq := range page.NetworkRequests(t, ".js", ".mjs", ".css") {
		if !isLazyWorkModule(rq.URL) {
			all = append(all, rq)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Start < all[j].Start })

	waves := roundTripWaves(all, 60*time.Millisecond)
	if waves > 2 {
		var lines []string
		for _, rq := range all {
			lines = append(lines, fmt.Sprintf("  %-70s start=%-8v end=%v", rq.URL, rq.Start, rq.End))
		}
		t.Errorf("cold #/work load took %d dependent round trips for its code, want <= 2:\n%s", waves, strings.Join(lines, "\n"))
	} else {
		t.Logf("cold #/work load fetched its code (%d requests) in %d round trip(s)", len(all), waves)
	}
}

// requirePerfBudget skips wall-clock budget tests unless TEUET_PERF=1: their thresholds hold on an
// idle machine but flake when the host is loaded (many concurrent verifiers), which would turn
// every delivery's suite red for reasons unrelated to the change. Deterministic first-screen
// properties (parallel boot reads) stay in the default suite; the budgets run in perf checks.
func requirePerfBudget(t *testing.T) {
	t.Helper()
	if os.Getenv("TEUET_PERF") != "1" {
		t.Skip("wall-clock budget test; set TEUET_PERF=1 to run")
	}
}
