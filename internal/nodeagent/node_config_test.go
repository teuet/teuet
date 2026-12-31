package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

func TestNodeResourceBrief(t *testing.T) {
	home := t.TempDir()
	a := &agent{cfg: Config{ConfigFile: filepath.Join(home, NodeConfigName)}}
	run := domain.Run{Role: domain.RunWorker}
	workspace := runtimeWorkspace{prompt: "Worker brief.", bundled: true}
	pull := kernel.PullLeaseResult{}
	for _, config := range []string{`{}`, `{"resources":{"compile":3}}`, `{}`} {
		writeConfigFile(t, a.cfg.ConfigFile, config)
		req, _, _ := a.prepareRuntimeStart(t.Context(), run, pull, &workspace, nil, false)
		if config == `{}` {
			if req.Prompt != workspace.prompt {
				t.Fatalf("prompt = %q", req.Prompt)
			}
			continue
		}
		const line = "Node resources: compile (3). Wrap just the command that needs a resource with `teuet use <name>[:<count>] -- <command> [args...]`."
		if !strings.Contains(req.Prompt, "\n"+line+"\n") || req.Env["TEUET_HOME"] != home {
			t.Fatalf("prompt = %q, node home = %q", req.Prompt, req.Env["TEUET_HOME"])
		}
	}
}

