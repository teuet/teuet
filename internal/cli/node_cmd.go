package cli

import (
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

// deadmanNodeCheckInterval is how often `node run --deadman-notifier` repeats the check: it is
// not a flag because the node's own liveness, not a human schedule, is what it watches.
const deadmanNodeCheckInterval = time.Minute

var errNodeIDRequired = errors.New("--node is required without a joined profile or remote server")

func retireNodeOperation(p *options, args []string) (parsedOp, error) {
	idFlag := p.idArg("node", "node")
	reason := p.String("reason", "", "reason for retirement")
	var id domain.ID
	return p.build(args, func() (err error) {
		id, err = resolveIDArg("node", "node", *idFlag, p.positionals)
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		resolved, err := resolveID(ctx, s, domain.EntityNode, id)
		if err != nil {
			return opResult{}, err
		}
		if err := s.l0.RetireNode(ctx, s.actor, kernel.RetireNodeRequest{NodeID: resolved, Reason: *reason}); err != nil {
			return opResult{}, err
		}
		return summary(success{true}, "node %s retired", nodeDisplayID(resolved)), nil
	})
}

func (r remoteLedger) RetireNode(ctx context.Context, _ domain.Principal, req kernel.RetireNodeRequest) error {
	return r.commandClient.RetireNode(ctx, req)
}

func readNow(ctx context.Context, ledger operatorLedger, all bool) (domain.NowView, error) {
	if all {
		return ledger.NowAll(ctx)
	}
	return ledger.Now(ctx)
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
	if neverStarted(node) {
		return "not started yet"
	}
	return pick(node.Healthy, "healthy", "unhealthy")
}

func formatTeamNode(node domain.NodeStatus) string {
	return fmt.Sprintf("%s · owner %s · %s", nodeDisplayID(node.ID), node.Owner, nodeState(node))
}

type nodeRunDeps struct {
	newClient    func(api.ClientConfig) (nodeagent.KernelClient, error)
	newHost      func() plugin.Host
	newKeystore  func(ids domain.IDGenerator) broker.Keystore
	newWorktrees func(baseDir string) nodeagent.WorktreeManager
	newMerge     func(client nodeagent.KernelClient) merge.Runner
	newVerifier  func(casRoot string) plugin.Verifier
	clock        domain.Clock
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
				return struct{ nodeagent.KernelClient }{client}, nil
			}
			return client, nil
		},
		newHost:      plugin.NewHost,
		newKeystore:  broker.NewLocalKeystore,
		newWorktrees: nodeagent.NewGitWorktreeManager,
		newMerge: func(client nodeagent.KernelClient) merge.Runner {
			return merge.NewRunner(merge.NewPlanner(), nodeagent.NewLocalGit(client), nodeagent.NewFence(client))
		},
		newVerifier: plugin.NewCommandVerifier,
		clock:       wallClock{},
	}
}

type nodeRunConfig struct {
	NodeID            domain.ID
	Target            targetOptions
	Runtimes          []nodeagent.RuntimeSpec
	RepoRoots         map[domain.ID]string
	WorktreeDir       string
	HeartbeatInterval time.Duration
	ProbeInterval     time.Duration
	PollInterval      time.Duration
	Concurrency       int
	Once              bool
	Acceptance        *dispatch.AcceptanceTarget
	IsolateUserConfig bool
	DrainTimeout      time.Duration

	runtimesFromFile    bool
	runtimesFromProfile bool

	// DeadmanNotifier, when set, runs the same `teuet deadman` check as an independent peer
	// inside this node process: pull-only nodes already poll L0, so no new server or entity
	// is needed for every node to watch it (complements the human-run `teuet deadman`).
	DeadmanNotifier string
	// HostL3 makes this node keep one L3 agent session alive for a member (SPEC §8.3, requirement 1); nil hosts nothing.
	HostL3 *nodeagent.HostL3Spec
	// UpgradePolicy is this node's self-upgrade posture (SPEC requirement 2): auto, notify
	// (the default), or pinned to a version. The target version itself is never set here; the
	// node only ever learns it from L0's heartbeat response.
	UpgradePolicy nodeagent.UpgradePolicy
	// ReleaseURL is the base URL an auto-policy node fetches release artifacts from (SPEC
	// requirement 2), the same shape `node upgrade` and install.sh use.
	ReleaseURL string
}

