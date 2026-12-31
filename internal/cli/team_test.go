package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type teamClientFake struct {
	commandClient
	join      func(kernel.JoinRequest) (kernel.JoinResult, error)
	issue     kernel.IssueTokenRequest
	deny      kernel.DenyVerdictRequest
	member    kernel.UpsertMemberRequest
	revoke    domain.ID
	revoked   domain.ID
	grant     kernel.CreateGrantRequest
	team      kernel.TeamFilter
	brief     domain.ID
	verdict   kernel.VerdictRequest
	steer     steer.Request
	objective string
}

func (f *teamClientFake) Join(_ context.Context, req kernel.JoinRequest) (kernel.JoinResult, error) {
	return f.join(req)
}

func (f *teamClientFake) Me(context.Context) (api.AuthMeResponse, error) {
	return api.AuthMeResponse{Auth: domain.AuthenticatedPrincipal{Principal: testActor, Owner: testActor.ID}}, nil
}

func (f *teamClientFake) Audit(_ context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	return []domain.AuditRow{{Kind: filter.Kinds[0], EntityKind: domain.EntityToken, EntityID: "token-abcdef12"}}, nil
}

func (f *teamClientFake) IssueToken(_ context.Context, req kernel.IssueTokenRequest) (domain.PrincipalToken, error) {
	f.issue = req
	return domain.PrincipalToken{ID: "token-abcdef12", TokenHash: req.TokenHash, Principal: req.Principal, Scope: req.Scope}, nil
}

func (f *teamClientFake) Tokens(context.Context, *domain.ID) ([]domain.PrincipalToken, error) {
	return []domain.PrincipalToken{{ID: "token-abcdef12", TokenHash: f.issue.TokenHash}}, nil
}

func (f *teamClientFake) RevokeToken(_ context.Context, id domain.ID) error {
	f.revoke = id
	return nil
}

func (f *teamClientFake) Members(context.Context) ([]domain.TeamMember, error) {
	return []domain.TeamMember{{ID: testActor.ID, Timezone: "UTC"}}, nil
}

func (f *teamClientFake) UpsertMember(_ context.Context, req kernel.UpsertMemberRequest) (domain.TeamMember, error) {
	f.member = req
	return domain.TeamMember{ID: req.MemberID, Timezone: req.Timezone, DeputyID: req.DeputyID}, nil
}

func (f *teamClientFake) CreateGrant(_ context.Context, req kernel.CreateGrantRequest) (domain.AuthorizationGrant, error) {
	f.grant = req
	return domain.AuthorizationGrant{ID: "grant-1", GranteeID: req.GranteeID, Scope: req.Scope}, nil
}

func (f *teamClientFake) RevokeGrant(_ context.Context, id domain.ID) error {
	f.revoked = id
	return nil
}

func (f *teamClientFake) RecordVerdict(_ context.Context, req kernel.VerdictRequest) (domain.Verdict, error) {
	f.verdict = req
	return domain.Verdict{ID: "verdict-1", DossierID: req.DossierID, Decision: req.Decision}, nil
}

func (f *teamClientFake) DenyVerdict(_ context.Context, req kernel.DenyVerdictRequest) (domain.Verdict, error) {
	f.deny = req
	return domain.Verdict{ID: req.VerdictID, DeniedAt: &testTime}, nil
}

func (f *teamClientFake) L3Brief(_ context.Context, owner domain.ID) (domain.L3Brief, error) {
	f.brief = owner
	return domain.L3Brief{Owner: owner, AsOf: testTime, Waiting: []domain.StatusLine{
		{Group: domain.StatusNeedsYou, Title: "Vendor refused", Why: "ask", Next: "answer"},
		{Group: domain.StatusSupervisor, Title: "Resume the review", Why: "finding", Next: "acknowledge"},
	}}, nil
}

func (f *teamClientFake) TeamView(_ context.Context, filter kernel.TeamFilter) (domain.TeamView, error) {
	f.team = filter
	return domain.TeamView{AsOf: testTime, ContractVersion: domain.ReadContractVersion,
		Members: []domain.TeamMemberStatus{{Member: domain.TeamMember{ID: testActor.ID, Timezone: "UTC"}, OnlineNodes: 2}}}, nil
}

