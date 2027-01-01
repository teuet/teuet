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
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

const (
	hostQuestion       = "Is this machine on most of the time?"
	reserveQuestion    = "How much of each CLI's quota should teuet leave free for your own use?"
	defaultReserve     = 20.0
	setupStatusTimeout = 5 * time.Second
	supervisorProgress = 15 * time.Second
)

type setupOptions struct {
	host      *bool
	reserve   *float64
	serveTeam *bool
	// switchTeam applies serveTeam on a registered machine once every answer is good.
	switchTeam func() error
	input      io.Reader
	prompts    io.Writer
}

func setupFlags(p *options) func() setupOptions {
	host := optional(p, "host-l3", "yes or no: is this machine on most of the time?", parseYesNo)
	reserve := optional(p, "reserve", "percentage of each CLI's quota left free for your own use outside teuet (0–100)", parseSetupReserve)
	serveTeam := optional(p, "serve-team", "yes or no: run items of teammates with this machine's quota (off until you turn it on)", parseYesNo)
	return func() setupOptions {
		return setupOptions{host: *host, reserve: *reserve, serveTeam: *serveTeam}
	}
}

func parseYesNo(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "y", "yes", "true":
		return true, nil
	case "n", "no", "false":
		return false, nil
	default:
		return false, errors.New("use yes or no")
	}
}

func parseSetupReserve(raw string) (float64, error) {
	value, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "%")), 64)
	if err != nil || math.IsNaN(value) || value < 0 || value > 100 {
		return 0, errors.New("use a percentage between 0 and 100")
	}
	return value, nil
}

func (c *invocation) setup(args []string) int {
	p := newOperatorOptions("setup")
	options := setupFlags(p)
	if err := p.parse(args); err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	cfg := options()
	cfg.input, cfg.prompts = c.stdin, c.stderr
	mode := p.outputMode()
	if mode == outputAuto && c.mode == outputAuto {
		mode = outputText
	}
	return c.withOutput(mode, func(home string, jsonOut bool) error {
		lock, err := acquireWriter(home)
		if err != nil {
			return err
		}
		defer lock.Close()
		profile, err := readRemote(home)
		if err != nil {
			return err
		}
		if profile.Server == "" || profile.NodeID == "" {
			return errors.New("run teuet join before teuet setup")
		}
		if cfg.serveTeam != nil {
			cfg.switchTeam = func() error { return c.setServeTeam(home, profile, *cfg.serveTeam) }
			if cfg.host == nil && cfg.reserve == nil {
				if err := cfg.switchTeam(); err != nil {
					return err
				}
				report := newServeTeamReport(home, cfg.serveTeam)
				return writeOperationOutput(c.stdout, opResult{data: report, text: report.text()}, jsonOut)
			}
		}
		settings, _, err := loadNodeConfig(home, true)
		if err != nil {
			return err
		}
		report, start, err := configureSetup(c.ctx, home, profile, settings, cfg, false, nil, c.discover)
		if err != nil {
			return err
		}
		report.finishSupervisor(c.ctx, home, profile, start, joinTrialLimit, func(line string) { fmt.Fprintln(c.stderr, line) })
		report.checkWorkers(c.ctx, home, profile)
		return writeOperationOutput(c.stdout, opResult{data: report, text: report.text()}, jsonOut)
	})
}

type setupReserve struct {
	Runtime string  `json:"runtime"`
	Percent float64 `json:"percent"`
}

func setupReserves(runtimes []nodeagent.RuntimeSpec) []setupReserve {
	reserves := make([]setupReserve, 0, len(runtimes))
	for _, spec := range runtimes {
		reserves = append(reserves, setupReserve{spec.Name, reservePercent(spec)})
	}
	return reserves
}

func reservePercent(spec nodeagent.RuntimeSpec) float64 {
	if spec.Reserve != nil {
		return *spec.Reserve
	}
	return defaultReserve
}

