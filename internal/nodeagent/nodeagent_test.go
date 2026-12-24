package nodeagent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
)

var baseTime = time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

type fixedClock struct{ at time.Time }

func (c fixedClock) Now() time.Time { return c.at }

func ptr[T any](v T) *T { return &v }

func uniqueRunID(t *testing.T) domain.ID {
	t.Helper()
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("random run id: %v", err)
	}
	return domain.ID(hex.EncodeToString(b[:]))
}

type fakeKernelClient struct {
	mu               sync.Mutex
	pulls            []kernel.PullLeaseResult
	pullErr          error
	heartbeats       []kernel.HeartbeatRequest
	probes           []kernel.ReportProbeRequest
	loginChallenges  []kernel.ReportLoginChallengeRequest
	receipts         []kernel.RunReceipt
	receiptErr       error
	checkRequests    []kernel.CheckSideEffectRequest
	checkResult      kernel.CheckSideEffectResult
	recordSideEffect []kernel.RecordSideEffectRequest
	decisions        []kernel.ApplyCoordinatorDecisionRequest
	repoIDs          []domain.ID
	syncs            []kernel.SyncNodeDeclarationRequest
	syncErr          error
	liveReqs         []kernel.LiveMessagesRequest
	liveResult       kernel.LiveMessagesResult
	liveErr          error
	heartbeatResult  kernel.HeartbeatResult
	heartbeatErr     error
}

func canStart(req kernel.PullLeaseRequest, r *domain.Run) bool {
	c := req.Capacity
	if r == nil || c == nil || r.Role == domain.RunMerge {
		return true
	}
	if r.Role == domain.RunVerifier {
		return c.Verifiers > 0
	}
	return c.More > 0
}

func (c *fakeKernelClient) PullLease(_ context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pullErr != nil {
		return kernel.PullLeaseResult{}, c.pullErr
	}
	for i, p := range c.pulls {
		if !canStart(req, p.Run) {
			continue
		}
		c.pulls = slices.Delete(c.pulls, i, i+1)
		return p, nil
	}
	return kernel.PullLeaseResult{Leased: false}, nil
}

func (c *fakeKernelClient) RequestHostL3(_ context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	return domain.HostedL3Lease{MemberID: req.MemberID, NodeID: req.NodeID, Epoch: 1}, nil
}

func (c *fakeKernelClient) Heartbeat(_ context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.heartbeats = append(c.heartbeats, req)
	if c.heartbeatErr != nil {
		return kernel.HeartbeatResult{}, c.heartbeatErr
	}
	return c.heartbeatResult, nil
}

func (c *fakeKernelClient) LiveMessages(_ context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.liveReqs = append(c.liveReqs, req)
	if c.liveErr != nil {
		return kernel.LiveMessagesResult{}, c.liveErr
	}
	return c.liveResult, nil
}

func (c *fakeKernelClient) SyncNodeDeclaration(_ context.Context, req kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncs = append(c.syncs, req)
	if c.syncErr != nil {
		return domain.Node{}, c.syncErr
	}
	return domain.Node{ID: req.NodeID, Runtimes: req.Runtimes}, nil
}

func (c *fakeKernelClient) ReportProbe(_ context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probes = append(c.probes, req)
	return domain.PoolSnapshot{ID: req.PoolID, NodeID: req.NodeID, Runtime: req.Runtime, InstructionSurfaceDigest: req.InstructionSurfaceDigest}, nil
}

func (c *fakeKernelClient) ReportLoginChallenge(_ context.Context, req kernel.ReportLoginChallengeRequest) (domain.Ask, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loginChallenges = append(c.loginChallenges, req)
	return domain.Ask{ID: "ask-login", Kind: domain.AskAuthorization, RootCauseKey: "credential_invalid:" + string(req.PoolID)}, nil
}

func (c *fakeKernelClient) RecordReceipt(_ context.Context, req kernel.RunReceipt) (domain.Run, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.receipts = append(c.receipts, req)
	if c.receiptErr != nil {
		return domain.Run{}, c.receiptErr
	}
	return domain.Run{ID: req.RunID, LeaseEpoch: req.LeaseEpoch, Outcome: &req.Outcome}, nil
}

func (c *fakeKernelClient) CheckSideEffect(_ context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checkRequests = append(c.checkRequests, req)
	return c.checkResult, nil
}

func (c *fakeKernelClient) ResolveSideEffect(_ context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	return domain.SideEffect{OpID: req.OpID, State: req.State}, nil
}

func (c *fakeKernelClient) RecordSideEffect(_ context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recordSideEffect = append(c.recordSideEffect, req)
	return domain.SideEffect{OpID: req.OpID, State: req.State, ResultRef: req.ResultRef, Reason: req.Reason}, nil
}

func (c *fakeKernelClient) ApplyCoordinatorDecision(_ context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	c.decisions = append(c.decisions, req)
	return kernel.ApplyCoordinatorDecisionResult{Applied: true}, nil
}

func (c *fakeKernelClient) SubmitAuditFindings(_ context.Context, _ kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	return []domain.AuditFinding{}, nil
}

func (c *fakeKernelClient) SubmitProposal(_ context.Context, _ kernel.SubmitProposalRequest) (domain.Proposal, error) {
	return domain.Proposal{}, nil
}

func (c *fakeKernelClient) RecordShadowResult(_ context.Context, _ kernel.RecordShadowResultRequest) (domain.ShadowObservation, error) {
	return domain.ShadowObservation{}, nil
}

func (c *fakeKernelClient) RepositoryIDs(context.Context) ([]domain.ID, error) {
	return c.repoIDs, nil
}

type fakeRuntime struct {
	op           sync.Mutex // held per operation: like a stdio adapter process, one at a time
	mu           sync.Mutex
	hs           plugin.Handshake
	probeResp    plugin.ProbeResponse
	probeErr     error
	probeCount   int
	loginResp    plugin.LoginResponse
	loginErr     error
	loginReqs    []plugin.LoginRequest
	loggedIn     bool // flips true once a Login call reports OK, so a re-probe sees a healthy pool
	startReqs    []plugin.StartRequest
	resumeReqs   []plugin.StartRequest
	startHandler func(context.Context, plugin.StartRequest, func(plugin.Event) error) error
	closed       bool
	// injectReqs and injectErr double for the optional CapabilityInject operation
	// (SPEC §2.7); a runtime whose handshake omits the
	// capability is never asked, regardless of these.
	injectReqs []plugin.InjectRequest
	injectErr  error
	// pgid, when nonzero, is what Pgid reports, for tests exercising the adapter
	// process registry; zero means "unknown", like an adapter with no real OS process.
	pgid int
}

func (r *fakeRuntime) Handshake() plugin.Handshake { return r.hs }

func (r *fakeRuntime) Probe(_ context.Context, _ plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	r.op.Lock()
	defer r.op.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.probeCount++
	if r.loggedIn {
		return plugin.ProbeResponse{OK: true}, nil
	}
	return r.probeResp, r.probeErr
}

// Login is fakeRuntime's double for the optional non-interactive login operation: a test
// configures loginResp to either succeed (OK: true, so the next Probe reports healthy) or
// return a device-login challenge (DeviceURL/ExpiresAt, so the caller hands it to L0).
func (r *fakeRuntime) Login(_ context.Context, req plugin.LoginRequest) (plugin.LoginResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loginReqs = append(r.loginReqs, req)
	if r.loginErr != nil {
		return plugin.LoginResponse{}, r.loginErr
	}
	if r.loginResp.OK {
		r.loggedIn = true
	}
	return r.loginResp, nil
}

func (r *fakeRuntime) Start(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	r.op.Lock()
	defer r.op.Unlock()
	r.mu.Lock()
	r.startReqs = append(r.startReqs, req)
	handler := r.startHandler
	r.mu.Unlock()
	if handler != nil {
		return handler(ctx, req, onEvent)
	}
	return nil
}

func (r *fakeRuntime) Resume(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	r.op.Lock()
	defer r.op.Unlock()
	r.mu.Lock()
	r.resumeReqs = append(r.resumeReqs, req)
	handler := r.startHandler
	r.mu.Unlock()
	if handler != nil {
		return handler(ctx, req, onEvent)
	}
	return nil
}

func (r *fakeRuntime) Inject(_ context.Context, req plugin.InjectRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.injectReqs = append(r.injectReqs, req)
	return r.injectErr
}

func (r *fakeRuntime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

func (r *fakeRuntime) Closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *fakeRuntime) Pgid() (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pgid == 0 {
		return 0, false
	}
	return r.pgid, true
}

type fakeHost struct {
	runtimes     map[string]*fakeRuntime
	qualifyRes   map[string]plugin.ProbeSuiteResult
	qualifyErr   map[string]error
	qualifyReqs  []plugin.ProbeRequest
	qualifyBlock map[string]bool // commands whose qualification hangs until ctx is cancelled

	mu      sync.Mutex
	started map[string]bool
	extras  []*fakeRuntime
}

