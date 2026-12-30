package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type verifyFunc func(context.Context, plugin.VerifyRequest) (plugin.VerifyResult, error)

func (f verifyFunc) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	return f(ctx, req)
}

func TestVerifierRunsChecksTogether(t *testing.T) {
	for _, scenario := range []string{"pass", "fail", "timing"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "timing" && os.Getenv("TEUET_PERF") != "1" {
				t.Skip("timing measurement")
			}
			repo, casRoot, signals := testRepository(t), t.TempDir(), t.TempDir()
			t.Setenv("CHECK_SIGNALS", signals)
			main := testGit(t, repo, "rev-parse", "main")
			t.Setenv("CHECK_BASE", main)
			testGit(t, repo, "checkout", "-b", "fleet/delivery")
			testGit(t, repo, "commit", "--allow-empty", "-m", "deliver")
			delivery, err := plugin.PutCommit(casRoot, testGit(t, repo, "rev-parse", "HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			testGit(t, repo, "checkout", "main")
			payload := verifyBriefPayload{RepoID: "repo", CommitSHA256: delivery.SHA256, DeliverySHA256: delivery.SHA256}
			for i := range 3 {
				command := fmt.Sprintf("sleep %d", i+1)
				if scenario != "timing" {
					command = `test "$(git merge-base main HEAD)" = "$CHECK_BASE" || exit 2
test ! -e written && test ! -e "$TMPDIR/written" || exit 1
touch written "$TMPDIR/written"
touch "$CHECK_SIGNALS/$TEUET_CHECK_ID"
while ! test -f "$CHECK_SIGNALS/a" -a -f "$CHECK_SIGNALS/b" -a -f "$CHECK_SIGNALS/c"; do sleep 0.05; done
`
					if scenario == "fail" && i == 0 {
						command += "exit 1"
					}
				}
				payload.Checks = append(payload.Checks, domain.Check{ID: domain.ID('a' + rune(i)), Kind: domain.CheckProbe, Required: true, Spec: command})
			}
			if scenario != "timing" {
				payload.Checks = append(payload.Checks, domain.Check{ID: "mutation", Kind: domain.CheckMutation, Required: true, Spec: "mutation"})
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			run := domain.Run{ID: "verifier", Role: domain.RunVerifier, DossierID: ptr(domain.ID("item")), LeaseEpoch: 1}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Run: &run, Leased: true, Brief: string(body)}}}
			verifier := plugin.NewCommandVerifier(casRoot)
			var node *agent
			var started atomic.Int32
			paths := make(chan string, len(payload.Checks))
			node = New(Config{NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
				VerifierConcurrency: 3, Machine: func() Machine { return Machine{Cores: 2} }},
				client, nil, NewGitWorktreeManager(t.TempDir()), nil, verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
					paths <- req.Worktree
					if !pathWithinDir(req.Worktree, merge.TempDir(ctx)) {
						t.Errorf("check checkout %q is outside %q", req.Worktree, merge.TempDir(ctx))
					}
					if req.Check.Kind == domain.CheckMutation {
						for _, id := range []string{"a", "b", "c"} {
							if _, err := os.Stat(filepath.Join(signals, id+"-done")); err != nil {
								return plugin.VerifyResult{}, fmt.Errorf("mutation started before %s finished: %w", id, err)
							}
						}
						return plugin.VerifyResult{Result: domain.VerificationPass}, nil
					}
					if started.Add(1) == 3 && scenario != "timing" {
						leases := node.snapshotLeases()
						if len(leases) != 1 || len(leases[0].Checks) != 3 {
							t.Errorf("want three active checks in run progress, got %+v", leases)
						} else {
							names := map[domain.ID]bool{}
							for _, check := range leases[0].Checks {
								names[check.ID] = true
							}
							if !names["a"] || !names["b"] || !names["c"] {
								t.Errorf("run progress names %v, want a, b and c", names)
							}
						}
					}
					for _, setting := range []struct{ key, want string }{
						{"maintenance.auto", "false"},
						{"gc.auto", "0"},
					} {
						out, err := merge.RunGit(ctx, req.Worktree, "config", "--get", setting.key)
						if err != nil || strings.TrimSpace(out) != setting.want {
							t.Errorf("Git %s in check workspace = %q, %v, want %q", setting.key, out, err, setting.want)
						}
					}
					res, err := verifier.Verify(ctx, req)
					if scenario != "timing" && err == nil {
						if req.Env["GOMAXPROCS"] != "2" || !strings.HasSuffix(req.Env["GOFLAGS"], " -p=2") {
							return plugin.VerifyResult{}, fmt.Errorf("three checks did not get the two-thread floor: %v", req.Env)
						}
						err = os.WriteFile(filepath.Join(signals, string(req.Check.ID)+"-done"), nil, 0o600)
					}
					return res, err
				}), fixedClock{baseTime}).(*agent)
			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			defer cancel()
			start := time.Now()
			if worked, err := node.RunOnce(ctx); err != nil || !worked {
				t.Fatalf("verifier run = %t, %v", worked, err)
			}
			t.Logf("three checks took %.2fs", time.Since(start).Seconds())
			close(paths)
			for path := range paths {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("finished check left checkout %q: %v", path, err)
				}
			}
			receipt := client.receipts[0]
			want := 3
			if scenario == "pass" {
				want++
			}
			if len(receipt.Probes) != want || len(receipt.Artifacts) != 3 {
				t.Fatalf("want %d ordered probes and three evidence artifacts, got %+v", want, receipt)
			}
			for i, probe := range receipt.Probes {
				result := domain.VerificationPass
				if scenario == "fail" && i == 0 {
					result = domain.VerificationFail
				}
				if probe.CheckID != payload.Checks[i].ID || probe.Result != result ||
					(i < 3 && probe.EvidenceSHA256 != receipt.Artifacts[i].SHA256) {
					t.Fatalf("probe %d = %+v, want %s %s with its evidence", i, probe, payload.Checks[i].ID, result)
				}
			}
		})
	}
}

