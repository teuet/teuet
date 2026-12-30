package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

// demoRefreshInterval caps how often demoServe restats the ledger file for a replacement: at
// most once per interval, whether the check is driven by the background ticker or by an
// incoming request. The ops refresh (docs/DEPLOY.md) writes a consistent copy and renames it
// into place at most every few minutes, so this interval only bounds staleness, not safety.
const demoRefreshInterval = 30 * time.Second

type snapshotClock struct{ at time.Time }

func (c snapshotClock) Now() time.Time { return c.at }

// Heartbeats bypass the audit log, so either source can date the copy.
func demoClock(ctx context.Context, db store.Database) (snapshotClock, error) {
	var clock snapshotClock
	err := db.View(ctx, func(r store.Reader) error {
		events, err := r.Audit(ctx, store.AuditFilter{})
		if err != nil {
			return err
		}
		for _, event := range events {
			if event.At.After(clock.at) {
				clock.at = event.At
			}
		}
		beats, err := r.NodeHeartbeats(ctx)
		if err != nil {
			return err
		}
		for _, beat := range beats {
			if beat.LastSeenAt.After(clock.at) {
				clock.at = beat.LastSeenAt
			}
		}
		return nil
	})
	return clock, err
}

// demoTurnstile reads the Turnstile secret once at startup (SPEC §14.4); it returns a nil
// verifier and an empty site key when Turnstile is not configured, in which case demo entry never
// requires a token.
func demoTurnstile(cfg watchConfig) (api.TurnstileVerifier, string, error) {
	if cfg.turnstileKey == "" {
		return nil, "", nil
	}
	secret, err := readTokenFile(cfg.turnstileSecretFile)
	if err != nil {
		return nil, "", fmt.Errorf("read Turnstile secret: %w", err)
	}
	return api.NewTurnstileVerifier(secret, nil), cfg.turnstileKey, nil
}

// demoFileID identifies a ledger file's on-disk identity and content, so demoServe can tell a
// replaced file (ops refresh: consistent copy + atomic rename, docs/DEPLOY.md) from a merely
// re-stat'd but unchanged one. Either the device/inode pair or the modification time changing is
// enough: an atomic rename gives it a new inode, an in-place rewrite only a new mtime.
type demoFileID struct {
	dev, ino  uint64
	mtimeNano int64
	size      int64
}

func demoFileIDOf(info os.FileInfo) demoFileID {
	id := demoFileID{mtimeNano: info.ModTime().UnixNano(), size: info.Size()}
	id.dev, id.ino = statFileID(info)
	return id
}

// demoGeneration is one read-only connection to the ledger file plus the HTTP handler built over
// its snapshot. demoSwapHandler swaps generations atomically when the file is replaced; a
// generation stays open, serving any request already dispatched to it, until wg reaches zero.
type demoGeneration struct {
	id      demoFileID
	db      store.Database
	handler http.Handler
	wg      sync.WaitGroup
}

// demoSwapHandler is the http.Handler demoServe hands to its listener. Every request checks
// (rate-limited to demoRefresh) whether the ledger file was replaced and, if so, swaps to a new
// generation before dispatching — never restarting the process and never failing the request
// that triggers the swap.
type demoSwapHandler struct {
	path    string
	refresh time.Duration
	build   func(os.FileInfo) (*demoGeneration, error)
	stderr  io.Writer

	mu      sync.RWMutex // guards gen against a concurrent swap draining it
	gen     *demoGeneration
	retired sync.WaitGroup

	checkMu     sync.Mutex
	lastChecked time.Time
}

func (h *demoSwapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.maybeSwap()
	h.mu.RLock()
	gen := h.gen
	gen.wg.Add(1)
	h.mu.RUnlock()
	defer gen.wg.Done()
	gen.handler.ServeHTTP(w, r)
}