// TestNodeConfigFile covers node.json as the only place for the settings of a node (SPEC §9.3):
// what the parser accepts, and what a running worker applies or refuses.
func TestNodeConfigFile(t *testing.T) {
	repo, otherRepo := t.TempDir(), t.TempDir()
	for _, tc := range []struct {
		name, file string
		want       NodeConfig
		err        string // names the setting; empty accepts the file
	}{
		{name: "empty", file: `{}`, want: NodeConfig{}},
		{name: "every setting", file: `{"repo_roots":{"repo":` + strconv.Quote(repo) + `},"concurrency":4,"verifier_concurrency":2,
			"upgrade_policy":"pinned v0.9.0","isolate_user_config":true,"deadman_notifier":"/bin/notify"}`,
			want: NodeConfig{RepoRoots: map[domain.ID]string{"repo": repo}, Concurrency: 4, VerifierConcurrency: 2,
				UpgradePolicy: UpgradePolicy{Mode: UpgradeModePinned, Pinned: "v0.9.0"}, IsolateUserConfig: true, DeadmanNotifier: "/bin/notify"}},
		{name: "auto", file: `{"upgrade_policy":"auto"}`, want: NodeConfig{UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto}}},
		{name: "notify", file: `{"upgrade_policy":"notify"}`, want: NodeConfig{UpgradePolicy: UpgradePolicy{Mode: UpgradeModeNotify}}},
		{name: "supervisor", file: `{"host_l3":{"member":"alice","runtime":"claude","resume_args":["--continue"],"context_policy":"rotate","context_window":200000}}`,
			want: NodeConfig{HostL3: &HostL3Spec{Member: "alice", Runtime: "claude", ResumeArgs: []string{"--continue"}, ContextPolicy: HostL3ContextRotate, ContextWindow: 200000}}},
		{name: "removed context_remind_tokens", file: `{"host_l3":{"member":"alice","runtime":"claude","context_window":200000,"context_remind_tokens":100000}}`, err: "context_remind_tokens was removed; delete it"},
		{name: "supervisor without a member", file: `{"host_l3":{"runtime":"claude"}}`, err: "member"},
		{name: "supervisor without a runtime", file: `{"host_l3":{"member":"alice"}}`, err: "runtime"},
		{name: "unknown context policy", file: `{"host_l3":{"member":"alice","runtime":"claude","context_policy":"shrink"}}`, err: "context_policy"},
		{name: "unknown supervisor key", file: `{"host_l3":{"member":"alice","runtime":"claude","modle":"opus"}}`, err: "modle"},
		{name: "unknown key", file: `{"concurency":2}`, err: "concurency"},
		{name: "misspelled runtime reserve", file: `{"runtimes":[{"name":"alice","command":"adapter","pool_id":"pool-alice","resreve":100}]}`, err: "resreve"},
		{name: "two values", file: `{} {}`, err: NodeConfigName},
		{name: "runtime without command", file: `{"runtimes":[{"name":"alice"}]}`, err: "requires name and command"},
		{name: "duplicate runtime", file: `{"runtimes":[{"name":"alice","command":"a"},{"name":"alice","command":"b"}]}`, err: `duplicate runtime "alice"`},
		{name: "relative checkout", file: `{"repo_roots":{"repo":"checkout"}}`, err: "repo_roots"},
		{name: "resources", file: `{"resources":{"compile":3}}`, want: NodeConfig{Resources: map[string]int{"compile": 3}}},
		{name: "invalid resource name", file: `{"resources":{"../compile":3}}`, err: "resource name"},
		{name: "invalid resource total", file: `{"resources":{"compile":-1}}`, err: "positive total"},
		{name: "automatic workers", file: `{"concurrency":0}`, want: NodeConfig{}},
		{name: "negative workers", file: `{"concurrency":-1}`, err: "concurrency"},
		{name: "negative verifiers", file: `{"verifier_concurrency":-1}`, err: "verifier_concurrency"},
		{name: "more verifiers than workers", file: `{"concurrency":2,"verifier_concurrency":3}`, want: NodeConfig{Concurrency: 2, VerifierConcurrency: 3}},
		{name: "empty policy", file: `{"upgrade_policy":""}`, err: "invalid upgrade policy"},
		{name: "unknown policy", file: `{"upgrade_policy":"always"}`, err: "invalid upgrade policy"},
		{name: "auto with a version", file: `{"upgrade_policy":"auto v0.9.0"}`, err: "invalid upgrade policy"},
		{name: "pinned without a version", file: `{"upgrade_policy":"pinned "}`, err: "invalid upgrade policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseNodeConfig([]byte(tc.file))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want one naming %q", err, tc.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("config = %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}

	// Each step changes the file of one running worker and sends one heartbeat.
	t.Run("live", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), NodeConfigName)
		base := `"repo_roots":{"repo":` + strconv.Quote(repo) + `},"concurrency":2`
		start := `{` + base + `,"host_l3":{"member":"alice","runtime":"claude"}}`
		writeConfigFile(t, path, start)
		cfg, err := ParseNodeConfig([]byte(start))
		if err == nil {
			cfg, err = cfg.ForProcess(false)
		}
		if err != nil {
			t.Fatal(err)
		}
		var stderr syncBuffer
		client := &fakeKernelClient{}
		host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd-alice": {probeResp: plugin.ProbeResponse{OK: true}}},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}}}
		a := New(Config{NodeConfig: cfg, NodeID: "node-alice", Version: "v0.1.0", ConfigFile: path, Stderr: &stderr},
			client, host, nil, nil, nil, fixedClock{baseTime}).(*agent)
		for _, step := range []struct {
			name, file  string
			concurrency int
			policy      string
			isolate     bool
			runtimes    int
			refused     string
		}{
			{name: "policy and isolation", file: `{` + base + `,"upgrade_policy":"pinned v0.9.0","isolate_user_config":true}`,
				concurrency: 2, policy: "pinned v0.9.0", isolate: true},
			{name: "another supervisor does not concern workers", file: `{` + base + `,"upgrade_policy":"pinned v0.9.0","isolate_user_config":true,"host_l3":{"member":"bob","runtime":"codex"}}`,
				concurrency: 2, policy: "pinned v0.9.0", isolate: true},
			{name: "a new checkout", file: `{"repo_roots":{"repo":` + strconv.Quote(otherRepo) + `},"concurrency":5}`,
				concurrency: 5, policy: "notify"},
			{name: "a new notifier applies nothing", file: `{` + base + `,"deadman_notifier":"/bin/notify"}`,
				concurrency: 5, policy: "notify", refused: "deadman_notifier"},
			{name: "omitted keys return to their defaults", file: `{"repo_roots":{"repo":` + strconv.Quote(repo) + `},"runtimes":[{"name":"alice","command":"cmd-alice"}]}`,
				concurrency: 0, policy: "notify", runtimes: 1},
			{name: "the start file", file: start, concurrency: 2, policy: "notify"},
		} {
			writeConfigFile(t, path, step.file)
			for range 2 {
				_ = a.checkHeartbeatConfig(t.Context())
				if err := a.sendHeartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				a.reloads.Wait()

			}
			hb := client.heartbeats[len(client.heartbeats)-1]
			if a.concurrency != step.concurrency || a.cfg.IsolateUserConfig != step.isolate || hb.Upgrade.Policy != step.policy || len(hb.Runtimes) != step.runtimes {
				t.Fatalf("%s: concurrency %d, isolate %t, policy %q, runtimes %v", step.name, a.concurrency, a.cfg.IsolateUserConfig, hb.Upgrade.Policy, hb.Runtimes)
			}
			if (hb.ConfigError != "") != (step.refused != "") || !strings.Contains(hb.ConfigError, step.refused) {
				t.Fatalf("%s: reported %q, want %q", step.name, hb.ConfigError, step.refused)
			}
			if step.refused != "" && strings.Count(stderr.String(), step.refused) != 1 {
				t.Fatalf("%s: logged %s", step.name, stderr.String())
			}
		}
	})
}