// StartRuntime returns the registered runtime on a command's first start; each later
// start is a new adapter process with the same behavior, recorded in extras.
func (h *fakeHost) StartRuntime(_ context.Context, command string, _ ...string) (plugin.Runtime, error) {
	rt, ok := h.runtimes[command]
	if !ok {
		return nil, errors.New("unknown runtime command: " + command)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.started[command] {
		extra := &fakeRuntime{probeResp: rt.probeResp, startHandler: rt.startHandler}
		h.extras = append(h.extras, extra)
		return extra, nil
	}
	if h.started == nil {
		h.started = make(map[string]bool)
	}
	h.started[command] = true
	return rt, nil
}

func (h *fakeHost) QualifyRuntime(ctx context.Context, rt plugin.Runtime, req plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	h.qualifyReqs = append(h.qualifyReqs, req)
	for cmd, candidate := range h.runtimes {
		if candidate == rt {
			if h.qualifyBlock[cmd] {
				<-ctx.Done()
				return plugin.ProbeSuiteResult{}, ctx.Err()
			}
			if err := h.qualifyErr[cmd]; err != nil {
				return plugin.ProbeSuiteResult{}, err
			}
			return h.qualifyRes[cmd], nil
		}
	}
	return plugin.ProbeSuiteResult{Passed: true}, nil
}

type fakeKeystore struct {
	mu      sync.Mutex
	minted  []broker.Scope
	revoked []domain.ID
	seq     int
}

func (k *fakeKeystore) Mint(_ context.Context, poolID domain.ID, scope broker.Scope, now time.Time) (broker.Handle, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.seq++
	k.minted = append(k.minted, scope)
	return broker.Handle{
		ID:        domain.ID("handle-" + string(poolID) + "-" + scope.Action),
		PoolID:    poolID,
		EnvVar:    "TEUET_CRED_HANDLE",
		ExpiresAt: now.Add(time.Hour),
	}, nil
}

func (k *fakeKeystore) EnvForHandle(_ context.Context, handleID domain.ID) (map[string]string, error) {
	return map[string]string{"TEUET_CRED_HANDLE": string(handleID)}, nil
}

func (k *fakeKeystore) Revoke(_ context.Context, handleID domain.ID) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.revoked = append(k.revoked, handleID)
	return nil
}

type fakeWorktrees struct {
	prepared []struct {
		repoRoot string
		dossier  domain.ID
		run      domain.ID
		readOnly bool
		baseRef  string
	}
	result       Worktree
	changedPaths []string
}

func (w *fakeWorktrees) Prepare(_ context.Context, repoRoot string, dossierID, runID domain.ID, readOnly bool, baseRef string) (Worktree, error) {
	w.prepared = append(w.prepared, struct {
		repoRoot string
		dossier  domain.ID
		run      domain.ID
		readOnly bool
		baseRef  string
	}{repoRoot, dossierID, runID, readOnly, baseRef})
	return w.result, nil
}

func (w *fakeWorktrees) ChangedPaths(_ context.Context, _ string) ([]string, error) {
	return w.changedPaths, nil
}

type fakeVerifier struct {
	reqs    []plugin.VerifyRequest
	results map[domain.ID]plugin.VerifyResult
	err     error
}

func (v *fakeVerifier) Verify(_ context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	v.reqs = append(v.reqs, req)
	if v.err != nil {
		return plugin.VerifyResult{}, v.err
	}
	return v.results[req.Check.ID], nil
}

type fakeMergeRunner struct {
	repoRoot   string
	mergeRunID domain.ID
	leaseEpoch int64
	leaseNonce string
	repoID     domain.ID
	candidate  merge.Candidate
	res        merge.RunResult
	err        error
}

func (m *fakeMergeRunner) Execute(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, repoID domain.ID, candidate merge.Candidate) (merge.RunResult, error) {
	m.repoRoot = repoRoot
	m.mergeRunID = mergeRunID
	m.leaseEpoch = leaseEpoch
	m.leaseNonce = leaseNonce(ctx)
	m.repoID, m.candidate = repoID, candidate
	return m.res, m.err
}

func TestQualifyRuntimeAndProbes(t *testing.T) {
	goodRT := &fakeRuntime{
		probeResp: plugin.ProbeResponse{
			OK: true, RemainingUnits: ptr(0), CapacityUnits: ptr(10),
			RemainingPercent: ptr(0.0), Window: "90m", ResetsAt: ptr(baseTime.Add(90 * time.Minute)),
		},
	}
	badRT := &fakeRuntime{}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"cmd-good": goodRT, "cmd-bad": badRT},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"cmd-good": {Passed: true, WorkspaceWrite: true, CompoundCommand: true, GitCommit: true, ReceiptDelivery: true, SessionCaptured: true},
			"cmd-bad":  {Passed: false, FailureReason: "git commit failed: read-only index"},
		},
	}
	client := &fakeKernelClient{}
	ks := &fakeKeystore{}
	ag := New(Config{
		NodeID: "node-1",
		Runtimes: []RuntimeSpec{
			{Name: "fake-good", Command: "cmd-good", PoolID: "pool-a", Models: []string{"m1"}},
			{Name: "fake-bad", Command: "cmd-bad", PoolID: "pool-b", Models: []string{"m2"}},
		},
		RepoRoots: map[domain.ID]string{"repo-b": "/b", "repo-a": "/a"},
	}, client, host, ks, nil, nil, nil, fixedClock{baseTime})

	err := ag.Qualify(t.Context())
	if !errors.Is(err, plugin.ErrProbeFailed) {
		t.Fatalf("Qualify error = %v, want ErrProbeFailed", err)
	}
	if !badRT.closed {
		t.Fatal("failed runtime was not closed")
	}
	if goodRT.closed {
		t.Fatal("qualified runtime should stay open")
	}
	// The passing runtime reported its pool probe; the failing one is also reported as a
	// failed probe for its pool (SPEC §4.3, §8.1, §8.3), so a quota-class failure still
	// opens the pool's circuit, with deterministically sorted AllowedRepos either way.
	if len(client.probes) != 2 {
		t.Fatalf("reported probes = %d, want 2", len(client.probes))
	}
	goodProbe, badProbe := client.probes[0], client.probes[1]
	if goodProbe.PoolID != "pool-a" || !goodProbe.OK || *goodProbe.RemainingUnits != 0 || !reflect.DeepEqual(goodProbe.AllowedRepos, []domain.ID{"repo-a", "repo-b"}) {
		t.Fatalf("unexpected good probe report = %+v", goodProbe)
	}
	if goodProbe.RemainingPercent == nil || *goodProbe.RemainingPercent != 0 ||
		goodProbe.Window != "90m" || goodProbe.ResetsAt == nil || !goodProbe.ResetsAt.Equal(*goodRT.probeResp.ResetsAt) {
		t.Fatalf("exhaustion evidence was lost: %+v", goodProbe)
	}
	if len(goodRT.startReqs)+len(goodRT.resumeReqs) != 0 {
		t.Fatal("depleted pool probe started a model turn")
	}
	if badProbe.PoolID != "pool-b" || badProbe.OK {
		t.Fatalf("unexpected bad probe report = %+v", badProbe)
	}
	// Qualification and probe reporting, for both runtimes, revoked their minted handles.
	if len(ks.revoked) != 4 {
		t.Fatalf("revoked handles = %v, want 4 (qualify good, probe good, qualify bad, probe bad)", ks.revoked)
	}
	// At least one runtime qualified, so a caller like `node run` should not abort.
	if qualified := ag.QualifiedRuntimes(); !reflect.DeepEqual(qualified, []string{"fake-good"}) {
		t.Fatalf("QualifiedRuntimes() = %v, want [fake-good]", qualified)
	}

	for _, scope := range ks.minted {
		if scope.RepoID != "repo-a" || scope.Action != "probe" {
			t.Fatalf("probe scope = %+v, want the first configured repository", scope)
		}
	}

	// Pulling a run targeting the unqualified runtime returns it to the queue without
	// invoking badRT and without counting as an attempt (SPEC §4.3, §8.3).
	client.pulls = []kernel.PullLeaseResult{{
		Leased: true,
		Run:    &domain.Run{ID: "run-bad", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake-bad", LeaseEpoch: 2},
	}}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce unqualified = (%v, %v)", worked, err)
	}
	if len(badRT.startReqs) != 0 {
		t.Fatal("unqualified runtime should never be started")
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunCancelled || client.receipts[0].ErrorClass != "" {
		t.Fatalf("receipt = %+v", client.receipts)
	}
}