func (f *teamClientFake) ApplySteer(_ context.Context, req steer.Request) (steer.Result, error) {
	f.steer = req
	return steer.Result{Outcome: steer.Stale, CurrentRev: 3, Delta: []domain.AuditRow{{EventID: "delta-1"}}}, store.ErrConflict
}

func (f *teamClientFake) CreateObjective(_ context.Context, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error) {
	f.objective = title
	return domain.Objective{ID: "objective-1", Title: title, Priority: priority}, nil
}

func TestTeamAndStatusShowNodeUpgrade(t *testing.T) {
	nodes := []domain.NodeStatus{
		{ID: "node-1", Owner: "alice", Healthy: true, Version: "v0.1.0", UpgradeCommand: "teuet node upgrade --to v0.2.0"},
		{ID: "node-2", Owner: "bob", Healthy: true, Version: "v0.2.0"},
		{ID: "node-3", Owner: "carol", Healthy: true, Build: "abc123"},
	}
	team := formatTeam(domain.TeamView{Nodes: nodes})
	status := formatStatus(nil, nil, testTime, false, &nodes)
	for _, text := range []string{team, status} {
		if !strings.Contains(text, "v0.1.0 · teuet node upgrade --to v0.2.0") || strings.Count(text, "teuet node upgrade") != 1 {
			t.Errorf("node upgrade hint missing or repeated in %q", text)
		}
	}
	if !strings.Contains(team, "node-2 · owner bob · healthy · v0.2.0") || !strings.Contains(team, "node-3 · owner carol · healthy\n") {
		t.Errorf("team versions = %q", team)
	}
}

func TestTeamCommandsUseAuthenticatedTarget(t *testing.T) {
	home := t.TempDir()
	tokenPath := filepath.Join(home, "bearer.token")
	if err := writePrivateLine(tokenPath, "bearer-fixture"); err != nil {
		t.Fatal(err)
	}
	const url = "http://127.0.0.1:12345"
	fake := &teamClientFake{}
	dials := 0
	dial := func(cfg api.ClientConfig) (commandClient, error) {
		dials++
		if cfg.BaseURL != url || cfg.UnixSocket != "" || cfg.Token != "bearer-fixture" {
			t.Fatalf("wrong authenticated target: %+v", cfg)
		}
		return fake, nil
	}
	run := func(code int, out string, args ...string) []byte {
		t.Helper()
		var stdout, stderr bytes.Buffer
		argv := append([]string{"--home", home, "--server", url, "--token-file", tokenPath}, args...)
		status := runCLI(t.Context(), argv, &stdout, &stderr, dial, watchDeps{}, nil)
		if status != code || !strings.Contains(stdout.String()+stderr.String(), out) {
			t.Fatalf("%v exit=%d, stdout=%q, stderr=%q", args, status, &stdout, &stderr)
		}
		return stdout.Bytes()
	}
	var minted struct {
		Token string `json:"token"`
	}
	out := run(0, "token-abcdef12", "token", "mint", "--invite", "--member", "member-1", "--json")
	if err := json.Unmarshal(out, &minted); err != nil {
		t.Fatal(err)
	}
	if len(minted.Token) != 64 || fake.issue.TokenHash != api.TokenHash(minted.Token) || !fake.issue.Scope.InviteOnly ||
		fake.issue.Owner != "member-1" || bytes.Contains(out, []byte(fake.issue.TokenHash)) {
		t.Fatal("invite did not send a hash-only scoped request and emit a raw token once")
	}
	if out := run(0, "token-abcdef12", "token", "list", "--json"); bytes.Contains(out, []byte(fake.issue.TokenHash)) {
		t.Fatal("token list exposed a token hash")
	}
	run(0, "token-abcdef12", "token", "mint", "--kind", "viewer", "--principal", "viewer-1", "--json")
	if fake.issue.Principal.Kind != domain.PrincipalViewer || fake.issue.Principal.ID != "viewer-1" {
		t.Fatalf("--kind viewer did not mint a viewer-kind token: %+v", fake.issue)
	}
	run(0, "revoked", "token", "revoke", "abcdef12")
	run(0, "UTC", "member", "list")
	run(0, "Europe/Paris", "member", "set", "--member", "member-1", "--timezone", "Europe/Paris", "--deputy", "prev-owner")
	run(0, "created", "grant", "add", "--grantee", "member-l3", "--scope", "publish")
	run(0, "revoked", "grant", "revoke", "--grant", "grant-1")
	run(0, "approve", "verdict", "--dossier", "d-1", "--intent-rev", "1", "--artifact", strings.Repeat("a", 64),
		"--decision", "approve", "--provenance", "human-relayed", "--on-behalf-of", "member-1", "--source-msg-id", "msg-1", "--quote", "Approved")
	run(0, "denied", "verdict", "deny", "verdict-1", "--reason", "Incorrect")
	run(0, "2 online nodes", "team", "--member", "member-1")
	brief := string(run(0, "Resume the review", "l3", "brief", "--owner", "member-1", "--text"))
	for _, section := range []string{"Needs you (1)\n  Vendor refused", "With the supervisor (1)\n  Resume the review"} {
		if !strings.Contains(brief, section) {
			t.Errorf("missing %q in brief:\n%s", section, brief)
		}
	}
	run(0, "Remote objective", "objective", "add", "--title", "Remote objective")
	run(1, "delta-1", "steer", "--scope", "cancel", "--dossier", "d-1", "--base-rev", "1")
	if fake.revoke != "token-abcdef12" || fake.member.DeputyID == nil || *fake.member.DeputyID != "prev-owner" ||
		fake.grant.Scope != "publish" || fake.revoked != "grant-1" || fake.deny.Reason != "Incorrect" ||
		fake.team.MemberID == nil || *fake.team.MemberID != "member-1" || fake.brief != "member-1" ||
		fake.objective != "Remote objective" || fake.steer.BaseRev == nil || *fake.steer.BaseRev != 1 ||
		fake.verdict.Provenance != domain.VerdictHumanRelayed || fake.verdict.SourceMsgID != "msg-1" {
		t.Fatalf("incomplete command dispatch: %+v", fake)
	}
	before := dials
	run(1, "local Unix socket", "repo", "add", "--path", home)
	if dials != before {
		t.Fatal("local-only command reached the remote API")
	}
}