// TestHostAppliesLiveSettings changes host_l3 beside a live session (SPEC §7.8). The context settings
// apply at once, the launch settings when the session next starts, and another identity is refused.
func TestHostAppliesLiveSettings(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	socket := filepath.Join(testutil.SocketDir(t), "tmux")
	previous := tmuxSocketArgs
	tmuxSocketArgs = func() []string { return []string{"-S", socket} }
	t.Cleanup(func() { tmuxSocketArgs = previous })

	path := filepath.Join(t.TempDir(), NodeConfigName)
	const start = `{"concurrency":4,"runtimes":[{"name":"alice","command":"cmd-alice"}],"host_l3":{"member":"alice","runtime":"claude","model":"sonnet"}}`
	writeConfigFile(t, path, start)
	cfg, err := ParseNodeConfig([]byte(start))
	if err == nil {
		cfg, err = cfg.ForProcess(true)
	}
	if err != nil {
		t.Fatal(err)
	}
	var stderr syncBuffer
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}}
	clock := &movingClock{at: baseTime}
	a := New(Config{NodeConfig: cfg, NodeID: "node-alice", StateDir: t.TempDir(), ConfigFile: path, Stderr: &stderr},
		client, nil, nil, nil, nil, clock).(*agent)
	h := a.hostL3
	h.brief, h.journal = nil, nil
	live, launches := true, []string{}
	h.aliveOverride = func() bool { return live }
	h.launchOverride = func(_ context.Context, cmdline string) error {
		live, launches = true, append(launches, cmdline)
		return nil
	}
	beat := func() domain.HostedL3Report {
		t.Helper()
		if err := a.sendHeartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		hb := client.heartbeats[len(client.heartbeats)-1]
		if a.concurrency != 0 || len(hb.Runtimes) != 0 {
			t.Fatalf("host has %d worker slots and runtimes %v", a.concurrency, hb.Runtimes)
		}
		if hb.HostedL3 == nil {
			return domain.HostedL3Report{}
		}
		return *hb.HostedL3
	}
	beat()
	if report := beat(); report.ContextUnavailableReason != "context_window_undeclared" || len(launches) != 1 || !strings.Contains(launches[0], "sonnet") {
		t.Fatalf("start: %+v, launches %q", report, launches)
	}

	writeConfigFile(t, path, `{"host_l3":{"member":"alice","runtime":"claude","model":"opus","context_policy":"rotate","context_window":200000,"wake_command":["wake"]}}`)
	if report := beat(); report.ContextUnavailableReason == "context_window_undeclared" || len(launches) != 1 ||
		h.spec.ContextPolicy != HostL3ContextRotate || !slices.Equal(h.spec.WakeCommand, []string{"wake"}) {
		t.Fatalf("context settings: %+v, spec %+v, launches %d", report, h.spec, len(launches))
	}

	for name, file := range map[string]string{
		"member":  `{"host_l3":{"member":"bob","runtime":"claude","model":"haiku"}}`,
		"runtime": `{"host_l3":{"member":"alice","runtime":"codex","model":"haiku"}}`,
		"no host": `{"concurrency":4}`,
	} {
		writeConfigFile(t, path, file)
		logged := len(stderr.String())
		beat()
		beat()
		if log := stderr.String()[logged:]; strings.Count(log, "host_l3") != 1 || h.spec.Member != "alice" || h.spec.Runtime != "claude" || h.spec.Model != "opus" {
			t.Fatalf("%s: spec %+v, logged %q", name, h.spec, log)
		}
	}

	// The refused files changed nothing, and the next launch uses the applied model.
	clock.at = clock.at.Add(10 * time.Minute)
	beat()
	live = false
	beat()
	if len(launches) != 2 || !strings.Contains(launches[1], "opus") {
		t.Fatalf("launches after an exit = %q", launches)
	}
}

