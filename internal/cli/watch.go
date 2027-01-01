package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/webui"
	"github.com/teuet/teuet/internal/work"
)

type wallClock struct{}

func (wallClock) Now() time.Time { return domain.UTC(time.Now()) }

type localIDs struct{ owner domain.ID }

func (g localIDs) NewID() domain.ID {
	for {
		id := domain.ID("id-" + rand.Text())
		if id != g.owner {
			return id
		}
	}
}

type watchConfig struct {
	portalExtensions  []string
	verifyMessage     string
	verifyArgs        []string
	interval          time.Duration
	notifier          string
	notifierArgs      []string
	postgres, replica string
	listen, casURL    string       // casURL is this server's HTTP(S) address; an s3:// address goes to s3
	s3                cas.S3Config // a bucket selects S3 instead of the server's directory
	signingSecretFile string
	sseLimit          int
	// demo and the turnstile fields configure `teuet serve --demo` (SPEC §14.4): a strictly
	// read-only server over a periodically refreshed copy of a ledger file.
	demo                              bool
	turnstileSecretFile, turnstileKey string
	// targetVersion overrides the release version L0 advertises to every node's heartbeat
	// (SPEC requirement 1); empty defers to this build's own stamped Version.
	targetVersion string
}

func parseWatchArgs(name string, args []string) (watchConfig, error) {
	p := newOptions(name)
	var cfg watchConfig
	p.IntVar(&cfg.sseLimit, "sse-limit", api.DefaultSSELimit, "maximum concurrent event streams per credential")
	p.DurationVar(&cfg.interval, "interval", 30*time.Second, "repository scan and sweep interval")
	p.StringVar(&cfg.notifier, "notifier", "", "optional secondary notifier executable path")
	notifierArgs := repeated(p, "notifier-arg", "argument passed to --notifier (repeatable)", nonempty[string])
	p.StringVar(&cfg.verifyMessage, "verify-message", "", "optional executable that verifies relayed message provenance")
	verifyArgs := repeated(p, "verify-message-arg", "argument passed to --verify-message (repeatable)", nonempty[string])
	p.StringVar(&cfg.postgres, "pg", "", "Postgres primary DSN (TEUET_PG, otherwise local SQLite)")
	p.StringVar(&cfg.replica, "pg-replica", "", "read-only Postgres replica DSN (TEUET_PG_REPLICA)")
	p.StringVar(&cfg.listen, "listen", "", "optional TCP address for the authenticated API and web UI")
	extensions := repeated(p, "portal-extension", "trusted team page NAME=HTTP(S)_URL (repeatable)", nonempty[string])
	p.StringVar(&cfg.casURL, "cas-url", "", "HTTP(S) base URL at which nodes reach this server's artifacts, or s3://BUCKET[/PREFIX] to keep them in S3")
	p.StringVar(&cfg.s3.Endpoint, "s3-endpoint", "", "HTTP(S) endpoint of the S3-compatible store")
	p.StringVar(&cfg.s3.Region, "s3-region", "", "S3 signing region (default us-east-1)")
	p.BoolVar(&cfg.s3.UsePathStyle, "s3-path-style", false, "address the S3 bucket by path")
	p.StringVar(&cfg.s3.AccessKeyID, "s3-access-key-id", "", "S3 access key ID (default AWS_ACCESS_KEY_ID)")
	p.StringVar(&cfg.s3.SecretAccessKey, "s3-secret-access-key", "", "S3 secret access key (default AWS_SECRET_ACCESS_KEY)")
	p.StringVar(&cfg.signingSecretFile, "signing-secret-file", "", "private file with the signing secret (default signing.secret in the ledger home)")
	p.BoolVar(&cfg.demo, "demo", false, "serve a strictly read-only public demo over a ledger file copy")
	p.StringVar(&cfg.turnstileSecretFile, "turnstile-secret-file", "", "Cloudflare Turnstile secret key file, gating --demo entry")
	p.StringVar(&cfg.turnstileKey, "turnstile-site-key", "", "Cloudflare Turnstile site key, published to the --demo web UI")
	p.StringVar(&cfg.targetVersion, "target-version", "", "override the release version every node's heartbeat advertises as the self-upgrade target (SPEC requirement 1; defaults to this build's own stamped version)")
	if err := p.parse(args); err != nil {
		return watchConfig{}, err
	}
	cfg.notifierArgs, cfg.verifyArgs = *notifierArgs, *verifyArgs
	cfg.portalExtensions = *extensions
	if err := cfg.chooseStore(); err != nil {
		return watchConfig{}, err
	}
	cfg.postgres = cmp.Or(cfg.postgres, os.Getenv("TEUET_PG"))
	cfg.replica = cmp.Or(cfg.replica, os.Getenv("TEUET_PG_REPLICA"))
	switch {
	case cfg.sseLimit <= 0:
		return watchConfig{}, errors.New("--sse-limit must be positive")
	case cfg.interval <= 0:
		return watchConfig{}, errors.New("--interval must be positive")
	case len(cfg.notifierArgs) > 0 && strings.TrimSpace(cfg.notifier) == "":
		return watchConfig{}, errors.New("--notifier-arg requires --notifier")
	case len(cfg.verifyArgs) > 0 && strings.TrimSpace(cfg.verifyMessage) == "":
		return watchConfig{}, errors.New("--verify-message-arg requires --verify-message")
	case cfg.casURL != "" && cfg.listen == "":
		return watchConfig{}, errors.New("--cas-url requires --listen")
	case cfg.replica != "" && cfg.postgres == "":
		return watchConfig{}, errors.New("--pg-replica requires --pg")
	case cfg.demo && cfg.postgres != "":
		return watchConfig{}, errors.New("--demo serves a local read-only ledger file copy; it does not take --pg")
	case cfg.demo && cfg.listen == "":
		return watchConfig{}, errors.New("--demo requires --listen")
	case (cfg.turnstileKey != "") != (cfg.turnstileSecretFile != ""):
		return watchConfig{}, errors.New("--turnstile-site-key and --turnstile-secret-file must be set together")
	case cfg.turnstileKey != "" && !cfg.demo:
		return watchConfig{}, errors.New("--turnstile-site-key and --turnstile-secret-file require --demo")
	}
	return cfg, nil
}

