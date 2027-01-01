package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

var errNodeIDRequired = errors.New("--node is required without a joined profile or remote server")

func retireNodeOperation(p *options, args []string) (parsedOp, error) {
	reason := p.String("reason", "", "reason for retirement")
	return p.buildID(args, "node", "node", domain.EntityNode, nil, func(ctx context.Context, s *operator, resolved domain.ID) (opResult, error) {
		if err := s.l0.RetireNode(ctx, s.actor, kernel.RetireNodeRequest{NodeID: resolved, Reason: *reason}); err != nil {
			return opResult{}, err
		}
		return summary(success{true}, "node %s retired", nodeDisplayID(resolved)), nil
	})
}

func (r remoteLedger) RetireNode(ctx context.Context, _ domain.Principal, req kernel.RetireNodeRequest) error {
	return r.commandClient.RetireNode(ctx, req)
}

func readNow(ctx context.Context, s *operator, all bool) (domain.NowView, error) {
	if all {
		return s.l0.NowAll(ctx, s.actor.ID)
	}
	return s.l0.Now(ctx, s.actor.ID)
}

// neverStarted reports a node that has not heartbeated yet (freshly joined): it is not unhealthy,
// it simply has not been started.
func neverStarted(node domain.NodeStatus) bool {
	return node.LastHeartbeat.Value == nil && node.LastHeartbeat.Unavailable == "no_heartbeat_recorded"
}

func nodeState(node domain.NodeStatus) string {
	if node.RetiredAt != nil {
		return "retired"
	}
	if node.SupervisorOnly {
		return "supervisor running, no worker running"
	}
	if neverStarted(node) {
		return "not started yet"
	}
	return pick(node.Healthy, "healthy", "unhealthy")
}

func nodeVersionText(node domain.NodeStatus) string {
	if node.UpgradeCommand != "" {
		return node.Version + " · " + node.UpgradeCommand
	}
	return node.Version
}

func formatTeamNode(node domain.NodeStatus) string {
	state := nodeState(node)
	if neverStarted(node) {
		state += "; run `teuet node run` (or `teuet node service install`)"
	}
	if version := nodeVersionText(node); version != "" {
		state += " · " + version
	}
	return fmt.Sprintf("%s · owner %s · %s", nodeDisplayID(node.ID), node.Owner, state)
}

type nodeRunDeps struct {
	newClient    func(api.ClientConfig) (nodeagent.KernelClient, error)
	newHost      func() plugin.Host
	newWorktrees func(baseDir string) nodeagent.WorktreeManager
	newMerge     func(client nodeagent.KernelClient) merge.Runner
	newVerifier  func(casRoot string) plugin.Verifier
	clock        domain.Clock
}

type localKernelClient struct {
	nodeagent.KernelClient
	api *api.Client
}

func (c localKernelClient) NotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	return c.api.NotifierStatus(ctx)
}

func defaultNodeRunDeps() nodeRunDeps {
	return nodeRunDeps{
		newClient: func(cfg api.ClientConfig) (nodeagent.KernelClient, error) {
			client, err := api.NewClient(cfg)
			if err != nil {
				return nil, err
			}
			if cfg.BaseURL == "" {
				// A solo node writes to the filesystem CAS shared with its local watcher.
				return localKernelClient{KernelClient: client, api: client}, nil
			}
			return client, nil
		},
		newHost:      plugin.NewHost,
		newWorktrees: nodeagent.NewGitWorktreeManager,
		newMerge: func(client nodeagent.KernelClient) merge.Runner {
			return merge.NewRunner(nodeagent.NewLocalGit(client), nodeagent.NewFence(client))
		},
		newVerifier: plugin.NewCommandVerifier,
		clock:       wallClock{},
	}
}

// nodeRunConfig is node.json plus what identifies this process and its run.
type nodeRunConfig struct {
	nodeagent.NodeConfig
	NodeID            domain.ID
	Target            targetOptions
	HeartbeatInterval time.Duration
	ProbeInterval     time.Duration
	PollInterval      time.Duration
	Hosting           bool // this process hosts the L3 session and takes no work
	Once              bool
	foreground        context.Context
	Acceptance        *dispatch.AcceptanceTarget
	// ReleaseURL is where an auto-policy node fetches release artifacts from (SPEC §8.3).
	ReleaseURL string
}