// configuredNode starts a process of node-alice from the node.json at path, against the ledger of x.
func configuredNode(x *externalDrill, path string) (*agent, *syncBuffer) {
	x.t.Helper()
	data, err := os.ReadFile(path)
	x.ok(err)
	cfg, err := ParseNodeConfig(data)
	x.ok(err)
	client := directLedgerClient{fakeKernelClient: &fakeKernelClient{}, svc: x.l0, node: domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode}}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd-alice": {probeResp: plugin.ProbeResponse{OK: true}}},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}}}
	log := &syncBuffer{}
	a := New(Config{NodeConfig: cfg, NodeID: "node-alice", CASRoot: x.t.TempDir(), ConfigFile: path, Stderr: log},
		client, host, nil, nil, nil, x.clock).(*agent)
	x.t.Cleanup(func() {
		a.reloads.Wait()

	})
	x.ok(a.Qualify(x.ctx))
	a.capacity() // normally sampled by the lease poller
	x.ok(a.sendHeartbeat(x.ctx))
	return a, log
}

// configuredLedger is a ledger with one repository, which node-alice serves by its node.json.
func configuredLedger(t *testing.T) (x *externalDrill, node func() domain.Node) {
	t.Helper()
	x = newLedgerDrill(t)
	x.root = testRepository(t)
	repo, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{Root: x.root, All: true})
	x.ok(err)
	x.repo = repo
	_, err = x.l0.RegisterNode(x.ctx, x.owner, kernel.RegisterNodeRequest{
		ID: "node-alice", Owner: x.owner.ID, TokenHash: domain.SHA256Hex([]byte("node-alice")),
		AcceptFrom: []domain.ID{"alice", "bob"}, Runtimes: []string{"alice"}, Capabilities: []string{"git"},
	})
	x.ok(err)
	return x, func() (n domain.Node) {
		t.Helper()
		x.ok(x.db.View(x.ctx, func(r store.Reader) (err error) {
			n, err = r.Node(x.ctx, "node-alice")
			return err
		}))
		return n
	}
}

const aliceRuntime = `"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice","models":[
	{"name":"low","tier":"low"},{"name":"mid","tier":"mid"},{"name":"strong","tier":"strong"}]}]`