// chooseStore reads --cas-url: an s3:// address moves to cfg.s3, a server address stays in casURL.
func (cfg *watchConfig) chooseStore() error {
	u, err := url.Parse(cfg.casURL)
	if err != nil || u.Scheme != "s3" {
		if cfg.casURL != "" && validateServerURL(cfg.casURL) != nil {
			return errors.New("--cas-url: give s3://BUCKET[/PREFIX] to keep artifacts in S3, or the HTTP(S) address, without credentials, query or fragment, at which nodes reach this server to keep them in its own directory")
		}
		if cfg.s3 != (cas.S3Config{}) {
			return errors.New("S3 options require --cas-url s3://BUCKET[/PREFIX]")
		}
		return nil
	}
	if u.Hostname() == "" || *u != (url.URL{Scheme: u.Scheme, Host: u.Hostname(), Path: u.Path, RawPath: u.RawPath}) {
		return errors.New("--cas-url: an S3 address is s3://BUCKET[/PREFIX]; give the endpoint, region and credentials with the --s3-* options")
	}
	cfg.casURL, cfg.s3.Bucket, cfg.s3.Prefix = "", u.Host, u.Path
	cfg.s3.AccessKeyID = cmp.Or(cfg.s3.AccessKeyID, os.Getenv("AWS_ACCESS_KEY_ID"))
	cfg.s3.SecretAccessKey = cmp.Or(cfg.s3.SecretAccessKey, os.Getenv("AWS_SECRET_ACCESS_KEY"))
	return nil
}