// maybeSwap rechecks the ledger file's identity at most once per h.refresh, then, only when it
// changed, builds a fresh generation and swaps it in. The outgoing generation keeps serving any
// request already dispatched to it until it finishes, then its connection is closed.
func (h *demoSwapHandler) maybeSwap() {
	// checkMu serializes the whole check, not just the rate-limit gate: a build is slow enough
	// (it opens a new SQLite connection) that several requests can otherwise race past the gate
	// before the first one finishes and stores the new generation, each then seeing the same
	// stale h.gen.id and redundantly rebuilding.
	h.checkMu.Lock()
	defer h.checkMu.Unlock()
	if time.Since(h.lastChecked) < h.refresh {
		return
	}
	h.lastChecked = time.Now()

	info, err := os.Stat(h.path)
	if err != nil {
		return // transient stat failure; keep serving the current generation
	}
	id := demoFileIDOf(info)
	h.mu.RLock()
	unchanged := id == h.gen.id
	h.mu.RUnlock()
	if unchanged {
		return
	}

	next, err := h.build(info)
	if err != nil {
		fmt.Fprintf(h.stderr, "teuet serve --demo: ledger refresh failed; will retry: %v\n", err)
		return
	}
	h.mu.Lock()
	old := h.gen
	h.gen = next
	h.mu.Unlock()
	h.retired.Add(1)
	go func() {
		defer h.retired.Done()
		old.wg.Wait()
		if err := old.db.Close(); err != nil {
			fmt.Fprintf(h.stderr, "teuet serve --demo: closing replaced ledger connection: %v\n", err)
		}
	}()
}

// demoServe runs `teuet serve --demo` (SPEC §14.4): a strictly read-only server over a ledger
// file copy that an external process refreshes by writing a consistent copy and renaming it into
// place (docs/DEPLOY.md). demoServe notices the replacement itself — by inode or mtime — and
// swaps to a new read-only connection without ever restarting: in-flight requests finish on the
// old connection, and the snapshot clock moves to the new file's time. There is no writer lock,
// no sweep or Git-observer scan, no outbox stream, and no node or run route — only the read-only
// API Server, gated so every request authenticates as the anonymous viewer (internal/api/auth.go's
// Config.Demo).
func demoServe(ctx context.Context, home string, cfg watchConfig, stderr io.Writer, deps watchDeps) error {
	if err := serverSupported(); err != nil {
		return err
	}
	if err := requireLedgerHome(home); err != nil {
		return err
	}
	path := filepath.Join(home, ledgerName)

	secret, err := watchSigningSecret(home, cfg.signingSecretFile)
	if err != nil {
		return err
	}
	turnstileVerify, siteKey, err := demoTurnstile(cfg)
	if err != nil {
		return err
	}
	build := func(info os.FileInfo) (*demoGeneration, error) {
		return buildDemoGeneration(ctx, path, demoFileIDOf(info), secret, siteKey, turnstileVerify, cfg.sseLimit, deps)
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	first, err := build(info)
	if err != nil {
		return err
	}

	listen := deps.listen
	if listen == nil {
		listen = net.Listen
	}
	tcp, err := listen("tcp", cfg.listen)
	if err != nil {
		first.db.Close()
		return err
	}
	defer tcp.Close()

	refresh := deps.demoRefresh
	if refresh <= 0 {
		refresh = demoRefreshInterval
	}
	// swap.gen starts as `first` and, from here on, every generation swap (including the final
	// one this function waits on below) is demoSwapHandler's own responsibility.
	swap := &demoSwapHandler{path: path, refresh: refresh, build: build, stderr: stderr, gen: first}
	listeners := []httpEndpoint{{tcp, swap}}
	announceWatch(stderr, home, listeners)
	err = serve(ctx, listeners, func(ctx context.Context) error {
		ticker := time.NewTicker(refresh)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				swap.maybeSwap()
			}
		}
	})

	swap.retired.Wait()
	swap.mu.RLock()
	final := swap.gen
	swap.mu.RUnlock()
	final.wg.Wait()
	if closeErr := final.db.Close(); closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	return err
}

func buildDemoGeneration(ctx context.Context, path string, id demoFileID, secret []byte, siteKey string, turnstileVerify api.TurnstileVerifier, sseLimit int, deps watchDeps) (*demoGeneration, error) {
	if err := checkPrivateFile(path, os.O_RDONLY); err != nil {
		return nil, err
	}
	db, err := deps.demoSnapshot(ctx, path)
	if err != nil {
		return nil, err
	}
	clock, err := demoClock(ctx, db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("read demo snapshot time: %w", err)
	}
	ids := localIDs{}
	svc := kernel.New(db, clock, ids, kernel.Config{}, steer.New(ids), work.New(ids))
	apiCfg := api.Config{
		SSELimit: sseLimit,
		Service:  svc, WebUI: deps.webUI(), SigningSecret: secret, DemoAsOf: clock.Now(),
		Demo: true, TurnstileSiteKey: siteKey, TurnstileVerify: turnstileVerify,
	}
	handler, err := deps.handler(apiCfg)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &demoGeneration{id: id, db: db, handler: handler(api.TransportHTTP)}, nil
}
