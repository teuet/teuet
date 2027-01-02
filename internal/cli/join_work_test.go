package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestJoinSharedCloneChoicesAndResume(t *testing.T) {
	source := t.TempDir()
	for _, args := range [][]string{
		{"init", "--initial-branch=main"},
		{"-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "--allow-empty", "-m", "Initial"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = source
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("prepare checkout: %v: %s", err, out)
		}
	}
	var many atomic.Bool
	repo := api.SharedRepository{ID: "first", Address: source, Branch: "main"}
	refused := api.SharedRepository{ID: "second", Address: "ssh://alice:fixture-secret@repo.example.invalid/team", Branch: "main"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repos := []api.SharedRepository{repo}
		if many.Load() {
			repos = append(repos, refused)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": repos})
	}))
	defer server.Close()
	client, err := api.NewClient(api.ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	home, cwd := t.TempDir(), t.TempDir()
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	roots := make(map[domain.ID]string)
	many.Store(true)
	if _, err := joinSharedRepository(t.Context(), client, home, cwd, roots, nil); err == nil ||
		!strings.Contains(err.Error(), "--repo ID") || !strings.Contains(err.Error(), "first") ||
		!strings.Contains(err.Error(), "second") || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatalf("shared choices: %v", err)
	}
	if _, err := joinSharedRepository(t.Context(), client, home, cwd, roots, []domain.ID{"first"}); err != nil {
		t.Fatal(err)
	}
	root := roots["first"]
	if !strings.HasPrefix(root, cwd+string(filepath.Separator)) {
		t.Fatalf("cloned outside working directory: %q", root)
	}
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	clear(roots) // Interrupted after cloning and before saving node.json.
	many.Store(false)
	if _, err := joinSharedRepository(t.Context(), client, home, cwd, roots, nil); err != nil || roots["first"] != root {
		t.Fatalf("resume clone: %v (%v)", roots, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "existing.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("resume changed an existing file (%v)", err)
	}
	refused.Address = filepath.Join(cwd, "inaccessible")
	if _, err := cloneJoinRepository(t.Context(), home, cwd, refused); err == nil ||
		!strings.Contains(err.Error(), refused.Address) || !strings.Contains(err.Error(), "Git read access") {
		t.Fatalf("refused clone: %v", err)
	}
}

type joinTrialLedger struct {
	kernel.Service
	failed atomic.Pointer[domain.ID]
}

func (s *joinTrialLedger) ItemView(ctx context.Context, _ domain.Principal, id domain.ID) (kernel.ItemView, error) {
	d, err := s.Dossier(ctx, id)
	view := kernel.ItemView{DossierView: domain.DossierView{ContractVersion: domain.ReadContractVersion, Dossier: d}}
	failed := s.failed.Load()
	if failed == nil {
		return kernel.ItemView{DossierView: view}, err
	}
	result := domain.VerificationFail
	if *failed != id {
		result = domain.VerificationPass
	}
	const hash = "delivery"
	view.Dossier.State = domain.DossierDelivered
	view.Dossier.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: d.Intent.Rev}
	view.Runs = []domain.Run{{ID: "worker", Role: domain.RunWorker, NodeID: "alice-node", IntentRev: d.Intent.Rev, Outcome: new(domain.RunSucceeded)}}
	view.ArtifactLinks = []domain.ArtifactLink{{RunID: new(domain.ID("worker")), ArtifactSHA256: hash, IntentRev: d.Intent.Rev}}
	view.CurrentProbes = []domain.ProbeResult{{CheckID: kernel.JoinTrialCheck, IntentRev: d.Intent.Rev, DeliverySHA256: hash, RunID: "verifier", Result: result}}
	return kernel.ItemView{DossierView: view}, err
}

