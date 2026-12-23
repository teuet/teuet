package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

type joinConfig struct {
	profile      remoteProfile
	runtimes     []nodeagent.RuntimeSpec
	repoRoots    map[domain.ID]string
	request      kernel.JoinRequest
	token        string
	tokenFile    string
	installHooks bool
	output       outputMode
}

type joinRepo struct {
	id   domain.ID
	root string
}

func parseJoinRepo(raw string) (joinRepo, error) {
	if strings.Contains(raw, "=") {
		mapping, err := parseRepoMapping(raw)
		return joinRepo{id: mapping.repoID, root: mapping.root}, err
	}
	id, err := nonempty[domain.ID](strings.TrimSpace(raw))
	return joinRepo{id: id}, err
}

func parseJoinArgs(args []string) (joinConfig, error) {
	p := newOperatorOptions("join")
	p.positionalUsage, p.maxPositional = "<url>", 1
	token := p.String("token", "", "one-time invite or human token")
	tokenFile := p.String("token-file", "", "private file containing the invite or human token")
	member := p.text("member", "team member ID")
	timezone := p.String("timezone", "UTC", "IANA time zone")
	deputy := optional(p, "deputy", "deputy member ID", nonempty[domain.ID])
	nodeID := p.String("node", "", "node ID (generated when omitted)")
	l3ID := p.String("l3", "", "L3 principal ID (defaults to <member>-l3)")
	headless := p.Bool("headless-l3", false, "restrict the generated L3 token to offline continuity")
	runtimes := repeated(p, "runtime", "runtime adapter as JSON or name=command (repeatable)", parseRuntimeSpec)
	repos := repeated(p, "repo", "accessible repository ID or repo_id=/local/checkout (repeatable)", parseJoinRepo)
	accept := repeated(p, "accept-from", "accepted principal or team (repeatable, defaults to member)", nonempty[domain.ID])
	caps := repeated(p, "capability", "declared node capability (repeatable)", nonempty[string])
	quota := p.String("quota-sharing", string(domain.QuotaOwnOnly), "own_only or team_pool")
	hooks := p.Bool("install-hooks", false, "install Git protection hooks for mapped checkouts")
	bindL3 := p.Bool("bind-l3", false, "use the joined L3 credential for l3 brief")
	bindIM := p.String("bind-im", "", "local notifier executable for the deadman command")
	if err := p.parse(args); err != nil {
		return joinConfig{}, err
	}
	if len(p.positionals) != 1 {
		return joinConfig{}, errors.New("join requires the team server URL")
	}
	server := strings.TrimRight(p.positionals[0], "/")
	if err := validateServerURL(server); err != nil {
		return joinConfig{}, err
	}
	if strings.TrimSpace(*token) != "" && strings.TrimSpace(*tokenFile) != "" {
		return joinConfig{}, errors.New("specify --token or --token-file")
	}
	id := domain.ID(strings.TrimSpace(*member))
	reg := nodeRegistration{
		ID: domain.ID(strings.TrimSpace(*nodeID)), AcceptFrom: *accept, Capabilities: *caps,
		QuotaSharing: domain.QuotaSharing(*quota),
	}
	if err := reg.validateQuotaSharing(); err != nil {
		return joinConfig{}, err
	}
	if len(reg.AcceptFrom) == 0 {
		reg.AcceptFrom = []domain.ID{id}
	}
	roots := make(map[domain.ID]string)
	for _, repo := range *repos {
		reg.Repos = append(reg.Repos, repo.id)
		if repo.root != "" {
			if previous, ok := roots[repo.id]; ok && previous != repo.root {
				return joinConfig{}, errors.New("each repository ID can map to one checkout")
			}
			roots[repo.id] = repo.root
		}
	}
	if *hooks && len(roots) == 0 {
		return joinConfig{}, errors.New("--install-hooks requires a --repo ID=/path mapping")
	}
	if _, err := time.LoadLocation(*timezone); err != nil {
		return joinConfig{}, errors.New("--timezone must be an IANA time zone")
	}
	return joinConfig{
		profile: remoteProfile{
			Server: server, MemberID: id, NodeID: reg.ID, BindL3: *bindL3, Notifier: strings.TrimSpace(*bindIM),
		},
		runtimes: *runtimes, repoRoots: roots,
		request: kernel.JoinRequest{
			MemberID: id, Timezone: *timezone, DeputyID: *deputy,
			L3PrincipalID: cmp.Or(domain.ID(strings.TrimSpace(*l3ID)), id+"-l3"), HeadlessL3: *headless,
			Node: &kernel.RegisterNodeRequest{ID: reg.ID, Owner: id, AcceptFrom: reg.AcceptFrom,
				Repos: domain.OrderedIDs(reg.Repos), Capabilities: reg.Capabilities, QuotaSharing: reg.QuotaSharing},
		},
		token: strings.TrimSpace(*token), tokenFile: strings.TrimSpace(*tokenFile),
		installHooks: *hooks, output: p.outputMode(),
	}, nil
}

