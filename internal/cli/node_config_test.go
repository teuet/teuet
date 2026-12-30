package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

const codexDeclaration = `{"name":"codex","command":"sh","args":["codex"],"pool_id":"alice-codex","tier_lines":{"low":10,"mid":20,"high":30,"strong":40},"models":[
	"basic",{"name":"advanced","efforts":[{"name":"high","score":40}],"tags":["review"],"cost":1.5}
]}`

const grokDeclaration = `{"name":"grok","command":"sh","args":["grok"],"pool_id":"alice-grok","models":[
	{"name":"fast","tier":"low","cost":0}
]}`

var errStartupComplete = errors.New("startup reached lease polling")

type configNodeClient struct {
	nodeagent.KernelClient
	probes []kernel.ReportProbeRequest
}

func (c *configNodeClient) RepositoryIDs(context.Context) ([]domain.ID, error) {
	return nil, nil
}

func (c *configNodeClient) SyncNodeDeclaration(context.Context, kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	return domain.Node{}, nil
}

func (c *configNodeClient) ReportProbe(_ context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	c.probes = append(c.probes, req)
	return domain.PoolSnapshot{}, nil
}

func (c *configNodeClient) PullLease(context.Context, kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	return kernel.PullLeaseResult{}, errStartupComplete
}

type configRuntime struct {
	stubPluginRT
	name string
}

type configHost struct {
	started []string
	fail    string
}

func (h *configHost) StartRuntime(_ context.Context, command string, args ...string) (plugin.Runtime, error) {
	h.started = append(h.started, strings.Join(append([]string{command}, args...), " "))
	return &configRuntime{name: args[0]}, nil
}

func (h *configHost) QualifyRuntime(_ context.Context, rt plugin.Runtime, _ plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	if rt.(*configRuntime).name == h.fail {
		return plugin.ProbeSuiteResult{FailureReason: "flag checks only"}, nil
	}
	return plugin.ProbeSuiteResult{Passed: true}, nil
}

func writeNodeConfig(t *testing.T, home, content string) {
	t.Helper()
	if err := writePrivateLine(filepath.Join(home, nodeagent.NodeConfigName), content); err != nil {
		t.Fatal(err)
	}
}

// nodeConfigFixture is alice's node at a team server, with content as its node.json.
func nodeConfigFixture(t *testing.T, content string) (string, nodeRunConfig) {
	t.Helper()
	home := t.TempDir()
	writeNodeConfig(t, home, content)
	token := filepath.Join(home, "node.token")
	if err := writePrivateLine(token, "fixture-token"); err != nil {
		t.Fatal(err)
	}
	return home, nodeRunConfig{NodeID: "alice-node", Target: targetOptions{"https://example.invalid", token}}
}

func configNodeDeps(host plugin.Host, client *configNodeClient) nodeRunDeps {
	deps := defaultNodeRunDeps()
	deps.newHost = func() plugin.Host { return host }
	deps.newClient = func(api.ClientConfig) (nodeagent.KernelClient, error) { return client, nil }
	return deps
}

func runConfigNode(t *testing.T, home string, cfg nodeRunConfig, deps nodeRunDeps) {
	t.Helper()
	cfg.Once = true
	if err := runNodeAgent(t.Context(), home, cfg, io.Discard, deps); !errors.Is(err, errStartupComplete) {
		t.Fatalf("node run did not reach lease polling: %v", err)
	}
}