func parseNodeRunArgs(args []string) (nodeRunConfig, error) {
	var cfg nodeRunConfig
	p := newOptions("node run")
	nodeID := p.String("node", "", "registered node ID (defaults to the joined node)")
	p.DurationVar(&cfg.HeartbeatInterval, "heartbeat-interval", 30*time.Second, "node and lease heartbeat interval (test hook)")
	p.DurationVar(&cfg.ProbeInterval, "probe-interval", 10*time.Minute, "live credential pool probe interval (test hook)")
	p.DurationVar(&cfg.PollInterval, "poll-interval", time.Second, "lease pull polling interval (test hook)")
	releaseURL := p.releaseURL()
	p.hide("heartbeat-interval", "probe-interval", "poll-interval")
	p.Func("accept-only", "with --once, restrict the pull to one role, dossier_id, intent_rev and artifact_sha256 (JSON)", func(raw string) error {
		if cfg.Acceptance != nil {
			return errors.New("only one acceptance target is allowed")
		}
		cfg.Acceptance = new(dispatch.AcceptanceTarget)
		return domain.DecodeJSON([]byte(raw), cfg.Acceptance, domain.RejectUnknownFields)
	})
	p.BoolVar(&cfg.Once, "once", false, "qualify runtimes and execute at most one leased run, then exit")
	p.BoolVar(&cfg.Hosting, "host-l3", false, "keep the L3 session of host_l3 in node.json alive, in a tmux window named teuet-l3-<member> (a plain child process without tmux), and take no worker leases")
	if err := p.parse(args); err != nil {
		return nodeRunConfig{}, err
	}
	if cfg.Acceptance != nil && (!cfg.Once || cfg.Hosting || !cfg.Acceptance.Valid()) {
		return nodeRunConfig{}, errors.New("--accept-only requires --once, no hosted agent, and a complete reviewer or verifier target")
	}
	if cfg.HeartbeatInterval <= 0 || cfg.ProbeInterval <= 0 || cfg.PollInterval <= 0 {
		return nodeRunConfig{}, errors.New("--heartbeat-interval, --probe-interval, and --poll-interval must be positive")
	}
	cfg.NodeID, cfg.ReleaseURL = domain.ID(strings.TrimSpace(*nodeID)), *releaseURL
	return cfg, nil
}

type repoMapping struct {
	repoID domain.ID
	root   string
}

func parseRepoMapping(raw string) (repoMapping, error) {
	id, path, ok := strings.Cut(raw, "=")
	id, path = strings.TrimSpace(id), strings.TrimSpace(path)
	if !ok || id == "" || path == "" {
		return repoMapping{}, errors.New("--repo must have the form repo_id=/path/to/repo")
	}
	abs, err := filepath.Abs(path)
	return repoMapping{domain.ID(id), abs}, err
}

func parseRuntimeSpec(raw string) (nodeagent.RuntimeSpec, error) {
	return nodeagent.ParseRuntimeSpec(raw)
}

// resolveNodeRunTarget loads the dialing target and node.json, shared by run and doctor.
func resolveNodeRunTarget(home string, cfg nodeRunConfig) (nodeRunConfig, clientTarget, error) {
	target, err := resolveTarget(home, cfg.Target, domain.PrincipalNode)
	if err != nil {
		return cfg, target, err
	}
	if cfg.NodeID == "" {
		cfg.NodeID = target.profile.NodeID
	}
	if target.BaseURL == "" {
		if cfg.NodeID == "" {
			return cfg, target, errNodeIDRequired
		}
		if err := requireLedgerHome(home); err != nil {
			return cfg, target, err
		}
	} else if err := ensurePrivateDir(home); err != nil {
		return cfg, target, err
	}
	if target.profile.NodeID != "" && cfg.NodeID != target.profile.NodeID && cfg.Target.tokenFile == "" {
		return cfg, target, errors.New("--node differs from the joined node; supply its --token-file")
	}
	if target.Token == "" {
		if target.Token, err = readTokenFile(defaultNodeTokenPath(home, cfg.NodeID)); err != nil {
			return cfg, target, err
		}
	}
	file, err := readNodeConfig(home)
	if err == nil {
		cfg.NodeConfig, err = file.ForProcess(cfg.Hosting)
	}
	return cfg, target, err
}

// resolveRepoRoots accepts a short repository ID in repo_roots exactly as `node register
// --repo` does (matchID), resolving each key against the server's registered list before
// `node run`/`node doctor` check or use it. A nil registered list (the server was
// unreachable) leaves roots as given; the caller's own reachability check surfaces that.
func resolveRepoRoots(roots map[domain.ID]string, registered []domain.ID) (map[domain.ID]string, error) {
	if len(roots) == 0 || registered == nil {
		return roots, nil
	}
	resolved := make(map[domain.ID]string, len(roots))
	for id, root := range roots {
		full, err := matchID(domain.EntityRepository, id, registered)
		if err != nil {
			return nil, err
		}
		resolved[full] = root
	}
	return resolved, nil
}