type runtimeDiscovery func(context.Context, plugin.Host, []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error)

// bundledRuntimeNames lists the runtime adapters teuet ships, in the same order as the
// Makefile's `RUNTIMES` and the `cross` build target (one directory per name under
// plugins/runtime): the vendor CLI `teuet join` looks for on PATH when `--runtime` is not
// given, and the bundled adapter command (`teuet-runtime-<name>`) it declares for each one
// it finds.
var bundledRuntimeNames = []string{"claude", "codex", "agy", "grok"}

// detectRuntimes probes PATH for each bundled runtime's vendor CLI and returns a RuntimeSpec,
// declared with its bundled adapter command, for every one found — the same candidates an
// explicit --runtime would pass to discover for qualification — plus the skip reason for each
// bundled runtime whose vendor CLI is absent (SPEC §7.7).
func detectRuntimes() ([]nodeagent.RuntimeSpec, map[string]string) {
	var specs []nodeagent.RuntimeSpec
	absent := make(map[string]string)
	for _, name := range bundledRuntimeNames {
		if _, err := exec.LookPath(name); err != nil {
			absent[name] = fmt.Sprintf("skipped: vendor CLI %q not found on PATH", name)
			continue
		}
		specs = append(specs, nodeagent.RuntimeSpec{Name: name, Command: "teuet-runtime-" + name})
	}
	return specs, absent
}

// skipReasonMax bounds a runtime skip reason to one line a human can actually read in a join
// report: a vendor CLI's own failure text can run to hundreds of characters (observed ~600 for
// one runtime) and often spans several lines of its own output pasted verbatim.
const skipReasonMax = 160

// truncateSkipReason keeps only the first line of a (possibly multi-line) vendor error, then clips
// it to skipReasonMax runes, so one runtime's noisy failure never dwarfs the rest of the report.
func truncateSkipReason(reason string) string {
	if i := strings.IndexAny(reason, "\r\n"); i >= 0 {
		reason = reason[:i]
	}
	return domain.Clip(reason, skipReasonMax)
}

// runtimeOutcome states one discovered runtime's result: declared, or skipped with the reason.
func runtimeOutcome(d nodeagent.DiscoveredRuntime) string {
	if d.Qualified {
		return "declared"
	}
	if _, err := exec.LookPath(d.Spec.Command); err != nil {
		return fmt.Sprintf("skipped: adapter %s not found on PATH", d.Spec.Command)
	}
	return "skipped: probe failed: " + truncateSkipReason(cmp.Or(d.ProbeResult.FailureReason, d.Error))
}

// runtimeReport returns one line per runtime: the discovered outcomes, then the vendor-absent skips.
func runtimeReport(discovered []nodeagent.DiscoveredRuntime, absent map[string]string) []string {
	var lines []string
	for _, d := range discovered {
		lines = append(lines, fmt.Sprintf("runtime %s: %s", d.Spec.Name, runtimeOutcome(d)))
	}
	for _, name := range bundledRuntimeNames {
		if reason, ok := absent[name]; ok {
			lines = append(lines, fmt.Sprintf("runtime %s: %s", name, reason))
		}
	}
	return lines
}

// genomeRef is the label, version and sha of an active genome version; the payload stays out of
// join output, which only needs to say which version the member now runs.
type genomeRef struct {
	Label   string      `json:"label"`
	Version int64       `json:"ver"`
	SHA256  domain.Hash `json:"sha256"`
}