type watchDeps struct {
	demoSnapshot func(context.Context, string) (store.Database, error)
	localCAS     func(cas.LocalConfig) (cas.Store, error)
	s3CAS        func(cas.S3Config) (cas.Store, error)
	handler      func(api.Config) (func(api.TransportKind) http.Handler, error)
	webUI        func() http.Handler
	listen       func(network, address string) (net.Listener, error) // demoServe's TCP listener, overridable for tests
	demoRefresh  time.Duration                                       // demoServe's ledger-replacement check interval, overridable for tests
}

func defaultWatchDeps() watchDeps {
	return watchDeps{
		demoSnapshot: store.OpenSQLiteSnapshot,
		localCAS:     cas.NewLocal, s3CAS: cas.NewS3, webUI: webui.Handler,
		listen: net.Listen, demoRefresh: demoRefreshInterval,
		handler: func(cfg api.Config) (func(api.TransportKind) http.Handler, error) {
			server, err := api.NewServer(cfg)
			if err != nil {
				return nil, err
			}
			return server.Handler, nil
		},
	}
}

func watch(ctx context.Context, home string, cfg watchConfig, stderr io.Writer, deps watchDeps) (err error) {
	if err := serverSupported(); err != nil {
		return err
	}
	lock, err := acquireWriter(home)
	if err != nil {
		return err
	}
	defer lock.Close()

	owner, err := readOwner(home)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("ledger is not initialized; run teuet init --owner ID")
	}
	if err != nil {
		return err
	}
	db, err := cfg.openLedger(ctx, home, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	clock, ids := wallClock{}, localIDs{owner}
	kcfg := buildKernelConfig(commandNotifier(cfg.notifier, cfg.notifierArgs), cfg.interval)
	kcfg.LocalOwner = owner
	kcfg.ReadLedgerSpace = cfg.ledgerSpaceReader(home)
	kcfg.VerifyMessage = commandMessageVerifier(cfg.verifyMessage, cfg.verifyArgs)
	// L0 advertises a target version in its heartbeat response (SPEC requirement 1), never
	// pushing anything: "dev" (an unstamped build, cli.version.go) means no version, so an
	// unstamped L0 advertises nothing rather than a meaningless target.
	if Version != "dev" {
		kcfg.BuildVersion = Version
	}
	kcfg.TargetVersion = cfg.targetVersion
	if cfg.replica != "" {
		replica, err := store.OpenPostgresReadOnly(ctx, cfg.replica)
		if err != nil {
			return fmt.Errorf("open Postgres replica: %w", redactedError(err))
		}
		defer func() { err = errors.Join(err, replica.Close()) }()
		kcfg.ReadDB = replica
	}
	kcfg.WriterLock = lock

	casRoot := filepath.Join(home, casName)
	if err := ensurePrivateDir(casRoot); err != nil {
		return err
	}
	var tcp net.Listener
	secret, err := watchSigningSecret(home, cfg.signingSecretFile)
	if err != nil {
		return err
	}
	localCASURL := cfg.casURL
	if cfg.listen != "" {
		tcp, err = net.Listen("tcp", cfg.listen)
		if err != nil {
			return err
		}
		defer tcp.Close()
		if localCASURL == "" {
			addr := tcp.Addr().(*net.TCPAddr)
			host := addr.IP.String()
			if addr.IP.IsUnspecified() {
				host = "localhost"
			}
			localCASURL = "http://" + net.JoinHostPort(host, fmt.Sprint(addr.Port))
		}
	}
	var s3 cas.Store
	if cfg.s3.Bucket != "" {
		cfg.s3.Clock = clock
		s3, err = deps.s3CAS(cfg.s3)
		kcfg.CAS = s3
	} else {
		kcfg.CAS, err = deps.localCAS(cas.LocalConfig{Root: casRoot, BaseURL: strings.TrimRight(localCASURL, "/"), SigningSecret: secret, Clock: clock})
	}
	if err != nil {
		return fmt.Errorf("open CAS: %w", redactedError(err))
	}
	s := &operator{
		l0:        kernel.New(db, clock, ids, kcfg, steer.New(ids), work.New(ids)),
		casRoot:   casRoot,
		s3:        s3,
		git:       observer.NewGit(casRoot),
		metrics:   metrics.New(cmp.Or[store.Store](kcfg.ReadDB, db), clock, cfg.interval),
		actor:     domain.Principal{ID: owner, Kind: domain.PrincipalHuman},
		clock:     clock,
		ids:       ids,
		serverURL: strings.TrimRight(localCASURL, "/"),
	}
	unix, err := listenLocked(home)
	if err != nil {
		return err
	}
	defer unix.Close()

	elector, shared := db.(store.Elector)
	var leads atomic.Bool
	apiCfg := api.Config{
		PortalExtensions: cfg.portalExtensions,
		SSELimit:         cfg.sseLimit,
		Service:          s.local(), CAS: kcfg.CAS, CASRoot: casRoot, LocalOwner: &s.actor,
		Outbox: db, PublicURL: s.serverURL,
		LocalCommand: http.HandlerFunc(s.handleCommand),
		WebUI:        deps.webUI(), SigningSecret: secret, Clock: clock,
	}
	if shared {
		apiCfg.IsLeader = leads.Load
	}
	handler, err := deps.handler(apiCfg)
	if err != nil {
		return err
	}
	listeners := []httpEndpoint{{unix, handler(api.TransportUnix)}}
	if tcp != nil {
		listeners = append(listeners, httpEndpoint{tcp, handler(api.TransportHTTP)})
	}

	ticker := time.NewTicker(cfg.interval)
	defer ticker.Stop()
	soon := s.requestScan()
	maintain := func(ctx context.Context) error {
		s.maintain(ctx, ticker.C, soon, stderr)
		return nil
	}
	if shared {
		alone := maintain
		maintain = func(ctx context.Context) error {
			kernel.Lead(ctx, elector, func(term context.Context) {
				if err := s.local().StartLeases(term); err != nil {
					reportSweepError(stderr)
					return
				}
				leads.Store(true)
				defer leads.Store(false)
				_ = alone(term)
			}, func(err error) {
				fmt.Fprintln(stderr, "teuet watch: leader election failed; will retry:", redactedError(err))
			})
			return nil
		}
	} else if err := s.local().StartLeases(ctx); err != nil {
		return err
	}
	announceWatch(stderr, home, listeners)
	return serve(ctx, listeners, maintain)
}

