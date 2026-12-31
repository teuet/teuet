package integration

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

// The CAS package tests the signature itself. This mock checks that the node
// uses the query-signed object endpoint and sends exactly the addressed bytes.
type fixtureS3 struct {
	mu      sync.Mutex
	objects map[domain.Hash][]byte
}

func (s *fixtureS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	digest, ok := strings.CutPrefix(r.URL.Path, "/m3-fixtures/objects/")
	if !ok || len(digest) != 64 || !domain.ValidOID(digest) {
		http.NotFound(w, r)
		return
	}
	hash := domain.Hash(digest)
	if r.Method == http.MethodPut {
		q := r.URL.Query()
		signed := q.Get("X-Amz-Signature")
		if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" ||
			!strings.HasPrefix(q.Get("X-Amz-Credential"), "fixture-access/") ||
			len(signed) != 64 || !domain.ValidOID(signed) || r.Header.Get("Authorization") != "" {
			http.Error(w, "expected a SigV4 query-signed upload", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(body)) != digest {
			http.Error(w, "object does not match its address", http.StatusBadRequest)
			return
		}
		if _, status := cas.ScanContent(domain.ArtifactLog, body); status != domain.ScanClean {
			http.Error(w, "object contains an unredacted secret", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.objects[hash] = body
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body := s.object(hash)
	if body == nil {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *fixtureS3) object(hash domain.Hash) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects[hash]
}

func newFixtureS3(t *testing.T) cas.Store {
	t.Helper()
	s3Server := httptest.NewServer(&fixtureS3{objects: make(map[domain.Hash][]byte)})
	t.Cleanup(s3Server.Close)
	objects, err := cas.NewS3(cas.S3Config{
		Endpoint: s3Server.URL, Bucket: "m3-fixtures", Prefix: "objects", Region: "us-east-1",
		AccessKeyID: "fixture-access", SecretAccessKey: "fixture-signing-key", UsePathStyle: true, Clock: &clock{at: fleetStart},
	})
	check(t, err)
	return objects
}

func writeJoinInput(t *testing.T, input string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "invitation")
	check(t, os.WriteFile(path, []byte(input+"\n"), 0o600))
	return path
}

func TestM3JoinRemoteNodeAndPresignedCAS(t *testing.T) {
	t.Parallel()
	testJoinRemoteNode(t, newArtifactServer(t))
}

func TestJoinRemoteNodeUploadsToS3(t *testing.T) {
	t.Parallel()
	server := newArtifactServer(t)
	server.objects = newFixtureS3(t)
	testJoinRemoteNode(t, server)
}

func testJoinRemoteNode(t *testing.T, server *artifactServer) {
	t.Helper()
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{CAS: server.objects})
	g := newGitRepo(t)
	g.commit("Remote node starting point")
	repo := f.registerRepo(g)
	const inviteRaw, ownerRaw = "m3-invite-fixture", "m3-operator-fixture"
	const member domain.ID = "joined-member"
	const nodeID domain.ID = "joined-node"
	invite := issueTeamToken(t, f.l0, owner, member, inviteRaw, domain.TokenScope{InviteOnly: true})
	issueTeamToken(t, f.l0, owner, owner.ID, ownerRaw, domain.TokenScope{})
	server.serve(t, f.l0, f.clock)
	issuer := teamClient(t, server.Server, ownerRaw)
	before, err := issuer.EvolutionView(f.ctx())
	check(t, err)

	bin, err := buildTeuet()
	check(t, err)
	p := &cliFixture{t: t, bin: bin, home: filepath.Join(t.TempDir(), "joined-home")}
	invitePath := filepath.Join(t.TempDir(), "invite.token")
	check(t, os.WriteFile(invitePath, []byte(inviteRaw+"\n"), 0o600))
	runtime := fakeRuntimeJSON(t, m1Runtime, "joined-pool", fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh))
	joinedJSON := p.runJSON("join", server.URL, "--no-service", "--token-file", invitePath, "--member", string(member),
		"--node", string(nodeID), "--runtime", runtime, "--repo", string(repo.ID)+"="+g.root, "--bind-l3")
	joined := decodeJSON[kernel.JoinResult](t, joinedJSON)
	equal(t, "joined member", joined.Member.ID, member)
	if joined.Node == nil || joined.ActiveRouter == nil || joined.ActivePolicy == nil || joined.L3Token == nil {
		t.Fatal("join omitted node, L3 credential or team genome")
	}
	equal(t, "joined node", joined.Node.ID, nodeID)
	equal(t, "default quota sharing", joined.Node.QuotaSharing, domain.QuotaOwnOnly)
	if !slices.Equal(joined.Node.Runtimes, []string{m1Runtime}) || !slices.Equal(joined.Node.AcceptFrom, []domain.ID{member}) {
		t.Fatalf("join omitted qualified runtime or owner-only admission: %+v", joined.Node)
	}
	equal(t, "inherited router", joined.ActiveRouter.Label, before.ActiveRouter.Label)
	equal(t, "inherited policy", joined.ActivePolicy.Label, before.ActivePolicy.Label)
	creds := assertJoinedCredentials(t, f, p, joinedJSON, joined, invite)
	_, err = teamClient(t, server.Server, inviteRaw).Join(f.ctx(), kernel.JoinRequest{MemberID: member})
	expectError(t, err, kernel.ErrForbidden)
	human := teamClient(t, server.Server, creds[domain.PrincipalHuman])
	me, err := human.Me(f.ctx())
	check(t, err)
	equal(t, "joined human authenticates", me.Auth.Principal.ID, member)
	l3 := teamClient(t, server.Server, creds[domain.PrincipalL3])
	me, err = l3.Me(f.ctx())
	check(t, err)
	equal(t, "joined L3 authenticates", me.Auth.Principal, joined.L3Token.Principal)

	const probeSecret = "fixture-secret-1234567890"
	d, err := human.CreateDossier(f.ctx(), domain.DossierDraft{
		KRID: f.keyResult, Owner: member,
		Intent: domain.IntentDraft{Goal: "Deliver through the joined node", Acceptance: []domain.Check{{
			ID: "redaction-probe", Kind: domain.CheckProbe,
			Spec:       "test -f delivery.txt && printf 'fixture probe: Authorization: Bearer %s%s\\n' fixture-secret- 1234567890",
			Required:   true,
			FailOnBase: true,
		}}},
		RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"delivery.txt"}}},
	})
	check(t, err)
	target := "refs/heads/main"
	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	ask, err := human.OpenAsk(f.ctx(), kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: "side_effect_authorization:" + string(opID),
		Question:     "Publish the verified fixture change?", Options: []string{"approve", "deny"},
	})
	check(t, err)
	_, err = human.AnswerAsk(f.ctx(), kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
	check(t, err)

	node := p.startProcess("joined-node", []string{
		"TEUET_FAKE_REMAINING_UNITS=8", "TEUET_FAKE_CAPACITY_UNITS=10", "TEUET_FAKE_COST=0.05",
	}, "node", "run", "--heartbeat-interval", "100ms", "--poll-interval", "50ms")
	p.watcherLog = node.logPath
	var final domain.DossierView
	defer func() {
		if t.Failed() {
			t.Logf("last dossier state: %s (%s), attempts: %+v", final.Dossier.State, final.Dossier.WaitingOn, final.Attempts)
			t.Logf("pools: %+v", f.pools())
			for _, row := range f.audit() {
				if row.Detail.ReasonCode != "" {
					t.Logf("%s %s: %s", row.Kind, row.EntityID, row.Detail.ReasonCode)
				}
			}
			for _, run := range final.Runs {
				t.Logf("run %s: role=%s epoch=%d outcome=%v", run.ID, run.Role, run.LeaseEpoch, run.Outcome)
			}
		}
	}()
	p.poll("joined node to verify, publish and confirm", func() bool {
		f.sweep()
		final, err = human.DossierView(f.ctx(), d.ID)
		check(t, err)
		select {
		case <-node.done:
			log, _ := os.ReadFile(node.logPath)
			t.Fatalf("joined node exited: %s", tail(log, 4000))
		default:
		}
		return len(final.ProbeResults) != 0 && final.Dossier.State == domain.DossierConfirmed
	})
	node.stop()
	if final.Dossier.Delivery == nil {
		t.Fatal("node ran the probe without a recorded delivery")
	}
	var worker domain.ID
	var redacted bool
	for _, run := range final.Runs {
		if run.Role == domain.RunWorker && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			equal(t, "worker ran on the joined node", run.NodeID, nodeID)
			if run.LeaseEpoch <= 0 {
				t.Fatalf("worker %s finished without a fenced lease", run.ID)
			}
			worker = run.ID
		}
	}
	for _, art := range final.Artifacts {
		body, err := server.objects.Get(f.ctx(), art.SHA256)
		if err != nil {
			t.Fatalf("ledger artifact %s was not uploaded: %v", art.SHA256, err)
		}
		if bytes.Contains(body, []byte(probeSecret)) {
			t.Fatal("the store holds an unredacted fixture secret")
		}
		if art.SecretScan == domain.ScanRedacted && bytes.Contains(body, []byte("fixture probe: Authorization: [REDACTED]")) {
			redacted = true
		}
	}
	if worker == "" {
		t.Fatal("joined node did not finish a worker lease")
	}
	equal(t, "published Git content", g.run("show", "HEAD:delivery.txt"), "run="+string(worker))
	equal(t, "acceptance probe outcome", final.ProbeResults[0].Result, domain.VerificationPass)
	equal(t, "probe content was redacted before direct upload", redacted, true)
	download, err := human.ArtifactContent(f.ctx(), final.Dossier.Delivery.ArtifactSHA256)
	check(t, err)
	if len(download) == 0 {
		t.Fatal("delivery artifact is unreadable through the remote API")
	}
	if final.Dossier.State != domain.DossierConfirmed {
		_, err = human.RecordVerdict(f.ctx(), kernel.VerdictRequest{
			DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: final.Dossier.Delivery.ArtifactSHA256,
			Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, Reason: "Verified remote delivery",
			IdempotencyKey: "joined-node-acceptance",
		})
		check(t, err)
	}
	equal(t, "remote delivery confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
	pairedEvents(t, f.db)
}

