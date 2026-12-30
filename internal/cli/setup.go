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
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

const (
	hostQuestion       = "Is this machine on most of the time?"
	reserveQuestion    = "How much of each CLI's quota stays unused by the team?"
	defaultReserve     = 20.0
	setupStatusTimeout = 5 * time.Second
)

type setupOptions struct {
	host    *bool
	reserve *float64
	input   io.Reader
	prompts io.Writer
}

func setupFlags(p *options) func() setupOptions {
	host := optional(p, "host-l3", "yes or no: is this machine on most of the time?", parseSetupHost)
	reserve := optional(p, "reserve", "percentage of each CLI's quota kept unused by the team (0–100)", parseSetupReserve)
	return func() setupOptions { return setupOptions{host: *host, reserve: *reserve} }
}

func parseSetupHost(raw string) (bool, error) {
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
		settings, err := readNodeConfig(home)
		if err != nil {
			return err
		}
		report, err := configureSetup(c.ctx, home, profile, settings, cfg, false, nil, c.discover)
		if err != nil {
			return err
		}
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
			answer, err := parseSetupHost(in.Text())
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

type setupReport struct {
	HostQuestion         string         `json:"host_question"`
	MachineUsuallyOn     bool           `json:"machine_usually_on"`
	ReserveQuestion      string         `json:"reserve_question"`
	Reserves             []setupReserve `json:"reserves"`
	ReserveDefault       float64        `json:"reserve_default_percent"`
	SetupCommand         string         `json:"setup_command"`
	WorkerCLIs           []string       `json:"worker_clis"`
	WorkerStatus         string         `json:"worker_status"`
	Server               string         `json:"server"`
	ServerRole           string         `json:"server_role"`
	SupervisorCLI        string         `json:"supervisor_cli,omitempty"`
	SupervisorNode       domain.ID      `json:"supervisor_node,omitempty"`
	SupervisorStatus     string         `json:"supervisor_status"`
	SupervisorReason     string         `json:"supervisor_reason,omitempty"`
	SupervisorNeedsInput bool           `json:"supervisor_needs_input"`
	SupervisorCommand    string         `json:"supervisor_command,omitempty"`
	FirstStep            string         `json:"first_step"`
	FirstCommand         string         `json:"first_command,omitempty"`
}

func (r setupReport) text() string {
	workers := r.WorkerStatus
	if len(r.WorkerCLIs) != 0 {
		workers += " (" + strings.Join(r.WorkerCLIs, ", ") + ")"
	}
	supervisor := r.SupervisorStatus
	if r.SupervisorCLI != "" {
		supervisor += " (" + r.SupervisorCLI + ")"
	}
	if r.SupervisorReason != "" {
		supervisor += ". " + r.SupervisorReason
	}
	command := func(s string) string {
		if s == "" {
			return ""
		}
		return " `" + s + "`"
	}
	attach := r.SupervisorCommand
	if attach == r.FirstCommand {
		attach = ""
	}
	return fmt.Sprintf("%s %s\n%s %s\nChange these answers with%s\n"+
		"This machine — writers and reviewers (L1), coordinators (L2): %s\n"+
		"Server %s — %s\nYour supervisor (L3): %s%s\n%s%s\n",
		r.HostQuestion, pick(r.MachineUsuallyOn, "yes", "no"), r.ReserveQuestion,
		formatSetupReserves(r.Reserves, r.ReserveDefault), command(r.SetupCommand),
		workers, r.Server, r.ServerRole, supervisor, command(attach), r.FirstStep, command(r.FirstCommand))
}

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
	if !slices.ContainsFunc(*view.Nodes.Value, func(n domain.NodeStatus) bool { return n.ID == profile.NodeID && n.Healthy }) {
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

func configureSetup(ctx context.Context, home string, profile remoteProfile, settings nodeagent.NodeConfig, opts setupOptions,
	noService bool, discovered []nodeagent.DiscoveredRuntime, discover runtimeDiscovery) (setupReport, error) {
	file, err := readSetupNodeFile(home)
	if err != nil {
		return setupReport{}, err
	}
	if input, ok := opts.input.(*os.File); !ok || !setupTerminal(input) {
		opts.input = nil
	}
	off := string(file.Host) == "null"
	host, reserve, err := setupAnswers(opts, !off, settings.Runtimes)
	if err != nil {
		return setupReport{}, err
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

	command := "teuet --home " + quoteJoinHome(home)
	report := setupReport{HostQuestion: hostQuestion, MachineUsuallyOn: host, ReserveQuestion: reserveQuestion,
		Reserves: setupReserves(settings.Runtimes), ReserveDefault: defaultReserve, SetupCommand: command + " setup",
		Server: profile.Server, ServerRole: "records decisions, queues work, and keeps the team ledger"}
	if reserve != nil {
		report.ReserveDefault = *reserve
	}
	viewer, err := setupViewer(home)
	var lease domain.HostedL3Lease
	if err == nil {
		lease, err = setupL3Status(ctx, viewer)
	}
	problem, err := applySetupHost(ctx, home, profile, &settings, host, noService, lease, err, discovered, discover)
	if err != nil {
		return report, err
	}
	report.finishSupervisor(ctx, home, profile, viewer, lease, settings.HostL3, problem)
	return report, nil
}

func setupL3Status(ctx context.Context, viewer *api.Client) (domain.HostedL3Lease, error) {
	ctx, cancel := context.WithTimeout(ctx, setupStatusTimeout)
	defer cancel()
	return viewer.L3Status(ctx)
}

func applySetupHost(ctx context.Context, home string, profile remoteProfile, settings *nodeagent.NodeConfig, host, noService bool,
	lease domain.HostedL3Lease, statusErr error, discovered []nodeagent.DiscoveredRuntime, discover runtimeDiscovery) (string, error) {
	spec := settings.HostL3
	existing := spec != nil
	switch {
	case spec != nil && spec.Member != profile.MemberID:
		return "This home has a supervisor configured for another member.", writeSetupNodeFile(home, *settings, false)
	case !host:
		if spec != nil && nodeOptionsSupported(true, false) == nil {
			if err := runNodeService(home, nodeServiceConfig{Action: "uninstall", HostL3: true}, io.Discard); err != nil {
				return "The hosted service could not be stopped. Check the service before switching.", writeSetupNodeFile(home, *settings, false)
			}
		}
		settings.HostL3 = nil
		return "You chose to open it in your own agent when needed.", writeSetupNodeFile(home, *settings, true)
	}
	reason := setupHostingReason(profile, lease, statusErr, noService)
	if lease.Mode == domain.L3Manual {
		lease.Runtime = ""
	}
	if reason == "" && spec == nil {
		vendor := setupHostRuntime(ctx, settings.Runtimes, lease.Runtime, discovered, discover)
		_, tmuxErr := exec.LookPath("tmux")
		switch {
		case vendor == "":
			reason = "No signed-in CLI that can host a supervisor was found."
		case tmuxErr != nil:
			reason = "Install tmux to host an interactive supervisor here."
		default:
			dir, err := os.Getwd()
			if err != nil {
				return "", err
			}
			spec = &nodeagent.HostL3Spec{Member: profile.MemberID, Runtime: vendor, Dir: dir}
			settings.HostL3 = spec
		}
	}
	if reason == "" && lease.Runtime != "" && lease.Runtime != spec.Runtime {
		reason = "The server selected a different supervisor CLI."
	}
	if reason == "" {
		switch _, err := resolveExecutable(spec.Runtime); {
		case err != nil:
			reason = "The configured supervisor CLI is missing."
		case existing && (spec.Runtime == "claude" || spec.Runtime == "codex") && lease.NodeID != profile.NodeID:
			specs := append(slices.Clone(settings.Runtimes), nodeagent.RuntimeSpec{Name: spec.Runtime, Command: "teuet-runtime-" + spec.Runtime})
			if setupHostRuntime(ctx, specs, spec.Runtime, discovered, discover) == "" {
				reason = "The configured supervisor CLI did not pass the sign-in and runtime checks."
			}
		}
	}
	if err := writeSetupNodeFile(home, *settings, false); err != nil || reason != "" {
		return reason, err
	}
	if err := runNodeService(home, nodeServiceConfig{Action: "ensure", HostL3: true}, io.Discard); err != nil {
		return "The hosted service could not start. " + truncateSkipReason(redactedError(err).Error()), nil
	}
	return "", nil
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

func setupHostRuntime(ctx context.Context, specs []nodeagent.RuntimeSpec, selected string, known []nodeagent.DiscoveredRuntime, discover runtimeDiscovery) string {
	for _, spec := range specs {
		vendor := domain.PoolVendor(domain.PoolSnapshot{Runtime: spec.Name, Vendor: spec.Vendor})
		if (vendor != "claude" && vendor != "codex") || (selected != "" && selected != vendor) {
			continue
		}
		if _, err := exec.LookPath(vendor); err != nil {
			continue
		}
		if slices.ContainsFunc(known, func(d nodeagent.DiscoveredRuntime) bool {
			return d.Spec.Name == spec.Name && d.Qualified && reservePercent(d.Spec) != 100
		}) {
			return vendor
		}
		// A fully reserved runtime skipped the login probe. Probe a copy for the supervisor.
		spec.Reserve = nil
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		found, err := discover(probeCtx, plugin.NewHost(), []nodeagent.RuntimeSpec{spec})
		cancel()
		if err == nil && len(found) == 1 && found[0].Qualified {
			return vendor
		}
	}
	return ""
}

func (r *setupReport) finishSupervisor(ctx context.Context, home string, profile remoteProfile, viewer *api.Client,
	lease domain.HostedL3Lease, spec *nodeagent.HostL3Spec, reason string) {
	command := "teuet --home " + quoteJoinHome(home)
	r.FirstStep = "First, tell your supervisor your goal."
	check, stop := context.WithTimeout(ctx, setupStatusTimeout)
	defer stop()
	waiting := reason == "" && spec != nil
	for check.Err() == nil {
		if lease.Mode == domain.L3Hosted && lease.NodeID == profile.NodeID && lease.Problem == "" &&
			time.Now().Before(lease.ExpiresAt) && r.checkLocalSupervisor(check, home, profile, lease) {
			if !r.SupervisorNeedsInput {
				r.SupervisorReason = reason
				r.FirstCommand = supervisorSayCommand(command, profile.MemberID)
			}
			return
		}
		if !waiting || lease.NodeID != "" && lease.NodeID != profile.NodeID || lease.Problem != "" {
			break
		}
		select {
		case <-check.Done():
		case <-time.After(250 * time.Millisecond):
			if current, err := viewer.L3Status(check); err == nil {
				lease = current
			}
		}
	}
	reason = cmp.Or(reason, lease.Problem, "A local supervisor session could not be verified.")
	if lease.Mode == domain.L3Hosted && lease.NodeID != "" && lease.NodeID != profile.NodeID && time.Now().Before(lease.ExpiresAt) {
		r.SupervisorStatus = "server reports hosting on machine " + nodeDisplayID(lease.NodeID)
		r.SupervisorNode, r.SupervisorCLI = lease.NodeID, lease.Runtime
		r.SupervisorReason = lease.Problem
		r.FirstCommand = supervisorSayCommand(command, profile.MemberID)
		return
	}
	r.SupervisorStatus, r.SupervisorReason = "local hosting unconfirmed", reason
	if !r.MachineUsuallyOn {
		r.SupervisorStatus = "open in your own agent"
	}
	if spec != nil && spec.Member == profile.MemberID {
		r.SupervisorCLI = spec.Runtime
	} else {
		r.SupervisorCLI = lease.Runtime
	}
	r.FirstStep = "Open your own agent using the standalone steps in docs/L3.md. Tell it your goal after it reads the brief with"
	r.FirstCommand = command + " l3 brief"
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

func supervisorSayCommand(command string, member domain.ID) string {
	return command + " say --to " + quoteJoinHome(string(member)) + " " + quoteJoinHome("My goal is ...")
}
