package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/mcp"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

type desktopFixture struct {
	*fleet
	cli                      *cliFixture
	git                      gitRepo
	repo                     domain.Repository
	server                   *httptest.Server
	root, invite, desktopCAS string
	objects                  cas.Store
	guide                    string
}

func newDesktop(t *testing.T) desktopFixture {
	t.Helper()
	guide, err := os.ReadFile("../docs/skills/teuet-setup/SKILL.md")
	check(t, err)
	root := t.TempDir()
	casRoot := filepath.Join(root, "server-objects")
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	signingKey := []byte("desktop-fixture-signing-key")
	objects, err := cas.NewLocal(cas.LocalConfig{
		Root: casRoot, BaseURL: "http://" + server.Listener.Addr().String(),
		SigningSecret: signingKey, Clock: &clock{at: fleetStart},
	})
	check(t, err)
	f := newM2FleetWithConfig(t, root, kernel.Config{CAS: objects})
	g := newGitRepo(t)
	g.commit("Starting point")
	repo := f.registerRepo(g)
	signingServer, err := api.NewServer(api.Config{
		Mode: "team", Service: f.l0, Clock: f.clock, CAS: objects, SigningSecret: signingKey,
	})
	check(t, err)
	server.Config.Handler = signingServer.Handler(api.TransportHTTP)
	server.Start()

	bin, err := buildTeuet()
	check(t, err)
	adapter := fakeBinary(t)
	tools := filepath.Join(root, "bin")
	check(t, os.Mkdir(tools, 0o700))
	check(t, os.Symlink(bin, filepath.Join(tools, "teuet")))
	for _, name := range []string{"sh", "git", "cat", "grep", "uptime"} {
		path, err := exec.LookPath(name)
		check(t, err)
		check(t, os.Symlink(path, filepath.Join(tools, name)))
	}
	home := filepath.Join(root, "desktop")
	invite := filepath.Join(root, "teuet-invite.token")
	t.Setenv("PATH", tools)
	t.Setenv("LC_ALL", "C")
	t.Setenv("HOME", root)
	t.Setenv("TEUET_HOME", home)
	t.Setenv("TEUET_NODE_TOKEN", "")
	t.Setenv("TEUET_PG", "")
	t.Setenv("TEUET_PG_REPLICA", "")
	t.Setenv("TEUET_SERVER", server.URL)
	t.Setenv("TEUET_MEMBER", "alice")
	t.Setenv("TEUET_INVITE_FILE", invite)
	t.Setenv("TEUET_RUNTIME", m1Runtime)
	t.Setenv("TEUET_ADAPTER", adapter)
	t.Setenv("TEUET_RUNTIME_SPEC", fakeRuntimeJSON(t, m1Runtime, "desktop-pool", fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh)))
	t.Setenv("TEUET_REPO", string(repo.ID)+"="+g.root)
	return desktopFixture{
		fleet: f.fleet, cli: &cliFixture{t: t, bin: bin, home: home},
		git: g, repo: repo, server: server, root: root, invite: invite,
		desktopCAS: filepath.Join(home, "cas"), objects: objects,
		guide: string(guide),
	}
}

func guideBlocks(guide string, languages ...string) []string {
	var blocks, lines []string
	fenced, collect := false, false
	for _, line := range strings.Split(guide, "\n") {
		if lang, ok := strings.CutPrefix(strings.TrimSpace(line), "```"); ok {
			if fenced && collect {
				blocks = append(blocks, strings.Join(lines, "\n"))
			}
			fenced = !fenced
			collect = fenced && slices.Contains(languages, strings.TrimSpace(lang))
			lines = nil
		} else if collect {
			lines = append(lines, line)
		}
	}
	return blocks
}

func guideCLIArgs(fields []string) []string {
	for len(fields) > 0 {
		switch flag, _, inline := strings.Cut(fields[0], "="); flag {
		case "--home", "--server", "--token-file":
			fields = fields[1:]
			if !inline && len(fields) > 0 {
				fields = fields[1:]
			}
		default:
			return fields
		}
	}
	return nil
}

