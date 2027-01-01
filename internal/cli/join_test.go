package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// joinDiscover returns a discovery fake whose result for each candidate comes from outcome.
func joinDiscover(outcome func(nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime) runtimeDiscovery {
	return func(_ context.Context, _ plugin.Host, candidates []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
		results := make([]nodeagent.DiscoveredRuntime, 0, len(candidates))
		for _, c := range candidates {
			results = append(results, outcome(c))
		}
		return results, nil
	}
}

func TestInviteLinkDecodesMintedFragmentOnce(t *testing.T) {
	const server, member, token = "https://team.example.invalid", "alice+bob&team", "fixture-invite"
	gotServer, gotMember, gotToken, err := inviteLink(joinURL(server, member, token))
	if err != nil || gotServer != server || gotMember != member || gotToken != token {
		t.Fatal("could not decode the minted invitation")
	}
}

// joinTokenFile also leaves the checkout: join looks up the origin of the repository it runs in.
func joinTokenFile(t *testing.T, value string) string {
	t.Helper()
	t.Chdir(t.TempDir())
	path := filepath.Join(t.TempDir(), "invite")
	if err := writePrivateLine(path, value); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestJoinRuntimeLinesStateOutcome covers requirement 1: each runtime line states whether the
// runtime was declared or skipped, and why, instead of claiming "declared" for every vendor CLI.
func TestJoinRuntimeLinesStateOutcome(t *testing.T) {
	// Vendor CLIs for all four runtimes are on PATH; adapters exist only for claude and grok.
	putJoinExecutables(t, "claude", "agy", "grok", "teuet-runtime-claude", "teuet-runtime-grok")

	home := t.TempDir()
	const server = "https://team.invalid"
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		switch c.Name {
		case "claude":
			return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
		case "grok":
			return nodeagent.DiscoveredRuntime{Spec: c, ProbeResult: plugin.ProbeSuiteResult{FailureReason: "missing session_id"},
				Error: "runtime probe suite failed: missing session_id"}
		default:
			return nodeagent.DiscoveredRuntime{Spec: c, Error: "start adapter: exec: not found"}
		}
	})

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice", "--node", "node-1", "--text"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	out := stdout.String()
	for _, line := range []string{
		"runtime claude: declared",
		"runtime agy: skipped: adapter teuet-runtime-agy not found on PATH",
		"runtime grok: skipped: probe failed: missing session_id",
	} {
		if !strings.Contains(out, line) {
			t.Fatalf("join output missing %q:\n%s", line, out)
		}
	}
}

// TestJoinNoRuntimesListsReasons covers requirement 2: when vendor CLIs are present but no runtime
// qualifies, join fails with each runtime's skip reason and how to obtain the adapters.
func TestJoinNoRuntimesListsReasons(t *testing.T) {
	putJoinExecutables(t, "claude", "codex", "agy", "grok")

	home := t.TempDir()
	const server = "https://team.invalid"
	fake := &teamClientFake{}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Error: "start adapter: exec: not found"}
	})

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice", "--node", "node-1"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code == 0 {
		t.Fatalf("join succeeded with no qualified runtimes; stdout=%s", &stdout)
	}
	msg := stderr.String()
	for _, want := range []string{
		"no declared runtimes passed qualification",
		"runtime claude: skipped: adapter teuet-runtime-claude not found on PATH",
		"runtime codex: skipped: adapter teuet-runtime-codex not found on PATH",
		"runtime agy: skipped: adapter teuet-runtime-agy not found on PATH",
		"runtime grok: skipped: adapter teuet-runtime-grok not found on PATH",
		"teuet-runtime-<name> adapters",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("join error missing %q:\n%s", want, msg)
		}
	}
}

// TestNeverStartedNodeNotUnhealthy covers requirement 3: a node that has never heartbeated reads
// as not started yet, with the command that starts it, rather than as unhealthy.
func TestNeverStartedNodeNotUnhealthy(t *testing.T) {
	never := domain.NodeStatus{
		ID: "node-new", Owner: "alice", QuotaSharing: domain.QuotaOwnOnly,
		LastHeartbeat: domain.Unavailable[time.Time]("no_heartbeat_recorded", testTime),
	}
	stale := domain.NodeStatus{
		ID: "node-lost", Owner: "bob", QuotaSharing: domain.QuotaOwnOnly,
		LastHeartbeat: measured(testTime.Add(-time.Hour)), LostAt: &testTime,
	}
	text := formatTeam(domain.TeamView{AsOf: testTime, Nodes: []domain.NodeStatus{never, stale}})

	wantNew := "not started yet; run `teuet node run` (or `teuet node service install`)"
	var newLine, lostLine string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "node-new") {
			newLine = line
		}
		if strings.Contains(line, "node-lost") {
			lostLine = line
		}
	}
	if !strings.Contains(newLine, wantNew) || strings.Contains(newLine, "unhealthy") {
		t.Fatalf("never-started node line = %q, want %q and not unhealthy", newLine, wantNew)
	}
	if !strings.Contains(lostLine, "unhealthy") {
		t.Fatalf("node with a heartbeat that went stale should stay unhealthy: %q", lostLine)
	}
}