// withStdin temporarily replaces os.Stdin with content's bytes for the duration of the test,
// so `teuet l3 journal set`'s `< file` redirect (SPEC §7.8, requirement 1)
// can be exercised in-process.
func withStdin(t *testing.T, content string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	prior := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = prior
		r.Close()
	})
}

func TestJournalVersionCLI(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "--expected-version is required"},
		{[]string{"--expected-version", "-1"}, "--expected-version must be non-negative"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			withStdin(t, "Ready notes")
			_, err := parseOperator(append([]string{"l3", "journal", "set", "--ready"}, tc.args...))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("set %v: got %v, want %s", tc.args, err, tc.want)
			}
		})
	}

	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ids := &testIDs{remaining: []domain.ID{"journal-first", "journal-second"}}
	svc := kernel.New(db, fixedClock{}, ids, kernel.Config{}, nil, nil)
	server, err := api.NewServer(api.Config{Service: svc, LocalOwner: &testActor})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler(api.TransportUnix))
	defer httpServer.Close()
	target := clientTarget{ClientConfig: api.ClientConfig{BaseURL: httpServer.URL}}

	run := func(wantErr string, args ...string) string {
		t.Helper()
		op, err := parseOperator(append([]string{"l3"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		err = runRemoteOperator(ctx, target, op, &stdout, op.output == outputJSON, dialCommand)
		if wantErr == "" && err != nil || wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
			t.Fatalf("%v: got error %v, want %q", args, err, wantErr)
		}
		return stdout.String()
	}
	run("current version is 0", "journal", "show")
	if out := run("", "brief"); !strings.Contains(out, "Journal v0") {
		t.Fatalf("empty brief omitted base 0: %q", out)
	}

	const draft = "status: on track\ntodos:\n- finish the draft\n"
	withStdin(t, draft)
	run("", "journal", "set", "--expected-version", "0")
	var shown domain.L3Journal
	out := run("", "journal", "show", "--json")
	if err := json.Unmarshal([]byte(out), &shown); err != nil || shown.Version != 1 ||
		shown.MemberID != testActor.ID || shown.Content != draft || shown.Ready {
		t.Fatalf("first journal: got %s, decode error %v", out, err)
	}

	const ready = "status: draft finished\n"
	withStdin(t, ready)
	run("", "journal", "set", "--expected-version", strconv.Itoa(shown.Version), "--ready")

	withStdin(t, "status: old draft\n")
	run("current version is 2", "journal", "set", "--expected-version", strconv.Itoa(shown.Version), "--ready")

	if out := run("", "journal", "show"); !strings.Contains(out, "v2") || !strings.Contains(out, ready) {
		t.Fatalf("show lost the successor version or content: %q", out)
	}
	var brief domain.L3Brief
	out = run("", "brief", "--json")
	if err := json.Unmarshal([]byte(out), &brief); err != nil || brief.Journal == nil ||
		brief.Journal.Version != 2 || !brief.Journal.Ready || brief.Journal.Body != ready || brief.Guidance == "" {
		t.Fatalf("brief lost the successor version, readiness, content, or guidance: %s, decode error %v", out, err)
	}
	if textOut := run("", "brief"); !strings.Contains(textOut, "How to hand out work:\n"+brief.Guidance) {
		t.Fatalf("text brief missing default guidance: %q", textOut)
	}
}

func TestJoinStagesHashOnlyCredentialsAndPersistsTarget(t *testing.T) {
	home := t.TempDir()
	const server = "https://team.invalid"
	const invite = "invite-fixture"
	fake := &teamClientFake{}
	var received kernel.JoinRequest
	fake.join = func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		received = req
		if _, err := os.Stat(filepath.Join(home, remoteName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("profile became active before the join response")
		}
		dir, err := filepath.Glob(filepath.Join(home, "join-*"))
		if err != nil || len(dir) != 1 {
			t.Fatalf("staged profile directory = %v, err=%v", dir, err)
		}
		for kind, hash := range map[domain.PrincipalKind]domain.Hash{
			domain.PrincipalHuman: req.HumanTokenHash, domain.PrincipalL3: *req.L3TokenHash, domain.PrincipalNode: req.Node.TokenHash,
		} {
			path := joinedTokenPath(home, filepath.Base(dir[0]), kind)
			token, err := readTokenFile(path)
			info, statErr := os.Stat(path)
			if err != nil || statErr != nil || len(token) != 64 || api.TokenHash(token) != hash {
				t.Fatalf("invalid staged %s credential: %v, %v", kind, err, statErr)
			}
			// readTokenFile checks the Windows ACL. Unix also has a fixed mode.
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("staged %s credential mode = %o, want 600", kind, info.Mode().Perm())
			}
		}
		if req.MemberID != "member-1" || req.Node.ID != "node-1" || req.Node.AcceptFrom[0] != "member-1" ||
			req.Node.QuotaSharing != domain.QuotaOwnOnly || strings.Join(req.Node.Runtimes, ",") != "qualified" ||
			len(req.Node.Repos) != 1 || req.Node.Repos[0] != "repo-1" {
			t.Fatalf("unexpected declaration: %+v", req.Node)
		}
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}, ActiveRouter: &domain.GenomeVersion{Track: domain.TrackRouterState, Version: 2}}, nil
	}
	dial := func(cfg api.ClientConfig) (commandClient, error) {
		if cfg.BaseURL != server || cfg.Token != invite {
			t.Fatalf("wrong join target: %+v", cfg)
		}
		return fake, nil
	}
	discover := func(_ context.Context, _ plugin.Host, candidates []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
		return []nodeagent.DiscoveredRuntime{{Spec: candidates[0], Qualified: true}, {Spec: candidates[1]}}, nil
	}
	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "node", "join", server, "--no-service", "--token-file", joinTokenFile(t, invite), "--member", "member-1", "--node", "node-1",
		"--runtime", "qualified=fake", "--runtime", "unqualified=fake", "--repo", "repo-1=" + home, "--bind-l3", "--bind-im", "notifier", "--json"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	profile, err := readRemote(home)
	if err != nil {
		t.Fatalf("profile=%+v err=%v", profile, err)
	}
	// A profile with the notifier that joins up to 0.4 wrote stays readable.
	profile.Notifier = "notifier"
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, remoteName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readRemote(home); err != nil || got != profile {
		t.Fatalf("older profile=%+v err=%v", got, err)
	}
	settings, err := readNodeConfig(home)
	if err != nil || settings.RepoRoots["repo-1"] != home || len(settings.Runtimes) != 1 || settings.DeadmanNotifier != "notifier" {
		t.Fatalf("settings=%+v err=%v", settings, err)
	}
	for kind, hash := range map[domain.PrincipalKind]domain.Hash{
		domain.PrincipalHuman: received.HumanTokenHash, domain.PrincipalL3: *received.L3TokenHash, domain.PrincipalNode: received.Node.TokenHash,
	} {
		target, err := resolveTarget(home, targetOptions{}, kind)
		if err != nil || target.BaseURL != server || api.TokenHash(target.Token) != hash || strings.Contains(stdout.String(), target.Token) {
			t.Fatalf("wrong %s credential selection or leaked credential, err=%v", kind, err)
		}
	}
	target, err := resolveTarget(home, targetOptions{server: "https://other.invalid"}, domain.PrincipalHuman)
	if err != nil || target.Token != "" || target.check(home) == nil {
		t.Fatal("joined credential could be forwarded to an unrelated explicit server")
	}
	if !strings.Contains(stdout.String(), `"ver": 2`) || strings.Contains(stdout.String(), invite) {
		t.Fatalf("join output omitted the genome or leaked the invite: %s", &stdout)
	}

	nodeCfg, err := parseNodeRunArgs([]string{"--once"})
	if err != nil {
		t.Fatal(err)
	}
	checkedDial := errors.New("node dial observed")
	nodeDeps := nodeRunDeps{newClient: func(cfg api.ClientConfig) (nodeagent.KernelClient, error) {
		if cfg.BaseURL != server || cfg.UnixSocket != "" || api.TokenHash(cfg.Token) != received.Node.TokenHash {
			t.Fatal("node run did not use its joined identity")
		}
		return nil, checkedDial
	}}
	if err := runNodeAgent(t.Context(), home, nodeCfg, io.Discard, nodeDeps); !errors.Is(err, checkedDial) {
		t.Fatalf("node run without explicit identity: %v", err)
	}

	// The consumed invitation can be supplied again without another join request.
	discover = joinDiscover(func(c nodeagent.RuntimeSpec) nodeagent.DiscoveredRuntime { return nodeagent.DiscoveredRuntime{Spec: c} })
	fake.join = func(kernel.JoinRequest) (kernel.JoinResult, error) {
		t.Fatal("join resent the invitation after activation")
		return kernel.JoinResult{}, nil
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("repeated join exit=%d stderr=%s", code, &stderr)
	}
}