func parseNodeRunArgs(args []string) (nodeRunConfig, error) {
	p := newOptions("node run")
	nodeID := p.String("node", "", "registered node ID (defaults to the joined node)")
	server := p.String("server", "", "remote team server URL")
	tokenFile := p.String("token-file", "", "path to 0600 node token file (defaults to <home>/nodes/<node>.token or TEUET_NODE_TOKEN)")
	runtimes := repeated(p, "runtime", "runtime adapter as JSON or name=command (repeatable); overrides runtimes in the node home config", parseRuntimeSpec)
	repos := repeated(p, "repo", "repository mapping as repo_id=/abs/path (repeatable)", parseRepoMapping)
	wtDir := p.String("worktree-dir", "", "base directory for isolated worktrees (defaults to <home>/worktrees)")
	hb := p.Duration("heartbeat-interval", 30*time.Second, "node and lease heartbeat interval")
	probe := p.Duration("probe-interval", 10*time.Minute, "live credential pool probe interval")
	poll := p.Duration("poll-interval", 1*time.Second, "lease pull polling interval")
	concurrency := p.Int("concurrency", 1, "worker slots: leased runs executed at once, each in its own worktree and adapter process (--once runs one; 0 is allowed with --host-l3 for an L3-only host)")
	isolate := p.Bool("isolate-user-config", false, "use project-only runtime settings while retaining credentials and tools")
	var accept *dispatch.AcceptanceTarget
	p.Func("accept-only", "with --once, restrict the pull to one role, dossier_id, intent_rev and artifact_sha256 (JSON)", func(raw string) error {
		if accept != nil {
			return errors.New("only one acceptance target is allowed")
		}
		accept = new(dispatch.AcceptanceTarget)
		return jsonv2.Unmarshal([]byte(raw), accept, jsonv2.RejectUnknownMembers(true))
	})
	once := p.Bool("once", false, "qualify runtimes and execute at most one leased run, then exit")
	drainTimeout := p.Duration("drain-timeout", 20*time.Minute, "on the first SIGTERM/SIGINT, how long to let in-flight runs finish before cancelling them like a lost lease; a second signal cancels them immediately")
	deadmanNotifier := p.String("deadman-notifier", "", "run the same teuet deadman check inside this node process, pushing through this local notifier command")
	hostL3 := optional(p, "host-l3",
		`JSON {"member":"…","runtime":"…","model":"…","effort":"…","extra_args":["…"],"dir":"…","context_policy":"compact","context_window":…} to keep one L3 agent session alive on this node, in a tmux window named teuet-l3-<member> (falls back to a plain child process without tmux); member is required and context_window optionally declares the model window in tokens`,
		parseHostL3Spec)
	upgradePolicy := p.String("upgrade-policy", "", `self-upgrade posture (SPEC requirement 2): "auto", "notify" (default), or "pinned <version>"; the target version itself always comes from L0's heartbeat response, never a flag`)
	releaseURL := p.String("release-url", defaultReleaseURL, "release artifacts base URL for an auto-policy self-upgrade (same shape install.sh and node upgrade use)")
	if err := p.parse(args); err != nil {
		return nodeRunConfig{}, err
	}
	if accept != nil && (!*once || *hostL3 != nil || !accept.Valid()) {
		return nodeRunConfig{}, errors.New("--accept-only requires --once, no hosted agent, and a complete reviewer or verifier target")
	}
	if *hb <= 0 || *probe <= 0 || *poll <= 0 || *drainTimeout <= 0 {
		return nodeRunConfig{}, errors.New("--heartbeat-interval, --probe-interval, --poll-interval, and --drain-timeout must be positive")
	}
	policy, err := nodeagent.ParseUpgradePolicy(*upgradePolicy)
	if err != nil {
		return nodeRunConfig{}, fmt.Errorf("--upgrade-policy: %w", err)
	}
	if *concurrency < 0 || (*concurrency == 0 && *hostL3 == nil) {
		return nodeRunConfig{}, errors.New("--concurrency must be at least 1 (or 0 with --host-l3)")
	}
	repoRoots := make(map[domain.ID]string, len(*repos))
	for _, m := range *repos {
		repoRoots[m.repoID] = m.root
	}
	return nodeRunConfig{
		NodeID: domain.ID(strings.TrimSpace(*nodeID)), Target: targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)},
		Runtimes: *runtimes, RepoRoots: repoRoots, WorktreeDir: strings.TrimSpace(*wtDir),
		HeartbeatInterval: *hb, ProbeInterval: *probe, PollInterval: *poll, Concurrency: *concurrency, Once: *once, Acceptance: accept,
		DrainTimeout: *drainTimeout, DeadmanNotifier: strings.TrimSpace(*deadmanNotifier), HostL3: *hostL3,
		IsolateUserConfig: *isolate, UpgradePolicy: policy, ReleaseURL: strings.TrimSpace(*releaseURL),
	}, nil
}