func TestJoinNamesLoginCommandAndRetry(t *testing.T) {
	putJoinExecutables(t, "teuet-runtime-example")
	home := t.TempDir()
	var auth plugin.RuntimeError
	if err := json.Unmarshal([]byte(`{"class":"auth","message":"signed out","login_command":"example auth login"}`), &auth); err != nil {
		t.Fatal(err)
	}
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, ProbeResult: plugin.ProbeSuiteResult{
			FailureReason: auth.Message, RuntimeError: &auth,
		}}
	})
	var stdout, stderr bytes.Buffer
	const token = "fixture-invite"
	link := joinURL("https://team.example.invalid", "alice", token)
	args := []string{"--home", home, "join", link, "--runtime", "example=teuet-runtime-example"}
	code := runCLI(t.Context(), args, &stdout, &stderr, dialCommand, watchDeps{}, discover)
	if code == 0 || !strings.Contains(stderr.String(), "Run `example auth login`") ||
		!strings.Contains(stderr.String(), "run the same join command again") || strings.Contains(stderr.String(), "install the teuet-runtime") {
		t.Fatal("join did not give sign-in and retry instructions")
	}
	if strings.Contains(stdout.String()+stderr.String(), token) {
		t.Fatal("join disclosed the invitation")
	}
}

// TestJoinJSONOmitsGenomePayload covers requirement 4: join --json carries each active genome's
// label, version and sha plus the next-step hint, never the policy payload text.
func TestJoinJSONOmitsGenomePayload(t *testing.T) {
	home := t.TempDir()
	const server = "https://team.invalid"
	const payloadMarker = "SECRET-POLICY-PAYLOAD-MARKER"
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{
			Member:       domain.TeamMember{ID: req.MemberID},
			L3Token:      &domain.PrincipalToken{},
			Node:         &domain.Node{ID: req.Node.ID},
			ActiveRouter: &domain.GenomeVersion{Track: domain.TrackRouterState, Label: "router-v3", Version: 3, SHA256: "abc123"},
			ActivePolicy: &domain.GenomeVersion{Track: domain.TrackPolicyPack, Label: "policy-v4", Version: 4, SHA256: "def456",
				PayloadJSON: `{"global_rules":[{"text":"` + payloadMarker + `"}]}`},
		}, nil
	}}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice", "--node", "node-1",
		"--runtime", "qualified=fake", "--json"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	if strings.Contains(stdout.String(), payloadMarker) || strings.Contains(stdout.String(), "payload_json") {
		t.Fatalf("join --json embeds the genome payload:\n%s", stdout.String())
	}
	var out struct {
		ActivePolicy struct {
			Label   string `json:"label"`
			Version int64  `json:"ver"`
			SHA256  string `json:"sha256"`
		} `json:"active_policy"`
		NextCommand string `json:"next_command"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode join json: %v\n%s", err, stdout.String())
	}
	if out.ActivePolicy.Label != "policy-v4" || out.ActivePolicy.Version != 4 || out.ActivePolicy.SHA256 != "def456" {
		t.Fatalf("active_policy = %+v", out.ActivePolicy)
	}
	if !strings.Contains(out.NextCommand, "node doctor") {
		t.Fatalf("next_command = %q", out.NextCommand)
	}
}

// TestJoinPrintsShortIDs covers requirement 7: join's own output (and its next-step
// hint) prints short IDs, like every other command, never the full generated ID.
func TestJoinPrintsShortIDs(t *testing.T) {
	const fullMember = "id-4NJGFAKEMEMBER11"
	home := t.TempDir()
	const server = "https://team.invalid"
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", fullMember,
		"--runtime", "qualified=fake", "--text"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	text := stdout.String()
	if strings.Contains(text, fullMember) {
		t.Fatalf("join text printed the full member ID instead of its short form:\n%s", text)
	}
	if !strings.Contains(text, shortID(domain.ID(fullMember))) {
		t.Fatalf("join text missing the short member ID %q:\n%s", shortID(domain.ID(fullMember)), text)
	}

	// The node ID is auto-generated (long, "id-"-prefixed) when --node is omitted:
	// every mention of it, including the next-step hint, must also stay short.
	fields := strings.Fields(text)
	for _, f := range fields {
		id := strings.Trim(f, "()")
		if strings.HasPrefix(id, "id-") && len(id) > shortIDLen {
			t.Fatalf("join text printed a full generated ID %q instead of its short form:\n%s", id, text)
		}
	}
}

// backtickCommands extracts each `...`-quoted command from a hint line.
func backtickCommands(s string) []string {
	var cmds []string
	for {
		i := strings.IndexByte(s, '`')
		if i < 0 {
			return cmds
		}
		s = s[i+1:]
		j := strings.IndexByte(s, '`')
		if j < 0 {
			return cmds
		}
		cmds = append(cmds, s[:j])
		s = s[j+1:]
	}
}

