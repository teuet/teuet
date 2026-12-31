package cli

import (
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
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

// unixSocketPathLimit is the length of sockaddr_un.sun_path on Linux (SPEC §9.4):
// 108 bytes including the trailing NUL. socketHeadroom reserves room for the
// longest filename teuet places under a node's temp directory.
const (
	unixSocketPathLimit = 108
	socketHeadroom      = 40
	minFreeRepoDisk     = 5 << 30 // 5 GiB
)

// doctorCheck is one `teuet node doctor` line (SPEC §9.3): a joining node reports what
// will break before it takes work, never blocking on its own result.
type doctorCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail,omitempty"`
	Hint    string `json:"hint,omitempty"`
	Warning bool   `json:"warning,omitempty"`
}

func (c doctorCheck) line() string {
	status := "fail"
	if c.OK {
		status = "ok"
	}
	if c.Warning {
		status = "warn"
	}
	line := fmt.Sprintf("%-20s %-4s", c.Name, status)
	if c.Detail != "" {
		line += " " + c.Detail
	}
	if c.Hint != "" {
		line += " — fix: " + c.Hint
	}
	return line
}

// nodeDoctorChecks runs every environment check a joining node needs before it is trusted
// with work (SPEC §9.3): runtime adapters, acceptance-probe tools, the Unix socket path
// budget, each mapped repository, and server reachability. The caller supplies the result
// of checking the server version and fetching the registered repositories.
func nodeDoctorChecks(ctx context.Context, cfg nodeRunConfig, registered []domain.ID, regErr error) []doctorCheck {
	var checks []doctorCheck
	for _, spec := range cfg.Runtimes {
		checks = append(checks, checkRuntime(spec))
	}
	checks = append(checks, platformToolChecks(ctx, cfg)...)
	if check, missing := checkGitIdentity(ctx, cfg.RepoRoots); missing {
		checks = append(checks, check)
	}
	// go is only required when a bound repo is itself a Go module (acceptance probes run
	// `go build`/`go vet`/`go test` there); a non-Go team binding non-Go repos must not be
	// told to stop over a tool their repos never need.
	if anyGoModuleRepo(cfg.RepoRoots) {
		checks = append(checks, checkGoTool())
	}
	checks = append(checks, checkTmpdir())
	for _, id := range slices.Sorted(maps.Keys(cfg.RepoRoots)) {
		checks = append(checks, checkRepoRoot(ctx, id, cfg.RepoRoots[id], registered, regErr))
	}
	checks = append(checks, checkServerReachable(regErr))
	return checks
}

// checkRuntime checks PATH, the pool and the models for the environment report shared by join, run, and doctor.
func checkRuntime(spec nodeagent.RuntimeSpec) doctorCheck {
	name := "runtime " + spec.Name
	vendor := domain.PoolVendor(domain.PoolSnapshot{Runtime: spec.Name, Vendor: spec.Vendor})
	path, err := resolveExecutable(spec.Command)
	if err != nil {
		return doctorCheck{Name: name, Detail: fmt.Sprintf("%s (vendor %s)", spec.Command, vendor),
			Hint: fmt.Sprintf("put %q on PATH or fix the runtime declaration; node run will still start with the other runtimes and retry this one in the background (at the pool circuit's retry time, else with backoff)", spec.Command)}
	}
	check := doctorCheck{Name: name, OK: true, Detail: fmt.Sprintf("%s (vendor %s)", path, vendor)}
	var lines []string
	if spec.PoolID == "" {
		lines = append(lines, `"pool_id": "<a name no other node uses>"`)
	}
	if len(spec.Models) == 0 {
		lines = append(lines, `"models": ["<model name>"]`)
	}
	if len(lines) > 0 {
		check.OK = false
		check.Hint = fmt.Sprintf("it gets no work yet; set %s for runtime %q in %s",
			strings.Join(lines, " and "), spec.Name, nodeagent.NodeConfigName)
	}
	return check
}

func checkPathTool(name string) doctorCheck {
	resolve := exec.LookPath
	if name == "sh" {
		resolve = func(string) (string, error) { return plugin.ShellPath() }
	}
	path, err := resolve(name)
	if errors.Is(err, plugin.ErrShellUnsupported) {
		return doctorCheck{Name: "tool " + name, Hint: err.Error()}
	}
	if err != nil {
		return doctorCheck{Name: "tool " + name, Hint: fmt.Sprintf("install %s and add it to PATH; acceptance probes inherit this process's PATH", name)}
	}
	return doctorCheck{Name: "tool " + name, OK: true, Detail: path}
}

