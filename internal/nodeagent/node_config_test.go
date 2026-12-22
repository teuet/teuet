package nodeagent

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// TestNodeConfigFile covers node.json as the only place for the settings of a node (SPEC §9.3):
// what the parser accepts, and what a running worker applies or refuses.
func TestNodeConfigFile(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		want       NodeConfig
		err        string // names the setting; empty accepts the file
	}{
		{name: "empty", file: `{}`, want: NodeConfig{Concurrency: 1}},
		{name: "every setting", file: `{"repo_roots":{"repo":"/alice/repo"},"concurrency":4,"verifier_concurrency":2,
			"upgrade_policy":"pinned v0.9.0","isolate_user_config":true,"deadman_notifier":"/bin/notify"}`,
			want: NodeConfig{RepoRoots: map[domain.ID]string{"repo": "/alice/repo"}, Concurrency: 4, VerifierConcurrency: 2,
				UpgradePolicy: UpgradePolicy{Mode: UpgradeModePinned, Pinned: "v0.9.0"}, IsolateUserConfig: true, DeadmanNotifier: "/bin/notify"}},
		{name: "auto", file: `{"upgrade_policy":"auto"}`, want: NodeConfig{Concurrency: 1, UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto}}},
		{name: "notify", file: `{"upgrade_policy":"notify"}`, want: NodeConfig{Concurrency: 1, UpgradePolicy: UpgradePolicy{Mode: UpgradeModeNotify}}},
		{name: "supervisor", file: `{"host_l3":{"member":"alice","runtime":"claude","resume_args":["--continue"],"context_policy":"rotate","context_window":200000}}`,
			want: NodeConfig{Concurrency: 1, HostL3: &HostL3Spec{Member: "alice", Runtime: "claude", ResumeArgs: []string{"--continue"}, ContextPolicy: HostL3ContextRotate, ContextWindow: 200000}}},
		{name: "supervisor without a member", file: `{"host_l3":{"runtime":"claude"}}`, err: "member"},
		{name: "supervisor without a runtime", file: `{"host_l3":{"member":"alice"}}`, err: "runtime"},
		{name: "unknown context policy", file: `{"host_l3":{"member":"alice","runtime":"claude","context_policy":"shrink"}}`, err: "context_policy"},
		{name: "unknown supervisor key", file: `{"host_l3":{"member":"alice","runtime":"claude","modle":"opus"}}`, err: "modle"},
		{name: "unknown key", file: `{"concurency":2}`, err: "concurency"},
		{name: "two values", file: `{} {}`, err: NodeConfigName},
		{name: "runtime without command", file: `{"runtimes":[{"name":"alice"}]}`, err: "requires name and command"},
		{name: "duplicate runtime", file: `{"runtimes":[{"name":"alice","command":"a"},{"name":"alice","command":"b"}]}`, err: `duplicate runtime "alice"`},
		{name: "relative checkout", file: `{"repo_roots":{"repo":"checkout"}}`, err: "repo_roots"},
		{name: "no workers", file: `{"concurrency":0}`, err: "concurrency"},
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
		const base = `"repo_roots":{"repo":"/alice/repo"},"concurrency":2`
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
			client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime}).(*agent)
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
			{name: "a new checkout applies nothing", file: `{"repo_roots":{"repo":"/bob/repo"},"concurrency":5}`,
				concurrency: 2, policy: "pinned v0.9.0", isolate: true, refused: "repo_roots"},
			{name: "a new notifier applies nothing", file: `{` + base + `,"deadman_notifier":"/bin/notify"}`,
				concurrency: 2, policy: "pinned v0.9.0", isolate: true, refused: "deadman_notifier"},
			{name: "omitted keys return to their defaults", file: `{"repo_roots":{"repo":"/alice/repo"},"runtimes":[{"name":"alice","command":"cmd-alice"}]}`,
				concurrency: 1, policy: "notify", runtimes: 1},
			{name: "the start file", file: start, concurrency: 2, policy: "notify"},
		} {
			writeConfigFile(t, path, step.file)
			for range 2 {
				if err := a.sendHeartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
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

// TestHostAppliesLiveSettings changes host_l3 beside a live session (SPEC §8.3). The context settings
// apply at once, the launch settings when the session next starts, and another identity is refused.
func TestHostAppliesLiveSettings(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tmux")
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
		client, nil, nil, nil, nil, nil, clock).(*agent)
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