// TestAuthFailureTriesNonInteractiveLoginFirst covers SPEC §8.1: a pool probe that fails with
// error class auth tries the adapter's optional non-interactive login before the kernel ever
// sees the failure. When login completes on its own, the node re-probes and reports that
// instead, so no device-login Ask is ever opened.
func TestAuthFailureTriesNonInteractiveLoginFirst(t *testing.T) {
	rt := &fakeRuntime{
		hs:        plugin.Handshake{Capabilities: []string{plugin.CapabilityLogin}},
		probeResp: plugin.ProbeResponse{OK: false, Error: &plugin.RuntimeError{Class: plugin.ErrorAuth, Message: "credential invalid"}},
		loginResp: plugin.LoginResponse{OK: true},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{}
	ag := New(Config{
		NodeID:   "node-1",
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-a", Models: []string{"m1"}}},
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify = %v, want nil (login recovers before the kernel ever sees the failure)", err)
	}
	if len(rt.loginReqs) != 1 {
		t.Fatalf("login attempts = %d, want 1", len(rt.loginReqs))
	}
	if len(client.probes) != 1 || !client.probes[0].OK || client.probes[0].ErrorClass != "" {
		t.Fatalf("reported probe = %+v, want one successful report after login recovered", client.probes)
	}
	if len(client.loginChallenges) != 0 {
		t.Fatalf("login challenges reported = %d, want 0 (login succeeded, no Ask needed)", len(client.loginChallenges))
	}
}

// TestAuthFailureReportsDeviceLoginChallengeWhenLoginCannotComplete covers the other half of
// SPEC §8.1: when non-interactive login cannot complete without a human, the node still
// reports the auth failure (unchanged pool circuit behavior) and additionally hands the
// adapter's device-login challenge to L0.
func TestAuthFailureReportsDeviceLoginChallengeWhenLoginCannotComplete(t *testing.T) {
	expiresAt := baseTime.Add(15 * time.Minute)
	rt := &fakeRuntime{
		hs:        plugin.Handshake{Capabilities: []string{plugin.CapabilityLogin}},
		probeResp: plugin.ProbeResponse{OK: false, Error: &plugin.RuntimeError{Class: plugin.ErrorAuth, Message: "credential invalid"}},
		loginResp: plugin.LoginResponse{OK: false, DeviceURL: "https://login.example.invalid/device?code=X", ExpiresAt: &expiresAt},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{}
	ag := New(Config{
		NodeID:   "node-1",
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-a", Models: []string{"m1"}}},
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})

	_ = ag.Qualify(t.Context())
	if len(rt.loginReqs) != 1 {
		t.Fatalf("login attempts = %d, want 1", len(rt.loginReqs))
	}
	if len(client.probes) != 1 || client.probes[0].OK || client.probes[0].ErrorClass != string(plugin.ErrorAuth) {
		t.Fatalf("reported probe = %+v, want the original auth failure still reported", client.probes)
	}
	if len(client.loginChallenges) != 1 {
		t.Fatalf("login challenges reported = %d, want 1", len(client.loginChallenges))
	}
	ch := client.loginChallenges[0]
	if ch.PoolID != "pool-a" || ch.NodeID != "node-1" || ch.DeviceURL != rt.loginResp.DeviceURL || !ch.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("login challenge report = %+v, want it to carry the adapter's device URL and expiry", ch)
	}
}

func TestQualifyBoundsWedgedAdapter(t *testing.T) {
	prev := qualifyTimeout
	qualifyTimeout = 50 * time.Millisecond
	defer func() { qualifyTimeout = prev }()

	wedged := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	host := &fakeHost{
		runtimes:     map[string]*fakeRuntime{"cmd-wedged": wedged},
		qualifyBlock: map[string]bool{"cmd-wedged": true},
	}
	ag := New(Config{
		NodeID:   "node-1",
		Runtimes: []RuntimeSpec{{Name: "wedged", Command: "cmd-wedged", PoolID: "pool-a", Models: []string{"m1"}}},
	}, &fakeKernelClient{}, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})

	done := make(chan error, 1)
	go func() { done <- ag.Qualify(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Qualify of a wedged adapter returned nil, want a deadline failure")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Qualify did not return within the bound; a wedged adapter still blocks startup")
	}
	if !wedged.closed {
		t.Fatal("wedged runtime was not closed after the qualification timeout")
	}
}

// mutableClock lets a test advance domain.Clock time deterministically, unlike the
// immutable fixedClock, so background requalification backoff can be exercised
// without a real sleep.
type mutableClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *mutableClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// TestNodeRunStartsWithQualifiedSubset covers requirement 1: a node with two declared
// runtimes, one of which fails qualification (e.g. a vendor quota exhaustion), still
// starts: the failure is reported through ReportProbe as a failed probe for its pool
// (so the circuit opens with its retry time, same as a live probe failure today), and
// only the healthy runtime is in the live set a heartbeat reports or a lease can target
// (SPEC §4.3, §8.1, §8.3).
func TestNodeRunStartsWithQualifiedSubset(t *testing.T) {
	goodRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	badRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: false, Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "RESOURCE_EXHAUSTED"}}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"cmd-good": goodRT, "cmd-bad": badRT},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"cmd-good": {Passed: true},
			"cmd-bad":  {Passed: false, FailureReason: "vendor quota exhausted"},
		},
	}
	client := &fakeKernelClient{}
	ag := New(Config{
		NodeID: "node-1",
		Runtimes: []RuntimeSpec{
			{Name: "fake-good", Command: "cmd-good", PoolID: "pool-a"},
			{Name: "fake-bad", Command: "cmd-bad", PoolID: "pool-b"},
		},
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})

	// Qualify reports the failure (a caller logs it) but does not itself abort anything;
	// `teuet node run` only aborts when QualifiedRuntimes is empty, which it is not here.
	if err := ag.Qualify(t.Context()); err == nil {
		t.Fatal("Qualify of a mixed runtime set returned nil, want fake-bad's reported failure")
	}
	if got := ag.QualifiedRuntimes(); !reflect.DeepEqual(got, []string{"fake-good"}) {
		t.Fatalf("QualifiedRuntimes() = %v, want [fake-good]; the node should start on the healthy subset", got)
	}
	if !badRT.closed {
		t.Fatal("the failing runtime's adapter was not closed")
	}

	// The failing runtime's pool still opened its circuit from a reported failed probe,
	// carrying the vendor's quota error class, exactly as a later live probe failure would.
	if len(client.probes) != 2 {
		t.Fatalf("reported probes = %d, want 2", len(client.probes))
	}
	badProbe := client.probes[1]
	if badProbe.PoolID != "pool-b" || badProbe.OK || badProbe.ErrorClass != string(plugin.ErrorQuota) {
		t.Fatalf("unexpected bad probe report = %+v", badProbe)
	}

	// The node starts and heartbeats only the healthy runtime.
	if err := ag.(*agent).sendHeartbeat(t.Context()); err != nil {
		t.Fatalf("sendHeartbeat: %v", err)
	}
	if len(client.heartbeats) != 1 || !reflect.DeepEqual(client.heartbeats[0].Runtimes, []string{"fake-good"}) {
		t.Fatalf("heartbeat runtimes = %+v, want [fake-good]", client.heartbeats)
	}

	// A lease for the unqualified runtime is refused and returned to the queue rather
	// than ever starting badRT (SPEC §4.3, §8.3).
	client.pulls = []kernel.PullLeaseResult{{
		Leased: true,
		Run:    &domain.Run{ID: "run-bad", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake-bad", LeaseEpoch: 1},
	}}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce for unqualified runtime = (%v, %v)", worked, err)
	}
	if len(badRT.startReqs) != 0 {
		t.Fatal("unqualified runtime should never be started")
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunCancelled || client.receipts[0].ErrorClass != "" {
		t.Fatalf("receipt = %+v, want a refused lease returned to the queue", client.receipts)
	}
}

// TestFailedRuntimeRequalifiesAndRejoins covers requirement 2: a runtime that failed
// qualification is retried in the background once its scheduled retry time arrives, and
// once it qualifies it joins the live set a heartbeat reports and a lease can target
// again (SPEC §4.3, §8.1, §8.3). It uses a mutable fake clock to control when the
// background backoff has elapsed without a real sleep, and relies on fakeHost
// qualifying a retried adapter's second process unconditionally to model the vendor
// recovering (e.g. the quota window resetting).
func TestFailedRuntimeRequalifiesAndRejoins(t *testing.T) {
	goodRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	badRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: false, Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "RESOURCE_EXHAUSTED"}}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"cmd-good": goodRT, "cmd-bad": badRT},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"cmd-good": {Passed: true},
			"cmd-bad":  {Passed: false, FailureReason: "vendor quota exhausted"},
		},
	}
	client := &fakeKernelClient{}
	clock := &mutableClock{at: baseTime}
	ag := New(Config{
		NodeID: "node-1",
		Runtimes: []RuntimeSpec{
			{Name: "fake-good", Command: "cmd-good", PoolID: "pool-a"},
			{Name: "fake-bad", Command: "cmd-bad", PoolID: "pool-b", Models: []string{"family-a"}},
		},
	}, client, host, &fakeKeystore{}, nil, nil, nil, clock)

	if err := ag.Qualify(t.Context()); err == nil {
		t.Fatal("Qualify want a reported failure for fake-bad")
	}
	if got := ag.QualifiedRuntimes(); !reflect.DeepEqual(got, []string{"fake-good"}) {
		t.Fatalf("QualifiedRuntimes() after initial Qualify = %v, want [fake-good]", got)
	}

	a, ok := ag.(*agent)
	if !ok {
		t.Fatalf("Agent implementation = %T, want *agent", ag)
	}

	// Too soon: the failed runtime's backoff has not elapsed, so it is left alone.
	if err := a.requalifyFailed(t.Context()); err != nil {
		t.Fatalf("requalifyFailed before backoff elapsed: %v", err)
	}
	if got := ag.QualifiedRuntimes(); !reflect.DeepEqual(got, []string{"fake-good"}) {
		t.Fatalf("QualifiedRuntimes() before backoff elapsed = %v, want unchanged [fake-good]", got)
	}
	if len(badRT.startReqs) != 0 && len(host.extras) != 0 {
		t.Fatal("requalifyFailed started a retry before its backoff elapsed")
	}

	// Advance the clock past the default background backoff: the failed runtime is
	// retried and, since the vendor adapter is healthy again, rejoins the live set.
	clock.Advance(defaultRequalifyBackoff)
	if err := a.requalifyFailed(t.Context()); err != nil {
		t.Fatalf("requalifyFailed after backoff elapsed: %v", err)
	}
	got := ag.QualifiedRuntimes()
	if !reflect.DeepEqual(got, []string{"fake-bad", "fake-good"}) {
		t.Fatalf("QualifiedRuntimes() after requalifying = %v, want [fake-bad fake-good]", got)
	}
	if len(host.extras) != 1 {
		t.Fatalf("requalification started %d adapter processes, want 1", len(host.extras))
	}
	if len(host.qualifyReqs) != 3 || host.qualifyReqs[1].Model != "family-a" || host.qualifyReqs[2].Model != "family-a" {
		t.Fatal("qualification and requalification must both request family-a")
	}

	// The next heartbeat reports both runtimes live again, which is what makes fake-bad's
	// pool available for routing once more.
	if err := a.sendHeartbeat(t.Context()); err != nil {
		t.Fatalf("sendHeartbeat: %v", err)
	}
	last := client.heartbeats[len(client.heartbeats)-1]
	lastRuntimes := slices.Clone(last.Runtimes)
	slices.Sort(lastRuntimes)
	if !reflect.DeepEqual(lastRuntimes, []string{"fake-bad", "fake-good"}) {
		t.Fatalf("heartbeat runtimes = %v, want [fake-bad fake-good]", lastRuntimes)
	}

	// A lease for fake-bad is now actually attempted instead of being refused.
	client.pulls = []kernel.PullLeaseResult{{
		Leased:  true,
		Run:     &domain.Run{ID: "run-ok", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake-bad", LeaseEpoch: 1},
		RepoIDs: []domain.ID{"repo"},
		Brief:   "work",
	}}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce after rejoin = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome == domain.RunCancelled {
		t.Fatalf("receipt after rejoin = %+v, want the run actually attempted rather than refused", client.receipts)
	}
}

