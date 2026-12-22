package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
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
// budget, each mapped repository, and server reachability. registered and regErr come from
// one shared authenticated GET (nodeagent.KernelClient.RepositoryIDs) so reachability and
// per-repo registration share a single round trip; the caller already made that call.
func nodeDoctorChecks(cfg nodeRunConfig, registered []domain.ID, regErr error) []doctorCheck {
	var checks []doctorCheck
	for _, spec := range cfg.Runtimes {
		checks = append(checks, checkRuntime(spec))
	}
	checks = append(checks, checkPathTool("sh"), checkPathTool("git"))
	// go is only required when a bound repo is itself a Go module (acceptance probes run
	// `go build`/`go vet`/`go test` there); a non-Go team binding non-Go repos must not be
	// told to stop over a tool their repos never need.
	if anyGoModuleRepo(cfg.RepoRoots) {
		checks = append(checks, checkGoTool())
	}
	checks = append(checks, checkTmpdir())
	for _, id := range slices.Sorted(maps.Keys(cfg.RepoRoots)) {
		checks = append(checks, checkRepoRoot(id, cfg.RepoRoots[id], registered, regErr))
	}
	checks = append(checks, checkServerReachable(regErr))
	if cfg.HostL3 != nil && cfg.Concurrency > 0 {
		checks = append(checks, doctorCheck{
			Name: "hosted L3", OK: true, Warning: true,
			Detail: "replacing the supervisor drains workers",
			Hint:   "run the host as its own process with --concurrency 0",
		})
	}
	return checks
}

// checkRuntime checks PATH for the environment report shared by join, run, and doctor.
func checkRuntime(spec nodeagent.RuntimeSpec) doctorCheck {
	name := "runtime " + spec.Name
	path, err := resolveExecutable(spec.Command)
	if err != nil {
		return doctorCheck{Name: name, Detail: spec.Command,
			Hint: fmt.Sprintf("put %q on PATH or fix the runtime declaration; node run will still start with the other runtimes and retry this one in the background (at the pool circuit's retry time, else with backoff)", spec.Command)}
	}
	return doctorCheck{Name: name, OK: true, Detail: path}
}

// resolveExecutable reports the resolved path of cmd if it both resolves (via PATH when
// it is a bare name) and is executable, matching what os/exec will actually run.
func resolveExecutable(cmd string) (string, error) {
	if !strings.Contains(cmd, string(os.PathSeparator)) {
		return exec.LookPath(cmd)
	}
	info, err := os.Stat(cmd)
	if err != nil {
		return "", err
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", cmd)
	}
	return cmd, nil
}

func checkPathTool(name string) doctorCheck {
	path, err := exec.LookPath(name)
	if err != nil {
		return doctorCheck{Name: "tool " + name, Hint: fmt.Sprintf("install %s and add it to PATH; acceptance probes inherit this process's PATH", name)}
	}
	return doctorCheck{Name: "tool " + name, OK: true, Detail: path}
}