// TestJoinNextCommandRuns covers requirement 2: every command join's next-step hint
// quotes must actually parse (the bug was `teuet node service install --node id-…`
// failing because `node service` defines no --node flag).
func TestJoinNextCommandRuns(t *testing.T) {
	home := filepath.Join(t.TempDir(), "alice's node")
	server, mint := joinTestServer(t)
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", mint(), "--member", "alice", "--node", "node-1",
		"--runtime", "qualified=missing-example-adapter", "--json"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dialCommand, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	var out struct {
		NextCommand string `json:"next_command"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode join json: %v\n%s", err, stdout.String())
	}

	cmds := backtickCommands(out.NextCommand)
	if len(cmds) != 1 {
		t.Fatalf("next_command = %q, want one quoted command", out.NextCommand)
	}
	// Run the hint in a shell with a fake teuet to inspect the arguments it receives.
	shell, args := "sh", []string{"-c", `teuet() { printf '%s\n' "$@"; }` + "\n" + cmds[0]}
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
		args = []string{"-NoProfile", "-NonInteractive", "-Command", `function teuet { $args | ForEach-Object { [Console]::WriteLine($_) } }; ` + cmds[0]}
	}
	output, err := exec.CommandContext(t.Context(), shell, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("run hint: %v: %s", err, output)
	}
	fields := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n")), "\n")
	if !slices.Equal(fields, []string{"--home", home, "node", "doctor"}) {
		t.Fatalf("repair command arguments = %q", fields)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI(t.Context(), []string{"--home", home, "join", "--no-service", "--runtime", "qualified=missing-example-adapter", "--text"}, &stdout, &stderr, dialCommand, watchDeps{}, discover); code != 0 {
		t.Fatalf("repeat join exit=%d stderr=%s", code, &stderr)
	}
	command := "Run `teuet --home " + quoteJoinHome(home)
	for _, want := range []string{command + " join --repo ID=/path`", command + " node run`"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("join output missing %q:\n%s", want, &stdout)
		}
	}
}

// TestJoinSkipReasonTruncated covers requirement 9: a runtime's skip reason in the join report is
// its vendor error's first line, clipped to 160 runes, never the raw multi-line text a vendor CLI
// can dump (observed ~600 characters for one runtime).
func TestJoinSkipReasonTruncated(t *testing.T) {
	putJoinExecutables(t, "claude", "agy", "teuet-runtime-agy")
	home := t.TempDir()
	const server = "https://team.invalid"
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	firstLine := "runtime probe suite failed: " + strings.Repeat("x", 600)
	rawError := firstLine + "\n" + strings.Repeat("stack trace line\n", 20)
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		if c.Name == "claude" {
			return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
		}
		return nodeagent.DiscoveredRuntime{Spec: c, Error: rawError}
	})

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice", "--node", "node-1", "--text"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	out := stdout.String()
	if strings.Contains(out, rawError) || strings.Contains(out, firstLine) {
		t.Fatalf("join output contains the untruncated vendor error:\n%s", out)
	}
	if strings.Contains(out, "stack trace line") {
		t.Fatalf("join output carries a line past the vendor error's first:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "runtime ") || !strings.Contains(line, "skipped: probe failed:") {
			continue
		}
		reason, _, _ := strings.Cut(line[strings.Index(line, "skipped: probe failed:")+len("skipped: probe failed: "):], ", runtime ")
		if n := len([]rune(reason)); n > skipReasonMax {
			t.Fatalf("skip reason is %d runes, want at most %d: %q", n, skipReasonMax, reason)
		}
	}
}