// Select an example by its operation and run its original shell text.
func (f desktopFixture) guideCommand(words ...string) string {
	for _, block := range guideBlocks(f.guide, "sh", "bash", "") {
		for _, line := range strings.Split(strings.ReplaceAll(block, "\\\n", ""), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			if fields[0] == "teuet" {
				fields = append([]string{"teuet"}, guideCLIArgs(fields[1:])...)
			}
			if fields[0] == "printf" && !slices.ContainsFunc(fields[1:], func(arg string) bool {
				return strings.Trim(arg, `"`) == "$TEUET_RUNTIME_SPEC"
			}) {
				continue
			}
			if len(fields) >= len(words) && slices.Equal(fields[:len(words)], words) {
				return block
			}
		}
	}
	return ""
}

func (f desktopFixture) runGuideCommand(command string) []byte {
	f.t.Helper()
	if command == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(f.t.Context(), 15*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = f.root
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatalf("setup command %q: %v\n%s\n%s", command, err, stderr.String(), out)
	}
	return out
}

func (f desktopFixture) issueInvite() {
	f.t.Helper()
	const token = "desktop-invite-fixture"
	issueTeamToken(f.t, f.l0, owner, "alice", token, domain.TokenScope{InviteOnly: true})
	check(f.t, os.WriteFile(f.invite, []byte(token+"\n"), 0o600))
}

type desktopProfile struct {
	TokenDir string    `json:"token_dir"`
	NodeID   domain.ID `json:"node_id"`
}

func (f desktopFixture) profile() desktopProfile {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.cli.home, "remote.json"))
	check(f.t, err)
	return decodeJSON[desktopProfile](f.t, raw)
}

func (f desktopFixture) tokenFile(kind string) string {
	return filepath.Join(f.cli.home, f.profile().TokenDir, kind+".token")
}

func (f desktopFixture) client(kind string) *api.Client {
	f.t.Helper()
	raw, err := os.ReadFile(f.tokenFile(kind))
	check(f.t, err)
	return teamClient(f.t, f.server, strings.TrimSpace(string(raw)))
}

func (f desktopFixture) joinFromGuide() domain.ID {
	f.t.Helper()
	f.issueInvite()
	// The older join example uses prose placeholders and a relative invite file.
	join := strings.NewReplacer("<server>", `"$TEUET_SERVER"`, "<member>", `"$TEUET_MEMBER"`).Replace(f.guideCommand("teuet", "join"))
	f.runGuideCommand(join)
	equal(f.t, "join does not report a pool", len(f.pools()), 0)
	f.runGuideCommand(f.guideCommand("printf"))
	doctor := f.runGuideCommand(f.guideCommand("teuet", "node", "doctor"))
	if !strings.Contains(strings.Join(strings.Fields(string(doctor)), " "), "server ok reachable") {
		f.t.Fatalf("guide's node doctor produced no successful server diagnostic: %q", doctor)
	}
	equal(f.t, "doctor does not report a pool", len(f.pools()), 0)
	f.qualifyFromGuide()
	return f.profile().NodeID
}

func (f desktopFixture) qualifyFromGuide() {
	f.t.Helper()
	if cmd := f.guideCommand("teuet", "node", "run"); cmd != "" {
		f.qualify("sh", "-c", "exec "+strings.TrimSpace(cmd))
	}
}

func (f desktopFixture) joinRecoveryFixture() {
	f.t.Helper()
	f.issueInvite()
	f.cli.run("join", f.server.URL, "--member", "alice",
		"--token-file", f.invite, "--runtime", m1Runtime+"="+os.Getenv("TEUET_ADAPTER"), "--repo", os.Getenv("TEUET_REPO"))
	equal(f.t, "join does not report a pool", len(f.pools()), 0)
	config := `{"runtimes":[` + os.Getenv("TEUET_RUNTIME_SPEC") + `]}`
	check(f.t, os.WriteFile(filepath.Join(f.cli.home, "node.json"), []byte(config), 0o600))
	f.qualify(f.cli.bin, "--home", f.cli.home, "node", "run")
}

func (f desktopFixture) setGuideDossier(id domain.ID) {
	f.t.Helper()
	f.t.Setenv("TEUET_SERVER", f.server.URL)
	f.t.Setenv("TEUET_HUMAN_TOKEN_FILE", f.tokenFile("human"))
	f.t.Setenv("TEUET_DOSSIER", string(id))
}

func (f desktopFixture) dossierFromGuide(id domain.ID) desktopDossierView {
	f.t.Helper()
	f.setGuideDossier(id)
	view := decodeJSON[desktopDossierView](f.t, f.runGuideCommand(f.guideCommand("teuet", "dossier", "show")))
	equal(f.t, "shown dossier", view.Dossier.ID, id)
	return view
}