func TestVerifierUsesCheckPlacesOnBusyNode(t *testing.T) {
	repo, casRoot := testRepository(t), t.TempDir()
	delivery, err := plugin.PutCommit(casRoot, testGit(t, repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	const modelRuns = 16
	client := &fakeKernelClient{}
	for i := range modelRuns {
		client.pulls = append(client.pulls, modelRun(domain.ID(fmt.Sprintf("model-%d", i))))
	}
	for i, count := range []int{1, 1, 4} {
		pull := verifierRunPull(t, domain.ID(fmt.Sprintf("verifier-%d", i)))
		payload := verifyBriefPayload{RepoID: "repo", CommitSHA256: delivery.SHA256, DeliverySHA256: delivery.SHA256}
		for j := range count {
			payload.Checks = append(payload.Checks, domain.Check{
				ID: domain.ID(fmt.Sprintf("wait-%d", j)), Kind: domain.CheckProbe, Required: true, Spec: "wait",
			})
		}
		brief, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		pull.Brief = string(brief)
		client.pulls = append(client.pulls, pull)
	}
	modelStarted := make(chan plugin.StartRequest, modelRuns)
	checkStarted := make(chan plugin.VerifyRequest, 7)
	release := make(chan struct{})
	node := aliceNode(t, Config{
		Concurrency: modelRuns, VerifierConcurrency: 7,
		CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
		Machine: func() Machine {
			return Machine{Cores: 32, CPUSet: 22, MemoryTotal: 64 * MemoryPerRun,
				MemoryAvailable: 48 * MemoryPerRun, cpuSome60: new(7.0)}
		},
	}, client, &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
		modelStarted <- req
		<-ctx.Done()
		return ctx.Err()
	}})
	node.worktrees = NewGitWorktreeManager(t.TempDir())
	node.verifier = verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
		checkStarted <- req
		select {
		case <-release:
			return plugin.VerifyResult{Result: domain.VerificationPass}, nil
		case <-ctx.Done():
			return plugin.VerifyResult{}, ctx.Err()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	var runs sync.WaitGroup
	defer func() {
		cancel()
		runs.Wait()
	}()
	startRun := func() <-chan struct{} {
		done := make(chan struct{})
		runs.Go(func() {
			defer close(done)
			if worked, err := node.RunOnce(ctx); !worked || err != nil && ctx.Err() == nil {
				t.Errorf("RunOnce = %t, %v", worked, err)
			}
		})
		return done
	}
	var models []plugin.StartRequest
	for range modelRuns {
		startRun()
		select {
		case req := <-modelStarted:
			models = append(models, req)
		case <-ctx.Done():
			t.Fatalf("only %d model runs started", len(models))
		}
	}

	// Every command waits at the same barrier. All four checks of the last
	// verifier must overlap, so four equal waits take one wait instead of four.
	var verifiers []<-chan struct{}
	for i, want := range [][]int{{22}, {11}, {3, 4, 5, 7}} {
		verifiers = append(verifiers, startRun())
		var limits []int
		for range want {
			select {
			case req := <-checkStarted:
				if req.RunID != domain.ID(fmt.Sprintf("verifier-%d", i)) {
					t.Fatalf("unexpected run %s started a check", req.RunID)
				}
				limit, _ := strconv.Atoi(req.Env["GOMAXPROCS"])
				limits = append(limits, limit)
				if limit < 3 || !strings.HasSuffix(req.Env["GOFLAGS"], fmt.Sprintf(" -p=%d", limit)) {
					t.Errorf("check %s CPU flags = %v", req.Check.ID, req.Env)
				}
			case <-ctx.Done():
				t.Fatalf("verifier %d started %d of %d checks before any could finish (CPU limits %v)", i, len(limits), len(want), limits)
			}
		}
		slices.Sort(limits)
		if !slices.Equal(limits, want) {
			t.Errorf("verifier %d CPU limits = %v, want %v", i, limits, want)
		}
	}
	close(release)
	for _, done := range verifiers {
		<-done
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if ctx.Err() != nil || len(client.receipts) != 3 {
		t.Fatalf("got %d verifier receipts, want 3 (%v)", len(client.receipts), ctx.Err())
	}
	for _, receipt := range client.receipts {
		if receipt.Outcome != domain.RunSucceeded {
			t.Errorf("verifier %s failed: %s", receipt.RunID, receipt.ErrorMessage)
		}
	}
	for _, req := range models {
		if req.Env["GOMAXPROCS"] != "2" || !strings.HasSuffix(req.Env["GOFLAGS"], " -p=2") {
			t.Errorf("model CPU flags = %v", req.Env)
		}
	}
}

func TestChecksReleaseCapacityAsTheyFinish(t *testing.T) {
	a := New(Config{VerifierConcurrency: 2, Machine: func() Machine { return Machine{Cores: 4} }},
		nil, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
	defer a.countRun(domain.Run{ID: "verifier", Role: domain.RunVerifier})()
	a.capacity()
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	done := make(chan error, 1)
	go func() {
		_, err := a.runChecks(ctx, 2, true, domain.Run{ID: "verifier"}, func(ctx context.Context, i int) (plugin.VerifyResult, error) {
			if i == 0 {
				<-ctx.Done()
			}
			return plugin.VerifyResult{}, nil
		}, nil)
		done <- err
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-a.workReady:
		if _, room := a.capacity(); room.Verifiers != 1 {
			t.Fatalf("free verifier places = %d, want 1 while the slow command runs", room.Verifiers)
		}
	case <-ctx.Done():
		t.Fatal("the completed command did not return its verifier place")
	}
}

func TestChecksFillFreePlacesWhilePeersRun(t *testing.T) {
	for _, occupied := range []bool{false, true} {
		t.Run(fmt.Sprint(occupied), func(t *testing.T) {
			a := New(Config{VerifierConcurrency: 2, Machine: func() Machine { return Machine{Cores: 8} }},
				nil, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
			defer a.countRun(domain.Run{ID: "verifier", Role: domain.RunVerifier})()
			var release func()
			if occupied {
				release = a.countRun(domain.Run{ID: "peer", Role: domain.RunVerifier})
			}
			a.capacity()
			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			first, third := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := a.runChecks(ctx, 3, true, domain.Run{ID: "verifier"}, func(ctx context.Context, i int) (plugin.VerifyResult, error) {
					switch i {
					case 0:
						close(first)
						select {
						case <-third:
						case <-ctx.Done():
						}
					case 2:
						close(third)
					}
					return plugin.VerifyResult{}, nil
				}, nil)
				done <- err
			}()
			defer cancel()
			<-first
			if occupied {
				release()
			}
			if err := <-done; err != nil {
				t.Fatalf("third check did not use the free place while the first ran: %v", err)
			}
		})
	}
}