func (cfg watchConfig) ledgerSpaceReader(home string) func() (kernel.LedgerSpace, error) {
	if cfg.postgres != "" {
		return nil
	}
	path := filepath.Join(home, ledgerName)
	return func() (kernel.LedgerSpace, error) {
		info, err := os.Stat(path)
		if err != nil {
			return kernel.LedgerSpace{}, err
		}
		free, err := freeDiskBytes(home)
		return kernel.LedgerSpace{Directory: home, Size: uint64(info.Size()), Free: free}, err
	}
}

func (cfg watchConfig) openLedger(ctx context.Context, home string, stderr io.Writer) (store.Database, error) {
	if cfg.postgres != "" {
		db, err := store.OpenPostgres(ctx, cfg.postgres)
		if err != nil {
			return nil, fmt.Errorf("open Postgres primary: %w", redactedError(err))
		}
		return db, nil
	}
	path := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(path, os.O_RDONLY); err != nil {
		return nil, err
	}
	return store.OpenSQLiteWithUpgradeReport(ctx, path, func(from, to int, copyPath string) {
		fmt.Fprintf(stderr, "Upgraded SQLite ledger from schema v%d to v%d. Backup: %s\n", from, to, copyPath)
	})
}

func watchSigningSecret(home, path string) ([]byte, error) {
	if path != "" {
		secret, err := readTokenFile(path)
		if err == nil && len(secret) < 32 {
			err = errors.New("signing secret must contain at least 32 bytes")
		}
		return []byte(secret), err
	}
	path = filepath.Join(home, "signing.secret")
	secret, err := readTokenFile(path)
	if errors.Is(err, os.ErrNotExist) {
		secret, _, err = api.GenerateToken()
		if err == nil {
			err = writePrivateLine(path, secret)
		}
	}
	return []byte(secret), err
}

