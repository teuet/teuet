package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	putFakeExecutables(t, "claude", "agy", "grok", "teuet-runtime-claude", "teuet-runtime-grok")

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
	putFakeExecutables(t, "claude", "codex", "agy", "grok")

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
	view := domain.NowView{ContractVersion: domain.ReadContractVersion, AsOf: testTime, Nodes: measured([]domain.NodeStatus{never, stale})}
	text := formatNowWithOptions(encodeNow(view), false)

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
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice", "--node", "node-1",
		"--runtime", "qualified=fake", "--json"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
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
	output, err := exec.CommandContext(t.Context(), "sh", "-c", `teuet() { printf '%s\n' "$@"; }
`+cmds[0]).CombinedOutput()
	if err != nil {
		t.Fatalf("run hint: %v: %s", err, output)
	}
	fields := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	if !slices.Equal(fields, []string{"--home", home, "node", "doctor"}) {
		t.Fatalf("repair command arguments = %q", fields)
	}
}

// TestJoinSkipReasonTruncated covers requirement 9: a runtime's skip reason in the join report is
// its vendor error's first line, clipped to 160 runes, never the raw multi-line text a vendor CLI
// can dump (observed ~600 characters for one runtime).
func TestJoinSkipReasonTruncated(t *testing.T) {
	putFakeExecutables(t, "claude", "agy", "teuet-runtime-agy")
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
func TestSecondJoinKeepsDeclaredModels(t *testing.T) {
	home := t.TempDir()
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}}
	dial := func(api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime {
		return nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
	})
	join := func() {
		t.Helper()
		var stderr bytes.Buffer
		if code := runCLI(t.Context(), []string{"--home", home, "join", "https://team.invalid", "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "alice",
			"--node", "alice-node", "--runtime", "grok=sh grok"}, io.Discard, &stderr, dial, watchDeps{}, discover); code != 0 {
			t.Fatalf("join exit=%d stderr=%s", code, &stderr)
		}
	}
	join()
	if err := os.WriteFile(filepath.Join(home, nodeagent.NodeConfigName), []byte(`{"concurrency":3,"runtimes":[`+grokDeclaration+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	join()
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
