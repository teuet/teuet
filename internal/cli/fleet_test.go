package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

type deadmanCommandFake struct {
	commandClient
	deadmanAPI
}

func (c deadmanCommandFake) Digests(ctx context.Context, kind string) ([]domain.Digest, error) {
	return c.deadmanAPI.Digests(ctx, kind)
}

func (c deadmanCommandFake) RecordDeadmanAlert(ctx context.Context, req kernel.DeadmanAlertRequest) (domain.Alert, error) {
	return c.deadmanAPI.RecordDeadmanAlert(ctx, req)
}

func (c deadmanCommandFake) NotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	return c.deadmanAPI.NotifierStatus(ctx)
}

type fleetKernelStub struct {
	kernel.Service
	mu               sync.Mutex
	nodesByHash      map[domain.Hash]domain.Node
	registeredIDs    map[domain.ID]bool
	lastNode         domain.Node
	lastBudget       domain.BudgetPolicy
	pullResult       kernel.PullLeaseResult
	pullErr          error
	receiptErr       error
	checkErr         error
	checkResult      kernel.CheckSideEffectResult
	digests          []domain.Digest
	deadmanAlerts    []kernel.DeadmanAlertRequest
	heartbeats       []kernel.HeartbeatRequest
	probes           []kernel.ReportProbeRequest
	syncs            []kernel.SyncNodeDeclarationRequest
	receipts         []kernel.RunReceipt
	sideEffects      []kernel.RecordSideEffectRequest
	coordDecisions   []kernel.ApplyCoordinatorDecisionRequest
	principals       []domain.Principal
	dossierViewValue domain.DossierView
}

func newFleetKernelStub() *fleetKernelStub {
	return &fleetKernelStub{
		nodesByHash:   make(map[domain.Hash]domain.Node),
		registeredIDs: make(map[domain.ID]bool),
	}
}

func (f *fleetKernelStub) Sweep(context.Context) error                 { return nil }
func (f *fleetKernelStub) Ingest(context.Context, observer.Scan) error { return nil }
func (f *fleetKernelStub) Repositories(context.Context) ([]domain.Repository, error) {
	return []domain.Repository{{ID: "id-rep-0000aaaa1111", Root: "/work/repo"}}, nil
}
func (f *fleetKernelStub) Audit(context.Context, store.AuditFilter) ([]domain.AuditRow, error) {
	return []domain.AuditRow{
		{EventID: "e-kr", Kind: domain.EventOKREntered, EntityKind: domain.EntityKeyResult, EntityID: "id-kr--00002222bbbb"},
	}, nil
}

func (f *fleetKernelStub) SetRollingCap(_ context.Context, actor domain.Principal, req kernel.SetRollingCapRequest) (domain.BudgetPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.lastBudget = domain.BudgetPolicy{
		Scope:             req.Scope,
		DailyCapUSD:       req.DailyCapUSD,
		DefaultRunCap:     req.DefaultRunCap,
		DefaultDossierCap: req.DefaultDossierCap,
		UpdatedBy:         actor,
		UpdatedAt:         testTime,
	}
	return f.lastBudget, nil
}

func (f *fleetKernelStub) RegisterNode(_ context.Context, actor domain.Principal, req kernel.RegisterNodeRequest) (domain.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	id := req.ID
	if id == "" {
		id = "node-auto-1"
	}
	if f.registeredIDs[id] {
		return domain.Node{}, store.ErrConflict
	}
	f.registeredIDs[id] = true
	node := domain.Node{
		ID:           id,
		Rev:          1,
		Owner:        req.Owner,
		TokenHash:    req.TokenHash,
		AcceptFrom:   req.AcceptFrom,
		Repos:        req.Repos,
		Runtimes:     req.Runtimes,
		Capabilities: req.Capabilities,
		QuotaSharing: req.QuotaSharing,
		RegisteredAt: testTime,
	}
	f.nodesByHash[req.TokenHash] = node
	f.lastNode = node
	return node, nil
}

func (f *fleetKernelStub) AuthenticateToken(_ context.Context, tokenHash domain.Hash) (domain.AuthenticatedPrincipal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	node, ok := f.nodesByHash[tokenHash]
	if !ok {
		return domain.AuthenticatedPrincipal{}, kernel.ErrForbidden
	}
	return domain.AuthenticatedPrincipal{
		Principal: domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, Owner: node.Owner,
	}, nil
}

func (f *fleetKernelStub) PullLease(_ context.Context, actor domain.Principal, _ kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	if f.pullErr != nil {
		return kernel.PullLeaseResult{}, f.pullErr
	}
	res := f.pullResult
	f.pullResult = kernel.PullLeaseResult{}
	return res, nil
}

func (f *fleetKernelStub) Heartbeat(_ context.Context, actor domain.Principal, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.heartbeats = append(f.heartbeats, req)
	return kernel.HeartbeatResult{}, nil
}

func (f *fleetKernelStub) SyncNodeDeclaration(_ context.Context, actor domain.Principal, req kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.syncs = append(f.syncs, req)
	return domain.Node{ID: req.NodeID, Runtimes: req.Runtimes}, nil
}

func (f *fleetKernelStub) ReportProbe(_ context.Context, actor domain.Principal, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.probes = append(f.probes, req)
	return domain.PoolSnapshot{ID: req.PoolID, NodeID: req.NodeID, Runtime: req.Runtime, Circuit: domain.CircuitClosed, UpdatedAt: testTime}, nil
}

func (f *fleetKernelStub) RecordReceipt(_ context.Context, actor domain.Principal, req kernel.RunReceipt) (domain.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.receipts = append(f.receipts, req)
	if f.receiptErr != nil {
		return domain.Run{}, f.receiptErr
	}
	return domain.Run{ID: req.RunID, LeaseEpoch: req.LeaseEpoch, Outcome: &req.Outcome}, nil
}

func (f *fleetKernelStub) CheckSideEffect(_ context.Context, actor domain.Principal, _ kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	if f.checkErr != nil {
		return kernel.CheckSideEffectResult{}, f.checkErr
	}
	return f.checkResult, nil
}

func (f *fleetKernelStub) RecordSideEffect(_ context.Context, actor domain.Principal, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.sideEffects = append(f.sideEffects, req)
	return domain.SideEffect{OpID: req.OpID, State: req.State, ResultRef: req.ResultRef, Reason: req.Reason}, nil
}

func (f *fleetKernelStub) ApplyCoordinatorDecision(_ context.Context, actor domain.Principal, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.coordDecisions = append(f.coordDecisions, req)
	return kernel.ApplyCoordinatorDecisionResult{Applied: true, CurrentRev: req.Decision.BaseRev + 1}, nil
}

