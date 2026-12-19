package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
)

type teamClientFake struct {
	commandClient
	join        func(kernel.JoinRequest) (kernel.JoinResult, error)
	issue       kernel.IssueTokenRequest
	deny        kernel.DenyVerdictRequest
	member      kernel.UpsertMemberRequest
	revoke      domain.ID
	revoked     domain.ID
	grant       kernel.CreateGrantRequest
	team        kernel.TeamFilter
	brief       domain.ID
	journalSet  kernel.L3JournalRequest
	journalShow domain.ID
	snapshot    kernel.SnapshotRequest
	verdict     kernel.VerdictRequest
	steer       steer.Request
	objective   string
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
	return domain.L3Brief{Owner: owner, AsOf: testTime, OpenAsks: []domain.Ask{{Question: "Resume the review"}}}, nil
}

func (f *teamClientFake) L3JournalSet(_ context.Context, req kernel.L3JournalRequest) (domain.L3Journal, error) {
	f.journalSet = req
	return domain.L3Journal{MemberID: req.Owner, Version: 2, Content: req.Content, Ready: req.Ready, CreatedAt: testTime}, nil
}

func (f *teamClientFake) L3JournalShow(_ context.Context, owner domain.ID) (domain.L3Journal, error) {
	f.journalShow = owner
	return domain.L3Journal{MemberID: owner, Version: 2, Content: "status: on track", Ready: true, CreatedAt: testTime}, nil
}

func (f *teamClientFake) TeamView(_ context.Context, filter kernel.TeamFilter) (domain.TeamView, error) {
	f.team = filter
	return domain.TeamView{AsOf: testTime, ContractVersion: domain.ReadContractVersion,
		Members: []domain.TeamMemberStatus{{Member: domain.TeamMember{ID: testActor.ID, Timezone: "UTC"}, OnlineNodes: 2}}}, nil
}

func (f *teamClientFake) ExternalSnapshot(_ context.Context, req kernel.SnapshotRequest) (domain.ExternalSnapshot, error) {
	f.snapshot = req
	return domain.ExternalSnapshot{SnapshotVersion: domain.SnapshotVersion, Window: req.Window}, nil
}

func (f *teamClientFake) ApplySteer(_ context.Context, req steer.Request) (steer.Result, error) {
	f.steer = req
	return steer.Result{Outcome: steer.Stale, CurrentRev: 3, Delta: []domain.AuditRow{{EventID: "delta-1"}}}, store.ErrConflict
}

func (f *teamClientFake) CreateObjective(_ context.Context, title string, priority int) (domain.Objective, error) {
	f.objective = title
	return domain.Objective{ID: "objective-1", Title: title, Priority: priority}, nil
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
	run(0, "Resume the review", "l3", "brief", "--owner", "member-1")
	run(0, `"snapshot_version"`, "snapshot", "export", "--text", "--from", "2026-01-01T00:00:00Z")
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
// so `teuet l3 journal set`'s `< file` redirect (SPEC §8.3, requirement 1)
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
	t.Cleanup(func() { os.Stdin = prior })
}