// retryAtClient answers every probe report with a pool circuit retry time.
type retryAtClient struct {
	*fakeKernelClient
	retryAt time.Time
}

func (c retryAtClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	snapshot, err := c.fakeKernelClient.ReportProbe(ctx, req)
	snapshot.RetryAt = &c.retryAt
	return snapshot, err
}

func TestQuotaRetryDoesNotWaitForDistantReset(t *testing.T) {
	for name, tc := range map[string]struct{ reset, wait time.Duration }{
		"distant reset is capped":  {reset: 72 * time.Hour, wait: maxRequalifyBackoff},
		"earlier reset is honored": {reset: 30 * time.Minute, wait: 30 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			rt := &fakeRuntime{probeResp: plugin.ProbeResponse{Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "usage limit"}}}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {FailureReason: "vendor quota exhausted"}},
			}
			clock := &mutableClock{at: baseTime}
			client := retryAtClient{&fakeKernelClient{}, baseTime.Add(tc.reset)}
			a := New(Config{NodeID: "node-1", Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-a"}}},
				client, host, &fakeKeystore{}, nil, nil, nil, clock).(*agent)
			if err := a.Qualify(t.Context()); err == nil {
				t.Fatal("Qualify succeeded, want a quota failure")
			}

			clock.Advance(tc.wait - time.Nanosecond)
			if err := a.requalifyFailed(t.Context()); err != nil || len(host.extras) != 0 {
				t.Fatalf("before %v: attempts = %d, err = %v, want none", tc.wait, len(host.extras), err)
			}
			clock.Advance(time.Nanosecond)
			if err := a.requalifyFailed(t.Context()); err != nil {
				t.Fatalf("requalifyFailed after %v: %v", tc.wait, err)
			}
			if got := a.QualifiedRuntimes(); !slices.Equal(got, []string{"fake"}) {
				t.Fatalf("QualifiedRuntimes() = %v, want [fake]", got)
			}
		})
	}
}

func TestRunOnceWorkerReviewerCoordinator(t *testing.T) {
	retryAt := baseTime.Add(5 * time.Minute)
	tests := []struct {
		name           string
		run            domain.Run
		brief          string
		events         []plugin.Event
		execErr        error
		wantResume     bool
		wantReadOnly   bool
		wantExtraWrite []string
		wantBranchGlob string
		wantOutcome    domain.RunOutcome
		wantErrClass   string
		wantRetryAt    *time.Time
		wantSession    string
		wantTokens     *int64
		wantCost       *float64
		baseRefs       map[domain.ID]string
		wantBaseRef    string
	}{
		{
			name: "worker start captures session, usage, common git dir, and changed paths",
			run: domain.Run{
				ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
				Runtime: "fake", Model: ptr("m-mid"), ModelTier: ptr("mid"), PoolID: "pool-1", LeaseEpoch: 3,
			},
			brief: "implement feature",
			events: []plugin.Event{
				{SessionID: "sess-123"},
				{Usage: &plugin.Usage{Tokens: ptr(int64(1500)), Cost: ptr(0.42), Basis: ptr(domain.BasisMeasured)}},
				{Exit: &plugin.ExitEvent{Code: 0}},
			},
			wantExtraWrite: []string{"/repo/.git"},
			wantBranchGlob: "fleet/d-1/run-1",
			wantOutcome:    domain.RunSucceeded,
			wantSession:    "sess-123",
			wantTokens:     ptr(int64(1500)),
			wantCost:       ptr(0.42),
		},
		{
			// M2: the worker worktree must branch off the dossier's resolved merge target
			// from the brief, not the primary checkout's current HEAD, or the delivery
			// cannot fast-forward onto it.
			name: "worker branches off the brief's resolved merge target, not primary HEAD",
			run: domain.Run{
				ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
				Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 3,
			},
			brief:          "Dossier: d-1\nRepo targets:\n- repo-1: (whole repository)\nMerge target repo-1: refs/heads/release\n",
			baseRefs:       map[domain.ID]string{"repo-1": "refs/heads/release"},
			events:         []plugin.Event{{Exit: &plugin.ExitEvent{Code: 0}}},
			wantExtraWrite: []string{"/repo/.git"},
			wantBranchGlob: "fleet/d-1/run-1",
			wantOutcome:    domain.RunSucceeded,
			wantBaseRef:    "refs/heads/release",
		},
		{
			name: "worker resume uses Resume with existing session id and omits missing usage (K7)",
			run: domain.Run{
				ID: "run-2", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
				Runtime: "fake", SessionID: "sess-existing", PoolID: "pool-1", LeaseEpoch: 4,
			},
			brief:          "continue",
			events:         []plugin.Event{{Exit: &plugin.ExitEvent{Code: 0}}},
			wantResume:     true,
			wantExtraWrite: []string{"/repo/.git"},
			wantBranchGlob: "fleet/d-1/run-1",
			wantOutcome:    domain.RunSucceeded,
			wantSession:    "sess-existing",
		},
		{
			name: "worker quota error carries error class and retry_at",
			run: domain.Run{
				ID: "run-3", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
				Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 5,
			},
			brief: "work",
			events: []plugin.Event{
				{Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "usage limit, try again at later", RetryAt: &retryAt}},
			},
			wantExtraWrite: []string{"/repo/.git"},
			wantBranchGlob: "fleet/d-1/run-1",
			wantOutcome:    domain.RunFailed,
			wantErrClass:   "quota",
			wantRetryAt:    &retryAt,
		},
		{
			name: "reviewer runs in read-only sandbox without extra writable git dir",
			run: domain.Run{
				ID: "run-rev", DossierID: ptr(domain.ID("d-1")), Role: domain.RunReviewer,
				Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 6,
			},
			brief:        "review diff",
			events:       []plugin.Event{{SessionID: "rev-1"}, {Exit: &plugin.ExitEvent{Code: 0}}},
			wantReadOnly: true,
			wantOutcome:  domain.RunSucceeded,
			wantSession:  "rev-1",
		},
		{
			name: "coordinator never resumes a previous session even if SessionID is set",
			run: domain.Run{
				ID: "run-l2", Role: domain.RunCoordinator,
				Runtime: "fake", SessionID: "stale-coord-session", PoolID: "pool-1", LeaseEpoch: 7,
			},
			brief: `{"Triggered":[{"Dossier":{"ID":"d-1","Rev":8}},{"Dossier":{"ID":"d-2","Rev":9}}]}`,
			events: []plugin.Event{
				{SessionID: "fresh-l2"},
				{Output: `[{"dossier_id":"d-1","base_rev":8,"decision":"patch","brief":"Try a smaller patch"},{"dossier_id":"d-2","base_rev":9,"decision":"stop"}]`},
				{Exit: &plugin.ExitEvent{Code: 0}},
			},
			wantReadOnly: true,
			wantResume:   false,
			wantOutcome:  domain.RunSucceeded,
			wantSession:  "fresh-l2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{
				probeResp: plugin.ProbeResponse{OK: true},
				startHandler: func(_ context.Context, _ plugin.StartRequest, onEvent func(plugin.Event) error) error {
					for _, ev := range tc.events {
						if err := onEvent(ev); err != nil {
							return err
						}
					}
					return tc.execErr
				},
			}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
			}
			client := &fakeKernelClient{
				pulls: []kernel.PullLeaseResult{{
					Leased:     true,
					Run:        &tc.run,
					Brief:      tc.brief,
					BaseRefs:   tc.baseRefs,
					PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
				}},
			}
			ks := &fakeKeystore{}
			wt := &fakeWorktrees{
				result:       Worktree{Path: "/wt/d-1/run-1", CommonGitDir: "/repo/.git", Branch: "fleet/d-1/run-1"},
				changedPaths: []string{"a.go", "b.go"},
			}
			repoRoot, casRoot := "/repo", ""
			if tc.run.Role == domain.RunReviewer {
				repoRoot, casRoot, tc.wantBaseRef = reviewCheckoutFixture(t, &client.pulls[0])
				wt.result = Worktree{Path: repoRoot, CommonGitDir: filepath.Join(repoRoot, ".git")}
			}
			ag := New(Config{
				NodeID:    "node-1",
				Runtimes:  []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
				RepoRoots: map[domain.ID]string{"repo-1": repoRoot},
				CASRoot:   casRoot,
			}, client, host, ks, wt, nil, nil, fixedClock{baseTime})

			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			worked, err := ag.RunOnce(t.Context())
			if !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			var gotReq plugin.StartRequest
			if tc.wantResume {
				if len(rt.resumeReqs) != 1 || len(rt.startReqs) != 0 {
					t.Fatalf("expected Resume, got start=%d resume=%d", len(rt.startReqs), len(rt.resumeReqs))
				}
				gotReq = rt.resumeReqs[0]
			} else {
				if len(rt.startReqs) != 1 || len(rt.resumeReqs) != 0 {
					t.Fatalf("expected Start, got start=%d resume=%d", len(rt.startReqs), len(rt.resumeReqs))
				}
				gotReq = rt.startReqs[0]
			}
			if gotReq.Sandbox.Network {
				t.Fatal("worker/reviewer/coordinator sandbox network must be false")
			}
			if tc.run.Role == domain.RunCoordinator {
				if len(client.decisions) != 2 || client.decisions[0].RunID != tc.run.ID ||
					client.decisions[0].LeaseEpoch != tc.run.LeaseEpoch || client.decisions[0].Decision.BaseRev != 8 ||
					client.decisions[1].Decision.DossierID != "d-2" {
					t.Fatalf("coordinator decisions = %+v", client.decisions)
				}
			}
			if len(gotReq.Sandbox.ExtraWritable) == 0 || gotReq.Sandbox.ExtraWritable[0] != gotReq.Env["TMPDIR"] || !slices.Equal(gotReq.Sandbox.ExtraWritable[1:], tc.wantExtraWrite) {
				t.Fatalf("ExtraWritable = %v, want %v", gotReq.Sandbox.ExtraWritable, tc.wantExtraWrite)
			}
			if gotReq.Env["GIT_TERMINAL_PROMPT"] != "0" || gotReq.Env["TEUET_RUN_ID"] != string(tc.run.ID) {
				t.Fatalf("unexpected env = %v", gotReq.Env)
			}
			if tc.run.Role == domain.RunCoordinator && len(wt.prepared) != 0 {
				t.Fatalf("coordinator opened a repository workspace: %+v", wt.prepared)
			}
			if tc.run.Role != domain.RunCoordinator && (len(wt.prepared) != 1 || wt.prepared[0].readOnly != tc.wantReadOnly) {
				t.Fatalf("worktree prepare = %+v, want readOnly=%v", wt.prepared, tc.wantReadOnly)
			}
			if tc.run.Role != domain.RunCoordinator && wt.prepared[0].baseRef != tc.wantBaseRef {
				t.Fatalf("worktree prepare baseRef = %q, want %q", wt.prepared[0].baseRef, tc.wantBaseRef)
			}
			lastScope := ks.minted[len(ks.minted)-1]
			if lastScope.BranchGlob != tc.wantBranchGlob {
				t.Fatalf("minted scope = %+v, want BranchGlob=%q", lastScope, tc.wantBranchGlob)
			}

			if len(client.receipts) != 1 {
				t.Fatalf("receipts = %d, want 1", len(client.receipts))
			}
			rcpt := client.receipts[0]
			if rcpt.Outcome != tc.wantOutcome || rcpt.ErrorClass != tc.wantErrClass || rcpt.SessionID != tc.wantSession {
				t.Fatalf("receipt = %+v", rcpt)
			}
			if !reflect.DeepEqual(rcpt.RetryAt, tc.wantRetryAt) || !reflect.DeepEqual(rcpt.Tokens, tc.wantTokens) || !reflect.DeepEqual(rcpt.Cost, tc.wantCost) {
				t.Fatalf("receipt usage/retry = %+v", rcpt)
			}
			if !tc.wantReadOnly && !reflect.DeepEqual(rcpt.ChangedPaths, []string{"a.go", "b.go"}) {
				t.Fatalf("ChangedPaths = %v", rcpt.ChangedPaths)
			}
			if tc.wantReadOnly && len(rcpt.ChangedPaths) != 0 {
				t.Fatalf("readOnly run should not submit ChangedPaths: %v", rcpt.ChangedPaths)
			}
		})
	}
}