func formatSetupReserves(reserves []setupReserve, fallback float64) string {
	if len(reserves) == 0 {
		return fmt.Sprintf("%g%% for each CLI", fallback)
	}
	var values []string
	for _, reserve := range reserves {
		values = append(values, fmt.Sprintf("%s %g%%", reserve.Runtime, reserve.Percent))
	}
	return strings.Join(values, ", ")
}

func setupAnswers(opts setupOptions, hostDefault bool, runtimes []nodeagent.RuntimeSpec) (bool, *float64, error) {
	host := hostDefault
	if opts.host != nil {
		host = *opts.host
	}
	reserve := opts.reserve
	if opts.input == nil {
		return host, reserve, nil
	}
	in := bufio.NewScanner(opts.input)
	if opts.host == nil {
		fmt.Fprintf(opts.prompts, "%s [%s] ", hostQuestion, pick(host, "yes", "no"))
		if in.Scan() && strings.TrimSpace(in.Text()) != "" {
			answer, err := parseYesNo(in.Text())
			if err != nil {
				return false, nil, fmt.Errorf("%s %w", hostQuestion, err)
			}
			host = answer
		}
	}
	if reserve == nil {
		fmt.Fprintf(opts.prompts, "%s [%s] ", reserveQuestion, formatSetupReserves(setupReserves(runtimes), defaultReserve))
		if in.Scan() && strings.TrimSpace(in.Text()) != "" {
			answer, err := parseSetupReserve(in.Text())
			if err != nil {
				return false, nil, fmt.Errorf("%s %w", reserveQuestion, err)
			}
			reserve = &answer
		}
	}
	return host, reserve, in.Err()
}

// serveTeamReport is the option to run items of teammates. A nil ServeTeam could not be read.
type serveTeamReport struct {
	ServeTeam        *bool  `json:"serve_team"`
	ServeTeamCommand string `json:"serve_team_command"`
}

func newServeTeamReport(home string, on *bool) serveTeamReport {
	return serveTeamReport{ServeTeam: on, ServeTeamCommand: homeCommand(home) + " setup --serve-team " + pick(on != nil && *on, "no", "yes")}
}

func (r serveTeamReport) text() string {
	const option = "run items of teammates with your quota"
	switch {
	case r.ServeTeam == nil:
		return "Option: " + option + ". Its state could not be read. Turn it on with `" + r.ServeTeamCommand + "`\n"
	case *r.ServeTeam:
		return "Option, on: " + option + ". Turn it off with `" + r.ServeTeamCommand + "`\n"
	}
	return "Option, off: " + option + ". Turn it on with `" + r.ServeTeamCommand + "`\n"
}

func (c *invocation) setServeTeam(home string, profile remoteProfile, on bool) error {
	target, err := c.resolve(home, domain.PrincipalHuman)
	if err != nil {
		return err
	}
	if !sameServer(target.BaseURL, profile.Server) {
		return errors.New("--serve-team requires the server this machine joined")
	}
	viewer, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, setupStatusTimeout)
	defer cancel()
	if _, err := viewer.ServeTeam(ctx, kernel.ServeTeamRequest{NodeID: profile.NodeID, On: on}); err != nil {
		return fmt.Errorf("could not change --serve-team: %w", err)
	}
	return nil
}

// setupReport tells the member in this order what they joined, where their supervisor is, whose
// items this machine runs, and what is optional.
type setupReport struct {
	Server               string    `json:"server"`
	Member               domain.ID `json:"member"`
	SupervisorStatus     string    `json:"supervisor_status"`
	SupervisorCLI        string    `json:"supervisor_cli,omitempty"`
	SupervisorNode       domain.ID `json:"supervisor_node,omitempty"`
	SupervisorReason     string    `json:"supervisor_reason,omitempty"`
	SupervisorNote       string    `json:"supervisor_note,omitempty"`
	SupervisorNeedsInput bool      `json:"supervisor_needs_input"`
	SupervisorCommand    string    `json:"supervisor_command,omitempty"`
	FirstStep            string    `json:"first_step"`
	FirstCommand         string    `json:"first_command,omitempty"`
	WorkerCLIs           []string  `json:"worker_clis"`
	WorkerStatus         string    `json:"worker_status"`
	serveTeamReport
	HostQuestion     string         `json:"host_question"`
	MachineUsuallyOn bool           `json:"machine_usually_on"`
	ReserveQuestion  string         `json:"reserve_question"`
	Reserves         []setupReserve `json:"reserves"`
	ReserveDefault   float64        `json:"reserve_default_percent"`
	SetupCommand     string         `json:"setup_command"`
}