type desktopDossierView struct {
	Dossier      domain.Dossier       `json:"dossier"`
	Artifacts    []domain.Artifact    `json:"artifacts"`
	ProbeResults []domain.ProbeResult `json:"probe_results"`
	Runs         []struct {
		ID   domain.ID      `json:"id"`
		Role domain.RunRole `json:"role"`
	} `json:"runs"`
}

func (f desktopFixture) holdFromGuide(id domain.ID) domain.Ask {
	f.t.Helper()
	f.setGuideDossier(id)
	out := f.runGuideCommand(f.guideCommand("teuet", "ask", "open"))
	view := f.viewDossier(id)
	for _, ask := range view.Asks {
		if ask.State == domain.AskOpen && domain.AskBlocksWork(ask) {
			opened := decodeJSON[domain.Ask](f.t, out)
			equal(f.t, "reported recovery hold", opened.ID, ask.ID)
			f.t.Logf("L0 records an open blocking Ask for the dossier in state %s", view.Dossier.State)
			return ask
		}
	}
	f.t.Fatalf("L0 reports no open blocking Ask for the dossier after running the guide's recovery steps (state: %s)", view.Dossier.State)
	return domain.Ask{}
}

func (f desktopFixture) freshPool(pool domain.PoolSnapshot, node domain.ID) bool {
	return pool.NodeID == node && pool.ProbeOK != nil && *pool.ProbeOK &&
		pool.Circuit == domain.CircuitClosed && pool.Unavailable == "" &&
		pool.LastProbeAt != nil && pool.LastProbeAt.Equal(f.clock.Now())
}

func (f desktopFixture) qualify(command string, args ...string) {
	f.t.Helper()
	// Start with no eligible work for this node. Stop it before releasing the
	// item so the desktop is the first worker that can pull it.
	ctx, cancel := context.WithTimeout(f.ctx(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Env = append(os.Environ(), "TEUET_FAKE_REMAINING_UNITS=8", "TEUET_FAKE_CAPACITY_UNITS=10")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	check(f.t, cmd.Start())
	defer func() {
		check(f.t, cmd.Process.Signal(os.Interrupt))
		check(f.t, cmd.Wait())
	}()
	node := f.profile().NodeID
	f.cli.until("a fresh runtime pool probe", func() bool {
		if !slices.ContainsFunc(f.pools(), func(pool domain.PoolSnapshot) bool { return f.freshPool(pool, node) }) {
			return false
		}
		var heartbeat domain.NodeHeartbeat
		err := f.db.View(f.ctx(), func(r store.Reader) error {
			var err error
			heartbeat, err = r.NodeHeartbeat(f.ctx(), node)
			return err
		})
		return err == nil && heartbeat.Instance != "" && !heartbeat.Draining
	})
}

func (f desktopFixture) dispatch(checks ...domain.Check) domain.Dossier {
	f.t.Helper()
	operator := f.operatorMCP()
	var d domain.Dossier
	operator.call("dispatch", domain.DossierDraft{
		KRID: f.kr(), Owner: "alice", Weight: domain.WeightStandard,
		Intent:         domain.IntentDraft{Goal: "Deliver the desktop change", Acceptance: checks},
		RepoTargets:    []domain.RepoTarget{{RepoID: f.repo.ID, PathsHint: []string{"fixture.txt"}}},
		ComplexityTier: new(domain.ComplexityS),
	}, &d)
	f.sweep()
	return d
}

type desktopMCP struct {
	t    *testing.T
	in   *json.Encoder
	out  *json.Decoder
	id   int
	kill func()
}

func startDesktopMCP(t *testing.T, bin string, args ...string) *desktopMCP {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, args...)
	in, err := cmd.StdinPipe()
	check(t, err)
	out, err := cmd.StdoutPipe()
	check(t, err)
	cmd.Stderr = os.Stderr
	check(t, cmd.Start())
	stop := sync.OnceValues(func() (error, error) {
		killErr := cmd.Process.Kill()
		return killErr, cmd.Wait()
	})
	t.Cleanup(func() { stop() })
	kill := func() {
		killErr, waitErr := stop()
		check(t, killErr)
		var exit *exec.ExitError
		if !errors.As(waitErr, &exit) {
			t.Fatalf("MCP process did not terminate after kill: %v", waitErr)
		}
	}
	c := &desktopMCP{t: t, in: json.NewEncoder(in), out: json.NewDecoder(out), kill: kill}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	c.rpc("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "desktop-test", "version": "1"},
	}, &init)
	equal(t, "MCP protocol", init.ProtocolVersion, "2024-11-05")
	check(t, c.in.Encode(map[string]string{"jsonrpc": "2.0", "method": "notifications/initialized"}))
	return c
}