func assertJoinedCredentials(t *testing.T, f *m2Fleet, p *cliFixture, reply []byte, joined kernel.JoinResult, invite domain.PrincipalToken) map[domain.PrincipalKind]string {
	t.Helper()
	profileBytes, err := os.ReadFile(filepath.Join(p.home, "remote.json"))
	check(t, err)
	profile := decodeJSON[struct {
		TokenDir string `json:"token_dir"`
	}](t, profileBytes)
	creds := make(map[domain.PrincipalKind]string)
	seen := make(map[string]bool)
	for _, kind := range []domain.PrincipalKind{domain.PrincipalHuman, domain.PrincipalL3, domain.PrincipalNode} {
		path := filepath.Join(p.home, profile.TokenDir, string(kind)+".token")
		info, err := os.Stat(path)
		check(t, err)
		equal(t, "private "+string(kind)+" credential file", info.Mode().Perm(), 0o600)
		body, err := os.ReadFile(path)
		check(t, err)
		raw := strings.TrimSpace(string(body))
		if len(raw) != 64 || !domain.ValidOID(raw) || seen[raw] {
			t.Fatalf("invalid or reused %s credential", kind)
		}
		seen[raw], creds[kind] = true, raw
		if bytes.Contains(reply, []byte(raw)) || bytes.Contains(profileBytes, []byte(raw)) {
			t.Fatalf("raw %s credential escaped its credential file", kind)
		}
	}
	f.view(func(r store.Reader) error {
		for kind, id := range map[domain.PrincipalKind]domain.ID{
			domain.PrincipalHuman: joined.HumanToken.ID, domain.PrincipalL3: joined.L3Token.ID,
		} {
			tok, err := r.Token(f.ctx(), id)
			if err != nil {
				return err
			}
			equal(t, "ledger hashes the "+string(kind)+" credential", tok.TokenHash == api.TokenHash(creds[kind]), true)
		}
		node, err := r.Node(f.ctx(), joined.Node.ID)
		if err != nil {
			return err
		}
		equal(t, "ledger hashes the node credential", node.TokenHash == api.TokenHash(creds[domain.PrincipalNode]), true)
		token, err := r.Token(f.ctx(), invite.ID)
		if err == nil && token.RevokedAt == nil {
			t.Fatal("join did not consume the invite")
		}
		return err
	})
	return creds
}

