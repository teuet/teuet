package integration

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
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

func newFixtureS3(t *testing.T) (*fixtureS3, cas.Store) {
	t.Helper()
	s3 := &fixtureS3{objects: make(map[domain.Hash][]byte)}
	s3Server := httptest.NewServer(s3)
	t.Cleanup(s3Server.Close)
	objects, err := cas.NewS3(cas.S3Config{
		Endpoint: s3Server.URL, Bucket: "m3-fixtures", Prefix: "objects", Region: "us-east-1",
		AccessKeyID: "fixture-access", SecretAccessKey: "fixture-signing-key", UsePathStyle: true, Clock: &clock{at: fleetStart},
	})
	check(t, err)
	return s3, objects
}

func TestM3JoinRemoteNodeAndPresignedCAS(t *testing.T) {
	t.Parallel()
	s3, objects := newFixtureS3(t)
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{CAS: objects})
	g := newGitRepo(t)
	g.commit("Remote node starting point")
	repo := f.registerRepo(g)
	const inviteRaw, ownerRaw = "m3-invite-fixture", "m3-operator-fixture"
	const member domain.ID = "joined-member"
	const nodeID domain.ID = "joined-node"
	invite := issueTeamToken(t, f.l0, owner, member, inviteRaw, domain.TokenScope{InviteOnly: true})
	issueTeamToken(t, f.l0, owner, owner.ID, ownerRaw, domain.TokenScope{})
	server := teamServer(t, api.Config{Service: f.l0, CAS: objects, Clock: f.clock})
	issuer := teamClient(t, server, ownerRaw)
	before, err := issuer.EvolutionView(f.ctx())
	check(t, err)

	bin, err := buildTeuet()
	check(t, err)
	p := &cliFixture{t: t, bin: bin, home: filepath.Join(t.TempDir(), "joined-home")}
	invitePath := filepath.Join(t.TempDir(), "invite.token")
	check(t, os.WriteFile(invitePath, []byte(inviteRaw+"\n"), 0o600))
	runtime := fakeRuntimeJSON(t, m1Runtime, "joined-pool", fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh))
	joinedJSON := p.runJSON("join", server.URL, "--token-file", invitePath, "--member", string(member),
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
	_, err = teamClient(t, server, inviteRaw).Join(f.ctx(), kernel.JoinRequest{MemberID: member})
	expectError(t, err, kernel.ErrForbidden)
	human := teamClient(t, server, creds[domain.PrincipalHuman])
	me, err := human.Me(f.ctx())
	check(t, err)
	equal(t, "joined human authenticates", me.Auth.Principal.ID, member)
	l3 := teamClient(t, server, creds[domain.PrincipalL3])
	me, err = l3.Me(f.ctx())
	check(t, err)
	equal(t, "joined L3 authenticates", me.Auth.Principal, joined.L3Token.Principal)

	const probeSecret = "fixture-secret-1234567890"
	d, err := human.CreateDossier(f.ctx(), domain.DossierDraft{
		KRID: f.keyResult, Owner: member,
		Intent: domain.IntentDraft{Goal: "Deliver through the joined node", Acceptance: []domain.Check{{
			ID: "redaction-probe", Kind: domain.CheckProbe,
			Spec:     "test -f delivery.txt && printf 'fixture probe: Authorization: Bearer %s%s\\n' fixture-secret- 1234567890",
			Required: true,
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
	p.poll("joined node to verify, publish and confirm", 10*time.Second, func() bool {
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
		body := s3.object(art.SHA256)
		if len(body) == 0 {
			t.Fatalf("ledger artifact %s has no direct S3 upload", art.SHA256)
		}
		if bytes.Contains(body, []byte(probeSecret)) {
			t.Fatal("object store received an unredacted fixture secret")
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