// TestJoinTextOutputIsClean verifies that `teuet join --text` omits stray genome track lines
// (`router_state 1` / `policy_pack 1`) and that the embedded node doctor tmpdir line reports
// free space rather than the directory path length in bytes.
func TestJoinTextOutputIsClean(t *testing.T) {
	home := t.TempDir()
	const server = "https://team.invalid"
	fake := &teamClientFake{
		join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
			return kernel.JoinResult{
				Member:       domain.TeamMember{ID: req.MemberID},
				L3Token:      &domain.PrincipalToken{},
				Node:         &domain.Node{ID: req.Node.ID},
				ActiveRouter: &domain.GenomeVersion{Track: domain.TrackRouterState, Version: 1},
				ActivePolicy: &domain.GenomeVersion{Track: domain.TrackPolicyPack, Version: 1},
			}, nil
		},
	}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := func(_ context.Context, _ plugin.Host, candidates []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
		return []nodeagent.DiscoveredRuntime{{Spec: candidates[0], Qualified: true}}, nil
	}
	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite-fixture"), "--member", "member-1", "--node", "node-1", "--runtime", "qualified=fake", "--text"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	out := stdout.String()
	if !strings.Contains(out, "You joined the shared space of the team at "+server+" as member-1") {
		t.Fatalf("join text missing header: %q", out)
	}
	for _, stray := range []string{"router_state", "policy_pack"} {
		if strings.Contains(out, stray) {
			t.Fatalf("join --text printed stray %q line:\n%s", stray, out)
		}
	}
	if len(strings.Split(strings.TrimSpace(out), "\n")) > 15 {
		t.Fatalf("join text exceeds 15 lines: %q", out)
	}
	for _, want := range []string{hostQuestion, reserveQuestion, "Your own supervisor: ", " l3 brief"} {
		if !strings.Contains(out, want) {
			t.Fatalf("join text missing %q: %s", want, out)
		}
	}
}

