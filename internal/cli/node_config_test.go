package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

func (c *configNodeClient) SyncNodeRuntimes(context.Context, kernel.SyncNodeRuntimesRequest) (domain.Node, error) {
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

func nodeConfigFixture(t *testing.T, content string) (string, []string) {
	t.Helper()
	home := t.TempDir()
	if content != "" {
		if err := os.WriteFile(filepath.Join(home, "node.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	token := filepath.Join(home, "node.token")
	if err := writePrivateLine(token, "fixture-token"); err != nil {
		t.Fatal(err)
	}
	return home, []string{"--node", "alice-node", "--server", "https://example.invalid", "--token-file", token}
}

func configNodeDeps(host plugin.Host, client *configNodeClient) nodeRunDeps {
	deps := defaultNodeRunDeps()
	deps.newHost = func() plugin.Host { return host }
	deps.newClient = func(api.ClientConfig) (nodeagent.KernelClient, error) { return client, nil }
	return deps
}

func runConfigNode(t *testing.T, home string, args []string, deps nodeRunDeps) {
	t.Helper()
	cfg, err := parseNodeRunArgs(append(slices.Clone(args), "--once"))
	if err != nil {
		t.Fatal(err)
	}
	if err := runNodeAgent(t.Context(), home, cfg, io.Discard, deps); !errors.Is(err, errStartupComplete) {
		t.Fatalf("node run did not reach lease polling: %v", err)
	}
}

func TestNodeRunLoadsDeclarationsFromConfig(t *testing.T) {
	home, args := nodeConfigFixture(t, `{"runtimes":[`+codexDeclaration+","+grokDeclaration+`]}`)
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
	for _, declarations := range [][]nodeagent.RuntimeSpec{want, want, want[1:]} {
		host, client := &configHost{}, &configNodeClient{}
		runArgs := slices.Clone(args)
		if len(declarations) == 1 {
			runArgs = append(runArgs, "--runtime", grokDeclaration)
		}
		runConfigNode(t, home, runArgs, configNodeDeps(host, client))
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
	home, args := nodeConfigFixture(t, "")
	args = append(args, "--runtime", grokDeclaration, "--runtime", codexDeclaration)
	host, client := &configHost{fail: "grok"}, &configNodeClient{}
	deps := configNodeDeps(host, client)
	runConfigNode(t, home, args, deps)
	if len(client.probes) != 2 || client.probes[0].PoolID != "alice-grok" || client.probes[0].OK ||
		client.probes[1].PoolID != "alice-codex" || !client.probes[1].OK {
		t.Errorf("pool reports = %+v, want grok unavailable and codex healthy", client.probes)
	}
	cfg, _, err := parseNodeDoctorArgs(append(args, "--isolate-user-config"))
	if err != nil {
		t.Fatal(err)
	}
	checks, err := runNodeDoctor(t.Context(), home, cfg, deps)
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

func TestSetupConfigExampleParses(t *testing.T) {
	setup := readRepoFile(t, "docs/SETUP.md")
	_, configSection, _ := strings.Cut(setup, "`node.json`")
	_, rest, ok := strings.Cut(configSection, "```json\n")
	example, _, closed := strings.Cut(rest, "\n```")
	if !ok || !closed {
		t.Fatal("SETUP.md is missing a fenced JSON node config example")
	}
	home, args := nodeConfigFixture(t, example)
	cfg, err := parseNodeRunArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err = resolveNodeRunTarget(home, cfg)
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
		{"--once", "--accept-only", raw, "--host-l3", `{"member":"alice","runtime":"fake"}`},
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

func TestNodeRunVerifierConcurrency(t *testing.T) {
	cfg, err := parseNodeRunArgs([]string{"--concurrency", "4", "--verifier-concurrency", "2"})
	if err != nil || cfg.VerifierConcurrency != 2 {
		t.Fatalf("set value: cfg.VerifierConcurrency=%d, err=%v; want 2, nil", cfg.VerifierConcurrency, err)
	}
	def, err := parseNodeRunArgs(nil)
	if err != nil || def.VerifierConcurrency != 0 {
		t.Fatalf("default: cfg.VerifierConcurrency=%d, err=%v; want 0, nil", def.VerifierConcurrency, err)
	}
	for _, args := range [][]string{
		{"--verifier-concurrency", "-1"},
		{"--concurrency", "2", "--verifier-concurrency", "3"},
		{"--verifier-concurrency", "2"},
	} {
		if _, err := parseNodeRunArgs(args); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
}

func TestNodeRunConfigPrecedence(t *testing.T) {
	fileContent := `{"concurrency":4,"verifier_concurrency":2,"runtimes":[` + codexDeclaration + `,` + grokDeclaration + `]}`

	t.Run("file values apply when flags omitted", func(t *testing.T) {
		home, args := nodeConfigFixture(t, fileContent)
		cfg, err := parseNodeRunArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _, err = resolveNodeRunTarget(home, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Concurrency != 4 || cfg.VerifierConcurrency != 2 || len(cfg.Runtimes) != 2 {
			t.Fatalf("resolved = (%d, %d, %d runtimes), want (4, 2, 2)", cfg.Concurrency, cfg.VerifierConcurrency, len(cfg.Runtimes))
		}
		if cfg.RuntimesFixed || cfg.ConcurrencyFixed || cfg.VerifierConcurrencyFixed {
			t.Fatalf("fixed flags should be false when omitted: %+v", cfg)
		}
	})

	t.Run("flags win over file and stay fixed", func(t *testing.T) {
		home, baseArgs := nodeConfigFixture(t, fileContent)
		args := append(slices.Clone(baseArgs), "--runtime", grokDeclaration, "--concurrency", "3", "--verifier-concurrency", "1")
		cfg, err := parseNodeRunArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _, err = resolveNodeRunTarget(home, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Concurrency != 3 || cfg.VerifierConcurrency != 1 || len(cfg.Runtimes) != 1 || cfg.Runtimes[0].Name != "grok" {
			t.Fatalf("resolved = (%d, %d, %+v), want (3, 1, [grok])", cfg.Concurrency, cfg.VerifierConcurrency, cfg.Runtimes)
		}
		if !cfg.RuntimesFixed || !cfg.ConcurrencyFixed || !cfg.VerifierConcurrencyFixed {
			t.Fatalf("fixed flags should be true when passed: %+v", cfg)
		}
	})

	t.Run("partial flag keeps other file fields", func(t *testing.T) {
		home, baseArgs := nodeConfigFixture(t, fileContent)
		args := append(slices.Clone(baseArgs), "--concurrency", "5")
		cfg, err := parseNodeRunArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _, err = resolveNodeRunTarget(home, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Concurrency != 5 || cfg.VerifierConcurrency != 2 || len(cfg.Runtimes) != 2 {
			t.Fatalf("resolved = (%d, %d, %d runtimes), want (5, 2, 2)", cfg.Concurrency, cfg.VerifierConcurrency, len(cfg.Runtimes))
		}
		if !cfg.ConcurrencyFixed || cfg.VerifierConcurrencyFixed || cfg.RuntimesFixed {
			t.Fatalf("unexpected fixed flags: conc=%t vconc=%t rt=%t", cfg.ConcurrencyFixed, cfg.VerifierConcurrencyFixed, cfg.RuntimesFixed)
		}
	})

	t.Run("invalid file fields and flag conflict refused by run and doctor", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			extra   []string
		}{
			{"unknown field", `{"unknown_field":1,"runtimes":[` + grokDeclaration + `]}`, nil},
			{"zero concurrency without host-l3", `{"concurrency":0}`, nil},
			{"verifier above file concurrency", `{"concurrency":2,"verifier_concurrency":3}`, nil},
			{"verifier above flag concurrency", `{"concurrency":4,"verifier_concurrency":3}`, []string{"--concurrency", "2"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home, baseArgs := nodeConfigFixture(t, tc.content)
				args := append(slices.Clone(baseArgs), tc.extra...)
				cfg, err := parseNodeRunArgs(args)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := resolveNodeRunTarget(home, cfg); err == nil {
					t.Fatalf("node run accepted invalid config %s", tc.content)
				}
				docCfg, _, err := parseNodeDoctorArgs(args)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := runNodeDoctor(t.Context(), home, docCfg, configNodeDeps(&configHost{}, &configNodeClient{})); err == nil {
					t.Fatalf("node doctor accepted invalid config %s", tc.content)
				}
			})
		}
	})

	t.Run("node doctor accepts valid file with concurrency", func(t *testing.T) {
		home, args := nodeConfigFixture(t, fileContent)
		docCfg, _, err := parseNodeDoctorArgs(append(slices.Clone(args), "--isolate-user-config"))
		if err != nil {
			t.Fatal(err)
		}
		checks, err := runNodeDoctor(t.Context(), home, docCfg, configNodeDeps(&configHost{}, &configNodeClient{}))
		if err != nil {
			t.Fatalf("runNodeDoctor = %v", err)
		}
		if check := findDoctorCheck(t, checks, "runtime codex"); !check.OK {
			t.Fatalf("codex check = %+v, want ok", check)
		}
	})
}