// TestNodeReportsItsRepositories adds an external place to node.json of a running node: the item
// that waited for it is leased without a restart (SPEC §9.3).
func TestNodeReportsItsRepositories(t *testing.T) {
	x, node := configuredLedger(t)
	path := filepath.Join(t.TempDir(), NodeConfigName)
	checkout := fmt.Sprintf("%q:%q", x.repo.ID, x.root)
	configure := func(roots string) {
		writeConfigFile(t, path, `{"repo_roots":{`+roots+`},`+aliceRuntime+`}`)
	}
	configure(checkout)
	a, _ := configuredNode(x, path)
	if got := node().Repos; !slices.Equal(got, []domain.ID{x.repo.ID}) {
		t.Fatalf("repositories after the start = %v, want %s", got, x.repo.ID)
	}
	registered := node()

	place, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{
		Root: "external:notes", Targets: []domain.PublicationTarget{{PublishTo: "fake=example.invalid/alice/notes"}},
	})
	x.ok(err)
	x.repo = place
	item := x.create("Publish the notes")
	pull := func() kernel.PullLeaseResult {
		t.Helper()
		res, err := a.client.PullLease(x.ctx, kernel.PullLeaseRequest{NodeID: "node-alice"})
		x.ok(err)
		return res
	}
	if pull().Leased {
		t.Fatal("leased an item for a place the node does not serve")
	}

	started := a.repoRoots()
	// The same change replaces the pool, whose first probe comes before the new list applies.
	roots := checkout + fmt.Sprintf(`,%q:""`, place.ID)
	writeConfigFile(t, path, `{"repo_roots":{`+roots+`},`+strings.Replace(aliceRuntime, "pool-alice", "pool-bob", 1)+`}`)
	x.ok(a.checkHeartbeatConfig(x.ctx))
	x.ok(a.sendHeartbeat(x.ctx))
	a.reloads.Wait()
	x.ok(a.sendHeartbeat(x.ctx)) // declares the new pool
	x.ok(x.l0.Sweep(x.ctx))
	if lease := pull(); !lease.Leased || *lease.Run.DossierID != item.ID {
		t.Fatalf("lease = %+v, want one for %s", lease, item.ID)
	}
	if len(started) != 1 {
		t.Fatalf("paths of a run in progress changed to %v", started)
	}

	// An unknown repository is refused by name, on every heartbeat, until the file is repaired.
	served := node()
	configure(checkout + `,"bob-repo":""`)
	for range 2 {
		x.ok(a.checkHeartbeatConfig(x.ctx))
		x.ok(a.sendHeartbeat(x.ctx))
		a.reloads.Wait()
		if !strings.Contains(a.configError, `"bob-repo" is not registered`) {
			t.Fatalf("reported %q, want a refusal that names bob-repo", a.configError)
		}
	}
	if got := node(); !reflect.DeepEqual(got, served) {
		t.Fatalf("a refused report changed the node to %+v", got)
	}
	configure(checkout)
	x.ok(a.checkHeartbeatConfig(x.ctx))
	x.ok(a.sendHeartbeat(x.ctx))
	a.reloads.Wait()
	got := node()
	if a.configError != "" || !slices.Equal(got.Repos, registered.Repos) {
		t.Fatalf("after the repair: repositories %v, error %q", got.Repos, a.configError)
	}
	if !slices.Equal(got.AcceptFrom, []domain.ID{"alice", "bob"}) || got.QuotaSharing != registered.QuotaSharing || !slices.Equal(got.Capabilities, registered.Capabilities) {
		t.Fatalf("the report changed what the owner decides: %+v", got)
	}
}