const gitIdentityHint = `Git user.name and user.email are not set; run ` + "`" + `git config --global user.name "..."` + "`" + ` and ` + "`" + `git config --global user.email "..."` + "`."

func checkGitIdentity(ctx context.Context, roots map[domain.ID]string) (doctorCheck, bool) {
	if _, err := exec.LookPath("git"); err != nil {
		return doctorCheck{}, false
	}
	if gitIdentityConfigured(ctx, roots) {
		return doctorCheck{}, false
	}
	return doctorCheck{Name: "git identity", Hint: gitIdentityHint}, true
}

func gitIdentityConfigured(ctx context.Context, roots map[domain.ID]string) bool {
	var localRoots []string
	for _, id := range slices.Sorted(maps.Keys(roots)) {
		root := roots[id]
		if root == "" {
			continue
		}
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			localRoots = append(localRoots, root)
		}
	}
	if len(localRoots) == 0 {
		return merge.HasConfiguredGitIdentity(ctx, "")
	}
	for _, root := range localRoots {
		if !merge.HasConfiguredGitIdentity(ctx, root) {
			return false
		}
	}
	return true
}

// anyGoModuleRepo reports whether any root in repo_roots is itself a Go module (has a
// top-level go.mod); only then do acceptance probes need `go` on PATH.
func anyGoModuleRepo(roots map[domain.ID]string) bool {
	for _, root := range roots {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); root != "" && err == nil {
			return true
		}
	}
	return false
}

// checkGoTool reports go's version in addition to resolving it, since acceptance probes
// (`go build`, `go vet`, `go test`) fail with an uninformative exit 127 when go is missing.
func checkGoTool() doctorCheck {
	path, err := exec.LookPath("go")
	if err != nil {
		return doctorCheck{Name: "tool go", Hint: "install Go and add it to PATH; acceptance probes run `go build`/`go vet`/`go test`"}
	}
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		return doctorCheck{Name: "tool go", Detail: path, Hint: "`go version` failed; reinstall Go"}
	}
	return doctorCheck{Name: "tool go", OK: true, Detail: strings.TrimSpace(string(out))}
}

// checkTmpdir rejects an environment whose temp directory is too long to hold the Unix
// sockets teuet creates under it (SPEC §9.3): sockaddr_un.sun_path is 108 bytes on Linux,
// so a long TMPDIR fails every such test inconclusively instead of with a clear cause.
func checkTmpdir() doctorCheck {
	dir := os.TempDir()
	if tempPathTooLong(dir) {
		return doctorCheck{Name: "tmpdir", Detail: fmt.Sprintf("%s (path %d bytes)", dir, len(dir)),
			Hint: "set TMPDIR (or the default temp dir) to a short path; AF_UNIX socket paths are capped at 108 bytes"}
	}
	free, err := freeDiskBytes(dir)
	if err != nil {
		return doctorCheck{Name: "tmpdir", Detail: dir, Hint: "cannot read free disk space for this path"}
	}
	return doctorCheck{Name: "tmpdir", OK: true, Detail: fmt.Sprintf("%s (%.1f GiB free)", dir, float64(free)/(1<<30))}
}