func TestNodeRunLoadsDeclarationsFromConfig(t *testing.T) {
	home, cfg := nodeConfigFixture(t, "{}")
	want := []nodeagent.RuntimeSpec{
		{Name: "codex", Command: "sh", Args: []string{"codex"}, PoolID: "alice-codex",
			Models: []string{"basic", "advanced"}, ModelCapabilities: []domain.ModelCapability{
				{Name: "advanced", Tier: "strong", Efforts: []domain.EffortProfile{{Name: "high", Tier: domain.TierStrong}}, Tags: []string{"review"}, Cost: ptr(1.5)},
			}},
		{Name: "grok", Command: "sh", Args: []string{"grok"}, PoolID: "alice-grok",
			Models: []string{"fast"}, ModelCapabilities: []domain.ModelCapability{
				{Name: "fast", Tier: "low", Cost: ptr(0.0)},
			}},
	}
	for i, content := range []string{codexDeclaration + "," + grokDeclaration, grokDeclaration} {
		declarations := want[i:]
		writeNodeConfig(t, home, `{"runtimes":[`+content+`]}`)
		host, client := &configHost{}, &configNodeClient{}
		runConfigNode(t, home, cfg, configNodeDeps(host, client))
		if len(client.probes) != len(declarations) || len(host.started) != len(declarations) {
			t.Fatalf("started %v, reported %d pools, want %d", host.started, len(client.probes), len(declarations))
		}
		for i, want := range declarations {
			got := client.probes[i]
			if !got.OK || got.Runtime != want.Name || got.PoolID != want.PoolID ||
				!slices.Equal(got.Models, want.Models) || !reflect.DeepEqual(got.ModelCapabilities, want.ModelCapabilities) ||
				host.started[i] != want.Command+" "+strings.Join(want.Args, " ") {
				t.Fatalf("startup declaration = %+v, command %q, want %+v", got, host.started[i], want)
			}
		}
	}
}

func TestFailedOptionalQualificationKeepsHealthyPools(t *testing.T) {
	home, cfg := nodeConfigFixture(t, `{"isolate_user_config":true,"runtimes":[`+grokDeclaration+`,`+codexDeclaration+`]}`)
	host, client := &configHost{fail: "grok"}, &configNodeClient{}
	deps := configNodeDeps(host, client)
	runConfigNode(t, home, cfg, deps)
	if len(client.probes) != 2 || client.probes[0].PoolID != "alice-grok" || client.probes[0].OK ||
		client.probes[1].PoolID != "alice-codex" || !client.probes[1].OK {
		t.Errorf("pool reports = %+v, want grok unavailable and codex healthy", client.probes)
	}
	checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, deps)
	if err != nil {
		t.Fatal(err)
	}
	if check := findDoctorCheck(t, checks, "runtime grok"); check.OK || !strings.Contains(check.Detail, "flag checks only") {
		t.Errorf("grok doctor check = %+v, want qualification failure", check)
	}
	if check := findDoctorCheck(t, checks, "runtime codex"); !check.OK {
		t.Errorf("codex doctor check = %+v, want healthy", check)
	}
	if len(client.probes) != 2 {
		t.Fatal("doctor wrote pool reports")
	}
}

func TestDeployConfigExampleParses(t *testing.T) {
	deploy := readRepoFile(t, "docs/DEPLOY.md")
	_, configSection, _ := strings.Cut(deploy, "### Node configuration")
	_, rest, ok := strings.Cut(configSection, "```json\n")
	example, _, closed := strings.Cut(rest, "\n```")
	if !ok || !closed {
		t.Fatal("DEPLOY.md is missing a fenced JSON node config example")
	}
	example = strings.Replace(example, `"/path/to/checkout"`, strconv.Quote(t.TempDir()), 1)
	home, cfg := nodeConfigFixture(t, example)
	cfg, _, err := resolveNodeRunTarget(home, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Runtimes) < 2 {
		t.Fatalf("loaded %d runtime profiles from the example, want at least two", len(cfg.Runtimes))
	}
	for _, spec := range cfg.Runtimes {
		if spec.PoolID == "" || len(spec.ModelCapabilities) == 0 || spec.ModelCapabilities[0].Cost == nil {
			t.Errorf("example runtime %q must declare a pool and a model cost", spec.Name)
		}
	}
}