// anyGoModuleRepo reports whether any bound --repo root is itself a Go module (has a
// top-level go.mod); only then do acceptance probes need `go` on PATH.
func anyGoModuleRepo(roots map[domain.ID]string) bool {
	for _, root := range roots {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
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
	if len(dir)+socketHeadroom >= unixSocketPathLimit {
		return doctorCheck{Name: "tmpdir", Detail: fmt.Sprintf("%s (path %d bytes)", dir, len(dir)),
			Hint: "set TMPDIR (or the default temp dir) to a short path; AF_UNIX socket paths are capped at 108 bytes"}
	}
	free, err := freeDiskBytes(dir)
	if err != nil {
		return doctorCheck{Name: "tmpdir", Detail: dir, Hint: "cannot read free disk space for this path"}
	}
	return doctorCheck{Name: "tmpdir", OK: true, Detail: fmt.Sprintf("%s (%.1f GiB free)", dir, float64(free)/(1<<30))}
}

// checkRepoRoot verifies a --repo mapping is actually usable: a real git work tree with an
// origin remote, registered under this repository ID, with room for a run's worktree and CAS
// objects. It only needs local state and the registered list already fetched for every repo,
// not a dedicated round trip per repo.
func checkRepoRoot(id domain.ID, root string, registered []domain.ID, regErr error) doctorCheck {
	name := "repo " + string(id)
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return doctorCheck{Name: name, Detail: root, Hint: "the --repo path must be an existing directory"}
	}
	if out, err := exec.Command("git", "-C", root, "rev-parse", "--is-inside-work-tree").Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		return doctorCheck{Name: name, Detail: root, Hint: "the --repo path must be a git work tree (git clone or git worktree add it)"}
	}
	// A missing origin remote is a warning, not a failure: plenty of bound repos are
	// local-only or push through a different remote name, and a joining node still works
	// without one.
	originNote := ""
	if out, err := exec.Command("git", "-C", root, "remote", "get-url", "origin").Output(); err != nil || strings.TrimSpace(string(out)) == "" {
		originNote = "; no origin remote (add one with `git remote add origin <url>` if this repo pushes there)"
	}
	if regErr == nil && !slices.Contains(registered, id) {
		return doctorCheck{Name: name, Detail: root, Hint: "run `teuet repo add` for this ID, or fix --repo's repository ID"}
	}
	free, err := freeDiskBytes(root)
	switch {
	case err != nil:
		return doctorCheck{Name: name, Detail: root, Hint: "cannot read free disk space for this path"}
	case free < minFreeRepoDisk:
		return doctorCheck{Name: name, Detail: fmt.Sprintf("%s (%.1f GiB free)%s", root, float64(free)/(1<<30), originNote),
			Hint: "free at least 5 GiB on this filesystem for worktrees and CAS objects"}
	default:
		return doctorCheck{Name: name, OK: true, Detail: fmt.Sprintf("%s (%.1f GiB free)%s", root, float64(free)/(1<<30), originNote)}
	}
}

func freeDiskBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

func checkServerReachable(regErr error) doctorCheck {
	if regErr != nil {
		return doctorCheck{Name: "server", Hint: fmt.Sprintf("check --server/--token-file and that the L0 server is running: %s", redactedError(regErr))}
	}
	return doctorCheck{Name: "server", OK: true, Detail: "reachable"}
}

// logDoctorWarnings runs the same checks `teuet node doctor` reports and logs one
// line per warning or failed check, without blocking `node run` (SPEC §9.3): a joining machine
// should see its environment traps, not be refused work over them.
func logDoctorWarnings(cfg nodeRunConfig, registered []domain.ID, regErr error, stderr io.Writer) {
	for _, check := range nodeDoctorChecks(cfg, registered, regErr) {
		if !check.OK || check.Warning {
			fmt.Fprintf(stderr, "teuet node doctor: %s\n", check.line())
		}
	}
}

type nodeDoctorConfig struct {
	nodeRunConfig
	viewerTokenFile string
}