// TestL3JournalCLISetAndShow covers SPEC §8.3's requirement 1's CLI surface: `teuet l3
// journal set [--ready] < file` sends stdin's content and the --ready flag through to L0, and
// `teuet l3 journal show` prints the latest version's content.
func TestL3JournalCLISetAndShow(t *testing.T) {
	home := t.TempDir()
	tokenPath := filepath.Join(home, "bearer.token")
	if err := writePrivateLine(tokenPath, "bearer-fixture"); err != nil {
		t.Fatal(err)
	}
	const url = "http://127.0.0.1:12345"
	fake := &teamClientFake{}
	dial := func(api.ClientConfig) (commandClient, error) { return fake, nil }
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

	withStdin(t, "status: on track\ntodos:\n- finish the draft\n")
	run(0, "v2", "l3", "journal", "set", "--owner", "member-1", "--ready")
	if fake.journalSet.Owner != "member-1" || !fake.journalSet.Ready ||
		!strings.Contains(fake.journalSet.Content, "finish the draft") {
		t.Fatalf("l3 journal set did not forward stdin content, owner, and --ready: %+v", fake.journalSet)
	}

	run(0, "status: on track", "l3", "journal", "show", "--owner", "member-1")
	if fake.journalShow != "member-1" {
		t.Fatalf("l3 journal show owner = %q, want member-1", fake.journalShow)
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
			if err != nil || statErr != nil || info.Mode().Perm() != 0o600 || len(token) != 64 || api.TokenHash(token) != hash {
				t.Fatalf("invalid staged %s credential: %v, %v", kind, err, statErr)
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
	args := []string{"--home", home, "join", server, "--token", invite, "--member", "member-1", "--node", "node-1",
		"--runtime", "qualified=fake", "--runtime", "unqualified=fake", "--repo", "repo-1=" + home, "--bind-l3", "--bind-im", "notifier", "--json"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	profile, err := readRemote(home)
	if err != nil || profile.Notifier != "notifier" || profile.RepoRoots["repo-1"] != home || len(profile.Runtimes) != 1 {
		t.Fatalf("profile=%+v err=%v", profile, err)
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

	// Simulate an ambiguous failure after the server may have committed.
	active := profile.TokenDir
	fake.join = func(kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{}, errors.New("connection closed before response")
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 1 || !strings.Contains(stderr.String(), "staged profile") {
		t.Fatalf("failed join exit=%d stderr=%s", code, &stderr)
	}
	profile, err = readRemote(home)
	if err != nil || profile.TokenDir != active {
		t.Fatal("failed join replaced the active profile")
	}
	staged, _ := filepath.Glob(filepath.Join(home, "join-*", remoteName))
	if len(staged) != 2 {
		t.Fatalf("staged profile was lost: %v", staged)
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
	args := []string{"--home", home, "join", server, "--token", "invite-fixture", "--member", "member-1", "--node", "node-1", "--runtime", "qualified=fake", "--text"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stderr=%s", code, &stderr)
	}
	out := stdout.String()
	if !strings.Contains(out, "joined "+server+" as member-1 (node node-1)") {
		t.Fatalf("join text missing header: %q", out)
	}
	for _, stray := range []string{"router_state", "policy_pack"} {
		if strings.Contains(out, stray) {
			t.Fatalf("join --text printed stray %q line:\n%s", stray, out)
		}
	}
	var tmpdirLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "doctor: tmpdir") {
			tmpdirLine = line
			break
		}
	}
	if tmpdirLine == "" {
		t.Fatalf("join --text missing doctor tmpdir line:\n%s", out)
	}
	if !strings.Contains(tmpdirLine, "GiB free") || strings.Contains(tmpdirLine, "bytes)") {
		t.Fatalf("doctor tmpdir line should report free space, not path length: %q", tmpdirLine)
	}
}

func TestWatchHelpDoesNotPrintCredentialDefaults(t *testing.T) {
	t.Setenv("TEUET_PG", "postgres-test-secret")
	t.Setenv("TEUET_PG_REPLICA", "postgres-replica-test-secret")
	t.Setenv("AWS_ACCESS_KEY_ID", "access-test-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s3-test-secret")
	var stdout bytes.Buffer
	if code := Run(t.Context(), []string{"serve", "--help"}, nil, &stdout, io.Discard); code != 0 ||
		!strings.Contains(stdout.String(), "AWS_SECRET_ACCESS_KEY") || strings.Contains(stdout.String(), "-test-secret") {
		t.Fatalf("unexpected serve help: %s", &stdout)
	}
}

func TestMessageVerifierRequiresPositiveReply(t *testing.T) {
	for _, tc := range []struct {
		name, script      string
		verified, wantErr bool
	}{
		{"verified", `read -r line; case "$line" in *'"source_msg_id":"msg-1"'*) printf '%s\n' '{"verified":true}' ;; *) exit 1 ;; esac`, true, false},
		{"denied", `printf '%s\n' '{"verified":false}'`, false, false},
		{"empty", `:`, false, true},
		{"failed", `printf '%s\n' '{"verified":true}'; exit 1`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verify := commandMessageVerifier("/bin/sh", []string{"-c", tc.script})
			verified, err := verify(t.Context(), "member-1", "msg-1", "Quote", testTime)
			if verified != tc.verified || (err != nil) != tc.wantErr {
				t.Fatalf("verified=%v err=%v", verified, err)
			}
		})
	}
}

type watchCASFake struct{ cas.Store }

func TestWatchComposition(t *testing.T) {
	for _, mode := range []string{"solo", "team"} {
		t.Run(mode, func(t *testing.T) {
			team := mode == "team"
			home := t.TempDir()
			if err := initialize(t.Context(), home, testActor.ID, store.OpenSQLite); err != nil {
				t.Fatal(err)
			}
			args := []string{"--listen", "127.0.0.1:0", "--interval", "1h"}
			if team {
				args = append(args, "--pg", "primary", "--pg-replica", "replica", "--s3-bucket", "artifacts", "--s3-path-style")
			}
			t.Setenv("TEUET_PG", "")
			t.Setenv("TEUET_PG_REPLICA", "")
			cfg, err := parseWatchArgs("serve", args)
			if err != nil {
				t.Fatal(err)
			}
			casStore := &watchCASFake{}
			var postgres []store.PostgresConfig
			var serverCfg api.Config
			keys := make(chan api.TransportKind, 2)
			started := make(chan kernel.LeaderConfig, 1)
			tcpAddress := make(chan string, 1)
			deps := watchDeps{
				sqlite: store.OpenSQLite,
				postgres: func(ctx context.Context, cfg store.PostgresConfig) (store.TeamDatabase, error) {
					postgres = append(postgres, cfg)
					db, err := store.OpenSQLite(ctx, filepath.Join(home, cfg.DSN+".sqlite"))
					if err != nil {
						return nil, err
					}
					return db.(store.TeamDatabase), nil
				},
				localCAS: func(cfg cas.LocalConfig) (cas.Store, error) {
					tcpAddress <- cfg.BaseURL
					if len(cfg.SigningSecret) < 32 || cfg.Root != filepath.Join(home, casName) {
						return nil, errors.New("invalid local CAS configuration")
					}
					return casStore, nil
				},
				s3CAS: func(cfg cas.S3Config) (cas.Store, error) {
					if cfg.Bucket != "artifacts" || !cfg.UsePathStyle || cfg.Clock == nil {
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
				leader: func(ctx context.Context, _ kernel.Service, cfg kernel.LeaderConfig) error {
					started <- cfg
					<-ctx.Done()
					cfg.OnLeaderChange(false)
					return nil
				},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- watch(ctx, home, cfg, io.Discard, deps) }()
			select {
			case err := <-done:
				t.Fatalf("watch exited at startup: %v", err)
			case key := <-keys:
				if key != api.TransportUnix || receive(t, keys) != api.TransportHTTP {
					t.Fatal("both listeners must use the same API configuration")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("watch did not start")
			}
			if serverCfg.Mode != mode || serverCfg.LocalOwner.ID != testActor.ID || serverCfg.Outbox == nil ||
				serverCfg.CAS != casStore || serverCfg.Service == nil || serverCfg.IsLeader() == team {
				t.Fatalf("unexpected API configuration: %+v", serverCfg)
			}
			if team {
				leader := receive(t, started)
				if len(postgres) != 2 || postgres[0].ReadOnly || !postgres[1].ReadOnly ||
					leader.Elector == nil || leader.SweepInterval != time.Hour || serverCfg.CASRoot != "" {
					t.Fatal("team watcher omitted primary, replica, advisory leadership, or S3 CAS")
				}
				leader.OnLeaderChange(true)
				if !serverCfg.IsLeader() {
					t.Fatal("leadership not reported by API config")
				}
			} else {
				client := &http.Client{Timeout: 5 * time.Second}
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
			unix := &http.Client{Transport: unixTransport(home), Timeout: 5 * time.Second}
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