// parseHostL3Spec decodes `node run --host-l3`'s JSON argument (SPEC §8.3,
// requirement 1) and validates the member and local context policy.
func parseHostL3Spec(raw string) (nodeagent.HostL3Spec, error) {
	var spec nodeagent.HostL3Spec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return nodeagent.HostL3Spec{}, fmt.Errorf("invalid --host-l3 JSON: %w", err)
	}
	spec.Member = domain.ID(strings.TrimSpace(string(spec.Member)))
	if spec.Member == "" {
		return nodeagent.HostL3Spec{}, errors.New("--host-l3 requires a member")
	}
	switch spec.ContextPolicy {
	case "", nodeagent.HostL3ContextCompact, nodeagent.HostL3ContextRotate, nodeagent.HostL3ContextOff:
	default:
		return nodeagent.HostL3Spec{}, fmt.Errorf("invalid --host-l3 context_policy %q: expected compact, rotate, or off", spec.ContextPolicy)
	}
	return spec, nil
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
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nodeagent.RuntimeSpec{}, errors.New("runtime spec must not be empty")
	}
	if strings.HasPrefix(trimmed, "{") {
		var s nodeagent.RuntimeSpec
		if err := json.Unmarshal([]byte(trimmed), &s); err != nil {
			return nodeagent.RuntimeSpec{}, fmt.Errorf("invalid runtime JSON: %w", err)
		}
		s.Name, s.Command = strings.TrimSpace(s.Name), strings.TrimSpace(s.Command)
		if s.Name == "" || s.Command == "" {
			return nodeagent.RuntimeSpec{}, errors.New("runtime JSON requires name and command")
		}
		return s, nil
	}
	left, cmdPart, ok := strings.Cut(trimmed, "=")
	left, cmdPart = strings.TrimSpace(left), strings.TrimSpace(cmdPart)
	if !ok || left == "" || cmdPart == "" {
		return nodeagent.RuntimeSpec{}, errors.New("--runtime must be JSON or name=command (optionally name:pool_id=command)")
	}
	name, poolID, _ := strings.Cut(left, ":")
	fields := strings.Fields(cmdPart)
	if len(fields) == 0 || strings.TrimSpace(name) == "" {
		return nodeagent.RuntimeSpec{}, errors.New("--runtime requires a runtime name and command")
	}
	return nodeagent.RuntimeSpec{
		Name: strings.TrimSpace(name), Command: fields[0], Args: fields[1:], PoolID: domain.ID(strings.TrimSpace(poolID)),
	}, nil
}

// resolveNodeRunTarget loads the dialing target and node defaults shared by run and doctor.
// Runtime flags override the node home config, which overrides the joined profile.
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
		target.Token, err = loadNodeToken(home, cfg.NodeID)
		if err != nil {
			return cfg, target, err
		}
	}
	if len(cfg.Runtimes) == 0 {
		cfg.Runtimes, err = readNodeRuntimes(home)
		if err != nil {
			return cfg, target, err
		}
		cfg.runtimesFromFile = cfg.Runtimes != nil
		if !cfg.runtimesFromFile {
			cfg.Runtimes = target.profile.Runtimes
			cfg.runtimesFromProfile = len(cfg.Runtimes) > 0
		}
	}
	if len(cfg.RepoRoots) == 0 {
		cfg.RepoRoots = target.profile.RepoRoots
	}
	return cfg, target, nil
}