func TestRunOnceVerifierAndMerge(t *testing.T) {
	deliverySHA := domain.Hash(strings.Repeat("a", 64))
	evSHA := domain.Hash(strings.Repeat("b", 64))
	verifyBrief, err := json.Marshal(verifyBriefPayload{
		DeliverySHA256: deliverySHA,
		Worktree:       "/wt/verify",
		Checks: []domain.Check{
			{ID: "chk-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{
			Leased: true,
			Run: &domain.Run{
				ID: "run-v1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunVerifier,
				LeaseEpoch: 2, IntentRev: 1,
			},
			Brief: string(verifyBrief),
		}},
	}
	ver := &fakeVerifier{
		results: map[domain.ID]plugin.VerifyResult{
			"chk-1": {
				Result: domain.VerificationPass,
				Evidence: []domain.Artifact{{
					SHA256: evSHA, Type: domain.ArtifactAcceptanceReceipt, SchemaVer: 1,
					CASRef: "cas:sha256:" + string(evSHA), Size: 42, RetentionClass: "evidence", SecretScan: domain.ScanClean,
				}},
			},
		},
	}
	ag := New(Config{NodeID: "node-1"}, client, nil, nil, nil, nil, ver, fixedClock{baseTime})
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("verifier RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded || len(client.receipts[0].Probes) != 1 {
		t.Fatalf("verifier receipt = %+v", client.receipts)
	}
	if p := client.receipts[0].Probes[0]; p.CheckID != "chk-1" || p.EvidenceSHA256 != evSHA || p.Result != domain.VerificationPass {
		t.Fatalf("probe evidence = %+v", p)
	}

	// Merge run: committed, then outcome_unknown.
	for _, tc := range []struct {
		name           string
		res            merge.RunResult
		err            error
		repoID         domain.ID
		wantOutcome    domain.RunOutcome
		wantErrorClass string
	}{
		{
			name:        "committed",
			res:         merge.RunResult{PublishedOID: "abc123", State: domain.SideEffectCommitted},
			wantOutcome: domain.RunSucceeded,
		},
		{
			name:        "outcome unknown suspends run",
			res:         merge.RunResult{State: domain.SideEffectOutcomeUnknown},
			wantOutcome: domain.RunOutcomeUnknown,
		},
		{
			name:        "no commit is failure",
			wantOutcome: domain.RunFailed,
		},
		{
			name:        "missing repository mapping cannot use another repository",
			repoID:      "missing",
			wantOutcome: domain.RunFailed,
		},
		{
			// F2: a Git invocation that fails for a reason other than a content conflict
			// (e.g. an older Git missing `merge-tree --write-tree`) is a node/host problem,
			// not a rejected candidate.
			name:           "git environment failure is classified as environment, not failure",
			err:            fmt.Errorf("merge candidate onto refs/heads/main: %w: unknown rev --write-tree", merge.ErrEnvironment),
			wantOutcome:    domain.RunFailed,
			wantErrorClass: string(plugin.ErrorEnvironment),
		},
		{
			name:           "a genuine merge failure is classified as failure",
			err:            fmt.Errorf("merge: push refs/heads/main: %w", merge.ErrPushRejected),
			wantOutcome:    domain.RunFailed,
			wantErrorClass: string(plugin.ErrorFailure),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoID := tc.repoID
			if repoID == "" {
				repoID = "repo-1"
			}
			batchJSON, err := json.Marshal(merge.Batch{
				RepoID:    repoID,
				TargetRef: "refs/heads/main",
				Candidates: []merge.Candidate{{
					DossierID: "d-1", IntentRev: 1, RunID: "run-w1", Branch: "fleet/d-1/run-w1", TargetRef: "refs/heads/main",
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			mClient := &fakeKernelClient{
				pulls: []kernel.PullLeaseResult{{
					Leased:     true,
					Run:        &domain.Run{ID: "run-m1", Role: domain.RunMerge, PoolID: "pool-merge", LeaseEpoch: 9},
					LeaseNonce: "lease-nonce",
					Brief:      string(batchJSON),
				}},
			}
			ks := &fakeKeystore{}
			runner := &fakeMergeRunner{res: tc.res, err: tc.err}
			mAgent := New(Config{
				NodeID:    "node-1",
				RepoRoots: map[domain.ID]string{"repo-1": "/repo/one"},
			}, mClient, nil, ks, nil, runner, nil, fixedClock{baseTime})
			worked, err := mAgent.RunOnce(t.Context())
			if !worked || err != nil {
				t.Fatalf("merge RunOnce = (%v, %v)", worked, err)
			}
			if len(mClient.receipts) != 1 || mClient.receipts[0].Outcome != tc.wantOutcome {
				t.Fatalf("merge receipt = %+v, want outcome %s", mClient.receipts, tc.wantOutcome)
			}
			if tc.wantErrorClass != "" && mClient.receipts[0].ErrorClass != tc.wantErrorClass {
				t.Fatalf("merge receipt ErrorClass = %q, want %q", mClient.receipts[0].ErrorClass, tc.wantErrorClass)
			}
			if tc.repoID != "" {
				if runner.repoRoot != "" || len(ks.minted) != 0 {
					t.Fatal("merge ran without its declared repository")
				}
				return
			}
			if runner.repoRoot != "/repo/one" || runner.mergeRunID != "run-m1" || runner.leaseEpoch != 9 ||
				runner.repoID != "repo-1" || runner.candidate.DossierID != "d-1" || runner.candidate.TargetRef != "refs/heads/main" {
				t.Fatalf("merge runner invocation = %+v", runner)
			}
			if runner.leaseNonce != "lease-nonce" {
				t.Fatal("merge runner did not receive the lease nonce")
			}
			if len(ks.minted) != 0 {
				t.Fatalf("a merge run needs no credential, minted %+v", ks.minted)
			}
		})
	}
}

func TestAgentRunHeartbeatAndProbeLoop(t *testing.T) {
	inFlight := make(chan struct{})
	release := make(chan struct{})
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, onEvent func(plugin.Event) error) error {
			close(inFlight)
			<-release
			return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{
			Leased:  true,
			Run:     &domain.Run{ID: "run-hb", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 5},
			RepoIDs: []domain.ID{"repo"},
			Brief:   "work",
		}},
	}
	ag := New(Config{
		NodeID:            "node-hb",
		HeartbeatInterval: 15 * time.Millisecond,
		ProbeInterval:     25 * time.Millisecond,
		PollInterval:      15 * time.Millisecond,
		Runtimes:          []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
	}, client, host, nil, nil, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()

	<-inFlight
	// Wait until at least one heartbeat carries the active lease.
	deadline := time.After(2 * time.Second)
	sawActiveLease := false
	for !sawActiveLease {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for heartbeat carrying active lease")
		case <-time.After(10 * time.Millisecond):
			client.mu.Lock()
			for _, hb := range client.heartbeats {
				for _, lease := range hb.Leases {
					if lease.RunID == "run-hb" && lease.LeaseEpoch == 5 {
						sawActiveLease = true
					}
				}
			}
			client.mu.Unlock()
		}
	}
	close(release)

	// Wait until receipt is submitted and at least one periodic probe ran beyond qualification.
	deadline = time.After(2 * time.Second)
	for {
		client.mu.Lock()
		gotReceipt := len(client.receipts) == 1
		gotProbe := len(client.probes) >= 2
		client.mu.Unlock()
		if gotReceipt && gotProbe {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for receipt and periodic probe")
		case <-time.After(10 * time.Millisecond):
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if !rt.closed {
		t.Fatal("Run shutdown did not close runtime handle")
	}
}

// #5: `node run --once` must poll for a run instead of giving up after a single
// PullLease that finds the queue momentarily empty.
func TestRunUntilLeasedPollsBeforeALeaseAppears(t *testing.T) {
	evSHA := domain.Hash(fmt.Sprintf("%064x", 7))
	verifyBrief, err := json.Marshal(verifyBriefPayload{
		DeliverySHA256: evSHA,
		Worktree:       "/wt/verify",
		Checks:         []domain.Check{{ID: "chk-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{
			{Leased: false},
			{Leased: false},
			{
				Leased: true,
				Run:    &domain.Run{ID: "run-v1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunVerifier, LeaseEpoch: 2, IntentRev: 1},
				Brief:  string(verifyBrief),
			},
		},
	}
	ver := &fakeVerifier{results: map[domain.ID]plugin.VerifyResult{
		"chk-1": {Result: domain.VerificationPass, Evidence: []domain.Artifact{{
			SHA256: evSHA, Type: domain.ArtifactAcceptanceReceipt, SchemaVer: 1,
			CASRef: "cas:sha256:" + string(evSHA), Size: 42, RetentionClass: "evidence", SecretScan: domain.ScanClean,
		}}},
	}}
	ag := New(Config{NodeID: "node-1", PollInterval: 5 * time.Millisecond}, client, nil, nil, nil, nil, ver, fixedClock{baseTime})

	worked, err := ag.RunUntilLeased(t.Context(), time.Second, nil)
	if err != nil || !worked {
		t.Fatalf("RunUntilLeased = (%v, %v), want (true, nil)", worked, err)
	}
	if len(client.pulls) != 0 {
		t.Fatalf("pulls remaining = %d, want all three consumed by polling", len(client.pulls))
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v", client.receipts)
	}
}

// #5: a bounded wait with nothing ever queued must report no-op, not hang or error.
func TestRunUntilLeasedReportsNoRunWithinBound(t *testing.T) {
	client := &fakeKernelClient{}
	ag := New(Config{NodeID: "node-1", PollInterval: 5 * time.Millisecond}, client, nil, nil, nil, nil, nil, fixedClock{baseTime})

	worked, err := ag.RunUntilLeased(t.Context(), 30*time.Millisecond, nil)
	if err != nil || worked {
		t.Fatalf("RunUntilLeased = (%v, %v), want (false, nil)", worked, err)
	}
}

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func testRepository(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	testGit(t, repo, "init", "-b", "main")
	testGit(t, repo, "commit", "--allow-empty", "-m", "initial")
	return repo
}

type testIDs struct{ next int }

func (ids *testIDs) NewID() domain.ID {
	ids.next++
	return domain.ID(fmt.Sprintf("id-%d", ids.next))
}

func TestWorkerDeliveryReceipt(t *testing.T) {
	repo := testRepository(t)
	casRoot := t.TempDir()
	baseOID := testGit(t, repo, "rev-parse", "HEAD")
	var wantOID string
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if req.Env["TEUET_TEST_CREDENTIAL"] != "test-fixture" {
				t.Fatal("worker did not receive scoped credentials")
			}
			if err := os.WriteFile(filepath.Join(req.CWD, "delivery.txt"), []byte("fixture\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			testGit(t, req.CWD, "add", "delivery.txt")
			testGit(t, req.CWD, "commit", "-m", "worker")
			wantOID = testGit(t, req.CWD, "rev-parse", "HEAD")
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{ID: "worker", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: 3}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, PathClaims: []domain.PathClaim{{RepoID: "repo"}},
	}}}
	keystore := broker.NewLocalKeystore(&testIDs{})
	clock := fixedClock{baseTime}
	if err := broker.SetKeystoreClock(keystore, clock); err != nil {
		t.Fatal(err)
	}
	if err := broker.InstallPool(keystore, "pool", "TEUET_TEST_CREDENTIAL", "test-fixture"); err != nil {
		t.Fatal(err)
	}
	ag := New(Config{
		NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}},
	}, client, host, keystore, NewGitWorktreeManager(t.TempDir()), nil, nil, clock)

	if err := ag.Qualify(t.Context()); err != nil || len(client.probes) != 1 || !client.probes[0].OK {
		t.Fatalf("qualified probe = %+v, %v", client.probes, err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
		t.Fatalf("worked=%v, receipts=%+v, err=%v", worked, client.receipts, err)
	}
	receipt := client.receipts[0]
	if receipt.RunID != run.ID || receipt.LeaseEpoch != run.LeaseEpoch || receipt.Outcome != domain.RunSucceeded ||
		receipt.DeliverySHA256 == nil || len(receipt.Artifacts) != 2 {
		t.Fatalf("worker receipt = %+v", receipt)
	}
	if receipt.PatchIdentity == "" || receipt.PatchIdentity != merge.PatchIdentity(t.Context(), repo, baseOID, wantOID) {
		t.Fatalf("worker receipt lacks the full file transition proof: %+v", receipt)
	}
	art := receipt.Artifacts[0]
	body, err := os.ReadFile(filepath.Join(casRoot, string(art.SHA256)))
	if err != nil {
		t.Fatal(err)
	}
	if wantOID == baseOID || string(body) != "commit\x001\x00"+wantOID+"\n" {
		t.Fatalf("delivery contained %q, want worker commit %s", body, wantOID)
	}
	if hash := domain.Hash(fmt.Sprintf("%x", sha256.Sum256(body))); *receipt.DeliverySHA256 != hash || art.SHA256 != hash {
		t.Fatalf("delivery receipt = %+v, expected CAS hash %s", receipt, hash)
	}
	scan, err := observer.NewGit(casRoot).Scan(t.Context(), domain.Repository{ID: "repo", Root: repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, commit := range scan.Commits {
		if commit.OID == wantOID && commit.Artifact == art {
			return
		}
	}
	t.Fatalf("observer did not reuse the receipt artifact %+v", art)
}

// TestWorkerRunWithNoNewCommitFails covers P0-3: a worker runtime that exits 0 without
// advancing HEAD must not be reported as a delivered success pinned to the pre-existing
// commit (SPEC §4.5), matching the HEAD before/after check QualifyRuntime already uses.
func TestWorkerRunWithNoNewCommitFails(t *testing.T) {
	repo := testRepository(t)
	casRoot := t.TempDir()
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			// Exits cleanly without touching HEAD: no commit, no file write.
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{ID: "worker", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: 3}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, PathClaims: []domain.PathClaim{{RepoID: "repo"}},
	}}}
	keystore := broker.NewLocalKeystore(&testIDs{})
	clock := fixedClock{baseTime}
	if err := broker.SetKeystoreClock(keystore, clock); err != nil {
		t.Fatal(err)
	}
	ag := New(Config{
		NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}},
	}, client, host, keystore, NewGitWorktreeManager(t.TempDir()), nil, nil, clock)

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
		t.Fatalf("worked=%v, receipts=%+v, err=%v", worked, client.receipts, err)
	}
	receipt := client.receipts[0]
	if receipt.Outcome != domain.RunFailed {
		t.Fatalf("Outcome = %v, want RunFailed for a worker run with no new commit (receipt=%+v)", receipt.Outcome, receipt)
	}
	if receipt.ErrorClass != string(plugin.ErrorFailure) {
		t.Fatalf("ErrorClass = %q, want %q", receipt.ErrorClass, plugin.ErrorFailure)
	}
	if receipt.DeliverySHA256 != nil || len(receipt.Artifacts) != 0 {
		t.Fatalf("expected no delivery artifact for a non-delivering run, got %+v", receipt)
	}
}

func TestRunWithoutCommitReportsTheReason(t *testing.T) {
	runNoCommit := func(t *testing.T, output string) kernel.RunReceipt {
		t.Helper()
		repo := testRepository(t)
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				if output != "" {
					if err := emit(plugin.Event{Output: output}); err != nil {
						return err
					}
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: "worker", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: 1}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true, Run: &run, PathClaims: []domain.PathClaim{{RepoID: "repo"}},
		}}}
		keystore := broker.NewLocalKeystore(&testIDs{})
		clock := fixedClock{baseTime}
		if err := broker.SetKeystoreClock(keystore, clock); err != nil {
			t.Fatal(err)
		}
		ag := New(Config{
			NodeID: "node", CASRoot: t.TempDir(), RepoRoots: map[domain.ID]string{"repo": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}},
		}, client, host, keystore, NewGitWorktreeManager(t.TempDir()), nil, nil, clock)
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatalf("Qualify: %v", err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
			t.Fatalf("worked=%v, receipts=%+v, err=%v", worked, client.receipts, err)
		}
		return client.receipts[0]
	}

	t.Run("answer", func(t *testing.T) {
		reason := "alice and bob cannot both own the schema migration"
		receipt := runNoCommit(t, reason)
		if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) {
			t.Fatalf("unexpected outcome/class: %+v", receipt)
		}
		want := noCommitMessage + ": " + reason
		if receipt.ErrorMessage != want {
			t.Fatalf("ErrorMessage = %q, want %q", receipt.ErrorMessage, want)
		}
	})

	t.Run("long answer", func(t *testing.T) {
		// Place a multi-byte rune across the 1500-byte tail cut so the boundary check is exercised.
		prefix := "HEAD-ONLY " + strings.Repeat("a", 200)
		tail := strings.Repeat("é", 750) + " tail-reason"
		receipt := runNoCommit(t, prefix+tail)
		if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) {
			t.Fatalf("unexpected outcome/class: %+v", receipt)
		}
		sep := noCommitMessage + ": "
		if !strings.HasPrefix(receipt.ErrorMessage, sep) {
			t.Fatalf("ErrorMessage missing prefix %q: %q", sep, receipt.ErrorMessage)
		}
		gotTail := strings.TrimPrefix(receipt.ErrorMessage, sep)
		if len(gotTail) > domain.MaxErrorDetailBytes {
			t.Fatalf("appended answer length = %d, want <= %d", len(gotTail), domain.MaxErrorDetailBytes)
		}
		if !utf8.ValidString(gotTail) {
			t.Fatalf("appended answer is not valid UTF-8: %q", gotTail)
		}
		if strings.Contains(gotTail, "HEAD-ONLY") || !strings.HasSuffix(gotTail, "tail-reason") {
			t.Fatalf("expected last %d bytes of answer, got %q", domain.MaxErrorDetailBytes, gotTail)
		}
	})

	t.Run("no answer", func(t *testing.T) {
		for _, empty := range []string{"", "   \n\t  "} {
			receipt := runNoCommit(t, empty)
			if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) {
				t.Fatalf("unexpected outcome/class: %+v", receipt)
			}
			if receipt.ErrorMessage != noCommitMessage {
				t.Fatalf("ErrorMessage = %q, want %q", receipt.ErrorMessage, noCommitMessage)
			}
		}
	})
}

