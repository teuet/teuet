package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

const codexDeclaration = `{"name":"codex","command":"sh","args":["codex"],"pool_id":"alice-codex","models":[
	"basic",{"name":"advanced","tier":"strong","efforts":["high"],"tags":["review"],"cost":1.5}
]}`

const grokDeclaration = `{"name":"grok","command":"sh","args":["grok"],"pool_id":"alice-grok","models":[
	{"name":"fast","tier":"low","cost":0}
]}`

var errStartupComplete = errors.New("startup reached lease polling")

type configNodeClient struct {
	nodeagent.KernelClient
	probes         []kernel.ReportProbeRequest
	approved       []domain.DeclarationChange
	declarationsAt *time.Time
}

func (c *configNodeClient) RepositoryIDs(context.Context) ([]domain.ID, error) {
	return nil, nil
}

func (c *configNodeClient) SyncNodeRuntimes(context.Context, kernel.SyncNodeRuntimesRequest) (domain.Node, error) {
	return domain.Node{}, nil
}

func (c *configNodeClient) ReportProbe(_ context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	c.probes = append(c.probes, req)
	var changes []domain.DeclarationChange
	for _, change := range c.approved {
		if req.PoolID == change.PoolID {
			changes = append(changes, change)
		}
	}
	return domain.PoolSnapshot{ApprovedDeclarations: changes, DeclarationsAt: c.declarationsAt}, nil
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
				{Name: "advanced", Tier: "strong", Efforts: []domain.EffortProfile{{Name: "high"}}, Tags: []string{"review"}, Cost: ptr(1.5)},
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

func TestNodeRunSavesApprovedDeclarations(t *testing.T) {
	home, args := nodeConfigFixture(t, `{"runtimes":[`+codexDeclaration+","+grokDeclaration+`]}`)
	client := &configNodeClient{approved: []domain.DeclarationChange{
		{PoolID: "alice-codex", Model: "advanced", Cost: ptr(2.0)},
	}}
	runConfigNode(t, home, args, configNodeDeps(&configHost{}, client))
	client = &configNodeClient{}
	runConfigNode(t, home, args, configNodeDeps(&configHost{}, client))
	want, err := parseRuntimeSpec(codexDeclaration)
	if err != nil {
		t.Fatal(err)
	}
	want.ModelCapabilities[0].Cost = ptr(2.0)
	got := client.probes[0]
	if !reflect.DeepEqual(got.ModelCapabilities, want.ModelCapabilities) || !slices.Equal(got.Models, want.Models) {
		t.Fatalf("saved declarations = %+v, want %+v", got, want)
	}
	cfg, err := readNodeConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	var original, saved any
	if err := errors.Join(json.Unmarshal([]byte(grokDeclaration), &original), json.Unmarshal(cfg.Runtimes[1], &saved)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, saved) {
		t.Fatal("approval changed an unrelated runtime")
	}
}

func TestNodeRunSavesApprovedDeclarationsInJoinedProfile(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	codex, err := parseRuntimeSpec(codexDeclaration)
	if err != nil {
		t.Fatal(err)
	}
	grok, err := parseRuntimeSpec(grokDeclaration)
	if err != nil {
		t.Fatal(err)
	}
	approvedAt := time.Date(2030, 1, 2, 0, 0, 0, 0, time.UTC)
	previousAt := approvedAt.AddDate(0, 0, -1)
	codex.DeclarationsAt = &previousAt
	profile := remoteProfile{
		Server: "https://example.invalid", MemberID: "alice", NodeID: "alice-node",
		TokenDir: "join-alice", Runtimes: []nodeagent.RuntimeSpec{codex, grok},
		BindL3: true, Notifier: "notify",
	}
	path := filepath.Join(home, remoteName)
	data, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateLine(path, string(data)); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateLine(joinedTokenPath(home, profile.TokenDir, domain.PrincipalNode), "fixture-token"); err != nil {
		t.Fatal(err)
	}

	client := &configNodeClient{
		approved:       []domain.DeclarationChange{{PoolID: "alice-codex", Model: "advanced", Cost: ptr(2.0)}},
		declarationsAt: &approvedAt,
	}
	runConfigNode(t, home, nil, configNodeDeps(&configHost{}, client))
	checkCost := func(client *configNodeClient, want float64) {
		t.Helper()
		if len(client.probes) != 2 || client.probes[0].PoolID != codex.PoolID {
			t.Fatalf("unexpected startup probes: %+v", client.probes)
		}
		caps := client.probes[0].ModelCapabilities
		if len(caps) != 1 || caps[0].Cost == nil {
			t.Fatalf("first probe missing declared cost: %+v", caps)
		}
		if got := *caps[0].Cost; got != want {
			t.Fatalf("first probe reported cost %g, want %g", got, want)
		}
	}
	checkCost(client, 1.5)
	restarted := &configNodeClient{}
	runConfigNode(t, home, nil, configNodeDeps(&configHost{}, restarted))
	checkCost(restarted, 2.0)

	saved, err := readRemote(home)
	if err != nil {
		t.Fatal(err)
	}
	profile.Runtimes[0].ModelCapabilities[0].Cost = ptr(2.0)
	profile.Runtimes[0].DeclarationsAt = &approvedAt
	if !reflect.DeepEqual(saved, profile) {
		t.Fatal("joined profile differs from the expected approved update")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("joined profile mode = %o, want 0600", info.Mode().Perm())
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