// resolveRepoRoots accepts a short repository ID in --repo exactly as `node register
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

func runNodeAgent(ctx context.Context, home string, cfg nodeRunConfig, stderr io.Writer, deps nodeRunDeps) error {
	cfg, target, err := resolveNodeRunTarget(home, cfg)
	if err != nil {
		return err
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
		if !status.OK || !status.IsLeader || !status.AcceptanceTarget {
			return errors.New("no active leader supporting acceptance targets")
		}
	}
	client, err := deps.newClient(target.ClientConfig)
	if err != nil {
		return err
	}
	// One authenticated GET serves both the doctor's server-reachability/repo-registration
	// checks (logged as warnings, never blocking) and the registered-repository validation below.
	registered, regErr := client.RepositoryIDs(ctx)
	if regErr == nil {
		var err error
		if cfg.RepoRoots, err = resolveRepoRoots(cfg.RepoRoots, registered); err != nil {
			return err
		}
	}
	logDoctorWarnings(cfg, registered, regErr, stderr)
	if len(cfg.RepoRoots) > 0 {
		if regErr != nil {
			return fmt.Errorf("check registered repositories: %w", regErr)
		}
		for _, id := range slices.Sorted(maps.Keys(cfg.RepoRoots)) {
			if registered != nil && !slices.Contains(registered, id) {
				return fmt.Errorf("--repo %s=%s: repository %q is not registered; run `teuet repo add` first", id, cfg.RepoRoots[id], id)
			}
		}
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
	if cfg.DeadmanNotifier != "" {
		// A dedicated client, not the node's own KernelClient: the deadman check reads
		// /deadman/* endpoints the node's narrower lease/heartbeat surface does not expose.
		// Pull-only nodes already poll L0, so this makes the node an independent peer
		// watching it too, with no new server and no new entity (SPEC §1.3 K1).
		deadmanClient, err := api.NewClient(target.ClientConfig)
		if err != nil {
			return fmt.Errorf("deadman notifier client: %w", err)
		}
		deadmanCtx, cancelDeadman := context.WithCancel(ctx)
		defer cancelDeadman()
		go func() {
			_ = runDeadman(deadmanCtx, deadmanConfig{
				Schedule: "00:00", Grace: inbox.DeadmanGrace, NotifierCmd: cfg.DeadmanNotifier,
				Interval: deadmanNodeCheckInterval, MaxUnreachable: 15 * time.Minute,
			}, io.Discard, true, deadmanClient, nil, wallClock{}, filepath.Join(home, deadmanStateFile))
		}()
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.RepoRoots)) {
		if err := merge.ProtectRepository(ctx, cfg.RepoRoots[id]); err != nil {
			return fmt.Errorf("protect repository %s: %w", id, err)
		}
	}
	wtDir := cmp.Or(cfg.WorktreeDir, filepath.Join(home, worktreeDir))
	// buildVersion is this node's own running release version (SPEC requirement 1-4): "dev"
	// (an unstamped build, cli.version.go) means no version, so it never self-upgrades.
	var buildVersion string
	if Version != "dev" {
		buildVersion = Version
	}
	drainNow := make(chan struct{}, 1)
	upgrader := buildNodeUpgrader(cfg, target, buildVersion, drainNow)
	// A node that executes any work at all keeps one slot dedicated to merge leases
	// (SPEC §4, requirement 6): merge runs are short and deterministic and must never
	// queue behind a busy model slot. An L3-only host (Concurrency 0) claims no run
	// leases at all, merge included.
	mergeConcurrency := 0
	if cfg.Concurrency > 0 {
		mergeConcurrency = 1
	}
	var saveDeclarations func(nodeagent.RuntimeSpec, []domain.DeclarationChange) error
	switch {
	case cfg.runtimesFromFile:
		saveDeclarations = func(spec nodeagent.RuntimeSpec, changes []domain.DeclarationChange) error {
			return saveApprovedDeclarations(home, spec, changes)
		}
	case cfg.runtimesFromProfile && cfg.NodeID == target.profile.NodeID:
		saveDeclarations = func(spec nodeagent.RuntimeSpec, changes []domain.DeclarationChange) error {
			return saveJoinedDeclarations(home, target.profile.TokenDir, spec, changes)
		}
	}
	ag := nodeagent.New(
		nodeagent.Config{
			NodeID: cfg.NodeID, CASRoot: casDir, StateDir: stateDir,
			HeartbeatInterval: cfg.HeartbeatInterval, ProbeInterval: cfg.ProbeInterval, PollInterval: cfg.PollInterval,
			Concurrency: cfg.Concurrency, MergeConcurrency: mergeConcurrency,
			Runtimes: cfg.Runtimes, SaveDeclarations: saveDeclarations, RepoRoots: cfg.RepoRoots, DrainTimeout: cfg.DrainTimeout,
			HostL3: cfg.HostL3, Stderr: stderr, IsolateUserConfig: cfg.IsolateUserConfig,
			Version: buildVersion, UpgradePolicy: cfg.UpgradePolicy, Upgrader: upgrader,
		},
		client, deps.newHost(), deps.newKeystore(localIDs{owner: cfg.NodeID}),
		deps.newWorktrees(wtDir), deps.newMerge(client), deps.newVerifier(casDir), deps.clock,
	)
	// A runtime that fails qualification does not abort the node: it is logged, reported
	// as a failed probe for its pool (opening the circuit as today), and retried in the
	// background. The node only refuses to start when none of its declared runtimes
	// qualified, since a node with zero qualified runtimes can never lease any work.
	if err := ag.Qualify(ctx); err != nil {
		if len(ag.QualifiedRuntimes()) == 0 {
			return err
		}
		fmt.Fprintf(stderr, "teuet node run: %s\n", redactedError(err))
	}
	if cfg.Once {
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
	claimCtx, runCtx, stopSignals := nodeDrainContexts(ctx, drainNow)
	defer stopSignals()
	return ag.Run(claimCtx, runCtx)
}

// buildNodeUpgrader wires an auto-policy node's actual self-upgrade attempt (SPEC
// requirement 2-3), sharing the fetch/verify/swap mechanics `node upgrade` already drives
// (internal/cli/node_upgrade.go): the same Target and identity Args (used by the default
// doctor check, which needs only `--node`/`--server`/`--token-file`, SPEC requirement 2), but
// its own Launch (the candidate needs the full "node run" invocation, not just identity
// flags) and Self (so a successful swap drains this old instance the same way a first
// SIGTERM does, before its next heartbeat, SPEC requirement 2). nil (this binary's own path
// cannot be resolved) disables self-upgrade; `node upgrade` run manually still works.
func buildNodeUpgrader(cfg nodeRunConfig, target clientTarget, buildVersion string, drainNow chan struct{}) *nodeagent.Upgrader {
	if buildVersion == "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	return &nodeagent.Upgrader{
		Target:  nodeagent.UpgradeTarget{BinaryPath: exe, AdapterDir: filepath.Dir(exe)},
		Fetcher: nodeagent.ReleaseFetcher{ReleaseURL: cfg.ReleaseURL},
		Policy:  cfg.UpgradePolicy,
		Args:    nodeIdentityArgs(string(cfg.NodeID), cfg.Target.server, cfg.Target.tokenFile),
		Launch: func(ctx context.Context, binaryPath string, _ []string) (nodeagent.Instance, error) {
			return launchNodeOverlap(binaryPath, os.Args[1:])
		},
		Self: drainSelfInstance{drain: drainNow},
	}
}