func (c *desktopMCP) rpc(method string, params any, result any) {
	c.t.Helper()
	c.id++
	check(c.t, c.in.Encode(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params}))
	var reply struct {
		JSONRPC string
		ID      int
		Result  json.RawMessage
		Error   json.RawMessage
	}
	if err := c.out.Decode(&reply); err != nil {
		c.t.Fatalf("MCP %s: %v", method, err)
	}
	equal(c.t, "response protocol", reply.JSONRPC, "2.0")
	equal(c.t, "response ID", reply.ID, c.id)
	if len(reply.Error) != 0 {
		c.t.Fatalf("MCP %s: %s", method, reply.Error)
	}
	check(c.t, json.Unmarshal(reply.Result, result))
}

func (c *desktopMCP) call(name string, args, result any) string {
	c.t.Helper()
	var reply struct {
		IsError bool
		Content []struct{ Type, Text string }
	}
	c.rpc("tools/call", map[string]any{"name": name, "arguments": args}, &reply)
	if len(reply.Content) != 1 || reply.Content[0].Type != "text" {
		c.t.Fatalf("MCP %s: %+v", name, reply)
	}
	if reply.IsError {
		if result != nil {
			c.t.Fatalf("MCP %s: %s", name, reply.Content[0].Text)
		}
		return reply.Content[0].Text
	}
	if result == nil {
		c.t.Fatalf("MCP %s unexpectedly succeeded: %s", name, reply.Content[0].Text)
	}
	check(c.t, json.Unmarshal([]byte(reply.Content[0].Text), result))
	return ""
}

func (c *desktopMCP) heartbeat(leases ...domain.LeaseHeartbeat) {
	c.t.Helper()
	var ack struct{ OK bool }
	c.call("heartbeat", kernel.HeartbeatRequest{Leases: leases}, &ack)
	equal(c.t, "heartbeat acknowledged", ack.OK, true)
}

func (f desktopFixture) run(id domain.ID) domain.Run {
	f.t.Helper()
	var run domain.Run
	f.view(func(r store.Reader) error {
		var err error
		run, err = r.Run(f.ctx(), id)
		return err
	})
	return run
}

func (c *desktopMCP) pull() kernel.PullLeaseResult {
	c.t.Helper()
	var lease kernel.PullLeaseResult
	c.call("next_item", kernel.PullLeaseRequest{OnlyRoles: []domain.RunRole{domain.RunWorker}}, &lease)
	return lease
}

func (f desktopFixture) mcp() *desktopMCP {
	f.t.Helper()
	return startDesktopMCP(f.t, f.cli.bin, "--home", f.cli.home, "mcp")
}

func (f desktopFixture) mcpFromGuide() *desktopMCP {
	f.t.Helper()
	return startDesktopMCP(f.t, "sh", "-c", "exec "+strings.TrimSpace(f.guideCommand("teuet", "mcp")))
}

func (f desktopFixture) operatorMCP() *desktopMCP {
	f.t.Helper()
	return startDesktopMCP(f.t, f.cli.bin, "--server", f.server.URL, "--token-file", f.tokenFile("human"), "mcp")
}

func (f desktopFixture) operatorFromGuide() *desktopMCP {
	f.t.Helper()
	for _, block := range guideBlocks(f.guide, "json") {
		var settings struct {
			MCPServers map[string]struct {
				Command string
				Args    []string
			}
		}
		if json.Unmarshal([]byte(block), &settings) != nil {
			continue
		}
		for _, operator := range settings.MCPServers {
			if len(guideCLIArgs(operator.Args)) == len(operator.Args) {
				continue
			}
			for i, arg := range operator.Args {
				switch arg {
				case "SERVER_URL", "<server>":
					operator.Args[i] = f.server.URL
				case "HUMAN_TOKEN_FILE", "operator.token":
					operator.Args[i] = f.tokenFile("human")
				}
			}
			return startDesktopMCP(f.t, operator.Command, operator.Args...)
		}
	}
	f.t.Fatal("no operator connection could be started from the guide's MCP configuration")
	return nil
}