// TestDrainingNodeKeepsItsConfig: once another process of the node took over, the old one neither
// reads node.json nor repeats an earlier refusal, so its owner is not told about it.
func TestDrainingNodeKeepsItsConfig(t *testing.T) {
	x, node := configuredLedger(t)
	path := filepath.Join(t.TempDir(), NodeConfigName)
	base := fmt.Sprintf(`"repo_roots":{%q:%q},`, x.repo.ID, x.root) + aliceRuntime
	writeConfigFile(t, path, `{`+base+`}`)
	old, _ := configuredNode(x, path)
	writeConfigFile(t, path, `{`+base+`,"concurrency":-1}`)
	x.ok(old.checkHeartbeatConfig(x.ctx))
	x.ok(old.sendHeartbeat(x.ctx))
	x.equal("told about the refused change", len(x.waiting()), 1)

	// The owner corrects the file before the new process starts.
	old.draining.Store(true)
	writeConfigFile(t, path, `{`+base+`}`)
	next, _ := configuredNode(x, path)
	x.equal("told after the start of the new process", len(x.waiting()), 0)
	writeConfigFile(t, path, `{"concurrency":5,`+aliceRuntime+`}`)
	recorder := &heartbeatRecorder{KernelClient: old.client}
	old.client = recorder
	for range 3 {
		x.ok(next.checkHeartbeatConfig(x.ctx))
		x.ok(next.sendHeartbeat(x.ctx))
		next.reloads.Wait()
		x.ok(old.checkHeartbeatConfig(x.ctx))
		x.ok(old.sendHeartbeat(x.ctx))
		x.equal("told while the old process drains", len(x.waiting()), 0)
	}
	x.equal("concurrency of the new process", next.concurrency, 5)
	x.equal("concurrency of the old process", old.concurrency, 0)
	x.equal("paths of the old process", old.repoRoots()[x.repo.ID], x.root)
	x.equal("repositories of the node", len(node().Repos), 0)
	x.equal("config error of the old process", recorder.last.ConfigError, "")
}

// waiting lists the alerts the status shows the owner: notices to read, with nothing to choose.
func (x *externalDrill) waiting() (texts []string) {
	x.t.Helper()
	view, err := x.l0.Now(x.ctx, x.owner.ID)
	x.ok(err)
	for _, line := range view.Status {
		if line.Why == "alert" {
			texts = append(texts, line.Title)
		}
	}
	return texts
}

type heartbeatRecorder struct {
	KernelClient
	last kernel.HeartbeatRequest
}

func (c *heartbeatRecorder) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	c.last = req
	return c.KernelClient.Heartbeat(ctx, req)
}

type cannedLeases struct {
	KernelClient
	pull func() (kernel.PullLeaseResult, error)
}

func (c cannedLeases) PullLease(context.Context, kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	return c.pull()
}

// TestUnreadableLeaseIsReported: a node that cannot read a lease logs each new cause once and shows it
// in the ledger until it has read a lease (SPEC §8.3).
func TestUnreadableLeaseIsReported(t *testing.T) {
	x, _ := configuredLedger(t)
	path := filepath.Join(t.TempDir(), NodeConfigName)
	writeConfigFile(t, path, `{`+aliceRuntime+`}`)
	a, log := configuredNode(x, path)
	var answer kernel.PullLeaseResult
	var failure error
	a.client = cannedLeases{a.client, func() (kernel.PullLeaseResult, error) { return answer, failure }}
	step := func(name string, pull kernel.PullLeaseResult, err error, lines int, shown string) {
		t.Helper()
		answer, failure = pull, err
		for range 3 {
			_, _ = a.pullLease(x.ctx, kernel.PullLeaseRequest{NodeID: a.cfg.NodeID})
			x.ok(a.sendHeartbeat(x.ctx))
		}
		x.equal(name+": lines in the log", strings.Count(log.String(), "lease request:"), lines)
		open := x.waiting()
		if shown == "" && len(open) != 0 || shown != "" && (len(open) != 1 || !strings.Contains(open[0], shown)) {
			t.Fatalf("%s: the owner is shown %q, want %q", name, open, shown)
		}
	}
	unreadable := func(field string) error { return fmt.Errorf("%w: field %q", kernel.ErrUnreadable, field) }
	step("unreachable server", kernel.PullLeaseResult{}, errors.New("connection refused"), 0, "")
	step("unreadable", kernel.PullLeaseResult{}, unreadable("WallCap"), 1, "WallCap")
	step("nothing to lease", kernel.PullLeaseResult{}, nil, 1, "WallCap")
	step("another cause", kernel.PullLeaseResult{}, unreadable("Brief"), 2, "Brief")
	step("a lease", kernel.PullLeaseResult{Leased: true, Run: &domain.Run{ID: "run"}}, nil, 2, "")
}