// checkRepoRoots reports only the checkouts the node can safely serve.
func checkRepoRoots(ctx context.Context, roots map[domain.ID]string, registered []domain.ID, regErr error, stderr io.Writer) (map[domain.ID]string, error) {
	if len(roots) > 0 && regErr != nil {
		return nil, fmt.Errorf("check registered repositories: %w", regErr)
	}
	ids := slices.Sorted(maps.Keys(roots))
	for _, id := range ids {
		if registered != nil && !slices.Contains(registered, id) {
			return nil, fmt.Errorf("repo_roots %s=%s: repository %q is not registered; run `teuet repo add` first", id, roots[id], id)
		}
	}
	served := maps.Clone(roots)
	for _, id := range ids {
		if roots[id] == "" {
			continue // an external place has no checkout
		}
		if _, err := merge.RunGit(ctx, roots[id], "rev-parse", "--show-toplevel"); err != nil {
			fmt.Fprintf(stderr, "teuet node run: repository %s not served: %s\n", id, redactedError(err))
			delete(served, id)
		}
	}
	return served, ctx.Err()
}

// Background workers share the lock so a Windows upgrade can start its replacement.
// A foreground worker needs exclusive use of the node and its process registry.
func lockNodeWorker(home string, node domain.ID, foreground bool) (*os.File, error) {
	return lockFile(filepath.Join(home, "worker-"+sanitizeFileToken(string(node))+".lock"), foreground)
}

func lockNodeHost(home string, member domain.ID) (*os.File, error) {
	path := filepath.Join(home, "host-l3-"+string(domain.SHA256Hex([]byte(member)))+".lock")
	lock, err := acquireFileLock(path)
	if errors.Is(err, errWriterActive) {
		// The PID is stored beyond the first byte, which Windows locks.
		file, readErr := openPrivate(path, os.O_RDONLY)
		if readErr == nil {
			var pid [20]byte
			_, readErr = file.ReadAt(pid[:], 1)
			file.Close()
			if readErr == nil {
				return nil, fmt.Errorf("the supervisor for %s is already hosted by teuet process PID %s", member, strings.TrimSpace(string(pid[:])))
			}
		}
		return nil, fmt.Errorf("another teuet process is starting the supervisor for %s", member)
	}
	if err != nil {
		return nil, err
	}
	if _, err := lock.WriteAt(fmt.Appendf(nil, "%20d", os.Getpid()), 1); err != nil {
		lock.Close()
		return nil, fmt.Errorf("record supervisor host PID: %w", err)
	}
	return lock, nil
}

func runNodeWithDrain(ctx context.Context, home string, run func(context.Context, context.Context) error) error {
	claimCtx, runCtx, stop, err := nodeDrainContexts(ctx, home)
	if err != nil {
		return err
	}
	defer stop()
	return run(claimCtx, runCtx)
}

func runNodeAgent(ctx context.Context, home string, cfg nodeRunConfig, stderr io.Writer, deps nodeRunDeps) error {
	err := nodeRunLifecycle(ctx, home, cfg.foreground, func(claimCtx, runCtx context.Context) error {
		return runNodeAgentContexts(claimCtx, runCtx, home, cfg, stderr, deps)
	})
	if errors.Is(err, nodeagent.ErrUpgraded) {
		return nil
	}
	return err
}