// Joining again discovers runtimes without their models. The declaration the owner wrote stays.
func TestSecondJoinKeepsIdentityAndDeclaredModels(t *testing.T) {
	home := t.TempDir()
	registrations := 0
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		registrations++
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}}
	dial := func(api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})
	join := func(args ...string) kernel.JoinResult {
		t.Helper()
		args = append([]string{"--home", home, "join", "--no-service", "--json"}, args...)
		var stdout, stderr bytes.Buffer
		if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
			t.Fatalf("join exit=%d stderr=%s", code, &stderr)
		}
		var result kernel.JoinResult
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	join("https://team.invalid", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice",
		"--node", "alice-node", "--runtime", "grok=sh grok")
	if err := os.WriteFile(filepath.Join(home, nodeagent.NodeConfigName), []byte(`{"concurrency":3,"runtimes":[`+grokDeclaration+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	result := join("--runtime", "grok=sh grok")
	if registrations != 1 {
		t.Fatalf("two joins sent %d registrations, want one so the node keeps its capabilities", registrations)
	}
	if result.Member.ID != "alice" || result.Node == nil || result.Node.ID != "alice-node" {
		t.Fatalf("repeat join identity: member=%q, node present=%t", result.Member.ID, result.Node != nil)
	}
	cfg, err := parseNodeRunArgs([]string{"--once"})
	if err != nil {
		t.Fatal(err)
	}
	client := &configNodeClient{}
	if err := runNodeAgent(t.Context(), home, cfg, io.Discard, configNodeDeps(&configHost{}, client)); !errors.Is(err, errStartupComplete) {
		t.Fatalf("node run did not reach lease polling: %v", err)
	}
	if len(client.probes) != 1 || client.probes[0].PoolID != "alice-grok" || len(client.probes[0].ModelCapabilities) != 1 || client.probes[0].ModelCapabilities[0].Tier != domain.TierLow {
		t.Fatalf("probes = %+v, want the declared pool and model", client.probes)
	}
}

// A runtime given as name=command gets a pool of its own, and join and doctor name the models
// that only the owner can add.
func TestJoinedRuntimeGetsPoolAndNamesMissingModels(t *testing.T) {
	home, cfg := nodeConfigFixture(t, "{}")
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}}
	dial := func(api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})
	var stdout, stderr bytes.Buffer
	if code := runCLI(t.Context(), []string{"--home", home, "join", "https://team.invalid", "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice",
		"--node", "alice-node", "--runtime", "alpha=sh alpha", "--runtime", "beta=sh beta", "--text"}, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	const hint = `set "models": ["<model name>"] for runtime "alpha" in node.json`
	if !strings.Contains(stdout.String(), "this machine needs attention for runtime alpha") {
		t.Errorf("join does not name the first failing check:\n%s", &stdout)
	}

	client := &configNodeClient{}
	deps := configNodeDeps(&configHost{}, client)
	runConfigNode(t, home, cfg, deps)
	if len(client.probes) != 2 || client.probes[0].PoolID == "" || client.probes[1].PoolID == "" || client.probes[0].PoolID == client.probes[1].PoolID {
		t.Fatalf("pool reports = %+v, want one pool for each runtime", client.probes)
	}
	doctor := func() doctorCheck {
		t.Helper()
		checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, deps)
		if err != nil {
			t.Fatal(err)
		}
		return findDoctorCheck(t, checks, "runtime alpha")
	}
	if check := doctor(); check.OK || !strings.Contains(check.Hint, hint) {
		t.Errorf("doctor without models = %+v", check)
	}
	path := filepath.Join(home, nodeagent.NodeConfigName)
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(saved, []byte(`"models": null`), []byte(`"models": ["fast"]`)), 0o600); err != nil {
		t.Fatal(err)
	}
	if check := doctor(); !check.OK {
		t.Errorf("doctor with a model = %+v", check)
	}
}