func TestNodeAcceptanceTarget(t *testing.T) {
	raw := `{"role":"reviewer","dossier_id":"example","intent_rev":1,"artifact_sha256":"` + strings.Repeat("a", 64) + `"}`
	cfg, err := parseNodeRunArgs([]string{"--once", "--accept-only", raw})
	if err != nil || cfg.Acceptance == nil || cfg.Acceptance.DossierID != "example" {
		t.Fatalf("missing acceptance target: %v", err)
	}
	for _, args := range [][]string{
		{"--accept-only", raw},
		{"--once", "--accept-only", raw, "--accept-only", raw},
		{"--once", "--accept-only", raw, "--host-l3"},
		{"--once", "--accept-only", "null"},
		{"--once", "--accept-only", strings.Replace(raw, "reviewer", "merge", 1)},
		{"--once", "--accept-only", strings.Replace(raw, `"intent_rev":1`, `"intent_rev":2,"intent_rev":1`, 1)},
		{"--once", "--accept-only", strings.Replace(raw, "artifact_sha256", "unknown", 1)},
	} {
		if _, err := parseNodeRunArgs(args); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
}

func TestNodeConfigReachesRunAndDoctor(t *testing.T) {
	deps := configNodeDeps(&configHost{}, &configNodeClient{})
	home, base := nodeConfigFixture(t, `{"resources":{"compile":3},"concurrency":4,"verifier_concurrency":2,"isolate_user_config":true,"runtimes":[`+codexDeclaration+`]}`)
	cfg, _, err := resolveNodeRunTarget(home, base)
	if err != nil || cfg.Concurrency != 4 || cfg.VerifierConcurrency != 2 || !cfg.IsolateUserConfig || len(cfg.Runtimes) != 1 {
		t.Fatalf("resolved = %+v, %v", cfg.NodeConfig, err)
	}
	checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: base}, deps)
	if err != nil || !findDoctorCheck(t, checks, "runtime codex").OK {
		t.Fatalf("doctor = %+v, %v", checks, err)
	}
	if got := findDoctorCheck(t, checks, "runs at once"); !got.OK || !strings.HasPrefix(got.Detail, "limit unknown") {
		t.Fatalf("doctor runs at once check = %+v", got)
	}

	writeNodeConfig(t, home, `{"unknown_field":1}`)
	if _, _, err := resolveNodeRunTarget(home, base); err == nil || !strings.Contains(err.Error(), "unknown_field") {
		t.Fatalf("node run with an invalid file: %v", err)
	}
	if _, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: base}, deps); err == nil || !strings.Contains(err.Error(), "unknown_field") {
		t.Fatalf("node doctor with an invalid file: %v", err)
	}
	writeNodeConfig(t, home, `{"resources":{"compile":0}}`)
	if _, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: base}, deps); err == nil || !strings.Contains(err.Error(), `resource "compile" must have a positive total`) {
		t.Fatalf("node doctor with invalid resources: %v", err)
	}
	if err := os.Remove(filepath.Join(home, nodeagent.NodeConfigName)); err != nil {
		t.Fatal(err)
	}
	if cfg, _, err := resolveNodeRunTarget(home, base); err != nil || cfg.Concurrency != 0 {
		t.Fatalf("without a file: %+v, %v", cfg.NodeConfig, err)
	}
}

// A host leaves work, runtimes and the dead-man watcher to the worker process that shares the file.
func TestHostProcessTakesNoWorkerSettings(t *testing.T) {
	home, cfg := nodeConfigFixture(t, `{"concurrency":4,"repo_roots":{"repo":`+strconv.Quote(t.TempDir())+`},"deadman_notifier":"notify","host_l3":{"member":"alice","runtime":"claude"},"runtimes":[`+codexDeclaration+`]}`)
	if worker, _, err := resolveNodeRunTarget(home, cfg); err != nil || worker.HostL3 != nil || worker.Concurrency != 4 {
		t.Fatalf("worker config = %+v, %v", worker.NodeConfig, err)
	}
	cfg.Hosting = true
	if runtime.GOOS == "windows" {
		if _, _, err := resolveNodeRunTarget(home, cfg); err == nil || !strings.Contains(err.Error(), "hosted supervisor does not run on Windows") {
			t.Fatalf("host on Windows: %v", err)
		}
		return
	}
	if _, _, err := resolveNodeRunTarget(t.TempDir(), cfg); err == nil || !strings.Contains(err.Error(), "host_l3") {
		t.Fatalf("host without a declared session: %v", err)
	}
	cfg, _, err := resolveNodeRunTarget(home, cfg)
	if err != nil || cfg.HostL3 == nil || cfg.Concurrency != 0 || len(cfg.Runtimes)+len(cfg.RepoRoots) != 0 || cfg.DeadmanNotifier != "" {
		t.Fatalf("host config = %+v, %v", cfg.NodeConfig, err)
	}
}