func buildKernelConfig(notify inbox.NotifyFunc, scanInterval time.Duration) kernel.Config {
	cfg := kernel.Config{Notifier: notify, ScanInterval: scanInterval}
	// Proposer signals build over hours; reading the whole audit log every sweep held the
	// ledger's write lock long enough to time out merges on a large ledger.
	if scanInterval == 0 || scanInterval >= time.Second {
		cfg.ProposerCheckInterval = 10 * time.Minute
	}
	return cfg
}

func commandNotifier(cmd string, args []string) inbox.NotifyFunc {
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	n := plugin.NewCommandNotifier(cmd, args...)
	return func(ctx context.Context, tier domain.InboxTier, text string) (bool, string, error) {
		res, err := n.Notify(ctx, plugin.NotifyRequest{
			DeliveryID: inbox.DeliveryID(ctx), Link: inbox.DeepLink(ctx), Recipient: inbox.Recipient(ctx), Tier: tier, Text: text,
		})
		if err != nil {
			return false, "", err
		}
		return res.Accepted, res.Reason, nil
	}
}

// The existing Notifier interface sends notifications. Verification uses an
// explicit command and requires a positive, structured response.
func commandMessageVerifier(command string, args []string) kernel.VerifyMessageFunc {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil
	}
	verifier := messageVerifier{command: command, args: args}
	return func(ctx context.Context, member domain.ID, id, quote string, at time.Time) (bool, error) {
		verified, reason, err := verifier.verify(ctx, member, id, quote, at)
		if errors.Is(err, kernel.ErrForbidden) {
			return false, kernel.ErrForbidden
		}
		if reason != "" {
			return false, fmt.Errorf("message verification refused: %s", reason)
		}
		return verified, err
	}
}

type messageVerifier struct {
	command string
	args    []string
	dir     string
	env     []string
}

func (v messageVerifier) verify(ctx context.Context, member domain.ID, id, quote string, at time.Time) (bool, string, error) {
	payload, err := json.Marshal(struct {
		Member domain.ID `json:"on_behalf_of"`
		ID     string    `json:"source_msg_id"`
		Quote  string    `json:"quote,omitempty"`
		Before time.Time `json:"before"`
	}{member, id, quote, at})
	if err != nil {
		return false, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := plugin.RunDetachedCommand(ctx, v.dir, plugin.MergeEnv(v.env, nil), append(payload, '\n'), 4096, v.command, v.args...)
	if err != nil {
		return false, "", fmt.Errorf("%w: message verifier command failed: %w", kernel.ErrForbidden, err)
	}
	if result.ExitCode != 0 {
		return false, "", fmt.Errorf("%w: message verifier exited with code %d", kernel.ErrForbidden, result.ExitCode)
	}
	reply, err := strictJSON[struct {
		Verified *bool           `json:"verified"`
		Reason   json.RawMessage `json:"reason"`
	}](strings.NewReader(result.Stdout))
	if err != nil {
		return false, "", fmt.Errorf("%w: invalid message verifier reply: %v", kernel.ErrForbidden, err)
	}
	if reply.Verified == nil {
		return false, "", fmt.Errorf("%w: message verifier reply is missing verified", kernel.ErrForbidden)
	}
	if reply.Reason == nil {
		return *reply.Verified, "", nil
	}
	if *reply.Verified {
		return false, "", errors.New("invalid message verifier reply: verified true with a reason")
	}
	var reason string
	if json.Unmarshal(reply.Reason, &reason) != nil || (reason != "mismatch" && reason != "unsupported") {
		return false, "", errors.New("invalid message verifier refusal reason")
	}
	return false, reason, nil
}

type httpEndpoint struct {
	listener net.Listener
	handler  http.Handler
}

func serve(ctx context.Context, endpoints []httpEndpoint, maintain func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, len(endpoints)+1)
	var servers []*http.Server
	for _, endpoint := range endpoints {
		server := &http.Server{
			Handler:           endpoint.handler,
			BaseContext:       func(net.Listener) context.Context { return ctx },
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       30 * time.Second,
			IdleTimeout:       5 * time.Second,
			ErrorLog:          quietHTTPLog,
		}
		servers = append(servers, server)
		go func() {
			err := server.Serve(endpoint.listener)
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			done <- err
		}()
	}
	go func() { done <- maintain(ctx) }()
	remaining := len(endpoints) + 1
	var err error
	select {
	case <-ctx.Done():
	case err = <-done:
		remaining--
	}
	cancel()
	// Keep the database and writer lock until handlers and scans have returned.
	for _, server := range servers {
		go func() { done <- server.Shutdown(context.Background()) }()
	}
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		err = nil
	}
	for range remaining + len(servers) {
		next := <-done
		if !errors.Is(next, context.Canceled) {
			err = errors.Join(err, next)
		}
	}
	return err
}