// TestJoinOnServerNamesOwnHome: the home of a running server is taken, and the error says what to run.
func TestJoinOnServerNamesOwnHome(t *testing.T) {
	home := t.TempDir()
	if err := ensurePrivateDir(home); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireWriter(home)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", "https://team.invalid", "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice"}
	code := runCLI(t.Context(), args, &stdout, &stderr, nil, watchDeps{}, nil)
	if code == 0 || !strings.Contains(stderr.String(), errWriterActive.Error()) || !strings.Contains(stderr.String(), "teuet --home <dir> join") {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
}

func joinTestServer(t *testing.T) (string, func() string) {
	t.Helper()
	return joinTestServerWithExpiry(t, fixedClock{}, nil)
}

func joinTestServerWithExpiry(t *testing.T, clock domain.Clock, expiry *time.Time) (string, func() string) {
	t.Helper()
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	svc := kernel.New(db, clock, localIDs{owner: bob.ID}, kernel.Config{}, nil, nil)
	srv, err := api.NewServer(api.Config{Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(srv.Handler(api.TransportHTTP))
	t.Cleanup(httpServer.Close)

	mintInvite := func() string {
		t.Helper()
		raw, hash, err := api.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.IssueToken(ctx, bob, kernel.IssueTokenRequest{
			Principal: bob, Owner: "alice", TokenHash: hash, Scope: domain.TokenScope{InviteOnly: true}, ExpiresAt: expiry,
		}); err != nil {
			t.Fatal(err)
		}
		return joinTokenFile(t, raw)
	}
	return httpServer.URL, mintInvite
}

// TestJoinSecondHomeUsesOwnTokenAndRefusalExplainsWhy walks through the documented flow:
// invitation for the first home, refusal with reason and cleanup on a second invitation,
// and success on the second home with the member's own human.token.
func TestJoinSecondHomeUsesOwnTokenAndRefusalExplainsWhy(t *testing.T) {
	ctx := t.Context()
	server, mintInvite := joinTestServer(t)
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})

	// First home joins with an invitation; a second one was made for the same new name.
	first, late := mintInvite(), mintInvite()
	home1 := t.TempDir()
	var stdout, stderr bytes.Buffer
	args1 := []string{"--home", home1, "join", server, "--no-service",
		"--token-file", first, "--member", "alice", "--runtime", "qualified=fake", "--text"}
	if code := runCLI(ctx, args1, &stdout, &stderr, dialCommand, watchDeps{}, discover); code != 0 {
		t.Fatalf("first join exit=%d stderr=%s", code, &stderr)
	}
	profile1, err := readRemote(home1)
	if err != nil {
		t.Fatal(err)
	}
	humanToken := joinedTokenPath(home1, profile1.TokenDir, domain.PrincipalHuman)

	// Second home with the other invitation is refused with the reason and what to do,
	// and leaves no staged join-pending behind.
	home2 := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	args2Invite := []string{"--home", home2, "join", server, "--no-service",
		"--token-file", late, "--member", "alice", "--runtime", "qualified=fake", "--text"}
	if code := runCLI(ctx, args2Invite, &stdout, &stderr, dialCommand, watchDeps{}, discover); code == 0 {
		t.Fatalf("second join with invite unexpectedly succeeded: stdout=%s", &stdout)
	}
	msg := stderr.String()
	for _, want := range []string{"join refused", "already a member", "human.token", "--token-file"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Run `teuet join` again with the same invitation") {
		t.Fatalf("refusal message still suggests repeating the invitation:\n%s", msg)
	}
	if _, err := os.Stat(filepath.Join(home2, pendingJoin)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused join left %s behind (err=%v)", pendingJoin, err)
	}

	// Second home succeeds immediately with alice's own human.token from home1.
	stdout.Reset()
	stderr.Reset()
	args2Own := []string{"--home", home2, "join", server, "--no-service",
		"--token-file", humanToken, "--member", "alice", "--runtime", "qualified=fake", "--text"}
	if code := runCLI(ctx, args2Own, &stdout, &stderr, dialCommand, watchDeps{}, discover); code != 0 {
		t.Fatalf("second join with human.token exit=%d stderr=%s", code, &stderr)
	}
	profile2, err := readRemote(home2)
	if err != nil {
		t.Fatal(err)
	}
	if profile2.MemberID != "alice" || profile2.NodeID == "" || profile2.NodeID == profile1.NodeID {
		t.Fatalf("second profile = %+v (first was %+v)", profile2, profile1)
	}
}

// TestJoinLostAnswerKeepsPendingAndSuggestsRetry verifies that when the server's answer is lost
// (not an explicit refusal), join keeps join-pending and tells the user to repeat the invitation.
func TestJoinLostAnswerKeepsPendingAndSuggestsRetry(t *testing.T) {
	putJoinExecutables(t)
	home := t.TempDir()
	fake := &teamClientFake{join: func(kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{}, errors.New("connection reset by peer")
	}}
	dial := func(api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})
	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", "https://team.invalid", "--no-service",
		"--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice", "--runtime", "qualified=fake"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code == 0 {
		t.Fatalf("join succeeded despite transport error")
	}
	if !strings.Contains(stderr.String(), "join was not confirmed. Run `teuet --home "+quoteJoinHome(home)+" join` again with the same invitation") {
		t.Fatalf("lost answer stderr = %q", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(home, pendingJoin, remoteName)); err != nil {
		t.Fatalf("lost answer should keep %s for retry: %v", pendingJoin, err)
	}
	if _, err := os.Stat(filepath.Join(home, nodeagent.NodeConfigName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unconfirmed registration published node.json")
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI(t.Context(), []string{"--home", home, "join", "--no-service"}, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("resume exit=%d: %s", code, &stderr)
	}
	settings, err := readNodeConfig(home)
	if err != nil || len(settings.Runtimes) != 1 || settings.Runtimes[0].Name != "qualified" ||
		settings.UpgradePolicy.Mode != nodeagent.UpgradeModeAuto || strings.Count(stdout.String(), "upgrade_policy") != 1 {
		t.Fatalf("recovered settings = %+v, %v", settings, err)
	}
}

func TestJoinRefusals(t *testing.T) {
	server, mint := joinTestServer(t)
	raw, err := readTokenFile(mint())
	if err != nil {
		t.Fatal(err)
	}
	link := joinURL(server, "alice", raw)
	home := filepath.Join(t.TempDir(), "new home")
	retry := "teuet --home " + quoteJoinHome(home) + " join"
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})
	file := joinTokenFile(t, link)
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	offline := httptest.NewServer(nil)
	offline.Close()
	t.Run("checkout assignment", func(t *testing.T) {
		// The default home is selected by the checkout, even without --home.
		testcmd.EmptyGitHome(t)
		base, err := homePath("")
		if err != nil {
			t.Fatal(err)
		}
		runGit(t, ".", "init")
		var out bytes.Buffer
		args := []string{"join", joinURL(server, "bob", raw), "--runtime", "none"}
		if code := runCLI(t.Context(), args, &out, &out, dialCommand, watchDeps{}, discover); code == 0 ||
			!strings.Contains(out.String(), "invitation is for") {
			t.Fatalf("checkout join exit=%d: %s", code, &out)
		}
		if _, err := os.Stat(filepath.Join(base, "projects.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused join assigned a project: %v", err)
		}
	})
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"both missing", []string{link}, []string{"Git", "agent program"}},
		{"missing Git", []string{link, "--runtime", "fake=adapter"}, []string{"Git"}},
		{"invalid link", []string{server + "/join#token=" + raw}, []string{"invalid invitation link"}},
		{"public file", []string{"--link-file", file}, []string{"private", "--link-file"}},
		{"no agent", []string{link}, []string{"agent program"}},
		{"wrong member", []string{joinURL(server, "bob", raw), "--runtime", "fake=adapter"}, []string{"invitation is for"}},
		{"unreachable", []string{joinURL(offline.URL, "alice", raw), "--runtime", "fake=adapter"}, []string{"connect"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "public file" && runtime.GOOS == "windows" {
				t.Skip("Unix file permissions")
			}
			switch tc.name {
			case "both missing":
				t.Setenv("PATH", t.TempDir())
			case "missing Git":
				putFakeExecutables(t, "codex")
			default:
				putJoinExecutables(t)
			}
			var out bytes.Buffer
			args := append([]string{"--home", home, "join"}, tc.args...)
			code := runCLI(t.Context(), args, &out, &out, dialCommand, watchDeps{}, discover)
			if code == 0 || strings.Contains(out.String(), raw) || !strings.Contains(out.String(), retry) {
				t.Errorf("exit=%d output=%q", code, &out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in %q", want, &out)
				}
			}
			if files, err := os.ReadDir(home); !errors.Is(err, os.ErrNotExist) && (err != nil || len(files) != 0) {
				t.Errorf("refusal changed home: %v, %v", files, err)
			}
		})
	}
	var out bytes.Buffer
	// An earlier request may have reached a server that never answered. A
	// corrected link must be able to use the same home and invitation.
	fake := &teamClientFake{join: func(kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{}, io.EOF
	}}
	dial := func(api.ClientConfig) (commandClient, error) { return fake, nil }
	bad := []string{"--home", home, "join", joinURL(offline.URL, "alice", raw), "--runtime", "fake=adapter"}
	if code := runCLI(t.Context(), bad, &out, &out, dial, watchDeps{}, discover); code == 0 ||
		!strings.Contains(out.String(), "join was not confirmed") {
		t.Fatalf("lost response exit=%d: %s", code, &out)
	}
	out.Reset()
	args := []string{"--home", home, "join", link, "--runtime", "none"}
	if code := runCLI(t.Context(), args, &out, &out, dialCommand, watchDeps{}, discover); code != 0 {
		t.Fatalf("corrected join exit=%d: %s", code, &out)
	}
	out.Reset()
	args[3] = joinURL(server, "bob", raw)
	if code := runCLI(t.Context(), args, &out, &out, dialCommand, watchDeps{}, discover); code == 0 ||
		!strings.Contains(out.String(), "different team or member") || !strings.Contains(out.String(), retry) {
		t.Fatalf("different member exit=%d: %s", code, &out)
	}
}