func TestProjectHomeAcrossCheckouts(t *testing.T) {
	bin, err := buildTeuet()
	check(t, err)
	home := t.TempDir()
	run := func(dir string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	first, second := newGitRepo(t), newGitRepo(t)
	first.commit("base")
	out, err := run(first.root, "home")
	check(t, err)
	equal(t, "no project spaces", out, "")
	for _, repo := range []gitRepo{first, second} {
		_, err := run(repo.root, "init", "--owner", "alice")
		check(t, err)
		equal(t, "checkout status", repo.run("status", "--porcelain"), "")
	}
	homes, err := filepath.Glob(filepath.Join(home, ".teuet", "projects", "checkout-*"))
	check(t, err)
	equal(t, "separate project spaces", len(homes), 2)
	for _, dir := range homes {
		info, err := os.Stat(dir)
		check(t, err)
		equal(t, "private project space", info.Mode().Perm(), os.FileMode(0o700))
	}
	spaces, err := run(first.root, "home")
	check(t, err)
	if !strings.Contains(spaces, first.root) || !strings.Contains(spaces, second.root) {
		t.Fatalf("spaces omit a repository: %s", spaces)
	}
	worktree := filepath.Join(t.TempDir(), "linked")
	first.run("worktree", "add", "--detach", worktree)
	_, err = run(worktree, "init", "--owner", "alice")
	check(t, err)
	got, err := run(worktree, "home")
	check(t, err)
	equal(t, "linked worktree shares its space", got, spaces)

	moved := filepath.Join(filepath.Dir(first.root), "moved")
	check(t, os.Rename(first.root, moved))
	got, err = run(moved, "init", "--owner", "alice")
	if err == nil || !strings.Contains(got, first.root) || !strings.Contains(got, moved) {
		t.Fatalf("moved checkout: %q (%v)", got, err)
	}
	t.Setenv("TEUET_HOME", homes[0])
	_, err = run(moved, "init", "--owner", "alice")
	check(t, err)
	_, err = run(moved, "--home", home, "init", "--owner", "alice")
	check(t, err)
}

func TestJoinInvitationRepairsAndStartsService(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("uses a fake systemd user service")
	}
	bin, err := buildTeuet()
	check(t, err)
	home := testutil.SocketDir(t)
	commands := filepath.Join(home, "bin")
	check(t, os.Mkdir(commands, 0o700))
	check(t, os.Symlink(fakeBinary(t), filepath.Join(commands, "teuet-runtime-codex")))
	check(t, os.Symlink("/bin/true", filepath.Join(commands, "codex")))
	serviceLog := filepath.Join(home, "service.log")
	check(t, os.WriteFile(filepath.Join(commands, "systemctl"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SERVICE_LOG\"\n"), 0o700))

	artifacts := newArtifactServer(t)
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{CAS: artifacts.objects})
	checkoutDir, err := os.MkdirTemp(home, "repo-")
	check(t, err)
	registered, checkout := newGitRepo(t), newGitRepoAt(t, checkoutDir)
	registered.commit("server base")
	registered.run("remote", "add", "origin", "https://alice:fixture-secret@example.invalid/team/project.git")
	repo := f.registerRepo(registered)
	checkout.run("remote", "add", "origin", "bob@example.invalid:team/project")
	const token = "fixture-invitation-for-bob"
	issueTeamToken(t, f.l0, owner, "bob", token, domain.TokenScope{InviteOnly: true})
	server, err := api.NewServer(api.Config{Service: f.l0, Clock: f.clock, CAS: artifacts.objects, SigningSecret: artifacts.key})
	check(t, err)
	handler := server.Handler(api.TransportHTTP)
	var joins atomic.Int32
	artifacts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/join" || joins.Add(1) != 1 {
			handler.ServeHTTP(w, r)
			return
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		if response.Code != http.StatusOK {
			t.Errorf("join request returned %d: %s", response.Code, response.Body)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	artifacts.Start()
	script := filepath.Join(home, "trial.sh")
	check(t, os.WriteFile(script, []byte(`case "$TEUET_RUN_ROLE" in
worker) printf '%s\n' ready > "$TEUET_OUTPUT_DIR/result.txt" ;;
reviewer) printf '%s\n' 'Reviewed result.txt:1.' 'Review-Disposition: approve' ;;
esac
`), 0o700))
	env := append(os.Environ(), "HOME="+home, "PATH="+commands+":/usr/bin:/bin", "SERVICE_LOG="+serviceLog,
		"TEUET_FAKE_SCRIPT="+script, "TEUET_FAKE_REMAINING_UNITS=20", "TEUET_FAKE_CAPACITY_UNITS=20")
	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Dir = checkout.root
		cmd.Env = env
		output, err := cmd.CombinedOutput()
		if strings.Contains(string(output), token) {
			t.Fatal("invitation token leaked")
		}
		return string(output), err
	}
	broken := writeJoinInput(t, artifacts.URL+"/broken#token="+token)
	if out, err := run("join", "--link-file", broken, "--no-service"); err == nil || !strings.Contains(out, "invalid invitation link") {
		t.Fatalf("broken link: %q (%v)", out, err)
	}
	link := artifacts.URL + "/join#member=bob&token=" + token
	if out, err := run("join", link, "--no-service"); err == nil || !strings.Contains(out, "join was not confirmed") {
		t.Fatalf("interrupted join: %q (%v)", out, err)
	}
	out, err := run("join", "--no-service")
	check(t, err)
	for _, want := range []string{"runtime codex: already declared", "serving repository " + string(repo.ID), "background service skipped", "Work readiness was not tried"} {
		if !strings.Contains(out, want) {
			t.Fatalf("repaired join missing %q: %s", want, out)
		}
	}
	if _, err := os.Stat(serviceLog); !os.IsNotExist(err) {
		t.Fatalf("--no-service touched the service manager: %v", err)
	}
	out, err = run("home")
	check(t, err)
	equal(t, "joined space and repository", strings.TrimSpace(out), "checkout\t"+checkout.root)
	profiles, err := filepath.Glob(filepath.Join(home, ".teuet", "projects", "checkout-*"))
	check(t, err)
	equal(t, "joined profile count", len(profiles), 1)
	config, err := os.ReadFile(filepath.Join(profiles[0], "node.json"))
	check(t, err)
	if !strings.Contains(string(config), "fake-mid") || !strings.Contains(string(config), "\"tier\": \"mid\"") {
		t.Fatalf("missing adapter model and tier: %s", config)
	}
	hook := checkout.run("rev-parse", "--path-format=absolute", "--git-path", "hooks/reference-transaction")
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Fatalf("join installed a reference transaction hook: %v", err)
	}
	equal(t, "checkout status after join", checkout.run("status", "--porcelain"), "")
	// Stand in for the host process started by systemd. Acquire the real lease
	// before join files the item, then let the worker and verifier run normally.
	tmux := fmt.Sprintf(`#!/bin/sh
case "$1" in
-u) printf '$1\tteuet-l3-bob\t123\t%%s\n' %q ;;
capture-pane) exit 0 ;;
*) exit 1 ;;
esac
`, filepath.Join(profiles[0], "node-state", "l3-session-123"))
	check(t, os.WriteFile(filepath.Join(commands, "tmux"), []byte(tmux), 0o700))
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	var machine domain.Node
	f.view(func(r store.Reader) error {
		nodes, err := r.Nodes(t.Context())
		for _, n := range nodes {
			if n.Owner == bob.ID {
				machine = n
			}
		}
		return err
	})
	host := domain.Principal{ID: machine.ID, Kind: domain.PrincipalNode}
	hb, err := f.l0.Heartbeat(t.Context(), host, kernel.HeartbeatRequest{
		NodeID: host.ID, Hosting: true, Instance: "host", HostRuntime: new("codex"),
	})
	check(t, err)
	lease, err := f.l0.RequestHostL3(t.Context(), host, kernel.HostL3Request{
		NodeID: host.ID, MemberID: bob.ID, Runtime: "codex", Instance: "host", Epoch: hb.L3Epoch,
		Acquire: true, ProofHash: domain.SHA256Hex([]byte("host")),
	})
	check(t, err)
	for range 2 {
		out, err = run("join", "--no-trial")
		check(t, err)
		if !strings.Contains(out, "background service started") || !strings.Contains(out, "Work readiness was not tried") {
			t.Fatalf("service setup: %s", out)
		}
	}
	log, err := os.ReadFile(serviceLog)
	check(t, err)
	equal(t, "worker and host service restarts", strings.Count(string(log), "--user restart "), 2)
	equal(t, "join requests", joins.Load(), int32(1))

	// The mock service manager has recorded the command. Run that command
	// under the test's process management and let it execute the real trial.
	proc := doFixture{bin: bin, home: home, env: env}
	worker := &cliFixture{t: t, bin: bin, home: profiles[0]}
	node := worker.startProcess("join-node", env, "node", "run")
	t.Cleanup(func() {
		node.stop()
		// Bundle verification leaves its unpacked delivery read-only.
		check(t, filepath.WalkDir(filepath.Join(profiles[0], "worktrees"), func(path string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(path, 0o700)
			}
			return err
		}))
	})
	trial := proc.start(t, checkout, "join")
	var items []domain.Dossier
	(&cliFixture{t: t, watcherLog: node.logPath}).poll("join trial delivery", func() bool {
		if out := trial.output(); bytes.Contains(out, []byte("could not confirm creation")) {
			t.Fatalf("trial: %s", out)
		}
		select {
		case <-node.done:
			log, _ := os.ReadFile(node.logPath)
			t.Fatalf("worker exited during trial: %s", log)
		default:
		}
		f.sweep()
		f.view(func(r store.Reader) error {
			var err error
			items, err = r.Dossiers(t.Context())
			return err
		})
		return len(items) == 1 && items[0].Delivery != nil
	})
	if out := trial.wait(t, 0); !bytes.Contains(out, []byte(`"ready": true`)) || !bytes.Contains(out, []byte("hosted on this machine")) || bytes.Contains(out, []byte(token)) {
		t.Fatalf("join did not report its passing trial safely: %s", out)
	}
	out, err = run("join", link)
	check(t, err)
	if !strings.HasSuffix(out, "this machine is ready to work\n") || !strings.Contains(out, "hosted on this machine") || !strings.Contains(out, string(items[0].ID)) {
		t.Fatalf("resumed join did not end with readiness: %s", out)
	}
	after, err := f.l0.L3Status(t.Context(), bob)
	check(t, err)
	equal(t, "hosted epoch", after.Epoch, lease.Epoch)
	equal(t, "hosted machine", after.NodeID, lease.NodeID)
	equal(t, "trial owner", items[0].Owner, domain.ID("bob"))
	equal(t, "trial repository targets", len(items[0].RepoTargets), 0)
}