func (f *fleetKernelStub) Digests(_ context.Context, kind string) ([]domain.Digest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.Digest
	for _, d := range f.digests {
		if kind == "" || d.Kind == kind {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *fleetKernelStub) RecordDeadmanAlert(_ context.Context, actor domain.Principal, req kernel.DeadmanAlertRequest) (domain.Alert, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals = append(f.principals, actor)
	f.deadmanAlerts = append(f.deadmanAlerts, req)
	return domain.Alert{
		ID:           "id-alert-0000dead0001",
		Kind:         domain.AlertDeadman,
		RootCauseKey: "deadman:" + req.PeriodKey,
		Addressee:    req.Addressee,
		Tier:         domain.InboxP0,
		Message:      req.Message,
		State:        domain.AlertOpen,
		OpenedAt:     testTime,
	}, nil
}

func (f *fleetKernelStub) DossierView(_ context.Context, _ domain.ID) (domain.DossierView, error) {
	return f.dossierViewValue, nil
}

func TestBudgetSetCommand(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub()
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	var stdout, stderr bytes.Buffer
	status := Run(t.Context(), []string{
		"--home", home, "budget", "set", "--daily-usd", "75.5",
		"--default-run-cap", "5", "--default-dossier-cap", "20",
	}, nil, &stdout, &stderr)
	if status != 0 {
		t.Fatalf("budget set status=%d stderr=%q", status, &stderr)
	}
	if !strings.Contains(stdout.String(), "budget scope=team set: daily=$75.50 run=$5.00 dossier=$20.00") {
		t.Fatalf("unexpected text output = %q", &stdout)
	}
	if k.lastBudget.Scope != "team" || k.lastBudget.DailyCapUSD != 75.5 || *k.lastBudget.DefaultRunCap != 5 || *k.lastBudget.DefaultDossierCap != 20 {
		t.Fatalf("recorded budget = %+v", k.lastBudget)
	}

	// Short KR ID resolution in --scope kr:<shortid> and JSON output.
	stdout.Reset()
	stderr.Reset()
	status = Run(t.Context(), []string{
		"--home", home, "budget", "set", "--scope", "kr:2222bbbb", "--daily-usd", "30", "--json",
	}, nil, &stdout, &stderr)
	if status != 0 {
		t.Fatalf("budget set kr status=%d stderr=%q", status, &stderr)
	}
	var policy domain.BudgetPolicy
	if err := json.Unmarshal(stdout.Bytes(), &policy); err != nil {
		t.Fatalf("decode policy: %v\n%s", err, &stdout)
	}
	if policy.Scope != "kr:id-kr--00002222bbbb" || policy.DailyCapUSD != 30 {
		t.Fatalf("kr budget policy = %+v", policy)
	}

	// Invalid budget flags fail with exit 2.
	for _, bad := range [][]string{
		{"budget", "set"},
		{"budget", "set", "--daily-usd", "0"},
		{"budget", "set", "--daily-usd", "-1"},
		{"budget", "set", "--daily-usd", "10", "--scope", "invalid"},
	} {
		stderr.Reset()
		if got := Run(t.Context(), bad, nil, io.Discard, &stderr); got != 2 {
			t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", bad, got, &stderr)
		}
	}
}

// H3: a node declaration is {accept_from, repos, runtimes, quota_sharing} (SPEC §9.3); the
// router only ever matches a node to work through runtimes/repos, so registering
// with neither would silently create a real node that can never be dispatched to.
func TestNodeRegisterRequiresRuntimeOrRepo(t *testing.T) {
	if _, err := parseNodeRegisterArgs([]string{"--id", "node-empty"}); err == nil {
		t.Fatal("register with no --runtime and no --repo should be rejected")
	}
	if _, err := parseNodeRegisterArgs([]string{"--id", "node-rt", "--runtime", "fake"}); err != nil {
		t.Fatalf("register with --runtime only should be accepted: %v", err)
	}
	if _, err := parseNodeRegisterArgs([]string{"--id", "node-repo", "--repo", "aaaa1111"}); err != nil {
		t.Fatalf("register with --repo only should be accepted: %v", err)
	}
}

func TestNodeRegisterTokenHashOnlyAndSocketAuth(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub()
	startTestWatcher(t, home, &operator{l0: k, casRoot: filepath.Join(home, casName), git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	// Register node: CLI generates token client-side, writes 0600 file, sends ONLY hash over /command.
	var stdout, stderr bytes.Buffer
	status := Run(t.Context(), []string{
		"--home", home, "node", "register",
		"--id", "node-alpha",
		"--repo", "aaaa1111",
		"--runtime", "fake",
		"--capability", "linux",
		"--quota-sharing", "team_pool",
		"--json",
	}, nil, &stdout, &stderr)
	if status != 0 {
		t.Fatalf("node register status=%d stderr=%q", status, &stderr)
	}

	// Token file must exist with mode 0600 and hash must match what kernel stored.
	tokenPath := defaultNodeTokenPath(home, "node-alpha")
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file perm = %o, want 0600", info.Mode().Perm())
	}
	rawToken, err := readTokenFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if hashToken(rawToken) != k.lastNode.TokenHash {
		t.Fatalf("stored token hash mismatch")
	}
	// K5: neither raw token nor hash may appear in JSON output.
	if strings.Contains(stdout.String(), rawToken) || strings.Contains(stdout.String(), string(k.lastNode.TokenHash)) {
		t.Fatalf("node register output leaked token material: %s", &stdout)
	}
	if !reflect.DeepEqual(k.lastNode.Repos, []domain.ID{"id-rep-0000aaaa1111"}) || k.lastNode.QuotaSharing != domain.QuotaTeamPool {
		t.Fatalf("registered node = %+v", k.lastNode)
	}

	// Unauthenticated and wrongly authenticated requests to /node/* fail with ErrForbidden (HTTP 401).
	for _, badToken := range []string{"", "wrong-token"} {
		badClient := newSocketKernelClient(home, badToken)
		if _, err := badClient.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: "node-alpha"}); !errors.Is(err, kernel.ErrForbidden) {
			t.Fatalf("token %q PullLease err = %v, want ErrForbidden", badToken, err)
		}
	}

	// Authenticated node client cannot impersonate another node ID.
	goodClient := newSocketKernelClient(home, rawToken)
	if _, err := goodClient.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: "node-other"}); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("impersonated PullLease err = %v, want ErrForbidden", err)
	}

	// Authenticated node client succeeds across all 7 node RPC endpoints and preserves sentinel errors.
	k.pullResult = kernel.PullLeaseResult{
		Leased: true,
		Run:    &domain.Run{ID: "run-1", Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 3},
		Brief:  "do work",
	}
	pulled, err := goodClient.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: "node-alpha"})
	if err != nil || !pulled.Leased || pulled.Run.ID != "run-1" {
		t.Fatalf("PullLease = (%+v, %v)", pulled, err)
	}
	if _, err := goodClient.Heartbeat(t.Context(), kernel.HeartbeatRequest{
		NodeID: "node-alpha",
		Leases: []domain.LeaseHeartbeat{{RunID: "run-1", LeaseEpoch: 3}},
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if _, err := goodClient.ReportProbe(t.Context(), kernel.ReportProbeRequest{
		PoolID: "pool-1", NodeID: "node-alpha", Runtime: "fake", OK: true,
	}); err != nil {
		t.Fatalf("ReportProbe: %v", err)
	}
	if _, err := goodClient.RecordReceipt(t.Context(), kernel.RunReceipt{
		RunID: "run-1", LeaseEpoch: 3, Outcome: domain.RunSucceeded,
	}); err != nil {
		t.Fatalf("RecordReceipt: %v", err)
	}
	t.Run("CAS acknowledgement", func(t *testing.T) {
		cas := filepath.Join(home, casName)
		art, err := plugin.PutCommit(cas, strings.Repeat("a", 40))
		if err != nil {
			t.Fatal(err)
		}
		receipt := kernel.RunReceipt{RunID: "run-1", LeaseEpoch: 3, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art}}
		if _, err := goodClient.RecordReceipt(t.Context(), receipt); err != nil {
			t.Fatalf("valid CAS receipt: %v", err)
		}
		path := filepath.Join(cas, string(art.SHA256))
		if err := os.WriteFile(path, bytes.Repeat([]byte("x"), int(art.Size)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := goodClient.RecordReceipt(t.Context(), receipt); !errors.Is(err, kernel.ErrInvalid) {
			t.Fatalf("corrupt CAS receipt = %v, want ErrInvalid", err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := goodClient.RecordReceipt(t.Context(), receipt); !errors.Is(err, kernel.ErrInvalid) {
			t.Fatalf("missing CAS receipt = %v, want ErrInvalid", err)
		}
		content := []byte("Bearer " + strings.Repeat("A", 32))
		hash := hashToken(string(content))
		if err := os.WriteFile(filepath.Join(cas, string(hash)), content, 0o600); err != nil {
			t.Fatal(err)
		}
		receipt.Artifacts = []domain.Artifact{{SHA256: hash, CASRef: "cas:sha256:" + string(hash),
			Type: domain.ArtifactLog, SchemaVer: 1, Size: int64(len(content)), SecretScan: domain.ScanClean}}
		if _, err := goodClient.RecordReceipt(t.Context(), receipt); !errors.Is(err, kernel.ErrInvalid) {
			t.Fatalf("CAS receipt with credential-shaped content = %v, want ErrInvalid", err)
		}
	})
	opID := domain.SideEffectOpID("d-1", 1, domain.ActionMerge, "refs/heads/main")
	k.checkResult = kernel.CheckSideEffectResult{Allowed: true, SideEffect: domain.SideEffect{OpID: opID, State: domain.SideEffectRequested}}
	if res, err := goodClient.CheckSideEffect(t.Context(), kernel.CheckSideEffectRequest{
		OpID: opID, DossierID: "d-1", RunID: "run-1", LeaseEpoch: 3, IntentRev: 1, Action: domain.ActionMerge, Target: "refs/heads/main",
	}); err != nil || !res.Allowed {
		t.Fatalf("CheckSideEffect = (%+v, %v)", res, err)
	}
	if _, err := goodClient.RecordSideEffect(t.Context(), kernel.RecordSideEffectRequest{
		OpID: opID, RunID: "run-1", LeaseEpoch: 3, State: domain.SideEffectCommitted, ResultRef: "abc123",
	}); err != nil {
		t.Fatalf("RecordSideEffect: %v", err)
	}
	if res, err := goodClient.ApplyCoordinatorDecision(t.Context(), kernel.ApplyCoordinatorDecisionRequest{
		RunID: "run-l2", LeaseEpoch: 1, Decision: domain.CoordinatorDecision{DossierID: "d-1", Decision: domain.CoordPatch, BaseRev: 2},
	}); err != nil || !res.Applied {
		t.Fatalf("ApplyCoordinatorDecision = (%+v, %v)", res, err)
	}

	// ErrStaleEpoch round-trips cleanly over the Unix socket.
	k.receiptErr = kernel.ErrStaleEpoch
	if _, err := goodClient.RecordReceipt(t.Context(), kernel.RunReceipt{
		RunID: "run-1", LeaseEpoch: 2, Outcome: domain.RunSucceeded,
	}); !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("stale receipt err = %v, want ErrStaleEpoch", err)
	}

	// Verify node token principal was passed to kernel.
	k.mu.Lock()
	lastPrincipal := k.principals[len(k.principals)-1]
	k.mu.Unlock()
	if lastPrincipal != (domain.Principal{ID: "node-alpha", Kind: domain.PrincipalNode}) {
		t.Fatalf("node principal = %+v", lastPrincipal)
	}

	// Human /command still rejects raw --token flag on node register.
	httpClient := &http.Client{Transport: unixTransport(home)}
	defer httpClient.CloseIdleConnections()
	resp, err := httpClient.Post("http://teuet/command", "application/json",
		strings.NewReader(`{"args":["node","register","--token","rawsecret"],"directory":"/tmp"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("raw --token over /command returned %d, want 400", resp.StatusCode)
	}

	tokenFile := filepath.Join(home, "nodes", "imported.token")
	suppliedHash := hashToken("already provisioned")
	args := []string{"node", "register", "--id", "imported", "--runtime", "fake", "--token-hash", string(suppliedHash), "--token-file", tokenFile, "--json"}
	out := runRenderCommand(t, home, args...)
	if k.lastNode.TokenHash != suppliedHash || strings.Contains(out, string(suppliedHash)) {
		t.Fatalf("explicit token hash was changed or exposed in JSON: %s", out)
	}
	if _, err := os.Stat(tokenFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("registration with an explicit hash created a token file: %v", err)
	}
	runRenderCommand(t, home, "node", "register", "--id", "generated", "--runtime", "fake", "--token-file="+tokenFile, "--text")
	token, err := readTokenFile(tokenFile)
	if err != nil || hashToken(token) != k.lastNode.TokenHash {
		t.Fatalf("generated token did not match the supplied path and stored hash: %v", err)
	}
}

// TestNodeRegisterTokenDirErrorIsAtomic: a --token-file whose parent directory is
// not a private 0700 directory must fail naming that directory (never misattribute
// it as the ledger home), and must not leave a node registered with no local token.
// A retry with the same --id after fixing the directory then succeeds outright; only
// a genuine duplicate --id names the node instead of the bare ledger conflict.
func TestNodeRegisterTokenDirErrorIsAtomic(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub()
	startTestWatcher(t, home, &operator{l0: k, casRoot: filepath.Join(home, casName), git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	tokenDir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// os.Mkdir applies the process umask, so set the non-compliant mode explicitly.
	if err := os.Chmod(tokenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(tokenDir, "bob.token")

	register := func(stdout, stderr *bytes.Buffer) int {
		return Run(t.Context(), []string{
			"--home", home, "node", "register",
			"--id", "node-bob",
			"--repo", "aaaa1111",
			"--runtime", "fake",
			"--token-file", tokenPath,
		}, nil, stdout, stderr)
	}

	var stdout, stderr bytes.Buffer
	if status := register(&stdout, &stderr); status == 0 {
		t.Fatalf("register with a non-0700 token directory should fail, stdout=%q", &stdout)
	}
	if !strings.Contains(stderr.String(), tokenDir) {
		t.Fatalf("error should name the token directory %q: %s", tokenDir, &stderr)
	}
	if strings.Contains(stderr.String(), "ledger home") {
		t.Fatalf("error misattributed the token directory as the ledger home: %s", &stderr)
	}
	if k.lastNode.ID != "" {
		t.Fatalf("node must not be registered when the token write fails, got %+v", k.lastNode)
	}

	if err := os.Chmod(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if status := register(&stdout, &stderr); status != 0 {
		t.Fatalf("retry after fixing the token directory should succeed, status=%d stderr=%q", status, &stderr)
	}
	if k.lastNode.ID != "node-bob" {
		t.Fatalf("retry did not register node-bob: %+v", k.lastNode)
	}

	stdout.Reset()
	stderr.Reset()
	if status := register(&stdout, &stderr); status == 0 {
		t.Fatalf("re-registering the same --id should fail, stdout=%q", &stdout)
	}
	if !strings.Contains(stderr.String(), "node-bob already exists") {
		t.Fatalf("duplicate --id error should name the node: %s", &stderr)
	}
	if strings.Contains(stderr.String(), "ledger write conflict") {
		t.Fatalf("duplicate --id error should not be the bare conflict message: %s", &stderr)
	}
}

// TestNotFoundErrorsNameEntity covers requirement 6's three error-wording fixes: a
// not-found lookup names the entity and ID instead of a bare "record not found"; running
// any command before `teuet init`/`teuet join` says so instead of leaking a raw lstat
// path error; and an unknown-flag error names it with "--", matching the docs, not the
// flag package's own single-dash wording.
func TestNotFoundErrorsNameEntity(t *testing.T) {
	t.Run("not-found lookup names the entity and ID", func(t *testing.T) {
		home := newTestLedgerHome(t)
		path := filepath.Join(home, ledgerName)
		db, err := store.OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ids := localIDs{testActor.ID}
		svc := kernel.New(db, fixedClock{}, ids, kernel.NewFleetConfig(db, fixedClock{}, ids, nil, 0), steer.New(ids), work.New(ids))
		startTestWatcher(t, home, &operator{l0: svc, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

		var stdout, stderr bytes.Buffer
		status := Run(t.Context(), []string{"--home", home, "dossier", "show", "id-dossier-nonexistent"}, nil, &stdout, &stderr)
		if status == 0 {
			t.Fatalf("expected a failure, stdout=%q", &stdout)
		}
		if !strings.Contains(stderr.String(), "dossier") || !strings.Contains(stderr.String(), "id-dossier-nonexistent") {
			t.Fatalf("not-found error should name the entity and ID: %s", &stderr)
		}
	})

	t.Run("pre-init says there is no ledger here", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "never-initialized")
		var stdout, stderr bytes.Buffer
		status := Run(t.Context(), []string{"--home", home, "now"}, nil, &stdout, &stderr)
		if status == 0 {
			t.Fatalf("expected a failure, stdout=%q", &stdout)
		}
		if !strings.Contains(stderr.String(), "no ledger here") || strings.Contains(stderr.String(), "lstat") {
			t.Fatalf("pre-init error should say there is no ledger here, not leak a raw lstat error: %s", &stderr)
		}
	})

	t.Run("an unknown flag is named with --, not the flag package's single dash", func(t *testing.T) {
		home := t.TempDir()
		var stdout, stderr bytes.Buffer
		status := Run(t.Context(), []string{"--home", home, "node", "run", "--nosuchflag"}, nil, &stdout, &stderr)
		if status == 0 {
			t.Fatalf("expected a failure, stdout=%q", &stdout)
		}
		if !strings.Contains(stderr.String(), "--nosuchflag") || strings.Contains(stderr.String(), ": -nosuchflag") {
			t.Fatalf("unknown flag error should use the -- form: %s", &stderr)
		}
	})
}

type stubPluginRT struct {
	events []plugin.Event
}

func (s *stubPluginRT) Handshake() plugin.Handshake {
	return plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion}
}
func (s *stubPluginRT) Probe(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	return plugin.ProbeResponse{OK: true, RemainingUnits: ptr(3), CapacityUnits: ptr(5)}, nil
}
func (s *stubPluginRT) Start(_ context.Context, _ plugin.StartRequest, onEvent func(plugin.Event) error) error {
	for _, ev := range s.events {
		if err := onEvent(ev); err != nil {
			return err
		}
	}
	return nil
}
func (s *stubPluginRT) Resume(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	return s.Start(ctx, req, onEvent)
}
func (s *stubPluginRT) Close() error      { return nil }
func (s *stubPluginRT) Pgid() (int, bool) { return 0, false }

type stubPluginHost struct{ rt plugin.Runtime }

func (h stubPluginHost) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return h.rt, nil
}
func (h stubPluginHost) QualifyRuntime(context.Context, plugin.Runtime, plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	return plugin.ProbeSuiteResult{Passed: true, WorkspaceWrite: true, CompoundCommand: true, GitCommit: true, ReceiptDelivery: true, SessionCaptured: true}, nil
}

type stubKeystore struct{}

func (stubKeystore) Mint(_ context.Context, poolID domain.ID, _ broker.Scope, now time.Time) (broker.Handle, error) {
	return broker.Handle{ID: "h-1", PoolID: poolID, ExpiresAt: now.Add(time.Hour)}, nil
}
func (stubKeystore) EnvForHandle(context.Context, domain.ID) (map[string]string, error) {
	return map[string]string{"FAKE_HANDLE": "h-1"}, nil
}
func (stubKeystore) Revoke(context.Context, domain.ID) error { return nil }

type stubMergeRunner struct{}

func (stubMergeRunner) Execute(context.Context, string, domain.ID, int64, domain.ID, merge.Candidate) (merge.RunResult, error) {
	return merge.RunResult{}, nil
}

type stubVerifier struct{}

func (stubVerifier) Verify(context.Context, plugin.VerifyRequest) (plugin.VerifyResult, error) {
	return plugin.VerifyResult{Result: domain.VerificationPass}, nil
}

func TestNodeRunEndToEndOverSocket(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub()
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	// Register node via CLI to create 0600 token file.
	if status := Run(t.Context(), []string{"--home", home, "node", "register", "--id", "node-run-1", "--runtime", "fake"}, nil, io.Discard, io.Discard); status != 0 {
		t.Fatalf("register node failed: %d", status)
	}

	k.pullResult = kernel.PullLeaseResult{
		Leased: true,
		Run: &domain.Run{
			ID: "run-e2e-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
			Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
		},
		RepoIDs: []domain.ID{"repo"}, Brief: "ship it",
	}

	cfg := nodeRunConfig{NodeID: "node-run-1", Once: true}
	writeNodeConfig(t, home, `{"runtimes":[{"name":"fake","command":"/bin/fake-adapter","pool_id":"pool-1","models":["m1"]}]}`)
	deps := nodeRunDeps{
		newClient: func(cfg api.ClientConfig) (nodeagent.KernelClient, error) {
			return newSocketKernelClient(filepath.Dir(cfg.UnixSocket), cfg.Token), nil
		},
		newHost: func() plugin.Host {
			return stubPluginHost{rt: &stubPluginRT{events: []plugin.Event{
				{SessionID: "sess-e2e"},
				{Usage: &plugin.Usage{Tokens: ptr(int64(250)), Cost: ptr(0.05), Basis: ptr(domain.BasisMeasured)}},
				{Exit: &plugin.ExitEvent{Code: 0}},
			}}}
		},
		newKeystore:  func(domain.IDGenerator) broker.Keystore { return stubKeystore{} },
		newWorktrees: func(string) nodeagent.WorktreeManager { return nil },
		newMerge:     func(nodeagent.KernelClient) merge.Runner { return stubMergeRunner{} },
		newVerifier:  func(string) plugin.Verifier { return stubVerifier{} },
		clock:        fixedClock{},
	}
	if err := runNodeAgent(t.Context(), home, cfg, io.Discard, deps); err != nil {
		t.Fatalf("runNodeAgent: %v", err)
	}
	if len(k.probes) != 1 || !k.probes[0].OK || k.probes[0].PoolID != "pool-1" {
		t.Fatalf("probes = %+v", k.probes)
	}
	if len(k.receipts) != 1 || k.receipts[0].RunID != "run-e2e-1" || k.receipts[0].SessionID != "sess-e2e" || *k.receipts[0].Cost != 0.05 {
		t.Fatalf("receipts = %+v", k.receipts)
	}
}

// N7: `node run` must reject an id in repo_roots that was never `repo add`ed,
// not silently accept it and run against a local path the kernel never heard of.
func TestNodeRunRejectsUnregisteredRepoID(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub() // only ever registers "id-rep-0000aaaa1111"
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	if status := Run(t.Context(), []string{"--home", home, "node", "register", "--id", "node-run-2", "--runtime", "fake"}, nil, io.Discard, io.Discard); status != 0 {
		t.Fatalf("register node failed: %d", status)
	}

	repoDir := t.TempDir()
	cfg := nodeRunConfig{NodeID: "node-run-2", Once: true}
	writeNodeConfig(t, home, `{"repo_roots":{"wrong-id":"`+repoDir+`"},"runtimes":[{"name":"fake","command":"/bin/fake-adapter","pool_id":"pool-1","models":["m1"]}]}`)
	deps := nodeRunDeps{
		newClient: func(cfg api.ClientConfig) (nodeagent.KernelClient, error) {
			return newSocketKernelClient(filepath.Dir(cfg.UnixSocket), cfg.Token), nil
		},
		newHost:      func() plugin.Host { return stubPluginHost{rt: &stubPluginRT{}} },
		newKeystore:  func(domain.IDGenerator) broker.Keystore { return stubKeystore{} },
		newWorktrees: func(string) nodeagent.WorktreeManager { return nil },
		newMerge:     func(nodeagent.KernelClient) merge.Runner { return stubMergeRunner{} },
		newVerifier:  func(string) plugin.Verifier { return stubVerifier{} },
		clock:        fixedClock{},
	}
	err := runNodeAgent(t.Context(), home, cfg, io.Discard, deps)
	if err == nil || !strings.Contains(err.Error(), "wrong-id") || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("runNodeAgent err = %v, want a clear rejection naming the unregistered repo id", err)
	}
}

// TestNodeRunRepoAcceptsShortID: `node run` must accept in repo_roots the same short ID
// `node register --repo` does, matching it against the registered list before the
// membership check, not reject it as unregistered.
func TestNodeRunRepoAcceptsShortID(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub() // registers Repositories() == ["id-rep-0000aaaa1111"]
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	if status := Run(t.Context(), []string{"--home", home, "node", "register", "--id", "node-run-short", "--runtime", "fake"}, nil, io.Discard, io.Discard); status != 0 {
		t.Fatalf("register node failed: %d", status)
	}

	k.pullResult = kernel.PullLeaseResult{
		Leased: true,
		Run: &domain.Run{
			ID: "run-short-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
			Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
		},
		Brief: "ship it",
	}

	repoDir := t.TempDir()
	if _, err := merge.RunGit(t.Context(), repoDir, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	cfg := nodeRunConfig{NodeID: "node-run-short", Once: true}
	writeNodeConfig(t, home, `{"repo_roots":{"aaaa1111":"`+repoDir+`"},"runtimes":[{"name":"fake","command":"/bin/fake-adapter","pool_id":"pool-1","models":["m1"]}]}`)
	deps := nodeRunDeps{
		newClient: func(cfg api.ClientConfig) (nodeagent.KernelClient, error) {
			return newSocketKernelClient(filepath.Dir(cfg.UnixSocket), cfg.Token), nil
		},
		newHost: func() plugin.Host {
			return stubPluginHost{rt: &stubPluginRT{events: []plugin.Event{
				{SessionID: "sess-short"},
				{Usage: &plugin.Usage{Tokens: ptr(int64(250)), Cost: ptr(0.05), Basis: ptr(domain.BasisMeasured)}},
				{Exit: &plugin.ExitEvent{Code: 0}},
			}}}
		},
		newKeystore:  func(domain.IDGenerator) broker.Keystore { return stubKeystore{} },
		newWorktrees: func(string) nodeagent.WorktreeManager { return nil },
		newMerge:     func(nodeagent.KernelClient) merge.Runner { return stubMergeRunner{} },
		newVerifier:  func(string) plugin.Verifier { return stubVerifier{} },
		clock:        fixedClock{},
	}
	if err := runNodeAgent(t.Context(), home, cfg, io.Discard, deps); err != nil {
		t.Fatalf("runNodeAgent with a short repo_roots id = %v, want it accepted like `node register --repo` does", err)
	}
}

func TestNodeRunWithRepoAgainstOldWatcher(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /node/pull-lease", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"code":"stale_epoch","error":"pull lease fixture"}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	home, repo := t.TempDir(), t.TempDir()
	if _, err := merge.RunGit(t.Context(), repo, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(home, "node.token")
	if err := writePrivateLine(tokenFile, "node-fixture"); err != nil {
		t.Fatal(err)
	}
	writeNodeConfig(t, home, `{"repo_roots":{"repo-1":"`+repo+`"}}`)
	cfg := nodeRunConfig{NodeID: "node-1", Target: targetOptions{server.URL, tokenFile}, Once: true}
	err := runNodeAgent(t.Context(), home, cfg, io.Discard, defaultNodeRunDeps())
	if !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("runNodeAgent = %v, want the watcher response from pull-lease", err)
	}
}

type fakeNotifier struct {
	calls []plugin.NotifyRequest
	res   plugin.NotifyResult
	err   error
}

func (n *fakeNotifier) Notify(_ context.Context, req plugin.NotifyRequest) (plugin.NotifyResult, error) {
	n.calls = append(n.calls, req)
	return n.res, n.err
}

type stubClock struct{ at time.Time }

func (c stubClock) Now() time.Time { return c.at }

func TestDeadmanCheckAndAlertOverSocket(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub()
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	client := newDeadmanClient(home)
	cfg := deadmanConfig{Schedule: "00:00", Grace: time.Hour, Period: "2026-01-02"}

	// 1. Before deadline with no digest: pending, no alert, no notifier call.
	notifier := &fakeNotifier{res: plugin.NotifyResult{Accepted: true}}
	res, err := checkDeadman(t.Context(), client, notifier, stubClock{time.Date(2026, 1, 2, 0, 30, 0, 0, time.UTC)}, cfg)
	if err != nil || res.Status != "pending" || len(notifier.calls) != 0 || len(k.deadmanAlerts) != 0 {
		t.Fatalf("pending check = (%+v, %v), notifier=%d, alerts=%d", res, err, len(notifier.calls), len(k.deadmanAlerts))
	}

	// 2. Past deadline with no digest: fires secondary notifier (P0) and posts deadman.alert through kernel API.
	res, err = checkDeadman(t.Context(), client, notifier, stubClock{time.Date(2026, 1, 2, 1, 5, 0, 0, time.UTC)}, cfg)
	if err != nil || res.Status != "alerted" || !res.NotifierSent || res.AlertID == nil {
		t.Fatalf("alerted check = (%+v, %v)", res, err)
	}
	if len(notifier.calls) != 1 || notifier.calls[0].Tier != domain.InboxP0 || !strings.Contains(notifier.calls[0].Text, "2026-01-02") {
		t.Fatalf("notifier calls = %+v", notifier.calls)
	}
	if len(k.deadmanAlerts) != 1 || k.deadmanAlerts[0].PeriodKey != "2026-01-02" || k.deadmanAlerts[0].Addressee != testActor.ID {
		t.Fatalf("deadman alerts = %+v", k.deadmanAlerts)
	}
	if text := formatDeadmanResult(res); !strings.Contains(text, "deadman alerted") || !strings.Contains(text, "notifier=delivered") {
		t.Fatalf("formatDeadmanResult = %q", text)
	}

	// 3. Past deadline without secondary notifier configured: records notifier_unconfigured (K7) and still posts alert.
	resNoNotif, err := checkDeadman(t.Context(), client, nil, stubClock{time.Date(2026, 1, 2, 1, 5, 0, 0, time.UTC)}, cfg)
	if err != nil || resNoNotif.Status != "alerted" || resNoNotif.NotifierReason != "notifier_unconfigured" {
		t.Fatalf("no-notifier check = (%+v, %v)", resNoNotif, err)
	}

	// 4. A durable digest row with a failed delivery still requires the secondary notifier.
	k.mu.Lock()
	k.digests = []domain.Digest{{ID: "id-dig-000011112222", Kind: "daily", Addressee: testActor.ID,
		PeriodKey: "2026-01-02", SentAt: testTime, Unavailable: "notifier_failed"}}
	k.mu.Unlock()
	resFailed, err := checkDeadman(t.Context(), client, notifier, stubClock{time.Date(2026, 1, 2, 2, 0, 0, 0, time.UTC)}, cfg)
	if err != nil || resFailed.Status != "alerted" || !resFailed.NotifierSent {
		t.Fatalf("failed delivery check = (%+v, %v)", resFailed, err)
	}
	k.mu.Lock()
	k.digests[0].Delivered = true
	k.digests[0].Unavailable = ""
	k.mu.Unlock()
	notifier.calls = nil
	resOK, err := checkDeadman(t.Context(), client, notifier, stubClock{time.Date(2026, 1, 2, 2, 0, 0, 0, time.UTC)}, cfg)
	if err != nil || resOK.Status != "ok" || !resOK.DigestFound || len(notifier.calls) != 0 {
		t.Fatalf("ok check = (%+v, %v)", resOK, err)
	}
	if text := formatDeadmanResult(resOK); !strings.Contains(text, "deadman ok: daily digest 11112222 observed for 2026-01-02") {
		t.Fatalf("ok text = %q", text)
	}

	// 5. Unreachable watcher past deadline still fires secondary notifier!
	deadHome := t.TempDir()
	notifier.calls = nil
	resDown, err := checkDeadman(t.Context(), newDeadmanClient(deadHome), notifier, stubClock{time.Date(2026, 1, 2, 2, 0, 0, 0, time.UTC)}, cfg)
	if err == nil || resDown.Status != "alerted" || resDown.WatcherReachable || !resDown.NotifierSent || len(notifier.calls) != 1 {
		t.Fatalf("watcher-down check = (%+v, %v), notifier=%+v", resDown, err, notifier.calls)
	}

	// 6. CLI invocation `teuet deadman --period 2026-01-02 --json` against live watcher.
	var stdout, stderr bytes.Buffer
	dial := func(cfg api.ClientConfig) (commandClient, error) {
		return deadmanCommandFake{deadmanAPI: newDeadmanClient(filepath.Dir(cfg.UnixSocket))}, nil
	}
	if status := runCLI(t.Context(), []string{"--home", home, "deadman", "--period", "2026-01-02", "--json"}, &stdout, &stderr, dial, watchDeps{}, nil); status != 0 {
		t.Fatalf("deadman CLI status=%d stderr=%q", status, &stderr)
	}
	var cliRes deadmanResult
	if err := json.Unmarshal(stdout.Bytes(), &cliRes); err != nil || cliRes.Status != "ok" || !cliRes.DigestFound {
		t.Fatalf("deadman CLI json = %+v, err=%v", cliRes, err)
	}
}

func TestFleetNow(t *testing.T) {
	poolID := domain.ID("id-pool-0000aaaa1111")
	nodeID := domain.ID("id-node-0000bbbb2222")
	dosID := domain.ID("id-dos--0000cccc3333")
	retryAt := testTime.Add(5 * time.Minute)
	probeOK := true

	nowDomain := domain.NowView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Inbox: measured([]domain.InboxGroup{{
			Addressee:    testActor.ID,
			RootCauseKey: "quota_exhausted:" + string(poolID),
			Tier:         domain.InboxP0,
			Alerts: []domain.Alert{{
				ID:           "id-alrt-0000dddd4444",
				Kind:         domain.AlertFailover,
				RootCauseKey: "quota_exhausted:" + string(poolID),
				Addressee:    testActor.ID,
				Tier:         domain.InboxP0,
				Message:      "pool A rate-limited; traffic shifted to pool B",
				DossierIDs:   []domain.ID{dosID},
				PoolID:       &poolID,
				State:        domain.AlertOpen,
				OpenedAt:     testTime,
			}},
			DossierIDs: []domain.ID{dosID},
		}}),
		Waiting:      measured([]domain.DossierWait{}),
		ActiveRuns:   measured([]domain.ActiveRun{}),
		Unclaimed:    measured([]domain.UnclaimedItem{}),
		Repositories: measured([]domain.RepositoryStatus{}),
		Nodes: measured([]domain.NodeStatus{{
			ID:            nodeID,
			Owner:         testActor.ID,
			Runtimes:      []string{"codex", "claude"},
			QuotaSharing:  domain.QuotaOwnOnly,
			RegisteredAt:  testTime.Add(-time.Hour),
			LastHeartbeat: measured(testTime.Add(-15 * time.Second)),
			Healthy:       true,
		}}),
		Pools: measured([]domain.PoolSnapshot{{
			ID:                poolID,
			NodeID:            nodeID,
			Runtime:           "codex",
			Circuit:           domain.CircuitOpen,
			RetryAt:           &retryAt,
			RemainingUnits:    measured(0),
			RemainingFraction: measured(0.0),
			LastProbeAt:       ptr(testTime.Add(-2 * time.Minute)),
			ProbeOK:           &probeOK,
			UpdatedAt:         testTime,
		}}),
		DetectorAlerts: domain.Reading[int]{Unavailable: "phase_2_detector_catalog", Freshness: &testTime},
		NodeHealth:     measured(1),
		Quota:          measured(0.5),
		Budget:         measured(42.5),
	}

	home := t.TempDir()
	startCommandSocket(t, home, &operator{l0: &projection{view: nowDomain}})
	var gotNow domain.NowView
	if err := json.Unmarshal([]byte(runRenderCommand(t, home, "now", "--json")), &gotNow); err != nil {
		t.Fatal(err)
	}
	if gotNow.ContractVersion != domain.ReadContractVersion || gotNow.Nodes.Value == nil || len(*gotNow.Nodes.Value) != 1 || gotNow.Pools.Value == nil || len(*gotNow.Pools.Value) != 1 {
		t.Fatalf("Now v2 = %+v", gotNow)
	}
	if gotNow.DetectorAlerts.Unavailable != "phase_2_detector_catalog" {
		t.Fatalf("detector alerts = %+v", gotNow.DetectorAlerts)
	}
	nowText := runRenderCommand(t, home, "now", "--text")
	for _, want := range []string{
		"Inbox (1)",
		"[P0] alert dddd4444  failover",
		"pool=aaaa1111",
		"dossiers=cccc3333",
		"Nodes (1)",
		"bbbb2222  owner=test-owner  healthy  sharing=own_only  runtimes=codex,claude  heartbeat 15s ago",
		"Pools (1)",
		"aaaa1111  node=bbbb2222  runtime=codex  circuit=open  units=0  quota=0.00  retry in 5m",
		"detectors: unavailable (phase_2_detector_catalog)",
		"nodes:     1",
		"quota:     0.50",
		"budget:    $42.50 (measured)",
	} {
		if !strings.Contains(nowText, want) {
			t.Errorf("Now v2 text missing %q:\n%s", want, nowText)
		}
	}
}

// TestFleetNowHumanChosenNames verifies G3: human-chosen node/pool IDs (never
// the "id-" generated form) render whole in `now` text, not truncated to
// their last 8 characters the way opaque generated IDs are.
func TestFleetNowHumanChosenNames(t *testing.T) {
	nodeID := domain.ID("node-grok")
	poolID := domain.ID("pool-grok")

	nowDomain := domain.NowView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Inbox:           measured([]domain.InboxGroup{}),
		Waiting:         measured([]domain.DossierWait{}),
		ActiveRuns:      measured([]domain.ActiveRun{}),
		Unclaimed:       measured([]domain.UnclaimedItem{}),
		Repositories:    measured([]domain.RepositoryStatus{}),
		Nodes: measured([]domain.NodeStatus{{
			ID:            nodeID,
			Owner:         testActor.ID,
			Runtimes:      []string{"grok"},
			QuotaSharing:  domain.QuotaOwnOnly,
			RegisteredAt:  testTime.Add(-time.Hour),
			LastHeartbeat: measured(testTime.Add(-15 * time.Second)),
			Healthy:       true,
		}}),
		Pools: measured([]domain.PoolSnapshot{{
			ID:                poolID,
			NodeID:            nodeID,
			Runtime:           "grok",
			Circuit:           domain.CircuitClosed,
			RemainingUnits:    measured(0),
			RemainingFraction: measured(0.0),
			UpdatedAt:         testTime,
		}}),
		DetectorAlerts: domain.Reading[int]{Unavailable: "phase_2_detector_catalog", Freshness: &testTime},
		NodeHealth:     measured(1),
		Quota:          measured(0.5),
		Budget:         measured(42.5),
	}

	home := t.TempDir()
	startCommandSocket(t, home, &operator{l0: &projection{view: nowDomain}})
	nowText := runRenderCommand(t, home, "now", "--text")
	for _, want := range []string{
		"\n  node-grok  owner=",
		"\n  pool-grok  node=node-grok  ",
	} {
		if !strings.Contains(nowText, want) {
			t.Errorf("Now text missing whole human-chosen name %q:\n%s", want, nowText)
		}
	}
	for _, unwanted := range []string{
		"\n  ode-grok  owner=",
		"\n  ool-grok  node=",
		"  node=ode-grok",
	} {
		if strings.Contains(nowText, unwanted) {
			t.Errorf("Now text truncated a human-chosen name (%q present):\n%s", unwanted, nowText)
		}
	}
}

func TestDossierShow(t *testing.T) {
	t.Run("local delivery", testLocalDossierShow)
	nodeID := domain.ID("id-node-0000bbbb2222")
	dosID := domain.ID("id-dos--0000cccc3333")
	fc := domain.FailureCapability
	tier := domain.TierHigh
	sev := domain.SeverityP2
	outcome := domain.RunFailed
	artHash := domain.Hash(strings.Repeat("a", 64))
	evHash := domain.Hash(strings.Repeat("b", 64))
	opID := domain.SideEffectOpID(dosID, 2, domain.ActionMerge, "refs/heads/main")
	confirmBasis := domain.ConfirmProbe
	fullView := domain.DossierView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Dossier: domain.Dossier{
			ID:                   dosID,
			KRID:                 "id-kr--000011112222",
			Owner:                testActor.ID,
			Rev:                  5,
			State:                domain.DossierConfirmed,
			WaitingOn:            domain.WaitNone,
			MinModelTier:         &tier,
			RequiredCapabilities: []string{"gpu"},
			Intent:               domain.Intent{Rev: 2, SHA256: artHash, IntentDraft: domain.IntentDraft{Goal: "Deliver M1 edge"}},
			ConfirmedAt:          ptr(testTime),
			ConfirmBasis:         &confirmBasis,
			ReworkCount:          1,
		},
		IntentHistory: []domain.IntentRevision{
			{Intent: domain.Intent{Rev: 1, SHA256: evHash, IntentDraft: domain.IntentDraft{Goal: "Initial"}}, ChangedBy: testActor, ChangedAt: testTime.Add(-time.Hour)},
			{Intent: domain.Intent{Rev: 2, SHA256: artHash, IntentDraft: domain.IntentDraft{Goal: "Deliver M1 edge"}}, ChangedBy: testActor, ChangedAt: testTime.Add(-10 * time.Minute)},
		},
		Attempts: []domain.Attempt{{
			AttemptNo:           1,
			IntentRev:           2,
			Verification:        domain.Verification{Result: domain.VerificationFail},
			FailureClass:        &fc,
			LearnedHypothesis:   "needs higher tier model",
			CountsAgainstBudget: true,
		}},
		Runs: []domain.Run{{
			ID: "id-run-0000eeee5555", DossierID: &dosID, Role: domain.RunWorker,
			Runtime: "codex", ModelTier: ptr("high"), NodeID: nodeID, LeaseEpoch: 1,
			Outcome: &outcome, Cost: ptr(1.25), CostBasis: ptr(domain.BasisMeasured), StartedAt: testTime.Add(-5 * time.Minute),
			ErrorClass: "failure", ErrorMessage: "runtime exited with code 1",
		}},
		Artifacts: []domain.Artifact{{
			SHA256: artHash, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(artHash), Size: 128, SecretScan: domain.ScanClean,
		}},
		ProbeResults: []domain.ProbeResult{{
			ID: "p-1", DossierID: dosID, IntentRev: 2, DeliverySHA256: artHash, CheckID: "chk-1", EvidenceSHA256: evHash, Result: domain.VerificationPass,
		}},
		Verdicts: []domain.Verdict{{
			ID: "id-vrd-0000ffff6666", DossierID: dosID, Decision: domain.DecisionApprove, Severity: &sev, Provenance: domain.VerdictAgent, Reason: "minor nit only",
		}},
		SideEffects: []domain.SideEffect{{
			OpID: opID, DossierID: dosID, Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted, ResultRef: "deadbeef",
		}},
		Cost:     measured(1.25),
		Evidence: domain.Evidence{EventIDs: []domain.ID{"ev-1"}, ArtifactHashes: []domain.Hash{artHash}},
	}

	home := t.TempDir()
	k := newFleetKernelStub()
	k.dossierViewValue = fullView
	startTestWatcher(t, home, &operator{l0: k, git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)

	// Text mode renders the complete DossierView.
	textOut := runRenderCommand(t, home, "dossier", "show", string(dosID), "--text")
	for _, want := range []string{
		"Dossier cccc3333 (rev 5)",
		"MinTier: high",
		"Routing: needs: gpu",
		"Cost:       $1.25 (measured)",
		"Intent history (2):",
		"Attempts (1):",
		"class=capability",
		`hypothesis="needs higher tier model"`,
		"Runs (1):",
		"eeee5555  worker  runtime=codex  node=bbbb2222  epoch=1  outcome=failed  tier=high  cost=$1.25",
		`error_class=failure  error_message="runtime exited with code 1"`,
		"Artifacts (1):",
		"Probes (1):",
		"Verdicts (1):",
		"Side effects (1):",
		"ref=deadbeef",
	} {
		if !strings.Contains(textOut, want) {
			t.Errorf("dossier show text missing %q:\n%s", want, textOut)
		}
	}

	// Verify the one documented DossierView shape: a nested "dossier" object (itself
	// carrying its own "attempts") plus the view's single top-level "attempts" list,
	// with no leftover PascalCase key or flattened top-level dossier field.
	data := []byte(runRenderCommand(t, home, "dossier", "show", "--json", "--", string(dosID)))
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	if _, exists := keys["Attempts"]; exists {
		t.Fatalf("dossier show emitted a PascalCase Attempts key: %s", data)
	}
	if _, exists := keys["id"]; exists {
		t.Fatalf("dossier show emitted a flattened top-level dossier field: %s", data)
	}
	var decodedView struct {
		domain.DossierView
		Runs []json.RawMessage `json:"runs"`
	}
	if err := json.Unmarshal(data, &decodedView); err != nil {
		t.Fatalf("unmarshal dossierView: %v", err)
	}
	if decodedView.ContractVersion != domain.ReadContractVersion || decodedView.Dossier.ID != dosID ||
		decodedView.Dossier.Rev != 5 || decodedView.Dossier.State != domain.DossierConfirmed ||
		len(decodedView.Attempts) != 1 || len(decodedView.Runs) != 1 ||
		len(decodedView.SideEffects) != 1 || *decodedView.Cost.Value != 1.25 {
		t.Fatalf("decoded dossierView = %+v", decodedView)
	}
	var run runJSON
	if err := json.Unmarshal(decodedView.Runs[0], &run); err != nil ||
		run.ErrorClass != "failure" || run.ErrorMessage != "runtime exited with code 1" {
		t.Fatalf("decoded run = %+v, err = %v", run, err)
	}
}

func TestNewCommandsHelpAndParseErrors(t *testing.T) {
	t.Setenv("TEUET_HOME", t.TempDir())
	for _, args := range []string{
		"budget --help", "budget set --help",
		"node --help", "node register --help", "node run --help",
		"deadman --help",
	} {
		t.Run("help "+args, func(t *testing.T) {
			var out bytes.Buffer
			if status := Run(t.Context(), strings.Fields(args), nil, &out, io.Discard); status != 0 || !strings.Contains(out.String(), "Usage:") {
				t.Fatalf("status = %d, output = %q", status, &out)
			}
		})
	}
	for _, args := range []string{
		"node register --token-hash short",
		"node register --quota-sharing everyone",
		"node register --token-file",
		"node run",
		"node run --node n-1 --poll-interval 0",
		"node run --node n-1 --concurrency 0",
		"node run --node n-1 --runtime badspec",
		"node run --node n-1 --repo badrepo",
		"--json node run --node n-1",
		"deadman --schedule 25:00",
		"deadman --grace -1m",
		"deadman --period not-a-date",
		"deadman --notifier-arg foo",
		"watch --notifier-arg foo",
		"dossier add --kr k-1 --goal G --min-model-tier ultra",
	} {
		t.Run("invalid "+args, func(t *testing.T) {
			var stderr bytes.Buffer
			if status := Run(t.Context(), strings.Fields(args), nil, io.Discard, &stderr); status != 2 || stderr.Len() == 0 {
				t.Fatalf("status = %d, stderr = %q", status, &stderr)
			}
		})
	}

	// Verify runtime spec parsing supports both JSON and name:pool=cmd forms.
	spec, err := parseRuntimeSpec("codex:pool-a=/usr/bin/codex --flag")
	if err != nil || spec.Name != "codex" || spec.PoolID != "pool-a" || spec.Command != "/usr/bin/codex" || !reflect.DeepEqual(spec.Args, []string{"--flag"}) {
		t.Fatalf("parseRuntimeSpec = (%+v, %v)", spec, err)
	}
	// Verify repo mapping parsing.
	mapping, err := parseRepoMapping("repo-1=/tmp/myrepo")
	if err != nil || mapping.repoID != "repo-1" || mapping.root != filepath.Clean("/tmp/myrepo") {
		t.Fatalf("parseRepoMapping = (%+v, %v)", mapping, err)
	}

	// Verify dossier add Phase 1 flags (--min-model-tier, --capability).
	l0 := new(routes)
	s := &operator{l0: l0, actor: testActor, clock: fixedClock{}}
	parsed, err := parseOperator([]string{"dossier", "add", "--kr", "kr-1", "--goal", "Use GPU", "--min-model-tier", "high", "--capability", "gpu", "--capability", "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parsed.run(t.Context(), s, "/tmp"); err != nil {
		t.Fatal(err)
	}
	gotDraft := l0.invoked[2].(domain.DossierDraft)
	if gotDraft.MinModelTier == nil || *gotDraft.MinModelTier != domain.TierHigh || !reflect.DeepEqual(gotDraft.RequiredCapabilities, []string{"gpu", "linux"}) {
		t.Fatalf("Phase 1 dossier draft = %+v", gotDraft)
	}
}

func TestNodeRegisterRejectsUnregisteredRepo(t *testing.T) {
	home := t.TempDir()
	k := newFleetKernelStub()
	startTestWatcher(t, home, &operator{l0: k, casRoot: filepath.Join(home, casName), git: &scanGit{tip: "tip"}, actor: testActor, clock: fixedClock{}}, nil)
	var stdout, stderr bytes.Buffer
	status := Run(t.Context(), []string{"--home", home, "node", "register", "--id", "node-x", "--repo", "zzzz9999", "--json"}, nil, &stdout, &stderr)
	if status == 0 || !strings.Contains(stdout.String()+stderr.String(), "not registered") {
		t.Fatalf("status=%d stdout=%q stderr=%q", status, &stdout, &stderr)
	}
}

func (f *fleetKernelStub) GoalsView(context.Context) (domain.GoalsView, error) {
	return domain.GoalsView{}, nil
}

func TestPoolLineShowsReserve(t *testing.T) {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	view := domain.NowView{
		AsOf: at,
		Pools: domain.Measured([]domain.PoolSnapshot{
			{ID: "pool-alice", Runtime: "codex", RemainingFraction: domain.Measured(0.0, at),
				QuotaWindow: domain.QuotaWindow{ActualRemainingPercent: new(8.0), ReservePercent: new(10.0)}},
			{ID: "pool-bob", Runtime: "claude", RemainingFraction: domain.Measured(0.08, at)},
			{ID: "pool-reserved", Runtime: "claude", Circuit: domain.CircuitOpen, RetryAt: new(at.Add(time.Hour)),
				RemainingFraction: domain.Measured(0.0, at), QuotaWindow: domain.QuotaWindow{ReservePercent: new(100.0)}},
		}, at),
	}
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	for locale, wants := range map[string][2]string{
		"en_US.UTF-8": {"8% left, 10% reserved", "reserved completely"},
		"zh_CN.UTF-8": {"剩余 8%，预留 10%", "完全预留"},
	} {
		want, complete := wants[0], wants[1]
		t.Run(locale, func(t *testing.T) {
			t.Setenv("LANG", locale)
			out := formatNowWithOptions(encodeNow(view), false)
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "pool-bob") && !strings.HasSuffix(line, "quota=0.08") {
					t.Errorf("pool without a reserve changed: %q", line)
				}
				if strings.Contains(line, "pool-reserved") && !strings.HasSuffix(line, "circuit=open  "+complete) {
					t.Errorf("completely reserved pool = %q", line)
				}
			}
			if !strings.Contains(out, "pool-bob") || !strings.Contains(out, "pool-reserved") || !strings.Contains(out, "quota=0.00  "+want) {
				t.Fatalf("expected both pool lines and localized reserve %q, got %s", want, out)
			}
		})
	}
}