func putJoinExecutables(t *testing.T, names ...string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	putFakeExecutables(t, names...)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(git, filepath.Join(os.Getenv("PATH"), "git")); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+filepath.Dir(git))
}

func TestWindowsRegistrationCapabilities(t *testing.T) {
	for _, tc := range []struct {
		goos           string
		declared, want []string
	}{
		{"windows", nil, []string{"windows"}},
		{"windows", []string{"git"}, []string{"git", "windows"}},
		{"windows", []string{"windows"}, []string{"windows"}},
		{"linux", []string{"git"}, []string{"git"}},
	} {
		args := []string{"--runtime", "fake"}
		joinArgs := []string{"--runtime", "fake=fake"}
		for _, cap := range tc.declared {
			args = append(args, "--capability", cap)
			joinArgs = append(joinArgs, "--capability", cap)
		}
		join, err := parseJoinArgs(joinArgs, tc.goos)
		if err != nil || !slices.Equal(join.request.Node.Capabilities, tc.want) {
			t.Fatalf("%s join %v: got %+v, error %v, want %v", tc.goos, tc.declared, join.request.Node, err, tc.want)
		}
		register, err := parseNodeRegisterArgs(args, tc.goos)
		if err != nil || !slices.Equal(register.registration.Capabilities, tc.want) {
			t.Fatalf("%s node register %v: got %v, error %v, want %v", tc.goos, tc.declared, register.registration.Capabilities, err, tc.want)
		}
	}
}