func TestVerifierChecksTheDeliveredCommit(t *testing.T) {
	repo := testRepository(t)
	casRoot := t.TempDir()
	wm := NewGitWorktreeManager(t.TempDir())
	wt, err := wm.Prepare(t.Context(), repo, "dossier", "worker", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "delivered.txt"), []byte("new content"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, wt.Path, "add", "delivered.txt")
	testGit(t, wt.Path, "commit", "-m", "deliver file")
	if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	delivered, err := plugin.PutCommit(casRoot, testGit(t, wt.Path, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	brief, err := json.Marshal(map[string]any{
		"delivery_sha256": delivered.SHA256, "commit_sha256": delivered.SHA256, "repo_id": "repo",
		"checks": []domain.Check{{ID: "file-exists", Kind: domain.CheckProbe, Spec: "test -f delivered.txt", Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: "verifier", Role: domain.RunVerifier, DossierID: ptr(domain.ID("dossier")), IntentRev: 1, LeaseEpoch: 1}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: string(brief)}}}
	agent := New(Config{NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo}},
		client, nil, nil, wm, nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime})
	if worked, err := agent.RunOnce(t.Context()); !worked || err != nil {
		t.Fatalf("verifier RunOnce = (%t, %v)", worked, err)
	}
	if len(client.receipts) != 1 || len(client.receipts[0].Probes) != 1 ||
		client.receipts[0].Probes[0].Result != domain.VerificationPass {
		t.Fatalf("probe did not see the delivered commit: %+v", client.receipts)
	}
}