func (r setupReport) text() string {
	command := func(s string) string {
		if s == "" {
			return ""
		}
		return " `" + s + "`"
	}
	supervisor := r.SupervisorStatus
	if r.SupervisorCLI != "" {
		supervisor += " (" + r.SupervisorCLI + ")"
	}
	if r.SupervisorReason != "" {
		supervisor += ". " + r.SupervisorReason
	}
	if !r.SupervisorNeedsInput {
		supervisor += command(r.SupervisorCommand)
	}
	if r.SupervisorNote != "" {
		supervisor = strings.TrimRight(supervisor, ".") + ". " + r.SupervisorNote
	}
	workers := ": " + r.WorkerStatus
	if len(r.WorkerCLIs) != 0 {
		workers = " with " + strings.Join(r.WorkerCLIs, ", ")
	}
	first := r.FirstStep
	if r.SupervisorNeedsInput || r.FirstCommand != r.SupervisorCommand {
		first += command(r.FirstCommand)
	}
	return fmt.Sprintf("You joined the shared space of the team at %s as %s\n"+
		"Your own supervisor: %s\n%s\n"+
		"This machine runs your items%s\n%s"+
		"%s %s\n%s %s\nChange these answers with%s\n",
		r.Server, shortID(r.Member), supervisor, first, workers, r.serveTeamReport.text(),
		r.HostQuestion, pick(r.MachineUsuallyOn, "yes", "no"), r.ReserveQuestion,
		formatSetupReserves(r.Reserves, r.ReserveDefault), command(r.SetupCommand))
}

func homeCommand(home string) string { return "teuet --home " + quoteJoinHome(home) }

func setupViewer(home string) (*api.Client, error) {
	target, err := resolveTarget(home, targetOptions{}, domain.PrincipalHuman)
	if err != nil {
		return nil, err
	}
	return api.NewClient(target.ClientConfig)
}

func (r *setupReport) checkWorkers(ctx context.Context, home string, profile remoteProfile) {
	r.WorkerStatus = "worker availability could not be verified"
	r.WorkerCLIs = []string{}
	r.serveTeamReport = newServeTeamReport(home, nil)
	viewer, err := setupViewer(home)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, setupStatusTimeout)
	defer cancel()
	view, err := viewer.NowAll(ctx)
	if err != nil || view.Nodes.Value == nil {
		return
	}
	i := slices.IndexFunc(*view.Nodes.Value, func(n domain.NodeStatus) bool { return n.ID == profile.NodeID })
	if i >= 0 {
		n := (*view.Nodes.Value)[i]
		r.serveTeamReport = newServeTeamReport(home, new(dispatch.ServesOthers(n.Owner, n.QuotaSharing, n.AcceptFrom)))
	}
	if i < 0 || !(*view.Nodes.Value)[i].Healthy {
		r.WorkerStatus = "no worker heartbeat confirmed"
		return
	}
	r.WorkerStatus = "worker online; no usable CLI verified"
	if view.Pools.Value == nil {
		return
	}
	for _, pool := range *view.Pools.Value {
		if pool.NodeID == profile.NodeID && pool.Unavailable == "" && pool.ProbeOK != nil && *pool.ProbeOK && len(pool.Models) > 0 &&
			!slices.ContainsFunc(r.Reserves, func(s setupReserve) bool { return s.Runtime == pool.Runtime && s.Percent == 100 }) {
			name := domain.PoolVendor(pool)
			if name != pool.Runtime {
				name += " as " + pool.Runtime
			}
			r.WorkerCLIs = append(r.WorkerCLIs, name)
		}
	}
	slices.Sort(r.WorkerCLIs)
	r.WorkerCLIs = slices.Compact(r.WorkerCLIs)
	if len(r.WorkerCLIs) != 0 {
		r.WorkerStatus = "worker online; qualified CLIs"
	}
}