func TestMCPDesktopJoinLeaseSubmit(t *testing.T) {
	f := newDesktop(t)
	node := f.joinFromGuide()
	client := f.mcpFromGuide()
	client.heartbeat()
	d := f.dispatch(
		domain.Check{ID: "content", Kind: domain.CheckProbe, Required: true, Spec: "grep -qx 'Desktop delivery' fixture.txt"},
		domain.Check{ID: "tracked", Kind: domain.CheckProbe, Required: true, Spec: "git ls-files --error-unmatch fixture.txt"},
	)
	lease := client.pull()
	if !lease.Leased || lease.Run == nil || lease.Run.DossierID == nil || lease.Brief == "" {
		var registered domain.Node
		f.view(func(r store.Reader) error {
			var err error
			registered, err = r.Node(f.ctx(), node)
			return err
		})
		t.Fatalf("next_item returned no usable worker lease (Leased=%t); joined node repositories=%v runtimes=%v, L0 pools=%+v",
			lease.Leased, registered.Repos, registered.Runtimes, f.pools())
	}
	run := lease.Run
	if run.LeaseExpiresAt == nil {
		t.Fatal("worker lease has no expiry")
	}
	equal(t, "leased dossier", *run.DossierID, d.ID)
	equal(t, "leasing node", run.NodeID, node)
	equal(t, "qualified pool", run.PoolID, domain.ID("desktop-pool"))
	if !slices.Equal(lease.RepoIDs, []domain.ID{f.repo.ID}) || lease.BaseRefs[f.repo.ID] == "" {
		t.Fatalf("lease omitted repository or base ref: %+v", lease)
	}
	f.advance(time.Second)
	client.heartbeat(domain.LeaseHeartbeat{RunID: run.ID, LeaseEpoch: run.LeaseEpoch})
	renewed := f.run(run.ID)
	if renewed.LeaseExpiresAt == nil || !renewed.LeaseExpiresAt.After(*run.LeaseExpiresAt) {
		t.Fatalf("heartbeat did not extend the lease: %v", renewed.LeaseExpiresAt)
	}

	f.git.run("switch", "-c", "fleet/desktop-delivery")
	oid := f.git.commit("Desktop delivery")
	f.git.run("switch", "main")
	artifact := f.uploadCommit(oid)

	var submitted domain.Run
	client.call("submit", kernel.RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact}, DeliverySHA256: &artifact.SHA256,
		ChangedPaths: []string{"fixture.txt"},
	}, &submitted)
	if submitted.ID != run.ID || submitted.Outcome == nil || *submitted.Outcome != domain.RunSucceeded {
		t.Fatalf("worker receipt was not accepted: %+v", submitted)
	}
	equal(t, "no probes before verifier", len(f.viewDossier(d.ID).ProbeResults), 0)
	f.sweep()
	agent := nodeagent.New(nodeagent.Config{NodeID: node, CASRoot: f.desktopCAS,
		RepoRoots: map[domain.ID]string{f.repo.ID: f.git.root}}, desktopVerifierClient{f.client("node")},
		nil, nil, nodeagent.NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(f.desktopCAS), f.clock)
	worked, err := agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "verifier ran", worked, true)

	view := f.dossierFromGuide(d.ID)
	if !slices.ContainsFunc(view.Artifacts, func(a domain.Artifact) bool {
		return a.SHA256 == artifact.SHA256 && a.CASRef == "cas:sha256:"+string(artifact.SHA256) &&
			a.Size == artifact.Size && a.Type == domain.ArtifactCommit && a.SchemaVer == 1 &&
			a.RetentionClass == "evidence" && a.SecretScan == domain.ScanClean
	}) {
		t.Fatalf("dossier receipt omitted the uploaded commit: %+v", view.Artifacts)
	}
	if len(view.ProbeResults) != len(d.Intent.Acceptance) {
		t.Fatalf("expected both probes, got %+v (runs: %+v)", view.ProbeResults, view.Runs)
	}
	var checkIDs []domain.ID
	for _, probe := range view.ProbeResults {
		equal(t, "probe result for "+string(probe.CheckID), probe.Result, domain.VerificationPass)
		equal(t, "probed delivery", probe.DeliverySHA256, artifact.SHA256)
		checkIDs = append(checkIDs, probe.CheckID)
		verifierRun := false
		for _, r := range view.Runs {
			if r.ID == probe.RunID && r.Role == domain.RunVerifier {
				verifierRun = true
				break
			}
		}
		if !verifierRun || probe.EvidenceSHA256 == "" {
			t.Fatalf("missing verifier evidence: %+v", probe)
		}
	}
	slices.Sort(checkIDs)
	if !slices.Equal(checkIDs, []domain.ID{"content", "tracked"}) {
		t.Fatalf("probe IDs = %v", checkIDs)
	}
	t.Log("desktop verifier passed both probes for the delivery staged locally and uploaded to L0")
}