func (s *operator) requestScan() <-chan struct{} {
	soon := make(chan struct{}, 1)
	s.scanSoon = func() {
		select {
		case soon <- struct{}{}:
		default:
		}
	}
	return soon
}

func (s *operator) maintain(ctx context.Context, ticks <-chan time.Time, soon <-chan struct{}, stderr io.Writer) {
	cycle := func(sweep bool) {
		if sweep {
			if err := s.local().Sweep(ctx); err != nil && ctx.Err() == nil {
				reportSweepError(stderr)
			}
		}
		s.scan(ctx, stderr)
	}
	cycle(true)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				ticks = nil
				continue
			}
			cycle(true)
		case <-soon:
			cycle(false)
		}
	}
}

func reportSweepError(stderr io.Writer) {
	fmt.Fprintln(stderr, "teuet watch: ledger sweep failed; will retry")
}

func (s *operator) scan(ctx context.Context, stderr io.Writer) {
	repos, err := s.local().Repositories(ctx)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintln(stderr, "teuet watch: repository lookup failed; will retry")
		}
		return
	}
	for _, repo := range repos {
		if ctx.Err() != nil {
			return
		}
		if repo.External() {
			continue
		}
		scan, err := s.git.Scan(ctx, repo)
		if err == nil && s.s3 != nil {
			err = s.replicateEvidence(ctx, scan)
		}
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(stderr, "teuet watch: Git scan failed for repository %q; will retry\n", repo.ID)
			}
			continue
		}
		if err := s.local().Ingest(ctx, scan); err != nil && ctx.Err() == nil {
			fmt.Fprintf(stderr, "teuet watch: intake failed for repository %q; will retry\n", repo.ID)
		}
	}
}

// replicateEvidence copies the commit envelopes a scan wrote to casRoot into the S3 store.
func (s *operator) replicateEvidence(ctx context.Context, scan observer.Scan) error {
	for _, commit := range scan.Commits {
		digest := commit.Artifact.SHA256
		data, err := os.ReadFile(filepath.Join(s.casRoot, string(digest)))
		if err != nil {
			return err
		}
		if err := s.s3.PutRaw(ctx, digest, data); err != nil {
			if errors.Is(err, cas.ErrSecretBlocked) {
				return errors.Join(err, s.local().RecordArtifactScanBlocked(ctx, digest))
			}
			return err
		}
	}
	return nil
}

// announceWatch confirms a successful start: what is watched and where it listens.
func announceWatch(w io.Writer, home string, listeners []httpEndpoint) {
	addrs := mapList(listeners, func(e httpEndpoint) string { return e.listener.Addr().String() })
	fmt.Fprintf(w, "teuet: watching %s; listening on %s\n", home, strings.Join(addrs, ", "))
}