// The settings of a node live in node.json, so none of the old flags is accepted.
func TestRemovedNodeFlagsAreRefused(t *testing.T) {
	for _, flag := range []string{"runtime", "repo", "concurrency", "verifier-concurrency", "upgrade-policy", "isolate-user-config",
		"deadman-notifier", "drain-timeout", "worktree-dir", "server", "token-file"} {
		for _, sub := range []string{"run", "doctor", "upgrade"} {
			var stderr strings.Builder
			if code := Run(t.Context(), []string{"--home", t.TempDir(), "node", sub, "--" + flag, "1"}, nil, io.Discard, &stderr); code != 2 ||
				!strings.Contains(stderr.String(), "--"+flag) {
				t.Errorf("node %s --%s = %d, %s", sub, flag, code, &stderr)
			}
		}
	}
}

func TestNodeRunNamesAnotherWorker(t *testing.T) {
	home, cfg := nodeConfigFixture(t, "{}")
	lock, err := lockNodeWorker(home, cfg.NodeID, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // A duplicate is rejected locally, even when the ledger cannot be reached.
	var output bytes.Buffer
	args := []string{"--home", home, "--server", cfg.Target.server, "--token-file", cfg.Target.tokenFile,
		"node", "run", "--node", string(cfg.NodeID)}
	if code := Run(ctx, args, nil, &output, &output); code == 0 ||
		!strings.Contains(output.String(), "another node is already running for this home") ||
		!strings.Contains(output.String(), "node service status") {
		t.Fatalf("second node run = %d: %s", code, &output)
	}

	t.Setenv(workerHandoverEnv, "1")
	successor, err := lockStartingNodeWorker(home, cfg.NodeID)
	if err != nil {
		t.Fatalf("upgrade successor could not take over: %v", err)
	}
	defer successor.Close()
	lock.Close()

	output.Reset()
	if code := Run(ctx, args, nil, &output, &output); code == 0 ||
		!strings.Contains(output.String(), "another node is already running for this home") {
		t.Fatalf("node run after handover = %d: %s", code, &output)
	}
}

func TestNodeHostLockRejectsSecondStartAndSurvivesCrash(t *testing.T) {
	const homeEnv = "TEUET_TEST_HOST_LOCK_HOME"
	if home := os.Getenv(homeEnv); home != "" {
		lock, err := lockNodeHost(home, "alice")
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		fmt.Fprintln(os.Stdout, "ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}

	home, cfg := nodeConfigFixture(t, `{"host_l3":{"member":"alice","runtime":"alpha"}}`)
	cfg.Hosting = true
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNodeHostLockRejectsSecondStartAndSurvivesCrash$")
	child.Env = append(os.Environ(), homeEnv+"="+home)
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("first process did not acquire the host lock: %q, %v", line, err)
	}

	want := fmt.Sprintf("teuet process PID %d", child.Process.Pid)
	if runtime.GOOS == "windows" {
		// The lock is also usable by the Windows build.
		lock, err := lockNodeHost(home, "alice")
		if lock != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("duplicate lock: %v", err)
		}
	} else {
		deps := defaultNodeRunDeps()
		deps.newClient = func(api.ClientConfig) (nodeagent.KernelClient, error) {
			t.Fatal("duplicate host reached the ledger client")
			return nil, nil
		}
		err := runNodeAgent(t.Context(), home, cfg, io.Discard, deps)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("second host: %v", err)
		}
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	lock, err := lockNodeHost(home, "alice")
	if err != nil {
		t.Fatalf("lock left by dead process blocked the next start: %v", err)
	}
	lock.Close()
}
