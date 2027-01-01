package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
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
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
)

type joinConfig struct {
	profile      remoteProfile
	runtimes     []nodeagent.RuntimeSpec
	repoRoots    map[domain.ID]string
	bindIM       string
	request      kernel.JoinRequest
	link         string
	linkFile     string
	noService    bool
	noTrial      bool
	registerOnly bool
	retry        string
	commitHome   func() error
	tokenFile    string
	session      string
	output       outputMode
	setup        setupOptions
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

func parseJoinArgs(args []string, goos string) (joinConfig, error) {
	p := newOperatorOptions("join")
	p.positionalUsage, p.maxPositional = "[<invitation-link> | <server>]", 1
	setup := setupFlags(p)
	link := p.String("link-file", "", "private file containing the invitation link")
	noTrial := p.Bool("no-trial", false, "skip the work readiness trial")
	noService := p.Bool("no-service", false, "skip installing the background service")
	tokenFile := p.String("token-file", "", "private file containing the invite or human token")
	member := p.String("member", "", "team member ID")
	timezone := p.String("timezone", "UTC", "IANA time zone")
	deputy := optional(p, "deputy", "deputy member ID", nonempty[domain.ID])
	nodeID := p.String("node", "", "node ID (generated when omitted)")
	runtimes := repeated(p, "runtime", "runtime adapter as JSON or name=command (repeatable), or none for registration only", nonempty[string])
	repos := repeated(p, "repo", "accessible repository ID or repo_id=/local/checkout (repeatable)", parseJoinRepo)
	accept := repeated(p, "accept-from", "accepted principal or team (repeatable, defaults to member)", nonempty[domain.ID])
	caps := repeated(p, "capability", "declared node capability (repeatable)", nonempty[string])
	quota := p.String("quota-sharing", string(domain.QuotaOwnOnly), "own_only or team_pool")
	bindL3 := p.Bool("bind-l3", false, "use the joined L3 credential for l3 brief")
	bindIM := p.String("bind-im", "", "command this machine runs to report that the server is gone (deadman_notifier in node.json)")
	if err := p.parse(args); err != nil {
		var help helpError
		if !errors.As(err, &help) {
			for _, arg := range args {
				if strings.Contains(arg, "#") {
					return joinConfig{}, errors.New("invalid join arguments. Run `teuet join --help`")
				}
			}
		}
		return joinConfig{}, err
	}
	var invitation string
	registerOnly := slices.Equal(*runtimes, []string{"none"})
	var specs []nodeagent.RuntimeSpec
	if !registerOnly {
		for _, raw := range *runtimes {
			spec, err := parseRuntimeSpec(raw)
			if err != nil {
				return joinConfig{}, err
			}
			specs = append(specs, spec)
		}
	}
	server := strings.TrimRight(strings.Join(p.positionals, ""), "/")
	if len(p.positionals) == 1 && strings.Contains(p.positionals[0], "#") {
		invitation, server = p.positionals[0], ""
		if _, _, _, err := inviteLink(invitation); err != nil {
			return joinConfig{}, err
		}
	}
	if server != "" {
		if err := validateServerURL(server); err != nil {
			return joinConfig{}, err
		}
	}
	if server != "" && strings.TrimSpace(*member) == "" {
		if strings.HasSuffix(server, "/join") {
			return joinConfig{}, errInvalidLink
		}
		return joinConfig{}, errors.New("--member is required with a server URL")
	}
	if (*link != "" && (server != "" || invitation != "")) || (server == "" && (*member != "" || *tokenFile != "")) {
		return joinConfig{}, errors.New("use an invitation link or a server with --member and --token-file")
	}
	id := domain.ID(strings.TrimSpace(*member))
	answers := setup()
	if answers.serveTeam != nil {
		if len(*accept) != 0 || *quota != string(domain.QuotaOwnOnly) {
			return joinConfig{}, errors.New("--serve-team sets --accept-from and --quota-sharing. Use it without them")
		}
		if *answers.serveTeam {
			*accept, *quota = []domain.ID{"team"}, string(domain.QuotaTeamPool)
		}
	}
	reg := nodeRegistration{
		ID: domain.ID(strings.TrimSpace(*nodeID)), AcceptFrom: *accept, Capabilities: registrationCapabilities(*caps, goos),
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
	if _, err := time.LoadLocation(*timezone); err != nil {
		return joinConfig{}, errors.New("--timezone must be an IANA time zone")
	}
	return joinConfig{
		profile: remoteProfile{
			Server: server, MemberID: id, NodeID: reg.ID, BindL3: *bindL3,
		},
		runtimes: specs, repoRoots: roots, bindIM: strings.TrimSpace(*bindIM),
		request: kernel.JoinRequest{
			MemberID: id, Timezone: *timezone, DeputyID: *deputy,
			Node: &kernel.RegisterNodeRequest{ID: reg.ID, Owner: id, AcceptFrom: reg.AcceptFrom,
				Repos: domain.OrderedIDs(reg.Repos), Capabilities: reg.Capabilities, QuotaSharing: reg.QuotaSharing},
		},
		link: invitation, linkFile: *link, tokenFile: strings.TrimSpace(*tokenFile), noService: *noService, noTrial: *noTrial,
		output: p.outputMode(), setup: answers, registerOnly: registerOnly,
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
func runtimeOutcome(d nodeagent.DiscoveredRuntime, loginCommand string) string {
	if d.Qualified {
		return "declared"
	}
	if loginCommand != "" {
		return "skipped: sign-in required. Run `" + loginCommand + "` and then run the same join command again"
	}
	if _, err := exec.LookPath(d.Spec.Command); err != nil {
		return fmt.Sprintf("skipped: adapter %s not found on PATH", d.Spec.Command)
	}
	return "skipped: probe failed: " + truncateSkipReason(cmp.Or(d.ProbeResult.FailureReason, d.Error))
}

// runtimeReport returns one line per runtime: the discovered outcomes, then the vendor-absent skips.
func runtimeReport(discovered []nodeagent.DiscoveredRuntime, absent map[string]string) (lines []string, needsLogin bool) {
	for _, d := range discovered {
		var command string
		if err := d.ProbeResult.RuntimeError; !d.Qualified && err != nil && err.Class == plugin.ErrorAuth {
			command = truncateSkipReason(err.LoginCommand)
			needsLogin = needsLogin || command != ""
		}
		lines = append(lines, fmt.Sprintf("runtime %s: %s", d.Spec.Name, runtimeOutcome(d, command)))
	}
	for _, name := range bundledRuntimeNames {
		if reason, ok := absent[name]; ok {
			lines = append(lines, fmt.Sprintf("runtime %s: %s", name, reason))
		}
	}
	return lines, needsLogin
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
// checks `teuet join` now runs at the end (SPEC §7.7), and the next-step hint line. Setup comes
// first, as in the text: what the member joined and whom this machine works for. Its
// ActiveRouter and ActivePolicy shadow the embedded fields, so JSON carries genomeRef summaries.
type joinOutput struct {
	Setup setupReport `json:"setup"`
	kernel.JoinResult
	ActiveRouter     *genomeRef       `json:"active_router,omitempty"`
	ActivePolicy     *genomeRef       `json:"active_policy,omitempty"`
	RuntimeDetection []string         `json:"runtime_detection,omitempty"`
	NodeDoctor       nodeDoctorReport `json:"node_doctor"`
	NextCommand      string           `json:"next_command"`
	Ready            bool             `json:"ready"`
	TrialItem        domain.ID        `json:"trial_item,omitempty"`
}

func inviteLink(raw string) (server, member, token string, err error) {
	u, parseErr := url.Parse(strings.TrimSpace(raw))
	if parseErr == nil && strings.HasSuffix(u.Path, "/join") {
		values, parseErr := url.ParseQuery(u.EscapedFragment())
		u.Path, u.RawPath, u.Fragment, u.RawFragment = strings.TrimSuffix(u.Path, "/join"), strings.TrimSuffix(u.EscapedPath(), "/join"), "", ""
		if parseErr == nil && values.Get("member") != "" && values.Get("token") != "" && validateServerURL(u.String()) == nil {
			return u.String(), values.Get("member"), values.Get("token"), nil
		}
	}
	return "", "", "", errInvalidLink
}

var errInvalidLink = errors.New("invalid invitation link")
var errNoTerminal = errors.New("read the invitation on a terminal or use --link-file")

func readInvitation(file string) (string, error) {
	if file != "" {
		link, err := readTokenFile(file)
		if err != nil {
			return "", fmt.Errorf("cannot read --link-file: %w. Use a private file readable only by its owner", err)
		}
		return link, nil
	}
	restore, err := hideTerminalInput()
	if err != nil {
		return "", err
	}
	defer restore()
	fmt.Fprint(os.Stderr, "Invitation link: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	fmt.Fprintln(os.Stderr)
	return line, err
}

func applyInvitation(cfg *joinConfig) (string, error) {
	link := cfg.link
	if link == "" {
		var err error
		link, err = readInvitation(cfg.linkFile)
		if err != nil {
			return "", err
		}
	}
	server, member, token, err := inviteLink(link)
	if err != nil {
		return "", err
	}
	cfg.profile.Server, cfg.profile.MemberID = server, domain.ID(member)
	cfg.request.MemberID, cfg.request.Node.Owner = cfg.profile.MemberID, cfg.profile.MemberID
	if slices.Equal(cfg.request.Node.AcceptFrom, []domain.ID{""}) {
		cfg.request.Node.AcceptFrom = []domain.ID{cfg.profile.MemberID}
	}
	return token, nil
}

func runJoin(ctx context.Context, home string, cfg joinConfig, stdout, stderr io.Writer, jsonOut bool, dial commandDialer, discover runtimeDiscovery) (joinErr error) {
	if cfg.retry == "" {
		cfg.retry = "teuet --home " + quoteJoinHome(home) + " join"
	}
	var token string
	defer func() {
		if joinErr == nil || errors.Is(joinErr, errJoinUnready) {
			return
		}
		message := redactJoinSecret(joinErr.Error(), token)
		if message != joinErr.Error() {
			joinErr = errors.New(message)
		}
		if !strings.Contains(message, cfg.retry) {
			joinErr = fmt.Errorf("%w. Run `%s` to retry", joinErr, cfg.retry)
		}
	}()
	// A fresh join stages under join-pending. Respect an existing ledger writer
	// without creating a writer.lock in an otherwise untouched home.
	if _, err := os.Lstat(filepath.Join(home, lockName)); err == nil {
		lock, err := acquireWriter(home)
		if errors.Is(err, errWriterActive) {
			return fmt.Errorf("%w: on the machine of the server, join from a separate home for this machine with teuet --home <dir> join ...", err)
		}
		if err != nil {
			return err
		}
		defer lock.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	settings, newPolicy, err := loadNodeConfig(home, true)
	if err != nil {
		return err
	}

	saved, err := readRemote(home)
	if err != nil {
		return err
	}
	var result kernel.JoinResult
	if cfg.link != "" || cfg.linkFile != "" {
		token, err = applyInvitation(&cfg)
		if err != nil {
			return err
		}
	}
	var pending remoteProfile
	if saved.Server == "" {
		pending, err = readRemote(filepath.Join(home, pendingJoin))
		if err != nil {
			return err
		}
		if pending.Server != "" {
			saved, err = resumeJoin(ctx, home, cfg, pending, dial)
			if err != nil {
				return err
			}
			if saved.Server != "" {
				settings, err = readNodeConfig(home)
				if err != nil {
					return err
				}
				newPolicy = newPolicy && settings.UpgradePolicy.Mode == nodeagent.UpgradeModeAuto
			}
		}
	}
	if saved.Server == "" && cfg.profile.Server == "" {
		token, err = applyInvitation(&cfg)
		if err != nil {
			return err
		}
	}
	if saved.Server != "" && differentJoinTarget(cfg.profile, saved) {
		return fmt.Errorf("this home is already joined to a different team or member. Run `%s` for that team or use `teuet --home <new-directory> join` and paste the new link", cfg.retry)
	}
	if saved.Server == "" && cfg.tokenFile != "" {
		token, err = readTokenFile(cfg.tokenFile)
		if err != nil {
			return err
		}
	}
	if saved.Server == "" && (token == "" || cfg.profile.MemberID == "") {
		return errJoinInviteRequired
	}

	node := *cfg.request.Node
	legacyRegistration := cfg.noService && cfg.link == "" && !cfg.noTrial
	allowEmpty := cfg.registerOnly || legacyRegistration && cfg.linkFile == ""
	if cfg.registerOnly {
		cfg.noService, cfg.noTrial = true, true
		if len(settings.Runtimes) != 0 {
			return errors.New("this home already declares runtimes. Use a separate home to register without an agent")
		}
	}
	var absent map[string]string
	if len(cfg.runtimes) == 0 && !cfg.registerOnly {
		cfg.runtimes, absent = detectRuntimes()
	}
	var discovered []nodeagent.DiscoveredRuntime
	cfg.runtimes = slices.DeleteFunc(cfg.runtimes, func(spec nodeagent.RuntimeSpec) bool {
		return slices.ContainsFunc(settings.Runtimes, func(old nodeagent.RuntimeSpec) bool { return old.Name == spec.Name })
	})
	if saved.Server == "" {
		// A declaration in a new home is a candidate, not proof it works.
		cfg.runtimes = append(cfg.runtimes, settings.Runtimes...)
		settings.Runtimes = nil
	}
	probed := len(cfg.runtimes) > 0
	if saved.Server == "" {
		if _, err := exec.LookPath("git"); err != nil {
			missing := "Git"
			if !probed && !allowEmpty {
				missing += " and a supported agent program with its adapter"
			}
			return fmt.Errorf("install %s and add it to PATH", missing)
		}
		if !probed && !allowEmpty {
			return fmt.Errorf("no supported agent program found on PATH. Install a vendor CLI and its teuet-runtime-<name> adapter, then run `%s` or use `%s --runtime none` for registration only", cfg.retry, cfg.retry)
		}
	}
	if probed {
		roots := maps.Clone(settings.RepoRoots)
		if roots == nil {
			roots = make(map[domain.ID]string, len(cfg.repoRoots))
		}
		maps.Copy(roots, cfg.repoRoots)
		// First join matches the current checkout to a repository ID only after discovery.
		if len(roots) == 0 {
			if root, err := observer.NewGit("").Discover(ctx, "."); err == nil {
				roots[""] = root
			}
		}
		if check, missing := checkGitIdentity(ctx, roots); missing {
			return errors.New(check.Hint)
		}
		discovered, err = discover(ctx, plugin.NewHost(), cfg.runtimes)
		if err != nil {
			return fmt.Errorf("discover runtimes: %w", err)
		}
		// Only qualified adapters are declared and reused by node run.
		cfg.runtimes = nil
		for _, runtime := range discovered {
			if runtime.Qualified {
				cfg.runtimes = append(cfg.runtimes, runtime.Spec)
			}
		}
	}
	report, needsLogin := runtimeReport(discovered, absent)
	for _, spec := range settings.Runtimes {
		report = append(report, fmt.Sprintf("runtime %s: already declared", spec.Name))
	}
	if probed && len(cfg.runtimes) == 0 && len(settings.Runtimes) == 0 {
		if !needsLogin {
			report = append(report, "install the teuet-runtime-<name> adapters on PATH (release builds ship them), or pass --runtime name=/path/to/adapter")
		}
		return fmt.Errorf("no declared runtimes passed qualification:\n  %s", strings.Join(report, "\n  "))
	}
	for _, spec := range cfg.runtimes {
		if spec.PoolID == "" {
			spec.PoolID = localIDs{}.NewID()
		}
		settings.Runtimes = append(settings.Runtimes, spec)
	}
	for _, spec := range settings.Runtimes {
		node.Runtimes = append(node.Runtimes, spec.Name)
	}
	if settings.RepoRoots == nil {
		settings.RepoRoots = make(map[domain.ID]string)
	}
	maps.Copy(settings.RepoRoots, cfg.repoRoots)
	settings.DeadmanNotifier = cmp.Or(cfg.bindIM, settings.DeadmanNotifier)
	profile := saved
	if saved.Server == "" {
		result, profile, err = activateJoin(ctx, home, cfg, pending, node, settings, token, dial)
		if err != nil {
			return err
		}
	} else {
		if cfg.setup.serveTeam != nil {
			caller := invocation{ctx: ctx, target: targetOptions{server: cfg.profile.Server, tokenFile: cfg.tokenFile}, session: cfg.session}
			cfg.setup.switchTeam = func() error { return caller.setServeTeam(home, profile, *cfg.setup.serveTeam) }
		}
		if err := saveJoinSettings(home, settings); err != nil {
			return err
		}
		result.Member.ID = profile.MemberID
		result.Node = &domain.Node{ID: profile.NodeID}
	}
	if cfg.commitHome != nil {
		if err := cfg.commitHome(); err != nil {
			return err
		}
	}
	target, err := resolveTarget(home, targetOptions{}, domain.PrincipalNode)
	if err != nil {
		return err
	}
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return err
	}
	repoLine, err := joinRepository(ctx, client, home, settings.RepoRoots, node.Repos)
	if legacyRegistration && len(node.Repos) == 0 && errors.Is(err, errJoinRepoLookup) {
		repoLine = err.Error()
	} else if err != nil {
		return err
	}
	setup, start, err := configureSetup(ctx, home, profile, settings, cfg.setup, cfg.noService, discovered, discover)
	if err != nil {
		return err
	}
	serviceLine := "background service skipped"
	if !cfg.noService {
		if err := runNodeService(home, nodeServiceConfig{Action: "ensure"}, io.Discard); err != nil {
			serviceLine = "background service failed to start"
		} else {
			serviceLine = "background service started"
		}
	}
	checks, err := runNodeDoctor(ctx, home, nodeDoctorConfig{discovered: discovered}, defaultNodeRunDeps())
	retry := "teuet --home " + quoteJoinHome(home) + " join"
	foreground := "Run `teuet --home " + quoteJoinHome(home) + " node run` to start the node in the foreground"
	badCheck := slices.IndexFunc(checks, func(c doctorCheck) bool { return !c.OK })
	doctorOK := len(settings.Runtimes) > 0 && err == nil && badCheck < 0
	doctorCommand := "teuet --home " + quoteJoinHome(home) + " node doctor"
	var hint, trialLine string
	var trialID domain.ID
	// The trial and the first start of the supervisor share one time limit.
	deadline := time.Now().Add(joinTrialLimit)
	progress := func(line string) { fmt.Fprintln(stderr, redactJoinSecret(line, token)) }
	switch {
	case len(settings.Runtimes) == 0:
		hint = "To finish, install a supported vendor CLI and its teuet-runtime-<name> adapter, then run `" + retry + "`"
	case err != nil:
		hint = "Run `" + doctorCommand + "` to diagnose the configuration"
	case badCheck >= 0:
		hint = fmt.Sprintf("this machine needs attention for %s. Run `%s`", checks[badCheck].Name, doctorCommand)
	case serviceLine == "background service failed to start":
		hint = "Run `teuet --home " + quoteJoinHome(home) + " node service install` to start the background service"
	case cfg.noService && !cfg.noTrial:
		hint = foreground
	case !cfg.noTrial:
		trialID, err = runJoinTrial(ctx, home, profile, settings.Runtimes, progress)
		if errors.Is(err, errJoinTrialRunning) {
			hint = fmt.Sprintf("Trial item %s is still running. Run `%s` again to follow it", trialID, retry)
		} else if err != nil {
			hint = fmt.Sprintf("%s. Run `%s` to retry", err, retry)
		} else {
			trialLine = fmt.Sprintf("Trial item %s passed its file check\n", trialID)
		}
	}
	if cfg.noService || cfg.noTrial {
		serviceLine += ". Work readiness was not tried"
	}
	ready := hint == "" && !cfg.noTrial
	success := hint == ""
	if ready {
		hint = "this machine is ready to work"
	} else if success && cfg.noService {
		hint = foreground
	} else if success {
		hint = "Run `" + retry + "` to try work readiness"
	}
	setup.finishSupervisor(ctx, home, profile, start, time.Until(deadline), progress)
	setup.checkWorkers(ctx, home, profile)
	text := setup.text() + fmt.Sprintf("%s\n%s\n%s\n",
		cmp.Or(strings.Join(report, ", "), "runtimes already configured"), repoLine, serviceLine)
	if cfg.noService && hint != foreground {
		text += foreground + "\n"
	}
	for _, w := range result.Warnings {
		text += "warning: " + w + "\n"
	}
	out := joinOutput{
		JoinResult: result, ActiveRouter: genomeRefOf(result.ActiveRouter), ActivePolicy: genomeRefOf(result.ActivePolicy),
		RuntimeDetection: report, NodeDoctor: nodeDoctorReport{OK: doctorOK, Checks: checks},
		NextCommand: hint, Ready: ready, TrialItem: trialID, Setup: setup,
	}
	text += trialLine
	if setup.SupervisorNeedsInput {
		out.NextCommand = setup.FirstStep
		if setup.FirstCommand != "" {
			out.NextCommand += " `" + setup.FirstCommand + "`"
		}
		if !success {
			text += hint + "\n"
		}
	}
	text += out.NextCommand + "\n"
	if newPolicy {
		text += `This machine upgrades itself when the server does, and you can set upgrade_policy in node.json to notify or "pinned <version>".` + "\n"
	}
	var reportOutput bytes.Buffer
	if err := writeOperationOutput(&reportOutput, opResult{data: out, text: text}, jsonOut); err != nil {
		return err
	}
	if _, err := io.WriteString(stdout, redactJoinSecret(reportOutput.String(), token)); err != nil {
		return err
	}
	if !success && !legacyRegistration && !cfg.registerOnly {
		return errJoinUnready
	}
	return nil
}

var errJoinUnready = errors.New("join is incomplete")

const pendingJoin = "join-pending"

var errJoinInviteRequired = errors.New("join requires an invitation link or --member and --token-file")

func resumeJoin(ctx context.Context, home string, cfg joinConfig, pending remoteProfile, dial commandDialer) (remoteProfile, error) {
	raw, err := readTokenFile(joinedTokenPath(home, pendingJoin, domain.PrincipalHuman))
	if err != nil {
		return remoteProfile{}, err
	}
	client, err := dial(api.ClientConfig{BaseURL: pending.Server, Token: raw})
	if err == nil {
		_, err = client.Me(ctx)
	}
	if err == nil {
		return pending, finishJoin(home, pending)
	}
	if errors.Is(err, kernel.ErrForbidden) || differentJoinTarget(cfg.profile, pending) {
		return remoteProfile{}, nil
	}
	return remoteProfile{}, errors.New("cannot check the interrupted join. Check the team server address and connection")
}

func differentJoinTarget(target, saved remoteProfile) bool {
	return target.Server != "" && (!sameServer(saved.Server, target.Server) || saved.MemberID != target.MemberID)
}

func activateJoin(ctx context.Context, home string, cfg joinConfig, profile remoteProfile, node kernel.RegisterNodeRequest, settings nodeagent.NodeConfig, token string, dial commandDialer) (kernel.JoinResult, remoteProfile, error) {
	var result kernel.JoinResult
	dir := filepath.Join(home, pendingJoin)
	client, err := dial(api.ClientConfig{BaseURL: cfg.profile.Server, Token: token})
	if err != nil {
		return result, profile, errors.New("cannot connect to the team server")
	}
	if profile.Server != "" && differentJoinTarget(cfg.profile, profile) {
		// A corrected link needs fresh credentials for the new server or member.
		if err := os.RemoveAll(dir); err != nil {
			return result, profile, err
		}
		profile = remoteProfile{}
	}
	fresh := profile.Server == ""
	createdHome := false
	if fresh {
		_, err := os.Lstat(home)
		createdHome = errors.Is(err, os.ErrNotExist)
		if err := ensurePrivateDir(home); err != nil {
			return result, profile, err
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return result, profile, err
		}
		profile = cfg.profile
		profile.NodeID = cmp.Or(node.ID, (localIDs{owner: profile.MemberID}).NewID())
		profile.TokenDir = pendingJoin
	}
	// Keep staged credentials only when a request may have reached the server.
	keep := !fresh
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
			_ = cas.SyncDir(home)
			if createdHome {
				_ = os.Remove(home)
			}
		}
	}()
	lock, err := acquireWriter(dir)
	if err != nil {
		return result, profile, err
	}
	defer lock.Close()
	node.ID = profile.NodeID
	var l3Hash domain.Hash
	cfg.request.L3TokenHash, cfg.request.Node = &l3Hash, &node
	for i, kind := range []domain.PrincipalKind{domain.PrincipalHuman, domain.PrincipalL3, domain.PrincipalNode} {
		path := joinedTokenPath(home, pendingJoin, kind)
		if fresh {
			raw, _, err := api.GenerateToken()
			if err != nil {
				return result, profile, err
			}
			if err := writePrivateLine(path, raw); err != nil {
				return result, profile, err
			}
		}
		raw, err := readTokenFile(path)
		if err != nil {
			return result, profile, err
		}
		*[]*domain.Hash{&cfg.request.HumanTokenHash, &l3Hash, &node.TokenHash}[i] = api.TokenHash(raw)
	}
	if err := saveJoinSettings(dir, settings); err != nil {
		return result, profile, err
	}
	if fresh {
		if err := errors.Join(publishJoin(dir, profile), cas.SyncDir(home)); err != nil {
			return result, profile, err
		}
	}
	result, err = client.Join(ctx, cfg.request)
	keep = true
	if err != nil {
		var op *net.OpError
		unreachable := errors.As(err, &op) && op.Op == "dial"
		if api.Answered(err) || unreachable && fresh {
			keep = false
			if unreachable {
				return result, profile, fmt.Errorf("cannot connect to the team server. Check the address and connection, then run `%s` and paste the corrected link", cfg.retry)
			}
			return result, profile, joinRefusalError(err)
		}
	}
	if err != nil || result.Node == nil || result.Node.ID != node.ID || result.Member.ID != profile.MemberID || result.L3Token == nil {
		return result, profile, fmt.Errorf("join was not confirmed. Run `%s` again with the same invitation", cfg.retry)
	}
	return result, profile, finishJoin(home, profile)
}

func finishJoin(home string, profile remoteProfile) error {
	// Publish settings only after the server accepted the credentials. If
	// interrupted here, the next join can still confirm them with Me.
	path := filepath.Join(home, pendingJoin, nodeagent.NodeConfigName)
	if _, err := os.Stat(path); err == nil {
		if err := cas.RetrySharing(func() error { return os.Rename(path, filepath.Join(home, nodeagent.NodeConfigName)) }); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return publishJoin(home, profile)
}

func redactJoinSecret(text, token string) string {
	if token == "" {
		return text
	}
	return strings.NewReplacer(token, "[redacted]", url.QueryEscape(token), "[redacted]").Replace(text)
}

func joinRefusalError(err error) error {
	msg := err.Error()
	switch {
	case errors.Is(err, kernel.ErrInvitationUsed):
		return errors.New("another machine used this invitation. Ask a team owner for a new invitation")
	case errors.Is(err, kernel.ErrInvitationRevoked):
		return errors.New("this invitation was revoked. Ask a team owner for a new invitation")
	case errors.Is(err, kernel.ErrInvitationExpired):
		return errors.New("this invitation expired. Ask a team owner for a new invitation")
	case strings.Contains(msg, "invalid or missing credentials"):
		return errors.New("join refused: the credential was rejected (invalid, expired, or already used). Ask a team owner for a new invitation")
	case strings.Contains(msg, "action forbidden for this credential"):
		return errors.New("join refused: this token cannot join; use an invitation or the member's own human.token")
	}
	msg = strings.TrimPrefix(msg, kernel.ErrForbidden.Error()+": ")
	return fmt.Errorf("join refused: %s", msg)
}

func publishJoin(home string, profile remoteProfile) error {
	data, err := json.Marshal(profile)
	if err != nil {
		return err
	}
	if err := writePrivateLine(filepath.Join(home, remoteName), string(data)); err != nil {
		return err
	}
	return cas.SyncDir(home)
}

func joinRepository(ctx context.Context, client *api.Client, home string, roots map[domain.ID]string, selected []domain.ID) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	root, err := observer.NewGit("").Discover(ctx, cwd)
	if err != nil {
		return joinSharedRepository(ctx, client, home, cwd, roots, selected)
	}
	for _, id := range slices.Sorted(maps.Keys(roots)) {
		if roots[id] == root {
			return fmt.Sprintf("serving repository %s", id), nil
		}
	}
	key := observer.OriginKey(observer.Origin(ctx, root))
	if key == "" {
		return "repository has no matchable origin. A team owner can register it on the server with `teuet repo add` and use `--repo ID=/path`", nil
	}
	ids, err := client.MatchRepository(ctx, key)
	switch {
	case err != nil:
		return "", errors.New("repository lookup failed. Run `teuet join` to retry")
	case ids == nil:
		return "this server cannot match repositories. Use `--repo ID=/path`", nil
	case len(ids) == 0:
		return "repository is unregistered. A team owner can register it on the server with `teuet repo add`", nil
	case len(ids) > 1:
		return "", fmt.Errorf("multiple repository IDs match %v. Use `teuet join --repo ID=/path`", ids)
	case roots[ids[0]] != "" && roots[ids[0]] != root:
		return fmt.Sprintf("repository %s already has a checkout. Use `--repo ID=/path` to change it", ids[0]), nil
	}
	roots[ids[0]] = root
	return fmt.Sprintf("serving repository %s", ids[0]), nil
}