func TestJoinTrialResumesAfterLostCreationAndNamesFailure(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	principal := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
	l0 := &joinTrialLedger{Service: kernel.New(db, fixedClock{}, localIDs{}, kernel.Config{}, nil, nil)}
	const token = "fixture-human-token"
	if _, err := l0.IssueToken(ctx, principal, kernel.IssueTokenRequest{Principal: principal, Owner: principal.ID, TokenHash: api.TokenHash(token)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l0.RegisterNode(ctx, principal, kernel.RegisterNodeRequest{
		ID: "alice-node", Owner: principal.ID, TokenHash: api.TokenHash("fixture-node-token"), Runtimes: []string{"codex"},
	}); err != nil {
		t.Fatal(err)
	}
	trial := kernel.JoinTrialRequest{NodeID: "alice-node"}
	stale := kernel.WithL3Session(ctx, 1, domain.SHA256Hex([]byte("stale")))
	if _, err := l0.JoinTrial(stale, principal, trial); !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("stale trial: %v", err)
	}
	for _, actor := range []domain.Principal{
		{ID: "bob", Kind: domain.PrincipalHuman}, {ID: principal.ID, Kind: domain.PrincipalL3},
	} {
		if _, err := l0.JoinTrial(ctx, actor, trial); !errors.Is(err, kernel.ErrForbidden) {
			t.Fatalf("trial by %v: %v", actor, err)
		}
	}
	if _, err := l0.JoinTrial(ctx, principal, kernel.JoinTrialRequest{NodeID: trial.NodeID, Model: "machine:other"}); !errors.Is(err, kernel.ErrInvalid) {
		t.Fatalf("trial routing: %v", err)
	}
	server, err := api.NewServer(api.Config{Service: l0})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler(api.TransportHTTP)
	var lost atomic.Bool
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/join/trial" && lost.CompareAndSwap(false, true) {
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, r)
			if res.Code != http.StatusOK {
				t.Errorf("create trial returned %d: %s", res.Code, res.Body.String())
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()
	client, err := api.NewClient(api.ClientConfig{BaseURL: httpServer.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	profile := remoteProfile{MemberID: "alice", NodeID: "alice-node"}
	runtimes := []nodeagent.RuntimeSpec{{Name: "codex", ModelCapabilities: []domain.ModelCapability{
		{Name: "expensive", Tier: domain.TierLow, Cost: new(3.0)}, {Name: "cheap", Tier: domain.TierMid, Cost: new(1.0)},
	}}}
	var lines []string
	join := func() (domain.ID, error) {
		lines = nil
		return tryJoinWork(ctx, client, profile, runtimes, joinTrialLimit, func(line string) {
			lines = append(lines, line)
		})
	}
	if _, err := join(); err == nil {
		t.Fatal("lost reply reported success")
	}
	trialCtx, cancelTrial := context.WithCancel(ctx)
	defer cancelTrial()
	id, err := tryJoinWork(trialCtx, client, profile, runtimes, joinTrialLimit, func(line string) {
		lines = append(lines, line)
		cancelTrial()
	})
	if id == "" || !errors.Is(err, context.Canceled) || len(lines) != 1 {
		t.Fatalf("running trial = %q, %v, progress %v", id, err, lines)
	}
	lines = nil
	failed, err := tryJoinWork(ctx, client, profile, runtimes, joinTrialLimit, func(line string) {
		lines = append(lines, line)
		l0.failed.Store(&id)
	})
	if failed != id || err == nil || !strings.Contains(err.Error(), "failed its file check") || len(lines) != 2 {
		t.Fatalf("failed trial = %q, %v, progress %v", failed, err, lines)
	}
	// The next join needs an ended trial in the ledger, even when the view simulates a failed probe.
	d, err := l0.Dossier(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l0.ApplySteer(ctx, principal, steer.Request{
		DossierID: id, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
	}); err != nil {
		t.Fatal(err)
	}
	ready, err := join()
	if err != nil || ready == id || ready == "" {
		t.Fatalf("repaired trial awaiting review = %q, %v", ready, err)
	}
	if again, err := join(); err != nil || again != ready {
		t.Fatalf("repeated join = %q, %v", again, err)
	}
	var items []domain.Dossier
	err = db.View(ctx, func(r store.Reader) error {
		var err error
		items, err = r.Dossiers(ctx)
		return err
	})
	if err != nil || len(items) != 2 {
		t.Fatalf("found %d trial items (%v)", len(items), err)
	}
	item := items[0]
	if item.Owner != profile.MemberID || len(item.RepoTargets) != 0 ||
		!slices.Equal(item.RequiredCapabilities, []string{"codex/cheap", "machine:alice-node"}) {
		t.Fatalf("trial was misrouted: owner=%s repos=%v routing=%v", item.Owner, item.RepoTargets, item.RequiredCapabilities)
	}
}

func TestJoinTrialRequiresPassingDeliveryHere(t *testing.T) {
	view := domain.DossierView{
		Dossier: domain.Dossier{ID: "trial", State: domain.DossierDelivered, Delivery: &domain.Delivery{ArtifactSHA256: "current"}},
		Runs: []domain.Run{
			{ID: "local", Role: domain.RunWorker, NodeID: "alice-node", Outcome: new(domain.RunSucceeded)},
			{ID: "remote", Role: domain.RunWorker, NodeID: "other-node", Outcome: new(domain.RunSucceeded)},
		},
		ArtifactLinks: []domain.ArtifactLink{
			{RunID: new(domain.ID("local")), ArtifactSHA256: "earlier"},
			{RunID: new(domain.ID("remote")), ArtifactSHA256: "current"},
		},
		CurrentProbes: []domain.ProbeResult{{CheckID: kernel.JoinTrialCheck, DeliverySHA256: "current", Result: domain.VerificationPass}},
	}
	if done, err := kernel.JoinTrialResult(view, "alice-node"); done || err != nil {
		t.Fatalf("another machine's delivery ended the trial: %v, %v", done, err)
	}
	for _, state := range []domain.DossierState{domain.DossierParked, domain.DossierCancelled, domain.DossierConfirmed} {
		view.Dossier.State = state
		if done, err := kernel.JoinTrialResult(view, "alice-node"); !done || err == nil {
			t.Fatalf("trial %s without a local delivery: %v, %v", state, done, err)
		}
	}
}

func TestJoinTrialRoutesWindowsNode(t *testing.T) {
	ctx := t.Context()
	cfg, err := parseJoinArgs(nil, domain.WindowsCapability)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	human := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
	nodeActor := domain.Principal{Kind: domain.PrincipalNode, ID: "win-node"}
	ids := &relayedSeqIDs{}
	l0 := kernel.New(db, fixedClock{}, ids, kernel.Config{Dispatch: dispatch.New(ids)}, nil, nil)
	const token = "fixture-human-token"
	if _, err := l0.IssueToken(ctx, human, kernel.IssueTokenRequest{Principal: human, Owner: human.ID, TokenHash: api.TokenHash(token)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l0.RegisterNode(ctx, human, kernel.RegisterNodeRequest{
		ID: nodeActor.ID, Owner: human.ID, TokenHash: api.TokenHash("fixture-node-token"),
		Runtimes: []string{"codex"}, Capabilities: cfg.request.Node.Capabilities,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l0.ReportProbe(ctx, nodeActor, kernel.ReportProbeRequest{
		PoolID: "pool-win", NodeID: nodeActor.ID, Runtime: "codex", Models: []string{"cheap"}, OK: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l0.Heartbeat(ctx, nodeActor, kernel.HeartbeatRequest{NodeID: nodeActor.ID}); err != nil {
		t.Fatal(err)
	}
	server, err := api.NewServer(api.Config{Service: l0})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler(api.TransportHTTP))
	defer httpServer.Close()
	client, err := api.NewClient(api.ClientConfig{BaseURL: httpServer.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	runtimes := []nodeagent.RuntimeSpec{{Name: "codex", Models: []string{"cheap"}}}
	trialCtx, cancelTrial := context.WithCancel(ctx)
	defer cancelTrial()
	id, _ := tryJoinWork(trialCtx, client, remoteProfile{MemberID: human.ID, NodeID: nodeActor.ID}, runtimes, joinTrialLimit, func(line string) {
		t.Log(line)
		cancelTrial()
	})
	if id == "" {
		t.Fatal("trial item was not created")
	}
	if err := l0.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	pulled, err := l0.PullLease(ctx, nodeActor, kernel.PullLeaseRequest{NodeID: nodeActor.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !pulled.Leased || pulled.Run == nil || pulled.Run.DossierID == nil || *pulled.Run.DossierID != id || pulled.Run.Role != domain.RunWorker {
		t.Fatalf("windows node could not lease its trial item %s: pulled=%+v", id, pulled)
	}
}