// checkRepoRoot verifies a repo_roots entry is actually usable: a real git work tree with an
// origin remote, registered under this repository ID, with room for a run's worktree and CAS
// objects. It only needs local state and the registered list already fetched for every repo,
// not a dedicated round trip per repo.
func checkRepoRoot(ctx context.Context, id domain.ID, root string, registered []domain.ID, regErr error) doctorCheck {
	name := "repo " + string(id)
	if root == "" && (regErr != nil || slices.Contains(registered, id)) {
		return doctorCheck{Name: name, OK: true, Detail: "external place, no checkout"}
	}
	if info, err := os.Stat(root); root != "" && (err != nil || !info.IsDir()) {
		return doctorCheck{Name: name, Detail: root, Hint: "the repo_roots path must be an existing directory"}
	}
	if out, err := merge.RunGit(ctx, root, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(string(out)) != "true" {
		return doctorCheck{Name: name, Detail: root, Hint: "the repo_roots path must be a git work tree (git clone or git worktree add it)"}
	}
	// A missing origin remote is a warning, not a failure: plenty of bound repos are
	// local-only or push through a different remote name, and a joining node still works
	// without one.
	originNote := ""
	if out, err := merge.RunGit(ctx, root, "remote", "get-url", "origin"); err != nil || strings.TrimSpace(string(out)) == "" {
		originNote = "; no origin remote (add one with `git remote add origin <url>` if this repo pushes there)"
	}
	if regErr == nil && !slices.Contains(registered, id) {
		return doctorCheck{Name: name, Detail: root, Hint: "run `teuet repo add` for this ID, or fix the repository ID in repo_roots"}
	}
	free, err := freeDiskBytes(root)
	check := checkFreeDisk(name, root, free, err)
	check.Detail += originNote
	return check
}

func checkFreeDisk(name, path string, free uint64, err error) doctorCheck {
	if err != nil {
		return doctorCheck{Name: name, Detail: path, Hint: "cannot read free disk space for this path"}
	}
	check := doctorCheck{Name: name, OK: free >= minFreeRepoDisk, Detail: fmt.Sprintf("%s (%.1f GiB free)", path, float64(free)/(1<<30))}
	if !check.OK {
		check.Hint = "free at least 5 GiB on this filesystem for worktrees and CAS objects"
	}
	return check
}

// checkWorkingCopies looks at the disk the working copies are on, which a link can name. Little
// space is a warning: the node still takes work.
func checkWorkingCopies(dir string, freeDisk func(string) (uint64, error)) doctorCheck {
	const name = "working copies"
	root, err := nodeagent.WorktreeRoot(dir)
	if err != nil {
		return doctorCheck{Name: name, Detail: "the node takes no work: " + err.Error(),
			Hint: "mount the disk, or make the directory the link names and give this account full access to it"}
	}
	free, err := freeDisk(root)
	check := checkFreeDisk(name, root, free, err)
	check.Warning, check.OK = !check.OK, true
	return check
}

func checkServerReachable(regErr error) doctorCheck {
	if errors.Is(regErr, api.ErrViewContractMismatch) {
		return doctorCheck{Name: "server", Detail: redactedError(regErr).Error()}
	}
	if regErr != nil {
		return doctorCheck{Name: "server", Hint: fmt.Sprintf("check --server/--token-file and that the L0 server is running: %s", redactedError(regErr))}
	}
	return doctorCheck{Name: "server", OK: true, Detail: "reachable"}
}

// checkRunLimit repeats what the running agent last reported to limit it. Doctor decides nothing
// itself: it does not know the active runs or the readings of the pools.
func checkRunLimit(node *domain.NodeStatus) doctorCheck {
	check := doctorCheck{Name: "runs at once", OK: true}
	switch {
	case node == nil:
		check.Detail = "limit unknown: cannot read this node's status; supply a viewer token with --viewer-token-file"
	case !node.Healthy || node.RunLimit == "":
		check.Detail = "limit unknown: no running agent reports it"
	default:
		check.Detail = "limited by " + node.RunLimit
	}
	return check
}

func checkServerNotifier(ctx context.Context, client nodeagent.KernelClient) (doctorCheck, bool) {
	statusClient, ok := client.(interface {
		NotifierStatus(context.Context) (domain.NotifierStatus, error)
	})
	if !ok {
		return doctorCheck{
			Name:    "notifier",
			OK:      true,
			Warning: true,
			Detail:  "notifier status unavailable from this client",
		}, true
	}
	status, err := statusClient.NotifierStatus(ctx)
	if err != nil {
		return doctorCheck{
			Name:    "notifier",
			OK:      true,
			Warning: true,
			Detail:  fmt.Sprintf("notifier status unavailable: %s", redactedError(err)),
		}, true
	}
	if status.Configured {
		return doctorCheck{}, false
	}
	return doctorCheck{
		Name:    "notifier",
		OK:      true,
		Warning: true,
		Detail:  "no notify command is set up; questions and reports are then seen only on the page and by the supervisor (set --notifier on teuet watch/serve to change this)",
	}, true
}

// checkOutageReport says whether this machine tells anybody that the server is gone (SPEC §8.2).
func checkOutageReport(command string) doctorCheck {
	check := doctorCheck{Name: "server outage", OK: true}
	if command == "" {
		check.Warning = true
		check.Detail = "no notify command is set on this machine, so it tells nobody when the server stops, cannot send messages or misses its daily digest"
		check.Hint = fmt.Sprintf(`on one machine other than the server's, set "deadman_notifier": "/path/to/command" in %s and restart the node`, nodeagent.NodeConfigName)
		return check
	}
	path, err := resolveExecutable(command)
	if err != nil {
		return doctorCheck{Name: check.Name, Detail: fmt.Sprintf("cannot run %q, so nobody is told when the server stops", command),
			Hint: "set deadman_notifier in " + nodeagent.NodeConfigName + " to an executable command and restart the node"}
	}
	check.Detail = "reported once with " + path
	return check
}

// logDoctorWarnings runs the same checks `teuet node doctor` reports and logs one
// line per warning or failed check, without blocking `node run` (SPEC §9.3): a joining machine
// should see its environment traps, not be refused work over them.
func logDoctorWarnings(ctx context.Context, cfg nodeRunConfig, registered []domain.ID, regErr error, stderr io.Writer) {
	for _, check := range nodeDoctorChecks(ctx, cfg, registered, regErr) {
		if !check.OK || check.Warning {
			fmt.Fprintf(stderr, "teuet node doctor: %s\n", check.line())
		}
	}
}

type nodeDoctorConfig struct {
	nodeRunConfig
	viewerTokenFile string
	discovered      []nodeagent.DiscoveredRuntime
}

func parseNodeDoctorArgs(args []string) (nodeDoctorConfig, outputMode, error) {
	p := newOperatorOptions("node doctor")
	nodeID := p.String("node", "", "registered node ID (defaults to the joined node)")
	viewerToken := p.String("viewer-token-file", "", "viewer token for checking quota sharing (defaults to the joined human token)")
	err := p.parse(args)
	return nodeDoctorConfig{nodeRunConfig: nodeRunConfig{NodeID: domain.ID(strings.TrimSpace(*nodeID))}, viewerTokenFile: strings.TrimSpace(*viewerToken)}, p.outputMode(), err
}

type nodeDoctorReport struct {
	OK     bool          `json:"ok"`
	Checks []doctorCheck `json:"checks"`
}

// runNodeDoctor resolves cfg exactly as `node run` would (joined profile defaults, token
// loading) and runs every check against that resolved environment.
func runNodeDoctor(ctx context.Context, home string, options nodeDoctorConfig, deps nodeRunDeps) ([]doctorCheck, error) {
	cfg, target, err := resolveNodeRunTarget(home, options.nodeRunConfig)
	if err != nil {
		return nil, err
	}
	client, err := deps.newClient(target.ClientConfig)
	if err != nil {
		return nil, err
	}
	registered, regErr := client.RepositoryIDs(ctx)
	if regErr == nil {
		if cfg.RepoRoots, err = resolveRepoRoots(cfg.RepoRoots, registered); err != nil {
			return nil, err
		}
	}
	checks := append(nodeDoctorChecks(ctx, cfg, registered, regErr), checkOutageReport(cfg.DeadmanNotifier))
	machine := nodeagent.CurrentMachine()
	for _, pressure := range []struct{ name, unavailable string }{
		{"memory pressure", machine.MemoryPressureUnavailable},
		{"CPU pressure", machine.CPUPressureUnavailable},
	} {
		if pressure.unavailable != "" {
			checks = append(checks, doctorCheck{Name: pressure.name, OK: true, Warning: true, Detail: pressure.unavailable})
		}
	}
	checks = append(checks, platformWriteChecks(home, cfg)...)
	if regErr == nil {
		if note, ok := checkServerNotifier(ctx, client); ok {
			checks = append(checks, note)
		}
	}
	gitIdentityMissing := slices.ContainsFunc(checks, func(c doctorCheck) bool {
		return c.Name == "git identity" && !c.OK
	})
	discovered := slices.Clone(options.discovered)
	// The environment report starts with runtime checks, in declaration order.
	if gitIdentityMissing {
		for i := range cfg.Runtimes {
			if checks[i].OK {
				checks[i].OK = false
				checks[i].Detail += " — qualification skipped because Git identity is missing"
			}
		}
	} else if len(cfg.Runtimes) > 0 {
		host := deps.newHost()
		for i, spec := range cfg.Runtimes {
			if checks[i].OK {
				var entry nodeagent.DiscoveredRuntime
				checks[i], entry = checkRuntimeQualification(ctx, host, spec, checks[i])
				discovered = append(discovered, entry)
			}
		}
	}
	checks = append(checks, doctorSupervisorCheck(ctx, home, cfg, discovered))
	for _, spec := range cfg.Runtimes {
		checks = append(checks, modelTierChecks(spec, deps.clock.Now())...)
	}
	var viewer *api.Client
	var node *domain.NodeStatus
	var targetVersion string
	if regErr == nil {
		if viewerTarget, err := resolveTarget(home, targetOptions{server: target.BaseURL, tokenFile: options.viewerTokenFile}, domain.PrincipalHuman); err == nil && (viewerTarget.UnixSocket != "" || viewerTarget.Token != "") {
			viewer, _ = api.NewClient(viewerTarget.ClientConfig)
		}
		node, targetVersion = readNodeStatus(ctx, viewer, cfg.NodeID)
	}
	if check, warn := checkNodeVersion(Version, targetVersion); warn {
		checks = append(checks, check)
	}
	checks = append(checks, checkRunLimit(node))
	if regErr == nil && !cfg.IsolateUserConfig && len(cfg.Runtimes) > 0 {
		checks = append(checks, doctorInstructionChecks(ctx, cfg, node, deps.newHost)...)
	}
	checks = append(checks, doctorLearnedRoutingCheck(ctx, viewer))
	worktrees := filepath.Join(home, worktreeDir)
	if _, err := os.Lstat(worktrees); err == nil {
		checks = append(checks, checkWorkingCopies(worktrees, freeDiskBytes))
	}
	report := nodeagent.InspectRoots(worktrees, filepath.Join(home, stateName, "runs"), filepath.Join(home, casName))
	for path, size := range report.Bytes {
		checks = append(checks, doctorCheck{Name: "root bytes", OK: true, Detail: fmt.Sprintf("%s: %d bytes", path, size)})
	}
	for _, process := range report.Processes {
		checks = append(checks, doctorCheck{Name: "root process", OK: true, Detail: fmt.Sprintf("pid %d: %s", process.PID, process.Path)})
	}
	if report.Unavailable != "" {
		checks = append(checks, doctorCheck{Name: "root scan", OK: true, Detail: report.Unavailable})
	}
	return checks, nil
}

func doctorSupervisorCheck(ctx context.Context, home string, cfg nodeRunConfig, discovered []nodeagent.DiscoveredRuntime) doctorCheck {
	check := doctorCheck{Name: "supervisor", OK: true}
	// Worker resolution strips host_l3. Read the saved choice before considering candidates.
	if cfg.HostL3 == nil {
		file, err := readSetupNodeFile(home)
		if err == nil && len(file.Host) > 0 {
			err = json.Unmarshal(file.Host, &cfg.HostL3)
		}
		if err != nil {
			return doctorCheck{Name: check.Name, Detail: redactedError(err).Error()}
		}
		if len(file.Host) > 0 && cfg.HostL3 == nil {
			check.Detail = "disabled (host_l3 is null; open in your own agent when needed)"
			return check
		}
	}
	if cfg.HostL3 != nil {
		check.Detail = cfg.HostL3.Runtime
		if _, err := resolveExecutable(cfg.HostL3.Runtime); err != nil {
			check.Warning = true
			check.Detail = fmt.Sprintf("%s (not found on PATH)", cfg.HostL3.Runtime)
			check.Hint = hostCLIRepair(home, cfg.HostL3.Runtime)
			return check
		}
		if note := supervisorContextNote(cfg.HostL3); note != "" {
			check.Detail += "; " + note
		}
		return check
	}
	choice := selectHostRuntime(ctx, cfg.Runtimes, "", discovered, nil)
	if choice.runtime != "" {
		check.Detail = fmt.Sprintf("not configured; %s can host a supervisor", choice.runtime)
		check.Hint = homeCommand(home) + " setup"
		return check
	}
	check.Warning = true
	check.Detail = "none usable (" + strings.Join(choice.reasons, "; ") + ")"
	check.Hint = hostCLIRepair(home, "")
	return check
}

func checkRuntimeQualification(ctx context.Context, host plugin.Host, spec nodeagent.RuntimeSpec, check doctorCheck) (doctorCheck, nodeagent.DiscoveredRuntime) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	results, err := nodeagent.DiscoverRuntimes(ctx, host, []nodeagent.RuntimeSpec{spec})
	var entry nodeagent.DiscoveredRuntime
	if len(results) > 0 {
		entry = results[0]
	} else {
		entry = nodeagent.DiscoveredRuntime{Spec: spec}
		if err != nil {
			entry.Error = err.Error()
		}
	}
	switch {
	case err != nil:
		check.Detail = redactedError(err).Error()
	case !results[0].Qualified:
		check.Detail = redactedError(errors.New(results[0].Error)).Error()
	default:
		return check, entry
	}
	check.OK = false
	check.Hint = "fix the runtime qualification failure; node run can still use healthy pools"
	return check, entry
}