type desktopVerifierClient struct{ *api.Client }

func (c desktopVerifierClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	req.OnlyRoles = []domain.RunRole{domain.RunVerifier}
	return c.Client.PullLease(ctx, req)
}

func (f desktopFixture) uploadCommit(oid string) domain.Artifact {
	f.t.Helper()
	artifact, err := plugin.PutCommit(f.desktopCAS, oid)
	check(f.t, err)
	_, err = f.objects.Stat(f.ctx(), artifact.SHA256)
	expectError(f.t, err, cas.ErrNotFound)
	check(f.t, nodeagent.UploadArtifactToPresignedURL(f.ctx(), f.client("node"), f.server.Client(), f.desktopCAS, artifact))
	got, err := f.objects.Get(f.ctx(), artifact.SHA256)
	check(f.t, err)
	framed, err := os.ReadFile(filepath.Join(f.desktopCAS, string(artifact.SHA256)))
	check(f.t, err)
	if !bytes.Equal(framed, []byte("commit\x001\x00"+oid+"\n")) {
		f.t.Fatal("staged commit does not match the documented envelope")
	}
	if !bytes.Equal(got, framed) {
		f.t.Fatal("uploaded bytes differ from the staged commit envelope")
	}
	return artifact
}

func TestMCPDroppedLeaseRecovered(t *testing.T) {
	f := newDesktop(t)
	f.joinRecoveryFixture()
	node := f.profile().NodeID
	client := f.mcp()
	client.heartbeat()
	d := f.dispatch()
	first := client.pull()
	if !first.Leased || first.Run == nil || first.Run.LeaseExpiresAt == nil {
		t.Fatalf("missing initial lease: %+v", first)
	}
	client.kill()

	restarted := f.mcp()
	equal(t, "item unavailable before expiry", restarted.pull().Leased, false)
	f.advance(first.Run.LeaseExpiresAt.Sub(f.clock.Now()) + time.Second)
	stale := domain.LeaseHeartbeat{RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch}
	restarted.heartbeat(stale)
	overdue := f.run(first.Run.ID)
	if overdue.LeaseExpiresAt == nil || !overdue.LeaseExpiresAt.Equal(*first.Run.LeaseExpiresAt) {
		t.Fatalf("stale heartbeat changed the expired deadline: %+v", overdue)
	}
	f.sweep()
	lost := f.run(first.Run.ID)
	if lost.Outcome == nil || *lost.Outcome != domain.RunLeaseLost || lost.LeaseEpoch <= first.Run.LeaseEpoch {
		t.Fatalf("expired lease was not fenced: %+v", lost)
	}

	t.Logf("L0 marked the expired run %s and left the dossier in state %s", *lost.Outcome, f.dossier(d.ID).State)
	hold := f.holdFromGuide(d.ID)
	f.qualifyFromGuide()
	if !slices.ContainsFunc(f.pools(), func(p domain.PoolSnapshot) bool { return f.freshPool(p, node) }) {
		t.Fatal("L0 has no fresh pool probe after following the guide's recovery steps")
	}
	restarted.heartbeat()
	equal(t, "item held while the pool qualified", restarted.pull().Leased, false)
	var answered domain.Ask
	f.operatorMCP().call("answer", kernel.AskAnswer{AskID: hold.ID, Option: "resume"}, &answered)
	equal(t, "answered recovery hold", answered.ID, hold.ID)
	if answered.State != domain.AskAnswered || answered.AnswerOption == nil || *answered.AnswerOption != "resume" {
		t.Fatalf("operator did not resume the held item: %+v", answered)
	}
	f.sweep()
	again := restarted.pull()
	if !again.Leased || again.Run == nil || again.Run.ID == first.Run.ID || again.Run.DossierID == nil {
		t.Fatalf("missing fresh lease: %+v", again)
	}
	equal(t, "re-leased dossier", *again.Run.DossierID, d.ID)
	equal(t, "rework count", f.dossier(d.ID).ReworkCount, 0)

	f.git.run("switch", "-c", "fleet/desktop-recovery")
	artifact := f.uploadCommit(f.git.commit("Recovered delivery"))
	receipt := kernel.RunReceipt{
		RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact}, DeliverySHA256: &artifact.SHA256, ChangedPaths: []string{"fixture.txt"},
	}
	message := restarted.call("submit", receipt, nil)
	if !strings.Contains(message, "stale_epoch") && !strings.Contains(message, kernel.ErrStaleEpoch.Error()) {
		t.Fatalf("stale submit returned %q", message)
	}
	equal(t, "old run stayed lost", *f.run(first.Run.ID).Outcome, domain.RunLeaseLost)

	replacement := again.Run
	if replacement.LeaseExpiresAt == nil {
		t.Fatal("replacement lease has no expiry")
	}
	f.advance(time.Second)
	restarted.heartbeat(domain.LeaseHeartbeat{RunID: replacement.ID, LeaseEpoch: replacement.LeaseEpoch})
	renewed := f.run(replacement.ID)
	if renewed.LeaseExpiresAt == nil || !renewed.LeaseExpiresAt.After(*replacement.LeaseExpiresAt) {
		t.Fatalf("replacement heartbeat did not extend the lease: %+v", renewed)
	}

	receipt.RunID, receipt.LeaseEpoch = again.Run.ID, again.Run.LeaseEpoch
	var submitted domain.Run
	restarted.call("submit", receipt, &submitted)
	equal(t, "replacement receipt", submitted.ID, again.Run.ID)
	if submitted.Outcome == nil || *submitted.Outcome != domain.RunSucceeded {
		t.Fatalf("replacement receipt failed: %+v", submitted)
	}
	t.Log("L0 rejected the stale receipt and accepted submission on the fresh, renewed lease")
}