func TestJoinWithoutRuntimeRegistersButIsUnready(t *testing.T) {
	putJoinExecutables(t)
	home := t.TempDir()
	server, mintInvite := joinTestServer(t)
	args := []string{"--home", home, "join", server, "--no-service", "--json",
		"--token-file", mintInvite(), "--member", "alice", "--node", "alice-node"}
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), args, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("join exit=%d: %s", code, &stderr)
	}
	var joined joinOutput
	if err := json.Unmarshal(stdout.Bytes(), &joined); err != nil {
		t.Fatal(err)
	}
	if joined.Node == nil || joined.Node.ID != "alice-node" {
		t.Fatal("join did not register the node")
	}
	if joined.NodeDoctor.OK || !strings.Contains(joined.NextCommand, "install a supported vendor CLI") {
		t.Fatalf("join readiness=%t, hint=%q", joined.NodeDoctor.OK, joined.NextCommand)
	}

	stdout.Reset()
	if code := Run(t.Context(), []string{"--home", home, "join", "--no-service", "--text"}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("repeat join exit=%d: %s", code, &stderr)
	}
	if !strings.Contains(stdout.String(), joined.NextCommand) || strings.Contains(stdout.String(), "this machine is ready") {
		t.Fatalf("join text does not explain the missing runtime: %s", &stdout)
	}
}

func TestJoinPreservesExistingUpgradePolicy(t *testing.T) {
	putJoinExecutables(t)
	server, invite := joinTestServer(t)
	home := t.TempDir()
	join := func(args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args = append([]string{"--home", home, "node", "join", "--no-service", "--runtime", "none", "--text"}, args...)
		if code := Run(t.Context(), args, nil, &stdout, &stderr); code != 0 || strings.Contains(stdout.String(), "upgrade_policy") {
			t.Fatalf("join exit=%d stdout=%s stderr=%s", code, &stdout, &stderr)
		}
	}
	check := func(policy string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(home, nodeagent.NodeConfigName))
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			Policy string `json:"upgrade_policy"`
		}
		if err := json.Unmarshal(data, &saved); err != nil || saved.Policy != policy {
			t.Fatalf("join changed policy %q to %q (%v)", policy, saved.Policy, err)
		}
	}
	writeNodeConfig(t, home, "{}")
	join(server, "--token-file", invite(), "--member", "alice")
	check("")
	for _, policy := range []string{"notify", "pinned v0.16.0", "", "auto"} {
		config := "{}"
		if policy != "" {
			config = `{"upgrade_policy":"` + policy + `"}`
		}
		writeNodeConfig(t, home, config)
		join()
		check(policy)
	}
}