func doctorLearnedRoutingCheck(ctx context.Context, viewer *api.Client) doctorCheck {
	check := doctorCheck{Name: "learned routing", OK: true, Detail: "state unavailable"}
	if viewer == nil {
		return check
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	view, err := viewer.EvolutionView(ctx)
	if err != nil {
		return check
	}
	check.Detail = learnedRoutingDetail(view)
	return check
}

func checkNodeVersion(running, target string) (doctorCheck, bool) {
	cmd := domain.NodeUpgradeCommand(running, target)
	if cmd == "" {
		return doctorCheck{}, false
	}
	detail := nodeVersionText(domain.NodeStatus{Version: running, UpgradeCommand: cmd})
	return doctorCheck{Name: "version", OK: true, Warning: true, Detail: detail}, true
}

// readNodeStatus reads the node and advertised release from the Fleet view, which takes a viewer
// token. It returns nil and "" if that fails.
func readNodeStatus(ctx context.Context, viewer *api.Client, id domain.ID) (*domain.NodeStatus, string) {
	if viewer == nil {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	view, err := viewer.NowAll(ctx)
	if err != nil {
		return nil, ""
	}
	if view.Nodes.Value != nil {
		nodes := *view.Nodes.Value
		if i := slices.IndexFunc(nodes, func(node domain.NodeStatus) bool { return node.ID == id }); i >= 0 {
			return &nodes[i], view.TargetVersion
		}
	}
	return nil, view.TargetVersion
}

func doctorInstructionChecks(ctx context.Context, cfg nodeRunConfig, node *domain.NodeStatus, newHost func() plugin.Host) []doctorCheck {
	if node == nil {
		return []doctorCheck{{Name: "personal config", OK: true, Warning: true,
			Detail: "quota sharing unavailable; supply a viewer token with --viewer-token-file"}}
	}
	quota := node.QuotaSharing
	if quota != domain.QuotaTeamPool {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	host := newHost()
	var checks []doctorCheck
	for _, spec := range cfg.Runtimes {
		rt, err := host.StartRuntime(ctx, spec.Command, spec.Args...)
		if err != nil {
			checks = append(checks, doctorCheck{Name: "personal config " + spec.Name, OK: true, Warning: true,
				Detail: "could not inspect adapter configuration; consider isolate_user_config in node.json"})
			continue
		}
		hs := rt.Handshake()
		_ = rt.Close()
		if warning := nodeagent.InstructionSurfaceWarning(quota, hs.InstructionSurfaceDigest); warning != "" {
			if len(hs.InstructionSurfaceFiles) > 0 {
				warning += " (files: " + strings.Join(hs.InstructionSurfaceFiles, ", ") + ")"
			}
			checks = append(checks, doctorCheck{Name: "personal config " + spec.Name, OK: true, Warning: true, Detail: warning})
		}
	}
	return checks
}

func writeDoctorOutput(stdout io.Writer, checks []doctorCheck, jsonOut bool) error {
	ok := true
	for _, check := range checks {
		ok = ok && check.OK
	}
	if jsonOut {
		if err := writeJSON(stdout, nodeDoctorReport{OK: ok, Checks: checks}); err != nil {
			return err
		}
	} else {
		for _, check := range checks {
			if _, err := fmt.Fprintln(stdout, check.line()); err != nil {
				return err
			}
		}
	}
	if !ok {
		return errors.New("one or more node doctor checks failed")
	}
	return nil
}