// A null host_l3 records a deliberate No. An absent host_l3 still gets the first-run default.
type setupNodeFile struct {
	nodeagent.NodeConfig
	Host json.RawMessage `json:"host_l3,omitempty"`
}

func readSetupNodeFile(home string) (setupNodeFile, error) {
	var file setupNodeFile
	f, err := openPrivate(filepath.Join(home, nodeagent.NodeConfigName), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return file, nil
	}
	if err != nil {
		return file, err
	}
	defer f.Close()
	if err := json.NewDecoder(f).Decode(&file); err != nil {
		return file, err
	}
	if len(file.Host) != 0 && string(file.Host) != "null" {
		var spec nodeagent.HostL3Spec
		if err := json.Unmarshal(file.Host, &spec); err != nil {
			return file, err
		}
		file.Host, err = json.Marshal(spec)
	}
	return file, err
}

func saveJoinSettings(home string, settings nodeagent.NodeConfig) error {
	file, err := readSetupNodeFile(home)
	if err != nil {
		return err
	}
	return writeSetupNodeFile(home, settings, string(file.Host) == "null")
}

func writeSetupNodeFile(home string, settings nodeagent.NodeConfig, off bool) error {
	file := setupNodeFile{NodeConfig: settings}
	if settings.HostL3 != nil {
		var err error
		file.Host, err = json.Marshal(settings.HostL3)
		if err != nil {
			return err
		}
	} else if off {
		file.Host = json.RawMessage("null")
	}
	current, err := readSetupNodeFile(home)
	if err != nil {
		return err
	}
	// Compare decoded values so Enter does not reformat a hand-written file.
	previous, err := json.Marshal(current)
	if err != nil {
		return err
	}
	next, err := json.Marshal(file)
	if err != nil || bytes.Equal(previous, next) {
		return err
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateLine(filepath.Join(home, nodeagent.NodeConfigName), string(data))
}

// supervisorStart is what setup did to host the member's supervisor: the way to follow its start,
// or the problem that keeps it from running here.
type supervisorStart struct {
	viewer  *api.Client
	lease   domain.HostedL3Lease
	readErr error
	spec    *nodeagent.HostL3Spec
	problem hostProblem
	poll    time.Duration
}

// hostProblem is why the supervisor is not hosted here, with the one command that repairs it if there is one.
type hostProblem struct{ reason, command string }

func configureSetup(ctx context.Context, home string, profile remoteProfile, settings nodeagent.NodeConfig, opts setupOptions,
	noService bool, discovered []nodeagent.DiscoveredRuntime, discover runtimeDiscovery) (setupReport, supervisorStart, error) {
	fail := func(err error) (setupReport, supervisorStart, error) { return setupReport{}, supervisorStart{}, err }
	file, err := readSetupNodeFile(home)
	if err != nil {
		return fail(err)
	}
	if input, ok := opts.input.(*os.File); !ok || !setupTerminal(input) {
		opts.input = nil
	}
	off := string(file.Host) == "null"
	host, reserve, err := setupAnswers(opts, !off, settings.Runtimes)
	if err != nil {
		return fail(err)
	}
	if opts.switchTeam != nil {
		if err := opts.switchTeam(); err != nil {
			return fail(err)
		}
	}
	settings.Runtimes = slices.Clone(settings.Runtimes)
	for i := range settings.Runtimes {
		if reserve != nil || settings.Runtimes[i].Reserve == nil {
			value := defaultReserve
			if reserve != nil {
				value = *reserve
			}
			settings.Runtimes[i].Reserve = &value
		}
	}

	report := setupReport{Server: profile.Server, Member: profile.MemberID,
		HostQuestion: hostQuestion, MachineUsuallyOn: host, ReserveQuestion: reserveQuestion,
		Reserves: setupReserves(settings.Runtimes), ReserveDefault: defaultReserve, SetupCommand: homeCommand(home) + " setup"}
	if reserve != nil {
		report.ReserveDefault = *reserve
	}
	start := supervisorStart{poll: 250 * time.Millisecond}
	start.viewer, start.readErr = setupViewer(home)
	if start.readErr == nil {
		start.lease, start.readErr = setupL3Status(ctx, start.viewer)
	}
	start.problem, err = applySetupHost(ctx, home, profile, &settings, host, noService, start.lease, start.readErr, discovered, discover)
	if err != nil {
		return fail(err)
	}
	start.spec = settings.HostL3
	return report, start, nil
}

func setupL3Status(ctx context.Context, viewer *api.Client) (domain.HostedL3Lease, error) {
	ctx, cancel := context.WithTimeout(ctx, setupStatusTimeout)
	defer cancel()
	return viewer.L3Status(ctx)
}

func applySetupHost(ctx context.Context, home string, profile remoteProfile, settings *nodeagent.NodeConfig, host, noService bool,
	lease domain.HostedL3Lease, statusErr error, discovered []nodeagent.DiscoveredRuntime, discover runtimeDiscovery) (hostProblem, error) {
	spec := settings.HostL3
	existing := spec != nil
	switch {
	case spec != nil && spec.Member != profile.MemberID:
		return hostProblem{reason: "This home has a supervisor configured for another member."}, writeSetupNodeFile(home, *settings, false)
	case !host:
		if spec != nil && nodeOptionsSupported(true, false) == nil {
			if err := runNodeService(home, nodeServiceConfig{Action: "uninstall", HostL3: true}, io.Discard); err != nil {
				return hostProblem{"The hosted service could not be stopped. Check it with", homeCommand(home) + " node service status --host-l3"}, writeSetupNodeFile(home, *settings, false)
			}
		}
		settings.HostL3 = nil
		return hostProblem{reason: "You chose to open it in your own agent when needed."}, writeSetupNodeFile(home, *settings, true)
	}
	problem := hostProblem{reason: setupHostingReason(profile, lease, statusErr, noService)}
	if lease.Mode == domain.L3Manual {
		lease.Runtime = ""
	}
	if problem.reason == "" && spec == nil {
		choice := selectHostRuntime(ctx, settings.Runtimes, lease.Runtime, discovered, discover)
		_, tmuxErr := exec.LookPath("tmux")
		switch {
		case choice.runtime == "":
			reason := "No signed-in CLI that can host a supervisor was found"
			if len(choice.reasons) > 0 {
				reason += " (" + strings.Join(choice.reasons, "; ") + ")"
			}
			if cmd := hostCLIRepair(home, lease.Runtime); cmd != "" {
				problem = hostProblem{reason + ". Repair it with", cmd}
			} else {
				problem = hostProblem{reason: reason + "."}
			}
		case tmuxErr != nil:
			problem = tmuxProblem(home)
		default:
			dir, err := os.Getwd()
			if err != nil {
				return hostProblem{}, err
			}
			spec = &nodeagent.HostL3Spec{Member: profile.MemberID, Runtime: choice.runtime, Dir: dir}
			settings.HostL3 = spec
		}
	}
	if problem.reason == "" && lease.Runtime != "" && lease.Runtime != spec.Runtime {
		problem.reason = "The server selected a different supervisor CLI."
	}
	if problem.reason == "" {
		switch _, err := resolveExecutable(spec.Runtime); {
		case err != nil:
			if cmd := hostCLIRepair(home, spec.Runtime); cmd != "" {
				problem = hostProblem{"The configured supervisor CLI is missing. Repair it with", cmd}
			} else {
				problem = hostProblem{reason: "The configured supervisor CLI is missing."}
			}
		case existing && isHostCLI(spec.Runtime) && lease.NodeID != profile.NodeID:
			specs := append(slices.Clone(settings.Runtimes), nodeagent.RuntimeSpec{Name: spec.Runtime, Command: "teuet-runtime-" + spec.Runtime})
			if selectHostRuntime(ctx, specs, spec.Runtime, discovered, discover).runtime == "" {
				if cmd := hostCLIRepair(home, spec.Runtime); cmd != "" {
					problem = hostProblem{"The configured supervisor CLI did not pass the sign-in and runtime checks. Repair it with", cmd}
				} else {
					problem = hostProblem{reason: "The configured supervisor CLI did not pass the sign-in and runtime checks."}
				}
			}
		}
	}
	if err := writeSetupNodeFile(home, *settings, false); err != nil || problem.reason != "" {
		return problem, err
	}
	if err := runNodeService(home, nodeServiceConfig{Action: "ensure", HostL3: true}, io.Discard); err != nil {
		return hostProblem{"The hosted service could not start: " + truncateSkipReason(redactedError(err).Error()) + ". Try again with", homeCommand(home) + " node service install --host-l3"}, nil
	}
	return hostProblem{}, nil
}

type hostCLI struct{ name, install, login string }

// hostCLIs are the CLIs that can host a supervisor, in the order setup prefers them.
var hostCLIs = []hostCLI{
	{"claude", "curl -fsSL https://claude.ai/install.sh | bash", "claude auth login"},
	{"codex", "npm install -g @openai/codex", "codex login"},
	{"agy", "", "agy login"},
}

func isHostCLI(name string) bool {
	return slices.ContainsFunc(hostCLIs, func(c hostCLI) bool { return c.name == name })
}

func supervisorContextNote(spec *nodeagent.HostL3Spec) string {
	if spec != nil && filepath.Base(spec.Runtime) == "agy" && spec.ContextWindow <= 0 {
		return "agy does not report its context window; set host_l3.context_window in node.json for context percentage."
	}
	return ""
}

// hostCLIRepair installs the CLI if none is there, signs in and joins again, which declares it.
func hostCLIRepair(home, selected string) string {
	var repair string
	for _, cli := range hostCLIs {
		if selected != "" && selected != cli.name {
			continue
		}
		command := cli.login + " && " + homeCommand(home) + " join"
		if _, err := exec.LookPath(cli.name); err == nil {
			return command
		}
		if cli.install != "" {
			repair = cmp.Or(repair, cli.install+" && "+command)
		}
	}
	return repair
}

func tmuxProblem(home string) hostProblem {
	for _, manager := range []struct{ name, install string }{
		{"brew", "brew install tmux"}, {"apt-get", "sudo apt-get install -y tmux"}, {"dnf", "sudo dnf install -y tmux"},
		{"pacman", "sudo pacman -S --noconfirm tmux"}, {"zypper", "sudo zypper install -y tmux"}, {"apk", "sudo apk add tmux"},
	} {
		if _, err := exec.LookPath(manager.name); err == nil {
			return hostProblem{"tmux is missing. Repair it with", manager.install + " && " + homeCommand(home) + " setup"}
		}
	}
	return hostProblem{"tmux is missing. Install it with your package manager and run", homeCommand(home) + " setup"}
}

func setupHostingReason(profile remoteProfile, lease domain.HostedL3Lease, statusErr error, noService bool) string {
	switch {
	case statusErr != nil:
		return "The server's supervisor selection could not be verified."
	case lease.Mode == domain.L3Hosted && lease.NodeID != "" && lease.NodeID != profile.NodeID:
		return "The server already has a supervisor on another machine."
	case noService:
		return "Background services were skipped."
	case lease.Mode == domain.L3Manual && time.Now().Before(lease.ExpiresAt):
		return "The server selected a supervisor you open yourself."
	case lease.Mode == domain.L3Paused:
		return "The server has paused your supervisor."
	}
	if err := nodeOptionsSupported(true, false); err != nil {
		return err.Error()
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return "Hosted services are unavailable on this system."
	}
	if strings.ContainsAny(string(profile.MemberID), ".:") {
		return "This member name cannot be used for a hosted session."
	}
	return ""
}

type hostCLIChoice struct {
	runtime string
	reasons []string
}

func discoveredFailureReason(d nodeagent.DiscoveredRuntime) string {
	if err := d.ProbeResult.RuntimeError; err != nil && err.Class == plugin.ErrorAuth {
		return "not signed in"
	}
	if d.Spec.Command != "" {
		if _, err := resolveExecutable(d.Spec.Command); err != nil {
			return fmt.Sprintf("adapter %s not found on PATH", d.Spec.Command)
		}
	}
	return cmp.Or(truncateSkipReason(cmp.Or(d.ProbeResult.FailureReason, d.Error)), "qualification failed")
}

func selectHostRuntime(ctx context.Context, specs []nodeagent.RuntimeSpec, selected string, known []nodeagent.DiscoveredRuntime, discover runtimeDiscovery) hostCLIChoice {
	var reasons []string
	for _, cli := range hostCLIs {
		if selected != "" && selected != cli.name {
			continue
		}
		if _, err := exec.LookPath(cli.name); err != nil {
			reasons = append(reasons, cli.name+": not installed")
			continue
		}
		var matched []nodeagent.RuntimeSpec
		for _, spec := range specs {
			if domain.PoolVendor(domain.PoolSnapshot{Runtime: spec.Name, Vendor: spec.Vendor}) == cli.name {
				matched = append(matched, spec)
			}
		}
		if len(matched) == 0 {
			if i := slices.IndexFunc(known, func(d nodeagent.DiscoveredRuntime) bool {
				return domain.PoolVendor(domain.PoolSnapshot{Runtime: d.Spec.Name, Vendor: d.Spec.Vendor}) == cli.name
			}); i >= 0 {
				if known[i].Qualified && reservePercent(known[i].Spec) != 100 {
					return hostCLIChoice{runtime: cli.name}
				}
				reasons = append(reasons, cli.name+": "+discoveredFailureReason(known[i]))
				continue
			}
			if _, err := exec.LookPath("teuet-runtime-" + cli.name); err != nil {
				reasons = append(reasons, fmt.Sprintf("%s: adapter teuet-runtime-%s not found on PATH", cli.name, cli.name))
			} else {
				reasons = append(reasons, cli.name+": not declared")
			}
			continue
		}
		var reason string
		for _, spec := range matched {
			if i := slices.IndexFunc(known, func(d nodeagent.DiscoveredRuntime) bool { return d.Spec.Name == spec.Name }); i >= 0 {
				if known[i].Qualified && reservePercent(known[i].Spec) != 100 {
					return hostCLIChoice{runtime: cli.name}
				}
				if !known[i].Qualified {
					reason = cmp.Or(reason, discoveredFailureReason(known[i]))
					continue
				}
			}
			if discover == nil {
				reason = cmp.Or(reason, "not qualified")
				continue
			}
			// A fully reserved runtime skipped the login probe. Probe a copy for the supervisor.
			spec.Reserve = nil
			probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			found, err := discover(probeCtx, plugin.NewHost(), []nodeagent.RuntimeSpec{spec})
			cancel()
			if err == nil && len(found) == 1 && found[0].Qualified {
				return hostCLIChoice{runtime: cli.name}
			}
			if err == nil && len(found) == 1 {
				reason = cmp.Or(reason, discoveredFailureReason(found[0]))
			} else if err != nil {
				reason = cmp.Or(reason, truncateSkipReason(redactedError(err).Error()))
			}
		}
		reasons = append(reasons, cli.name+": "+cmp.Or(reason, "not qualified"))
	}
	return hostCLIChoice{reasons: reasons}
}

// finishSupervisor follows the start of the member's supervisor for at most wait and reports where it
// is. A first start takes longer than one status read: the host registers, waits for its lease and
// opens the CLI.
func (r *setupReport) finishSupervisor(ctx context.Context, home string, profile remoteProfile, start supervisorStart, wait time.Duration, progress func(string)) {
	command := homeCommand(home)
	const say = " and say one of these.\n" +
		"With an objective: “Tell me how far this project is and who is working on what, then suggest one thing I could take on.”\n" +
		"With no objective: “I want to ... Turn it into a goal with measurable results, then start.”"
	ctx, stop := context.WithTimeout(ctx, max(wait, setupStatusTimeout))
	defer stop()
	waiting := start.problem.reason == "" && start.spec != nil
	if start.spec != nil && start.spec.Member == profile.MemberID {
		r.SupervisorNote = supervisorContextNote(start.spec)
	}
	lease, readErr := start.lease, start.readErr
	began, told := time.Now(), time.Time{}
	for {
		if waiting {
			current, err := start.viewer.L3Status(ctx)
			if err == nil {
				lease, readErr = current, nil
			} else if ctx.Err() == nil {
				readErr = err
			}
		}
		if lease.Mode == domain.L3Hosted && lease.NodeID == profile.NodeID && lease.Problem == "" &&
			time.Now().Before(lease.ExpiresAt) && r.checkLocalSupervisor(ctx, home, profile, lease) {
			if !r.SupervisorNeedsInput {
				r.SupervisorReason = start.problem.reason
				r.FirstStep = "Open your supervisor's window" + say
				r.FirstCommand = r.SupervisorCommand
			}
			return
		}
		if !waiting || ctx.Err() != nil || lease.NodeID != "" && lease.NodeID != profile.NodeID || lease.Problem != "" {
			break
		}
		if time.Since(told) >= supervisorProgress {
			told = time.Now()
			progress(fmt.Sprintf("Starting your supervisor (%s) on this machine · %s", start.spec.Runtime, time.Since(began).Round(time.Second)))
		}
		select {
		case <-ctx.Done():
		case <-time.After(start.poll):
		}
	}
	if lease.Mode == domain.L3Hosted && lease.NodeID != "" && lease.NodeID != profile.NodeID && time.Now().Before(lease.ExpiresAt) {
		r.SupervisorStatus = "hosted on your machine " + nodeDisplayID(lease.NodeID)
		r.SupervisorNode, r.SupervisorCLI = lease.NodeID, lease.Runtime
		r.SupervisorReason = lease.Problem
		r.FirstStep = "Open your supervisor's window on that machine" + say
		return
	}
	r.SupervisorCLI = lease.Runtime
	if start.spec != nil && start.spec.Member == profile.MemberID {
		r.SupervisorCLI = start.spec.Runtime
	}
	r.SupervisorReason, r.SupervisorCommand = start.problem.reason, start.problem.command
	r.FirstStep = "To work with it now, open your own agent using the standalone steps in docs/L3.md. Tell it your goal after it reads the brief with"
	r.FirstCommand = command + " l3 brief"
	switch {
	case !r.MachineUsuallyOn:
		r.SupervisorStatus = "open in your own agent"
	case readErr != nil:
		r.SupervisorStatus = "unconfirmed"
		r.SupervisorReason = cmp.Or(r.SupervisorReason, "The server's answer about it could not be read.")
	case !waiting:
		r.SupervisorStatus = "not hosted on this machine"
		r.SupervisorReason = cmp.Or(r.SupervisorReason, lease.Problem)
	default:
		r.SupervisorStatus = "not up yet"
		r.SupervisorReason = cmp.Or(lease.Problem, "It is still starting.") + " Check its service with"
		r.SupervisorCommand = command + " node service status --host-l3"
		r.FirstStep = "When it is up, open your supervisor's window" + say
		r.FirstCommand = ""
	}
}

func (r *setupReport) checkLocalSupervisor(ctx context.Context, home string, profile remoteProfile, lease domain.HostedL3Lease) bool {
	live, attach, attention := nodeagent.InspectHostedL3(ctx, filepath.Join(home, stateName), profile.MemberID)
	if !live {
		return false
	}
	r.SupervisorStatus, r.SupervisorNode, r.SupervisorCLI = "hosted on this machine", lease.NodeID, lease.Runtime
	r.SupervisorCommand = attach
	r.SupervisorNeedsInput = attention
	if attention {
		r.SupervisorReason = "The CLI is waiting for you."
		r.FirstStep, r.FirstCommand = "First, open the session and answer the vendor prompt with", attach
		if attach == "" {
			r.FirstStep = "First, answer the vendor prompt in the CLI you opened."
		}
	}
	return true
}