func TestJoinPositionalLinkFromFreshHome(t *testing.T) {
	server, mint := joinTestServer(t)
	raw, err := readTokenFile(mint())
	if err != nil {
		t.Fatal(err)
	}
	link := joinURL(server, "alice", raw)
	home := filepath.Join(t.TempDir(), "fresh")
	t.Setenv("TEUET_HOME", home)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	putJoinExecutables(t)
	run := func(args ...string) (int, string) {
		t.Helper()
		var output bytes.Buffer
		code := Run(t.Context(), append([]string{"join"}, args...), nil, &output, &output)
		if strings.Contains(output.String(), raw) || strings.Contains(output.String(), link) {
			t.Fatal("join disclosed the invitation")
		}
		return code, output.String()
	}
	if code, out := run(joinURL(server, "bob", raw), "--runtime", "none"); code != 1 ||
		!strings.Contains(out, "invitation is for") || !strings.Contains(out, "Use the name in the invitation") ||
		!strings.Contains(out, "ask a team owner for a new invitation") {
		t.Error("join did not explain how to recover from an invitation name mismatch")
	}
	if code, out := run(link, "--runtime", "none"); code != 0 || !strings.Contains(out, "You joined") || !strings.Contains(out, "install a supported vendor CLI") {
		t.Fatalf("fresh join = %d: %s", code, out)
	} else if strings.Count(out, `This machine upgrades itself when the server does, and you can set upgrade_policy in node.json to notify or "pinned <version>".`) != 1 {
		t.Fatalf("fresh join upgrade notice: %s", out)
	}
	settings, err := readNodeConfig(home)
	if err != nil || settings.UpgradePolicy.Mode != nodeagent.UpgradeModeAuto {
		t.Fatalf("fresh join policy = %v (%v)", settings.UpgradePolicy, err)
	}
	profile, err := readRemote(home)
	if err != nil || profile.MemberID != "alice" || profile.NodeID == "" {
		t.Fatalf("joined profile = %+v, %v", profile, err)
	}
	if code, out := run(link); code != 1 || !strings.Contains(out, "You joined") || strings.Contains(out, "upgrade_policy") {
		t.Fatalf("resume = %d: %s", code, out)
	}
	if resumed, err := readRemote(home); err != nil || resumed != profile {
		t.Fatalf("resume changed the profile: %+v (%v)", resumed, err)
	}
	if err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if bytes.Contains(data, []byte(raw)) {
			t.Fatal("join saved the invitation")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEUET_HOME", filepath.Join(t.TempDir(), "other"))
	if code, out := run(link, "--runtime", "none"); code != 1 || !strings.Contains(out, "another machine used this invitation") || !strings.Contains(out, "new invitation") {
		t.Fatalf("used invitation = %d: %s", code, out)
	}
	if code, _ := run("--repo", link, "--unknown"); code == 0 {
		t.Fatal("invalid arguments succeeded")
	}

	clock := &stubClock{at: testTime}
	expiry := clock.at.Add(time.Minute).Truncate(time.Microsecond)
	expiringServer, mintExpiring := joinTestServerWithExpiry(t, clock, &expiry)
	raw, err = readTokenFile(mintExpiring())
	if err != nil {
		t.Fatal(err)
	}
	clock.at = expiry
	link = joinURL(expiringServer, "alice", raw)
	if code, out := run(link, "--runtime", "none"); code != 1 || !strings.Contains(out, "invitation expired") || !strings.Contains(out, "new invitation") {
		t.Fatalf("expired invitation = %d: %s", code, out)
	}
}

func TestJoinRejectsInstallHooks(t *testing.T) {
	_, err := parseJoinArgs([]string{"--install-hooks", "--member", "alice", "--token-file", "token", "--repo", "r=/tmp/repo", "https://example.invalid"}, "linux")
	if err == nil || !strings.Contains(err.Error(), "not defined") {
		t.Fatalf("join --install-hooks: %v", err)
	}
}