// M2: the worker worktree must base on the dossier's resolved merge target ref, not the
// primary checkout's current HEAD, when the two have diverged.
func TestGitWorktreeManagerBasesOnGivenRefNotPrimaryHEAD(t *testing.T) {
	repo := testRepository(t)
	mainOID := testGit(t, repo, "rev-parse", "main")
	testGit(t, repo, "checkout", "-b", "wip")
	testGit(t, repo, "commit", "--allow-empty", "-m", "wip work")
	headOID := testGit(t, repo, "rev-parse", "HEAD")
	if headOID == mainOID {
		t.Fatal("setup: HEAD and main must diverge")
	}

	wm := NewGitWorktreeManager(t.TempDir())
	wt, err := wm.Prepare(t.Context(), repo, "dos-1", "run-1", false, "refs/heads/main")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := testGit(t, wt.Path, "merge-base", "HEAD", mainOID); got != mainOID {
		t.Fatalf("worktree based on %s (via HEAD merge-base), want based on main %s", got, mainOID)
	}
	if got := testGit(t, wt.Path, "rev-parse", "HEAD^{commit}"); got != mainOID {
		t.Fatalf("worktree HEAD = %s, want main's tip %s (not primary checkout's HEAD %s)", got, mainOID, headOID)
	}
}