func genomeRefOf(v *domain.GenomeVersion) *genomeRef {
	if v == nil {
		return nil
	}
	return &genomeRef{Label: v.Label, Version: v.Version, SHA256: v.SHA256}
}

// joinOutput extends kernel.JoinResult with the runtime detection report, the node doctor
// checks `teuet join` now runs at the end (SPEC §7.7), and the next-step hint line. Its
// ActiveRouter and ActivePolicy shadow the embedded fields, so JSON carries genomeRef summaries.
type joinOutput struct {
	kernel.JoinResult
	ActiveRouter     *genomeRef       `json:"active_router,omitempty"`
	ActivePolicy     *genomeRef       `json:"active_policy,omitempty"`
	RuntimeDetection []string         `json:"runtime_detection,omitempty"`
	NodeDoctor       nodeDoctorReport `json:"node_doctor"`
	NextCommand      string           `json:"next_command"`
}

func runJoin(ctx context.Context, home string, cfg joinConfig, stdout io.Writer, jsonOut bool, dial commandDialer, discover runtimeDiscovery) error {
	token := cfg.token
	if cfg.tokenFile != "" {
		value, err := readTokenFile(cfg.tokenFile)
		if err != nil {
			return err
		}
		token = value
	}
	if token == "" {
		return errors.New("join requires --token or --token-file")
	}
	if err := ensurePrivateDir(home); err != nil {
		return err
	}
	lock, err := acquireWriter(home)
	if errors.Is(err, errWriterActive) {
		return fmt.Errorf("%w: on the machine of the server, join the node from a home of its own with teuet --home <dir> join ...", err)
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	settings, err := readNodeConfig(home)
	if err != nil {
		return err
	}

	if cfg.installHooks {
		for _, id := range slices.Sorted(maps.Keys(cfg.repoRoots)) {
			if err := merge.ProtectRepository(ctx, cfg.repoRoots[id]); err != nil {
				return fmt.Errorf("protect repository %s: %w", id, err)
			}
		}
	}
	node := *cfg.request.Node
	// Explicit --runtime always wins; with none given, declare whichever bundled adapters
	// this machine's vendor CLIs qualify for.
	var absent map[string]string
	if len(cfg.runtimes) == 0 {
		cfg.runtimes, absent = detectRuntimes()
	}
	var discovered []nodeagent.DiscoveredRuntime
	probed := len(cfg.runtimes) > 0
	if probed {
		discovered, err = discover(ctx, plugin.NewHost(), cfg.runtimes)
		if err != nil {
			return fmt.Errorf("discover runtimes: %w", err)
		}
		// Only qualified adapters are declared and reused by node run.
		cfg.runtimes = nil
		for _, runtime := range discovered {
			if runtime.Qualified {
				cfg.runtimes = append(cfg.runtimes, runtime.Spec)
				node.Runtimes = append(node.Runtimes, runtime.Spec.Name)
			}
		}
	}
	report := runtimeReport(discovered, absent)
	if probed && len(node.Runtimes) == 0 {
		return fmt.Errorf("no declared runtimes passed qualification:\n  %s\n"+
			"install the teuet-runtime-<name> adapters on PATH (release builds ship them), or pass --runtime name=/path/to/adapter",
			strings.Join(report, "\n  "))
	}
	client, err := dial(api.ClientConfig{BaseURL: cfg.profile.Server, Token: token})
	if err != nil {
		return err
	}
	if node.ID == "" {
		node.ID = (localIDs{owner: cfg.profile.MemberID}).NewID()
	}
	cfg.profile.NodeID = node.ID
	dir, err := os.MkdirTemp(home, "join-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			for _, kind := range []domain.PrincipalKind{domain.PrincipalHuman, domain.PrincipalL3, domain.PrincipalNode} {
				_ = os.Remove(joinedTokenPath(home, filepath.Base(dir), kind))
			}
			_ = os.Remove(filepath.Join(dir, remoteName))
			_ = os.Remove(dir)
		}
	}()
	cfg.profile.TokenDir = filepath.Base(dir)
	var l3Hash domain.Hash
	cfg.request.L3TokenHash = &l3Hash
	for _, credential := range []struct {
		kind domain.PrincipalKind
		hash *domain.Hash
	}{
		{domain.PrincipalHuman, &cfg.request.HumanTokenHash},
		{domain.PrincipalL3, &l3Hash},
		{domain.PrincipalNode, &node.TokenHash},
	} {
		raw, hash, err := api.GenerateToken()
		if err != nil {
			return err
		}
		*credential.hash = hash
		if err := writePrivateLine(joinedTokenPath(home, cfg.profile.TokenDir, credential.kind), raw); err != nil {
			return err
		}
	}
	cfg.request.Node = &node
	profileJSON, err := json.Marshal(cfg.profile)
	if err != nil {
		return err
	}
	if err := writePrivateLine(filepath.Join(dir, remoteName), string(profileJSON)); err != nil {
		return err
	}
	if err := errors.Join(cas.SyncDir(dir), cas.SyncDir(home)); err != nil {
		return err
	}

	// The server may commit even if the response is lost. Preserve the staged
	// profile and credentials from this point so they can be recovered.
	cleanup = false
	result, err := client.Join(ctx, cfg.request)
	if err != nil {
		return fmt.Errorf("join request failed (staged profile in %s): %w", dir, redactedError(err))
	}
	if result.Node == nil || result.Node.ID != node.ID || result.Member.ID != cfg.profile.MemberID || result.L3Token == nil {
		return fmt.Errorf("incomplete join response (staged profile in %s)", dir)
	}
	// Declared runtimes stay: they carry models and costs that discovery cannot know.
	if len(settings.Runtimes) == 0 {
		settings.Runtimes = cfg.runtimes
	}
	for i := range settings.Runtimes {
		if settings.Runtimes[i].PoolID == "" { // without a pool the server never offers it work
			settings.Runtimes[i].PoolID = localIDs{}.NewID()
		}
	}
	if len(cfg.repoRoots) > 0 {
		settings.RepoRoots = cfg.repoRoots
	}
	settingsJSON, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := writePrivateLine(filepath.Join(home, nodeagent.NodeConfigName), string(settingsJSON)); err != nil {
		return fmt.Errorf("save node settings: %w", err)
	}
	if err := writePrivateLine(filepath.Join(home, remoteName), string(profileJSON)); err != nil {
		return fmt.Errorf("activate joined profile from %s: %w", dir, err)
	}
	if err := cas.SyncDir(home); err != nil {
		return err
	}
	text := fmt.Sprintf("joined %s as %s (node %s)\n", cfg.profile.Server, shortID(result.Member.ID), nodeDisplayID(result.Node.ID))
	for _, line := range report {
		text += line + "\n"
	}

	// Run the same checks `teuet node doctor` would against the settings now saved: the
	// repos just accepted by this join are known locally, so this needs no extra round trip.
	checks := nodeDoctorChecks(ctx, nodeRunConfig{NodeConfig: settings}, node.Repos, nil, false)
	ok := true
	for _, check := range checks {
		text += "doctor: " + check.line() + "\n"
		ok = ok && check.OK
	}
	nextRun := fmt.Sprintf("teuet --home %s node run --node %s", domain.ShellQuote(home), domain.ShellQuote(nodeDisplayID(result.Node.ID)))
	// `node service install` takes no --node flag at all (the service it installs runs
	// `node run` bare, resolving this node from the joined profile): a hint with --node
	// here is one that fails on its first run.
	nextService := "teuet node service install"
	hint := fmt.Sprintf("fix the checks above, then `%s` (or `%s`)", nextRun, nextService)
	if ok {
		hint = fmt.Sprintf("next: `%s`, or run it as a background service with `%s`", nextRun, nextService)
	}
	text += hint + "\n"

	out := joinOutput{
		JoinResult:       result,
		ActiveRouter:     genomeRefOf(result.ActiveRouter),
		ActivePolicy:     genomeRefOf(result.ActivePolicy),
		RuntimeDetection: report,
		NodeDoctor:       nodeDoctorReport{OK: ok, Checks: checks},
		NextCommand:      hint,
	}
	return writeOperationOutput(stdout, opResult{data: out, text: text}, jsonOut)
}