func TestWatchHelpDoesNotPrintCredentialDefaults(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "access-test-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s3-test-secret")
	var stdout bytes.Buffer
	if code := Run(t.Context(), []string{"serve", "--help"}, nil, &stdout, io.Discard); code != 0 ||
		!strings.Contains(stdout.String(), "AWS_SECRET_ACCESS_KEY") || strings.Contains(stdout.String(), "-test-secret") {
		t.Fatalf("unexpected serve help: %s", &stdout)
	}
}

func TestMessageVerifierRequiresPositiveReply(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(newTestLedgerHome(t), ledgerName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: alice.ID, Kind: domain.PrincipalL3}
	ids := localIDs{alice.ID}
	base := kernel.New(db, fixedClock{}, ids, kernel.Config{}, nil, nil)
	obj, err := base.CreateObjective(ctx, alice, "Plan", 1)
	check(err)
	kr, err := base.CreateKeyResult(ctx, alice, obj.ID, "Result")
	check(err)
	d, err := base.CreateDossier(ctx, alice, domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Decide"}})
	check(err)
	token, hash, err := api.GenerateToken()
	check(err)
	_, err = base.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: bob, Owner: alice.ID, TokenHash: hash})
	check(err)
	note := "Relayed context"
	steerReq := steer.Request{
		DossierID: d.ID, OnBehalfOf: &alice.ID, SourceMsgID: "msg-1", Kind: domain.SteerAppendOnly,
		Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: &note},
	}
	verdictReq := kernel.VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, Decision: domain.DecisionReject, ArtifactSHA256: domain.SHA256Hex([]byte("example")),
		Provenance: domain.VerdictHumanRelayed, OnBehalfOf: &alice.ID, SourceMsgID: "msg-1", Quote: "Please reject", IdempotencyKey: "relayed-verdict",
	}
	for _, tc := range []struct {
		name, reply, status, refusal string
	}{
		{"verified", `{"verified":true}`, "0", ""},
		{"mismatch", `{"verified":false,"reason":"mismatch"}`, "0", "message verification refused: mismatch"},
		{"unsupported", `{"verified":false,"reason":"unsupported"}`, "0", "message verification refused: unsupported"},
		{"legacy denial", `{"verified":false}`, "0", ""},
		{"unknown reason", `{"verified":false,"reason":"other"}`, "0", "invalid message verifier refusal reason"},
		{"reason on success", `{"verified":true,"reason":"mismatch"}`, "0", "invalid message verifier reply"},
		{"empty reason on success", `{"verified":true,"reason":""}`, "0", "invalid message verifier reply"},
		{"empty reply", "", "0", ""},
		{"failed command", `{"verified":true}`, "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const script = `read -r line || exit 2
case "$line" in *'"source_msg_id":"msg-1"'*) printf '%s\n' "$1"; exit "$2";; esac
exit 2`
			cfg := kernel.Config{VerifyMessage: commandMessageVerifier("sh", []string{"-c", script, "verifier", tc.reply, tc.status})}
			svc := kernel.New(db, fixedClock{}, ids, cfg, nil, nil)
			server, err := api.NewServer(api.Config{Service: svc})
			check(err)
			httpServer := httptest.NewServer(server.Handler(api.TransportHTTP))
			defer httpServer.Close()
			client, err := api.NewClient(api.ClientConfig{BaseURL: httpServer.URL, Token: token})
			check(err)

			result, err := client.ApplySteer(ctx, steerReq)
			if tc.name == "verified" {
				if err != nil || result.Outcome != steer.Applied {
					t.Fatalf("legacy positive reply: steer outcome = %v, error = %v", result.Outcome, err)
				}
				return
			}
			_, verdictErr := client.RecordVerdict(ctx, verdictReq)
			want := kernel.ErrForbidden.Error()
			if tc.refusal != "" {
				want = tc.refusal
			}
			for _, refusal := range []error{err, verdictErr} {
				if !errors.Is(refusal, kernel.ErrForbidden) || !strings.HasPrefix(refusal.Error(), want) {
					t.Fatalf("write returned %v, want forbidden with %q", refusal, want)
				}
			}
		})
	}
	rows, err := base.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
		domain.EventSteerApplied, domain.EventVerdictRecorded, domain.EventVerdictRejectedProvenance,
	}})
	check(err)
	counts := map[domain.EventKind]int{}
	for _, row := range rows {
		counts[row.Kind]++
	}
	if counts[domain.EventSteerApplied] != 1 || counts[domain.EventVerdictRecorded] != 0 ||
		counts[domain.EventVerdictRejectedProvenance] != 8 {
		t.Fatalf("unexpected relayed write events: %v", counts)
	}
}

func TestServeRefusesUnknownOptions(t *testing.T) {
	const option = "--no-such-option"
	var stderr bytes.Buffer
	code := Run(t.Context(), []string{"serve", option, "value"}, nil, io.Discard, &stderr)
	if want := "flag provided but not defined: " + option; code != 2 || !strings.Contains(stderr.String(), want) {
		t.Errorf("serve %s: exit %d, stderr %q, want %q", option, code, &stderr, want)
	}
}

func TestServePostgresOptions(t *testing.T) {
	t.Setenv("TEUET_PG", "")
	t.Setenv("TEUET_PG_REPLICA", "replica-env")
	if _, err := parseWatchArgs("serve", nil); err == nil || !strings.Contains(err.Error(), "--pg-replica requires --pg") {
		t.Errorf("a replica without a primary returned %v", err)
	}
	t.Setenv("TEUET_PG", "primary-env")
	cfg, err := parseWatchArgs("serve", []string{"--pg", "primary-flag"})
	if err != nil || cfg.postgres != "primary-flag" || cfg.replica != "replica-env" {
		t.Errorf("primary %q, replica %q, error %v", cfg.postgres, cfg.replica, err)
	}
	if _, err := parseWatchArgs("serve", []string{"--demo", "--listen", "127.0.0.1:0"}); err == nil || !strings.Contains(err.Error(), "does not take --pg") {
		t.Errorf("a demo on Postgres returned %v", err)
	}
}

func TestCASURLSaysWhatToGive(t *testing.T) {
	const address = "s3://BUCKET[/PREFIX]"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--cas-url", "ftp://files.example.invalid"}, "HTTP(S) address"},
		{[]string{"--cas-url", "/var/lib/artifacts"}, "HTTP(S) address"},
		{[]string{"--cas-url", "s3://"}, "--s3-*"},
		{[]string{"--cas-url", "s3://name:fixture-pass@artifacts"}, "--s3-*"},
		{[]string{"--cas-url", "s3://artifacts?region=eu"}, "--s3-*"},
		{[]string{"--s3-region", "eu-west-1"}, "S3 options require"},
		{[]string{"--cas-url", "https://fleet.example.invalid", "--s3-path-style"}, "S3 options require"},
	} {
		_, err := parseWatchArgs("serve", append([]string{"--listen", "127.0.0.1:0"}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), address) || !strings.Contains(err.Error(), tc.want) ||
			strings.Contains(err.Error(), "fixture-pass") {
			t.Errorf("serve %v: %v", tc.args, err)
		}
	}
}

func TestS3BucketAndPrefixAreNoOptions(t *testing.T) {
	for _, option := range []string{"--s3-bucket", "--s3-prefix"} {
		_, err := parseWatchArgs("serve", []string{"--listen", "127.0.0.1:0", "--cas-url", "s3://artifacts", option, "artifacts"})
		if err == nil || !strings.Contains(err.Error(), "not defined") {
			t.Errorf("serve %s: %v", option, err)
		}
	}
}

type watchCASFake struct{ cas.Store }

func TestWatchComposition(t *testing.T) {
	requireTestServer(t)
	for _, objects := range []string{"local", "s3"} {
		t.Run(objects, func(t *testing.T) {
			s3 := objects == "s3"
			home := testutil.SocketDir(t)
			if err := initialize(t.Context(), home, testActor.ID, store.OpenSQLite); err != nil {
				t.Fatal(err)
			}
			args := []string{"--listen", "127.0.0.1:0", "--interval", "1h"}
			if s3 {
				args = append(args, "--cas-url", "s3://artifacts/team/one", "--s3-path-style")
			}
			cfg, err := parseWatchArgs("serve", args)
			if err != nil {
				t.Fatal(err)
			}
			casStore := &watchCASFake{}
			var serverCfg api.Config
			keys := make(chan api.TransportKind, 2)
			tcpAddress := make(chan string, 1)
			deps := watchDeps{
				localCAS: func(cfg cas.LocalConfig) (cas.Store, error) {
					tcpAddress <- cfg.BaseURL
					if len(cfg.SigningSecret) < 32 || cfg.Root != filepath.Join(home, casName) {
						return nil, errors.New("invalid local CAS configuration")
					}
					return casStore, nil
				},
				s3CAS: func(cfg cas.S3Config) (cas.Store, error) {
					if cfg.Bucket != "artifacts" || cfg.Prefix != "/team/one" || !cfg.UsePathStyle || cfg.Clock == nil {
						return nil, errors.New("invalid S3 configuration")
					}
					return casStore, nil
				},
				webUI: func() http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "web fixture") })
				},
				handler: func(cfg api.Config) (func(api.TransportKind) http.Handler, error) {
					serverCfg = cfg
					return func(kind api.TransportKind) http.Handler {
						keys <- kind
						mux := http.NewServeMux()
						if kind == api.TransportUnix {
							mux.Handle("/command", cfg.LocalCommand)
						}
						mux.Handle("/", cfg.WebUI)
						return mux
					}, nil
				},
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- watch(ctx, home, cfg, io.Discard, deps)
			}()
			defer func() { cancel(); <-done }()
			select {
			case err := <-done:
				t.Fatalf("watch exited at startup: %v", err)
			case key := <-keys:
				if key != api.TransportUnix || receive(t, keys) != api.TransportHTTP {
					t.Fatal("both listeners must use the same API configuration")
				}
			case <-time.After(testcmd.WaitTimeout):
				t.Fatal("watch did not start")
			}
			if serverCfg.LocalOwner.ID != testActor.ID || serverCfg.Outbox == nil || serverCfg.CAS != casStore ||
				serverCfg.Service == nil || serverCfg.CASRoot != filepath.Join(home, casName) ||
				!strings.HasPrefix(serverCfg.PublicURL, "http://127.0.0.1:") {
				t.Fatalf("unexpected API configuration: %+v", serverCfg)
			}
			if !s3 {
				client := &http.Client{Timeout: testcmd.WaitTimeout}
				res, err := client.Get(receive(t, tcpAddress))
				if err != nil {
					t.Fatal(err)
				}
				payload, err := io.ReadAll(res.Body)
				res.Body.Close()
				if err != nil || string(payload) != "web fixture" {
					t.Fatalf("TCP handler body=%q err=%v", payload, err)
				}
			}
			unix := &http.Client{Transport: unixTransport(home), Timeout: testcmd.WaitTimeout}
			defer unix.CloseIdleConnections()
			res, err := unix.Post("http://teuet/command", "application/json", strings.NewReader(`{"args":["events"],"directory":"/work"}`))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("legacy command returned %s", res.Status)
			}
			cancel()
			if err := receive(t, done); err != nil {
				t.Fatal(err)
			}
			if _, err := net.Dial("unix", filepath.Join(home, socketName)); err == nil {
				t.Fatal("watcher left the Unix listener open")
			}
		})
	}
}

func (f *teamClientFake) GoalsView(context.Context) (domain.GoalsView, error) {
	return domain.GoalsView{}, nil
}