func TestSetupSkillCommandsRun(t *testing.T) {
	f := newDesktop(t)
	f.runGuideCommand(f.guideCommand("teuet", "version"))
	node := f.joinFromGuide()
	worker := f.mcpFromGuide()
	var list struct{ Tools []struct{ Name string } }
	worker.rpc("tools/list", nil, &list)
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"heartbeat", "next_item", "submit"}) {
		t.Fatalf("node tools = %v", names)
	}
	worker.heartbeat()
	client := f.operatorFromGuide()
	var progress domain.NowView
	client.call("progress", struct{}{}, &progress)
	var health []mcp.NodeHealth
	client.call("node_health", struct{}{}, &health)
	i := slices.IndexFunc(health, func(h mcp.NodeHealth) bool { return h.NodeID == node })
	if i < 0 || !health[i].Healthy {
		t.Fatalf("operator node_health did not report the joined node as healthy: %+v", health)
	}
	h := health[i]
	if h.Strays.Unavailable == "" || h.Bytes.Unavailable == "" || h.LoadAverage.Unavailable == "" {
		t.Fatalf("node_health omitted diagnosis reasons: %+v", h)
	}
	t.Logf("operator node_health reported the joined node healthy with diagnosis reasons for strays, bytes, and load")
	var pools []domain.PoolSnapshot
	if progress.Pools.Value != nil {
		pools = *progress.Pools.Value
	}
	if !slices.ContainsFunc(pools, func(p domain.PoolSnapshot) bool { return f.freshPool(p, node) }) {
		t.Fatalf("operator progress reports no qualified pool for the joined node after guide setup (pools: %+v, unavailable: %q)",
			pools, progress.Pools.Unavailable)
	}

	d := f.dispatch()
	f.dossierFromGuide(d.ID)
	f.holdFromGuide(d.ID)
	load := f.runGuideCommand(f.guideCommand("uptime"))
	if matched, _ := regexp.Match(`load averages?:[[:space:]]+[0-9]`, load); !matched {
		t.Fatalf("guide's uptime produced no load average: %q", load)
	}
	t.Log("local doctor reported server reachability and uptime reported a load average")
}