// launchNodeOverlap starts binaryPath as a second "node run" instance alongside this one
// (SPEC requirement 2 overlap), with this process's own full command line (starting "node
// run", unlike the shorter identity args the doctor check uses) and environment, so it
// authenticates and resolves paths exactly as the running node does.
// Automatic upgrades use a two-second settle delay and SIGTERM for the candidate's drain.
func launchNodeOverlap(binaryPath string, args []string) (nodeagent.Instance, error) {
	cmd := exec.Command(binaryPath, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &overlapInstance{cmd: cmd}, nil
}

// overlapInstance is the candidate "node run" process an auto-policy upgrade launches
// (SPEC requirement 2). There is no shared heartbeat channel at this layer to watch, so
// Healthy reports healthy once the process is still alive after a short settle delay, the
// same heuristic nodeagent's own default Launch uses for the manual `node upgrade` path.
type overlapInstance struct{ cmd *exec.Cmd }

func (o *overlapInstance) Healthy(ctx context.Context, grace time.Duration) bool {
	settle := time.NewTimer(2 * time.Second)
	defer settle.Stop()
	select {
	case <-settle.C:
	case <-ctx.Done():
		return false
	}
	return o.cmd.Process != nil && o.cmd.ProcessState == nil
}

// Stop signals the candidate the same way a lost lease or operator Ctrl-C would: SIGTERM
// starts its own drain (graceful), SIGKILL ends it immediately (a failed health check).
func (o *overlapInstance) Stop(_ context.Context, graceful bool) error {
	if o.cmd.Process == nil {
		return nil
	}
	if graceful {
		return o.cmd.Process.Signal(syscall.SIGTERM)
	}
	return o.cmd.Process.Kill()
}

// drainSelfInstance is the Upgrader.Self for `node run --upgrade-policy auto`'s own running
// instance (SPEC requirement 2): once the new candidate is confirmed healthy, Stop enters
// this old process into the same drain a first SIGTERM/SIGINT would (nodeDrainContexts),
// before its next heartbeat, so L0 never sees two instances both still claiming.
type drainSelfInstance struct{ drain chan<- struct{} }

func (drainSelfInstance) Healthy(context.Context, time.Duration) bool { return true }

func (d drainSelfInstance) Stop(context.Context, bool) error {
	select {
	case d.drain <- struct{}{}:
	default:
	}
	return nil
}

// nodeDrainContexts gives the node's steady-state Run loop its claim and run
// lifetimes (SPEC §8.1): the first SIGINT/SIGTERM, or a successful auto-policy self-upgrade
// swap signalling on drainNow (SPEC requirement 2), cancels claimCtx so the node stops
// leasing new runs immediately but keeps heartbeating and lets runs already leased finish
// normally, bounded by Config.DrainTimeout; a second signal cancels runCtx too, cancelling
// any run still in flight exactly like a lost lease. cmd/teuet/main.go leaves ctx itself
// uncancelled by signals for `node run` so those two stages are independent of its
// single-stage signal.NotifyContext.
func nodeDrainContexts(ctx context.Context, drainNow <-chan struct{}) (claimCtx, runCtx context.Context, stop func()) {
	claimCtx, cancelClaim := context.WithCancel(ctx)
	runCtx, cancelRun := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		first, stopFirst := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		select {
		case <-first.Done():
		case <-drainNow:
		case <-done:
			stopFirst()
			return
		}
		stopFirst()
		cancelClaim()

		second, stopSecond := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stopSecond()
		select {
		case <-second.Done():
			cancelRun()
		case <-done:
		}
	}()
	return claimCtx, runCtx, func() {
		close(done)
		cancelClaim()
		cancelRun()
	}
}

func loadNodeToken(home string, nodeID domain.ID) (string, error) {
	if envToken := strings.TrimSpace(os.Getenv("TEUET_NODE_TOKEN")); envToken != "" {
		return envToken, nil
	}
	return readTokenFile(defaultNodeTokenPath(home, nodeID))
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

func parseNodeRegisterArgs(args []string) (nodeRegisterConfig, error) {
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
		Capabilities: *caps, QuotaSharing: domain.QuotaSharing(strings.TrimSpace(*quota)),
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
// a node declares {accept_from, repos, runtimes, quota_sharing} (SPEC §9.3), and the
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
	if rawToken != "" {
		dest := cmp.Or(cfg.tokenFile, defaultNodeTokenPath(home, reg.ID))
		if err := writePrivateLine(dest, rawToken); err != nil {
			return fmt.Errorf("write node token: %w", err)
		}
	}
	msg, err := commandResponse(ctx, home, request{Directory: cwd, Registration: &reg})
	if err != nil {
		return err
	}
	return writeCallOutput(msg, stdout, jsonOut)
}