func TestGitWorktreeManagerAndLocalMergeGit(t *testing.T) {
	repo := testRepository(t)

	baseDir := t.TempDir()
	wm := NewGitWorktreeManager(baseDir)

	wt, err := wm.Prepare(t.Context(), repo, "dos-1", "run-1", false, "")
	if err != nil {
		t.Fatalf("Prepare worker worktree: %v", err)
	}
	if wt.Branch != "fleet/dos-1/run-1" {
		t.Fatalf("branch = %q, want fleet/dos-1/run-1", wt.Branch)
	}
	wantCommon := filepath.Join(wt.Path, ".git")
	if wt.CommonGitDir != wantCommon {
		t.Fatalf("CommonGitDir = %q, want %q", wt.CommonGitDir, wantCommon)
	}

	// Commit one file and leave another modified/untracked, then verify ChangedPaths.
	if err := os.WriteFile(filepath.Join(wt.Path, "committed.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, wt.Path, "add", "committed.txt")
	testGit(t, wt.Path, "commit", "-m", "worker change")
	commitOID := testGit(t, wt.Path, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(wt.Path, "untracked.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "design -> notes.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := wm.ChangedPaths(t.Context(), wt.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changed, []string{"committed.txt", "design -> notes.txt", "untracked.txt"}) {
		t.Fatalf("ChangedPaths = %v", changed)
	}

	// Read-only worktree is detached.
	roWT, err := wm.Prepare(t.Context(), repo, "dos-1", "run-rev", true, "")
	if err != nil {
		t.Fatalf("Prepare read-only worktree: %v", err)
	}
	if roWT.Branch != "" {
		t.Fatalf("read-only branch = %q, want empty", roWT.Branch)
	}

	// Exercise NewLocalGit fast-forward publish and QueryOpID.
	if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	mg := NewLocalGit(nil)
	baseOID, err := mg.FetchRef(t.Context(), repo, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	tempRef, err := mg.CreateTempRef(t.Context(), repo, baseOID)
	if err != nil {
		t.Fatal(err)
	}
	defer mg.DeleteTempRef(t.Context(), repo, tempRef)

	newOID, err := mg.ApplyCandidate(t.Context(), repo, tempRef, merge.Candidate{
		DossierID: "dos-1", IntentRev: 1, RunID: "run-1", Branch: wt.Branch, CommitOID: commitOID, TargetRef: "refs/heads/main",
	})
	if err != nil || newOID != commitOID {
		t.Fatalf("ApplyCandidate = (%q, %v), want %q", newOID, err, commitOID)
	}
	if err := mg.VerifyTempRef(t.Context(), repo, tempRef, baseOID, merge.Candidate{CommitOID: commitOID}); err != nil {
		t.Fatal(err)
	}
	opID := domain.SideEffectOpID("dos-1", 1, domain.ActionMerge, "refs/heads/main")
	committed, known, _, err := mg.QueryOpID(t.Context(), repo, "refs/heads/main", opID)
	if err != nil || !known || committed {
		t.Fatalf("pre-push QueryOpID = (%v, %v, %v)", committed, known, err)
	}
	if _, err := merge.RunGit(t.Context(), repo, "update-ref", "refs/heads/main", commitOID, baseOID); err == nil {
		t.Fatal("uncredentialed Git command moved the protected branch")
	}
	if _, err := merge.RunGit(t.Context(), repo, "update-ref", merge.OperationRef(opID), commitOID); err == nil {
		t.Fatal("uncredentialed Git command forged an operation marker")
	}
	expired := errors.New("lease expired while Git held the refs")
	err = merge.UpdateProtectedRef(t.Context(), repo, "refs/heads/main", baseOID, commitOID, opID, nil, func() error { return expired })
	if !errors.Is(err, expired) || testGit(t, repo, "rev-parse", "refs/heads/main") != baseOID {
		t.Fatalf("prepared ref transaction committed after denial: %v", err)
	}
	if err := merge.UpdateProtectedRef(t.Context(), repo, "refs/heads/main", baseOID, commitOID, opID, nil, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	committed, known, gotOID, err := mg.QueryOpID(t.Context(), repo, "refs/heads/main", opID)
	if err != nil || !known || !committed || gotOID != commitOID {
		t.Fatalf("post-push QueryOpID = (%v, %v, %q, %v)", committed, known, gotOID, err)
	}

	// The idempotency marker and branch update must commit together. Reusing
	// an operation ID must leave both refs unchanged.
	testGit(t, wt.Path, "commit", "--allow-empty", "-m", "later work")
	if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	laterOID := testGit(t, wt.Path, "rev-parse", "HEAD")
	err = merge.UpdateProtectedRef(t.Context(), repo, "refs/heads/main", commitOID, laterOID, opID, nil, func() error { return nil })
	if err == nil || testGit(t, repo, "rev-parse", "refs/heads/main") != commitOID {
		t.Fatalf("duplicate operation changed the protected ref or succeeded: %v", err)
	}
	committed, known, gotOID, err = mg.QueryOpID(t.Context(), repo, "refs/heads/main", opID)
	if err != nil || !known || !committed || gotOID != commitOID {
		t.Fatalf("duplicate operation changed the original marker: (%v, %v, %q, %v)", committed, known, gotOID, err)
	}
}

func TestLocalMergeTemporaryRefsAreUniqueAcrossClients(t *testing.T) {
	repo := testRepository(t)
	oid := testGit(t, repo, "rev-parse", "HEAD")
	first, err := NewLocalGit(nil).CreateTempRef(t.Context(), repo, oid)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewLocalGit(nil).CreateTempRef(t.Context(), repo, oid)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("independent merge clients selected the same temporary ref %s", first)
	}
}

// TestEndedAdapterIsReplaced covers an adapter whose process ended with a cancelled run: the next
// run gets a new process, which is kept for the runs after it.
func TestEndedAdapterIsReplaced(t *testing.T) {
	old := &fakeRuntime{}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": old}, started: map[string]bool{"cmd": true}}
	ag := &agent{host: host, runtimes: map[string]plugin.Runtime{"fake": old}}
	acquire := func(kept plugin.Runtime) plugin.Runtime {
		t.Helper()
		rt, release, err := ag.acquireAdapter(t.Context(), "fake", kept, RuntimeSpec{Name: "fake", Command: "cmd"})
		if err != nil {
			t.Fatal(err)
		}
		release()
		return rt
	}
	if acquire(old) != old {
		t.Fatal("a live adapter was not reused")
	}
	_ = old.Close()
	fresh := acquire(old)
	if fresh == old || fresh.(*fakeRuntime).Closed() || ag.runtimes["fake"] != fresh {
		t.Fatal("the ended adapter was not replaced")
	}
	if acquire(fresh) != fresh || len(host.extras) != 1 {
		t.Fatalf("%d processes started, want 1 that is kept", len(host.extras))
	}
}

func TestFenceAdapter(t *testing.T) {
	opID := domain.SideEffectOpID("d-1", 1, domain.ActionMerge, "refs/heads/main")
	client := &fakeKernelClient{
		checkResult: kernel.CheckSideEffectResult{
			Allowed:    false,
			SideEffect: domain.SideEffect{OpID: opID, State: domain.SideEffectCommitted},
			Reason:     "stale_lease_epoch",
		},
	}
	fence := NewFence(client)
	ctx := WithLeaseNonce(t.Context(), "lease-nonce")
	res, err := fence.Check(ctx, merge.FenceCheckRequest{
		OpID: opID, DossierID: "d-1", RunID: "r-1", LeaseEpoch: 2, IntentRev: 1,
		Action: domain.ActionMerge, Target: "refs/heads/main",
	})
	if err != nil || res.Allowed || res.State != domain.SideEffectFenceRejected || res.Reason != "stale_lease_epoch" {
		t.Fatalf("fence Check = (%+v, %v)", res, err)
	}
	if len(client.checkRequests) != 1 || client.checkRequests[0].LeaseNonce != "lease-nonce" {
		t.Fatal("CheckSideEffect omitted the lease nonce")
	}
	if err := fence.RecordOutcome(ctx, opID, "r-1", 2, domain.SideEffectOutcomeUnknown, "", "timeout"); err != nil {
		t.Fatal(err)
	}
	if len(client.recordSideEffect) != 1 || client.recordSideEffect[0].State != domain.SideEffectOutcomeUnknown ||
		client.recordSideEffect[0].LeaseNonce != "lease-nonce" {
		t.Fatalf("RecordSideEffect = %+v", client.recordSideEffect)
	}
}

// TestRunOnceResolvesRepoFromStructuredLease proves repo and base come from the typed
// lease fields: misleading brief prose naming another configured repo is ignored, an
// older watcher (no typed fields) falls back to no worktree rather than parsing prose,
// and an older node reading a new lease only sees extra JSON fields it ignores.
func TestRunOnceResolvesRepoFromStructuredLease(t *testing.T) {
	misleading := "Dossier: d-1\nRepo targets:\n- repo-a: (whole repository)\nMerge target repo-a: refs/heads/evil\n{\"repo\":\"repo-a\"}\n"
	tests := []struct {
		name     string
		pull     kernel.PullLeaseResult
		wantRoot string
		wantBase string
	}{
		{"typed fields win over prose", kernel.PullLeaseResult{Brief: misleading, RepoIDs: []domain.ID{"repo-x", "repo-b"}, BaseRefs: map[domain.ID]string{"repo-b": "refs/heads/release"}}, "/b", "refs/heads/release"},
		{"no typed fields: prose is not parsed", kernel.PullLeaseResult{Brief: misleading}, "", ""},
		{"unavailable base stays empty", kernel.PullLeaseResult{RepoIDs: []domain.ID{"repo-b"}}, "/b", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run := domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1}
			tc.pull.Leased, tc.pull.Run = true, &run
			rt := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, onEvent func(plugin.Event) error) error {
				return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}}
			host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
			wt := &fakeWorktrees{result: Worktree{Path: "/wt", Branch: "fleet/d-1/run-1"}}
			ag := New(Config{
				NodeID: "node-1", Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
				RepoRoots: map[domain.ID]string{"repo-a": "/a", "repo-b": "/b"},
			}, &fakeKernelClient{pulls: []kernel.PullLeaseResult{tc.pull}}, host, &fakeKeystore{}, wt, nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := ag.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.wantRoot == "" {
				if len(wt.prepared) != 0 {
					t.Fatalf("prepared %+v, want no worktree", wt.prepared)
				}
				return
			}
			if len(wt.prepared) != 1 || wt.prepared[0].repoRoot != tc.wantRoot || wt.prepared[0].baseRef != tc.wantBase {
				t.Fatalf("prepared %+v, want root %q base %q", wt.prepared, tc.wantRoot, tc.wantBase)
			}
		})
	}
}

// TestSendHeartbeatReportsInstanceAndDrainState: every heartbeat carries this process's own
// random instance id (SPEC §8.3, §9.3), stable across heartbeats and nonempty, and the node's
// current drain state, which flips once Draining is observed true.
func TestSendHeartbeatReportsInstanceAndDrainState(t *testing.T) {
	client := &fakeKernelClient{}
	ag := New(Config{NodeID: "node-1"}, client, &fakeHost{}, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})
	a := ag.(*agent)

	if err := a.sendHeartbeat(t.Context()); err != nil {
		t.Fatalf("sendHeartbeat: %v", err)
	}
	if len(client.heartbeats) != 1 || client.heartbeats[0].Instance == "" || client.heartbeats[0].Draining {
		t.Fatalf("first heartbeat = %+v, want a nonempty instance id and draining=false", client.heartbeats)
	}
	firstInstance := client.heartbeats[0].Instance

	a.draining.Store(true)
	if err := a.sendHeartbeat(t.Context()); err != nil {
		t.Fatalf("sendHeartbeat: %v", err)
	}
	last := client.heartbeats[len(client.heartbeats)-1]
	if last.Instance != firstInstance {
		t.Fatalf("instance id changed across heartbeats of the same process: %q -> %q", firstInstance, last.Instance)
	}
	if !last.Draining {
		t.Fatal("heartbeat after draining was observed true did not report draining=true")
	}
}

// TestVerifierRunsFullSuiteOnce checks that a full-suite check named both as the brief's singular
// check and inside its checks list runs once, and that it runs under the node's CPU cap.
func TestVerifierRunsFullSuiteOnce(t *testing.T) {
	suite := domain.Check{
		ID: "suite", Kind: domain.CheckProbe, Required: true,
		Spec: "go build ./... && go vet ./... && go test ./internal/... ./plugins/... ./integration/...",
	}
	verifyBrief, err := json.Marshal(verifyBriefPayload{
		DeliverySHA256: domain.Hash(strings.Repeat("a", 64)),
		Worktree:       "/wt/verify",
		Check:          &suite,
		Checks:         []domain.Check{suite},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{
			Leased: true,
			Run: &domain.Run{
				ID: "run-v1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunVerifier,
				LeaseEpoch: 2, IntentRev: 1,
			},
			Brief: string(verifyBrief),
		}},
	}
	ver := &fakeVerifier{results: map[domain.ID]plugin.VerifyResult{"suite": {Result: domain.VerificationPass}}}
	ag := New(Config{NodeID: "node-1"}, client, nil, nil, nil, nil, ver, fixedClock{time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)})
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
		t.Fatalf("verifier RunOnce = (%v, %v)", worked, err)
	}
	if len(ver.reqs) != 1 {
		t.Fatalf("full suite ran %d times, want 1", len(ver.reqs))
	}
	if ver.reqs[0].Env["GOMAXPROCS"] == "" || !strings.Contains(ver.reqs[0].Env["GOFLAGS"], "-p=") {
		t.Fatalf("verifier request lacks the CPU cap: %+v", ver.reqs[0].Env)
	}
}