func runNodeAgentContexts(ctx, runCtx context.Context, home string, cfg nodeRunConfig, stderr io.Writer, deps nodeRunDeps) error {
	cfg, target, err := resolveNodeRunTarget(home, cfg)
	if err != nil {
		return err
	}
	key, identity, ready := nodeUpgradeProbe(cfg)
	if probe := os.Getenv(key); probe != "" {
		if probe != identity || cfg.UpgradePolicy.Mode == nodeagent.UpgradeModePinned {
			return errors.New("node configuration changed during upgrade")
		}
		client, err := deps.newClient(target.ClientConfig)
		if err != nil {
			return err
		}
		if _, err := client.RepositoryIDs(ctx); err != nil {
			return err
		}
		req := kernel.HeartbeatRequest{NodeID: cfg.NodeID, Instance: rand.Text()}
		if cfg.Hosting {
			req.HostRuntime = &cfg.HostL3.Runtime
		} else {
			// A draining report from another instance leaves the active worker
			// and its capacity in place. L0 returns that worker's instance.
			req.Draining = true
		}
		res, err := client.Heartbeat(ctx, req)
		if err != nil {
			return err
		}
		if !cfg.Hosting && (res.Instance == "" || res.Instance == req.Instance) {
			return errors.New("worker heartbeat did not confirm the active instance")
		}
		_, err = fmt.Fprintln(os.Stdout, ready)
		return err
	}
	if !cfg.Hosting && cfg.foreground == nil {
		if exe, err := os.Executable(); err == nil {
			nodeagent.CleanupUpgrade(exe)
		}
	}
	var hostHandover string
	if cfg.Hosting {
		// The session and its commands must not inherit the handover.
		hostHandover = os.Getenv(hostHandoverEnv)
		_ = os.Unsetenv(hostHandoverEnv)
		lock, err := lockNodeHost(home, cfg.HostL3.Member)
		if err != nil {
			return err
		}
		defer lock.Close()
	} else if cfg.foreground == nil {
		lock, err := lockNodeWorker(home, cfg.NodeID, false)
		if errors.Is(err, errWriterActive) {
			return errors.New("this machine is already serving work through teuet do")
		}
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	client, err := deps.newClient(target.ClientConfig)
	if err != nil {
		return err
	}
	if cfg.DeadmanNotifier != "" && !cfg.Once {
		// It starts before anything that needs the server, which may already be gone.
		server, err := api.NewClient(target.ClientConfig)
		if err != nil {
			return err
		}
		watchCtx, stop := context.WithCancel(ctx)
		var watcher sync.WaitGroup
		defer func() {
			stop()
			watcher.Wait()
		}()
		watcher.Go(func() {
			watchServer(watchCtx, home, cfg.DeadmanNotifier, server, stderr)
		})
	}
	registered, regErr := client.RepositoryIDs(ctx)
	if errors.Is(regErr, api.ErrViewContractMismatch) {
		var mismatch *api.ViewContractMismatch
		if !errors.As(regErr, &mismatch) || mismatch.ServerVersion <= domain.ReadContractVersion {
			return regErr
		}
		if cfg.UpgradePolicy.Mode != nodeagent.UpgradeModeAuto || cfg.Once || cfg.foreground != nil {
			return fmt.Errorf("%w. Run teuet node upgrade --to <version>", regErr)
		}
		fmt.Fprintf(stderr, "teuet node run: server contract v%d is newer than node contract v%d, waiting for automatic upgrade\n",
			mismatch.ServerVersion, domain.ReadContractVersion)
		regErr = nil
		// Repository registration uses the node RPC, which carries no read contract.
		if len(cfg.RepoRoots) > 0 {
			c, err := api.NewClient(target.ClientConfig)
			if err != nil {
				return err
			}
			registered, regErr = c.NodeRepositoryIDs(ctx)
		}
	}
	// Older watchers may ignore unfamiliar fields. Check support before even
	// qualifying runtimes (which records pool probes).
	if cfg.Acceptance != nil {
		c, err := api.NewClient(target.ClientConfig)
		if err != nil {
			return err
		}
		status, err := c.Health(ctx)
		if err != nil {
			return fmt.Errorf("check acceptance target support: %w", err)
		}
		if !status.OK || !status.AcceptanceTarget {
			return errors.New("the server does not support acceptance targets")
		}
	}
	if regErr == nil {
		var err error
		if cfg.RepoRoots, err = resolveRepoRoots(cfg.RepoRoots, registered); err != nil {
			return err
		}
	}
	logDoctorWarnings(ctx, cfg, registered, regErr, stderr)
	if cfg.RepoRoots, err = checkRepoRoots(ctx, cfg.RepoRoots, registered, regErr, stderr); err != nil {
		return err
	}
	casDir := filepath.Join(home, casName)
	if err := ensurePrivateDir(casDir); err != nil {
		return err
	}
	// stateDir holds the node-local adapter process registry (SPEC §9.11): `node run`
	// reaps anything recorded there, left running by a crashed prior incarnation of
	// itself, before it claims its first lease.
	stateDir := filepath.Join(home, stateName)
	if err := ensurePrivateDir(stateDir); err != nil {
		return err
	}
	var buildVersion string
	var upgrader *nodeagent.Upgrader
	if Version != "" && Version != "dev" {
		buildVersion = Version
	}
	// The policy can change to auto while the node runs. A host of any build can adopt
	// the program that a deployment put in its place.
	if buildVersion != "" || cfg.Hosting {
		if exe, err := os.Executable(); err == nil && cfg.foreground == nil {
			upgrader = nodeUpgrader(exe, cfg.ReleaseURL, home, cfg.NodeID, cfg.Target)
			configureNodeUpgrade(upgrader, cfg)
		}
	}
	cliTarget := []string{"--home", home}
	if target.BaseURL != "" {
		cliTarget = append(cliTarget, "--server", target.BaseURL)
	}
	ag := nodeagent.New(
		nodeagent.Config{
			NodeConfig: cfg.NodeConfig, NodeID: cfg.NodeID, CASRoot: casDir, StateDir: stateDir,
			HeartbeatInterval: cfg.HeartbeatInterval, ProbeInterval: cfg.ProbeInterval, PollInterval: cfg.PollInterval,
			CLITarget: cliTarget, FormatL3News: waitLines, Stderr: stderr, Version: buildVersion, Upgrader: upgrader,
			HostHandover: hostHandover, ConfigFile: filepath.Join(home, nodeagent.NodeConfigName),
			ReadNamedResources: func() map[string]domain.NamedResourceStatus {
				return readNamedResources(home)
			},
			PrepareRepoRoots: func(ctx context.Context, roots map[domain.ID]string) (map[domain.ID]string, error) {
				if len(roots) == 0 {
					return roots, nil
				}
				registered, regErr := client.RepositoryIDs(ctx)
				roots, err := resolveRepoRoots(roots, registered)
				if err != nil {
					return nil, err
				}
				return checkRepoRoots(ctx, roots, registered, regErr, stderr)
			},
		},
		client, deps.newHost(),
		deps.newWorktrees(filepath.Join(home, worktreeDir)), deps.newMerge(client), deps.newVerifier(casDir), deps.clock,
	)
	if cfg.Once {
		// A runtime that fails qualification does not abort the node: it is logged, reported
		// as a failed probe for its pool (opening the circuit as today), and retried in the
		// background. The node only refuses to start when none of its declared runtimes
		// qualified, since a node with zero qualified runtimes can never lease any work.
		if err := ag.Qualify(ctx); err != nil {
			if len(cfg.Runtimes) > 0 && len(ag.QualifiedRuntimes()) == 0 {
				return err
			}
			fmt.Fprintf(stderr, "teuet node run: %s\n", redactedError(err))
		}
		worked, err := ag.RunUntilLeased(ctx, dispatch.LeaseTTL, cfg.Acceptance)
		if err != nil {
			return err
		}
		if worked {
			fmt.Fprintln(stderr, "teuet node run --once: leased and executed one run")
		} else {
			fmt.Fprintf(stderr, "teuet node run --once: no run became available to lease within %s\n", dispatch.LeaseTTL)
		}
		return nil
	}
	if runCtx != nil {
		return ag.Run(ctx, runCtx)
	}
	return runNodeWithDrain(ctx, home, ag.Run)
}

// nodeRegistration contains the operator's declaration and a token hash.
// The watcher supplies the owner and resolves repository IDs.
type nodeRegistration struct {
	ID           domain.ID           `json:"id"`
	TokenHash    domain.Hash         `json:"token_hash"`
	AcceptFrom   []domain.ID         `json:"accept_from"`
	Repos        []domain.ID         `json:"repos"`
	Runtimes     []string            `json:"runtimes"`
	Capabilities []string            `json:"capabilities"`
	QuotaSharing domain.QuotaSharing `json:"quota_sharing"`
}

type nodeRegisterConfig struct {
	registration nodeRegistration
	tokenFile    string
	output       outputMode
}

func registrationCapabilities(caps []string, goos string) []string {
	if goos == domain.WindowsCapability && !slices.Contains(caps, domain.WindowsCapability) {
		return slices.Concat(caps, []string{domain.WindowsCapability})
	}
	return caps
}

func parseNodeRegisterArgs(args []string, goos string) (nodeRegisterConfig, error) {
	p := newOperatorOptions("node register")
	id := p.String("id", "", "optional node ID (auto-generated when omitted)")
	tokenHash := optional(p, "token-hash", "64-char lowercase hex SHA-256 digest of node token", func(raw string) (domain.Hash, error) {
		h := domain.Hash(strings.TrimSpace(raw))
		return h, validateTokenHash(h)
	})
	tokenFile := optional(p, "token-file", "path for the generated node token", nonempty[string])
	accept := repeated(p, "accept-from", "principal ID accepted by this node (repeatable; defaults to owner)", nonempty[domain.ID])
	repos := repeated(p, "repo", "repository ID accessible on this node (repeatable)", nonempty[domain.ID])
	runtimes := repeated(p, "runtime", "declared runtime adapter name (repeatable)", nonempty[string])
	caps := repeated(p, "capability", "declared host/runtime capability (repeatable)", nonempty[string])
	quota := p.String("quota-sharing", string(domain.QuotaOwnOnly), "quota sharing posture (own_only or team_pool)")
	if err := p.parse(args); err != nil {
		return nodeRegisterConfig{}, err
	}
	reg := nodeRegistration{
		ID: domain.ID(strings.TrimSpace(*id)), AcceptFrom: *accept, Repos: *repos, Runtimes: *runtimes,
		Capabilities: registrationCapabilities(*caps, goos), QuotaSharing: domain.QuotaSharing(strings.TrimSpace(*quota)),
	}
	if *tokenHash != nil {
		reg.TokenHash = **tokenHash
	}
	if err := reg.validateQuotaSharing(); err != nil {
		return nodeRegisterConfig{}, err
	}
	if err := reg.validateDeclaresCapability(); err != nil {
		return nodeRegisterConfig{}, err
	}
	var tf string
	if *tokenFile != nil {
		tf = strings.TrimSpace(**tokenFile)
	}
	return nodeRegisterConfig{reg, tf, p.outputMode()}, nil
}

func (r nodeRegistration) validateQuotaSharing() error {
	if r.QuotaSharing != domain.QuotaOwnOnly && r.QuotaSharing != domain.QuotaTeamPool {
		return errors.New("--quota-sharing must be own_only or team_pool")
	}
	return nil
}

// validateDeclaresCapability rejects a node with no declared runtime or repo (H3):
// a node declaration is {accept_from, repos, runtimes, quota_sharing} (SPEC §9.3), and the
// router only ever matches it to work through runtimes/repos. Registering with
// neither silently creates a real node that can never be dispatched to, with no
// usage error pointing at why.
func (r nodeRegistration) validateDeclaresCapability() error {
	if len(r.Runtimes) == 0 && len(r.Repos) == 0 {
		return errors.New("node register requires at least one --runtime or --repo")
	}
	return nil
}

// runNodeRegisterClient generates and persists the raw token locally (SPEC §9.2, K5),
// before registering the node, so a token-write failure (bad permissions on the
// token file's own directory, say) never leaves a committed node with no local
// token: the client picks the node ID itself when --id is omitted so the token
// destination is known upfront, writes the token first, and only then asks the
// kernel to commit the node. A retry after fixing the token directory reuses the
// same --id and lands cleanly; the kernel is append-only and cannot roll a
// half-done registration back, so writing first is what keeps this atomic.
func runNodeRegisterClient(ctx context.Context, home string, cfg nodeRegisterConfig, stdout io.Writer, jsonOut bool) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	reg := cfg.registration
	if reg.ID == "" {
		reg.ID = localIDs{}.NewID()
	}
	var rawToken string
	if reg.TokenHash == "" {
		rawToken, reg.TokenHash, err = api.GenerateToken()
		if err != nil {
			return err
		}
	}
	var dest string
	if rawToken != "" {
		dest = cmp.Or(cfg.tokenFile, defaultNodeTokenPath(home, reg.ID))
		if err := ensurePrivateDir(filepath.Dir(dest)); err != nil {
			return fmt.Errorf("write node token: %w", err)
		}
		if err := publishAtomicFile(dest, []byte(rawToken+"\n"), true, os.Link); err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("token file for node %s already exists at %q", nodeDisplayID(reg.ID), dest)
			}
			return fmt.Errorf("write node token: %w", err)
		}
	}
	msg, status, err := postSocket(ctx, home, "/command", "", request{Directory: cwd, Registration: &reg})
	if err != nil {
		// A dial failure is safe to retry. A lost reply may follow a committed registration.
		if dest != "" && errors.Is(err, errWatcherUnavailable) {
			err = errors.Join(err, os.Remove(dest))
		}
		return err
	}
	if dest != "" && status >= http.StatusBadRequest && status < http.StatusInternalServerError && msg.Error != "" {
		return errors.Join(writeCallOutput(msg, stdout, jsonOut), os.Remove(dest))
	}
	if msg.Error == "" && status != http.StatusOK {
		return errors.New("invalid response from watcher")
	}
	return writeCallOutput(msg, stdout, jsonOut)
}