func parseNodeDoctorArgs(args []string) (nodeDoctorConfig, outputMode, error) {
	p := newOperatorOptions("node doctor")
	nodeID := p.String("node", "", "registered node ID (defaults to the joined node)")
	server := p.String("server", "", "remote team server URL")
	tokenFile := p.String("token-file", "", "path to 0600 node token file (defaults to <home>/nodes/<node>.token or TEUET_NODE_TOKEN)")
	isolate := p.Bool("isolate-user-config", false, "check the node as if run with project-only runtime settings")
	concurrency := p.Int("concurrency", 1, "worker slots used by node run")
	verifierConcurrency := p.Int("verifier-concurrency", 0, "verifier slots used by node run (0 uses default; must be between 0 and --concurrency)")
	hostL3 := optional(p, "host-l3", "hosted supervisor JSON used by node run", parseHostL3Spec)
	viewerToken := p.String("viewer-token-file", "", "viewer token for checking quota sharing (defaults to the joined human token)")
	runtimes := repeated(p, "runtime", "runtime adapter as JSON or name=command (repeatable); overrides runtimes in the node home config", parseRuntimeSpec)
	repos := repeated(p, "repo", "repository mapping as repo_id=/abs/path (repeatable); defaults to the joined node's repo roots", parseRepoMapping)
	if err := p.parse(args); err != nil {
		return nodeDoctorConfig{}, outputAuto, err
	}
	if *concurrency < 0 || (*concurrency == 0 && *hostL3 == nil) {
		return nodeDoctorConfig{}, outputAuto, errors.New("--concurrency must be at least 1 (or 0 with --host-l3)")
	}
	if *verifierConcurrency < 0 || *verifierConcurrency > *concurrency {
		return nodeDoctorConfig{}, outputAuto, errors.New("--verifier-concurrency must be between 0 and --concurrency")
	}
	var runtimesFixed, concurrencyFixed, verifierConcurrencyFixed bool
	p.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "runtime":
			runtimesFixed = true
		case "concurrency":
			concurrencyFixed = true
		case "verifier-concurrency":
			verifierConcurrencyFixed = true
		}
	})
	repoRoots := make(map[domain.ID]string, len(*repos))
	for _, m := range *repos {
		repoRoots[m.repoID] = m.root
	}
	return nodeDoctorConfig{viewerTokenFile: strings.TrimSpace(*viewerToken), nodeRunConfig: nodeRunConfig{
		IsolateUserConfig:        *isolate,
		Concurrency:              *concurrency,
		VerifierConcurrency:      *verifierConcurrency,
		RuntimesFixed:            runtimesFixed,
		ConcurrencyFixed:         concurrencyFixed,
		VerifierConcurrencyFixed: verifierConcurrencyFixed,
		HostL3:                   *hostL3,
		NodeID:                   domain.ID(strings.TrimSpace(*nodeID)),
		Target:                   targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)},
		Runtimes:                 *runtimes,
		RepoRoots:                repoRoots,
	}}, p.outputMode(), nil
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
	checks := nodeDoctorChecks(cfg, registered, regErr)
	if len(cfg.Runtimes) > 0 {
		host := deps.newHost()
		// The environment report starts with runtime checks, in declaration order.
		for i, spec := range cfg.Runtimes {
			if checks[i].OK {
				checks[i] = checkRuntimeQualification(ctx, host, spec, checks[i])
			}
		}
	}
	for _, spec := range cfg.Runtimes {
		checks = append(checks, modelTierChecks(spec, deps.clock.Now())...)
	}
	if regErr == nil && !cfg.IsolateUserConfig && len(cfg.Runtimes) > 0 {
		checks = append(checks, doctorInstructionChecks(ctx, home, cfg, target, options.viewerTokenFile, deps.newHost)...)
	}
	report := nodeagent.InspectRoots(cmp.Or(cfg.WorktreeDir, filepath.Join(home, worktreeDir)), filepath.Join(home, stateName, "runs"), filepath.Join(home, casName))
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

func checkRuntimeQualification(ctx context.Context, host plugin.Host, spec nodeagent.RuntimeSpec, check doctorCheck) doctorCheck {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	results, err := nodeagent.DiscoverRuntimes(ctx, host, []nodeagent.RuntimeSpec{spec})
	switch {
	case err != nil:
		check.Detail = redactedError(err).Error()
	case !results[0].Qualified:
		check.Detail = redactedError(errors.New(results[0].Error)).Error()
	default:
		return check
	}
	check.OK = false
	check.Hint = "fix the runtime qualification failure; node run can still use healthy pools"
	return check
}

func doctorInstructionChecks(ctx context.Context, home string, cfg nodeRunConfig, target clientTarget, viewerTokenFile string, newHost func() plugin.Host) []doctorCheck {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unavailable := doctorCheck{Name: "personal config", OK: true, Warning: true,
		Detail: "quota sharing unavailable; supply a viewer token with --viewer-token-file"}
	viewerTarget, err := resolveTarget(home, targetOptions{server: target.BaseURL, tokenFile: viewerTokenFile}, domain.PrincipalHuman)
	if err != nil {
		return []doctorCheck{unavailable}
	}
	viewer, err := api.NewClient(viewerTarget.ClientConfig)
	if err != nil {
		return []doctorCheck{unavailable}
	}
	view, err := viewer.NowAll(ctx)
	if err != nil || view.Nodes.Value == nil {
		return []doctorCheck{unavailable}
	}
	i := slices.IndexFunc(*view.Nodes.Value, func(node domain.NodeStatus) bool { return node.ID == cfg.NodeID })
	if i < 0 {
		return []doctorCheck{unavailable}
	}
	quota := (*view.Nodes.Value)[i].QuotaSharing
	if quota != domain.QuotaTeamPool {
		return nil
	}

	host := newHost()
	var checks []doctorCheck
	for _, spec := range cfg.Runtimes {
		rt, err := host.StartRuntime(ctx, spec.Command, spec.Args...)
		if err != nil {
			checks = append(checks, doctorCheck{Name: "personal config " + spec.Name, OK: true, Warning: true,
				Detail: "could not inspect adapter configuration; consider --isolate-user-config"})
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
