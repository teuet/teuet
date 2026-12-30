//go:build unix

package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// spawnOrphanGroup starts a real, detached, slow-to-finish process group — standing in
// for an adapter leader a fake prior incarnation of this node started and recorded —
// and arranges for it to be killed at test cleanup even if the test under exercise
// fails to reap it. It returns the leader's pid (equal to its own pgid) and its
// kernel-reported start time.
func spawnOrphanGroup(t *testing.T) (pid int, startTime uint64) {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn orphan group: %v", err)
	}
	// A signaled process stays a zombie — kill(pgid, 0) still finds it — until
	// something waits on it, exactly as it would for a reaped process's real parent
	// (internal/plugin's startProcess). Waiting here in the background is what makes
	// this stand-in behave like that real parent, not like a node that never reaps.
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-waited
	})
	start, ok := processStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("could not read spawned process's start time")
	}
	return cmd.Process.Pid, start
}

func waitForGroupGone(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(testcmd.WaitTimeout)
	for time.Now().Before(deadline) {
		if !processGroupAlive(pgid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process group %d still alive", pgid)
}

// TestNodeStartReapsRecordedOrphanGroup covers a recorded live group from a fake prior
// incarnation: the node terminates it before its first lease pull (SPEC §9.11).
func TestNodeStartReapsRecordedOrphanGroup(t *testing.T) {
	prevGrace, prevPoll := reapGrace, reapPollInterval
	reapGrace, reapPollInterval = time.Second, 5*time.Millisecond
	t.Cleanup(func() { reapGrace, reapPollInterval = prevGrace, prevPoll })

	pid, start := spawnOrphanGroup(t)

	stateDir := t.TempDir()
	reg := newProcessRegistry(stateDir)
	if err := reg.record(registryRow{RunID: "orphan-run", LeaseEpoch: 9, PGID: pid, PID: pid, StartTime: start}); err != nil {
		t.Fatalf("record: %v", err)
	}

	client := &fakeKernelClient{} // no run to lease: pulls is empty
	ag := New(Config{NodeID: "node-1", StateDir: stateDir}, client, &fakeHost{}, nil, nil, nil, fixedClock{baseTime})

	if processGroupAlive(pid) == false {
		t.Fatal("test setup: orphan group should still be alive before RunOnce")
	}
	if _, err := ag.RunOnce(t.Context()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	waitForGroupGone(t, pid)

	rows, err := reg.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("registry rows after reap = %+v, want none", rows)
	}
}

// TestReapSkipsReusedPid covers a registry row whose pid now belongs to a different
// process (a different start time): it is dropped without any signal, since the node
// touches only processes it recorded itself (K1).
func TestReapSkipsReusedPid(t *testing.T) {
	prevGrace := reapGrace
	reapGrace = time.Second
	t.Cleanup(func() { reapGrace = prevGrace })

	// A real, currently-alive process group whose recorded start time is wrong, as if
	// its pid had since been reused by an unrelated process.
	pid, realStart := spawnOrphanGroup(t)

	stateDir := t.TempDir()
	reg := newProcessRegistry(stateDir)
	if err := reg.record(registryRow{RunID: "stale-run", LeaseEpoch: 3, PGID: pid, PID: pid, StartTime: realStart + 1}); err != nil {
		t.Fatalf("record: %v", err)
	}

	if err := reapOrphans(reg); err != nil {
		t.Fatalf("reapOrphans: %v", err)
	}

	// Never signaled: the group is still alive.
	if !processGroupAlive(pid) {
		t.Fatal("reapOrphans killed a process group it never recorded (pid-reuse row)")
	}

	rows, err := reg.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("registry rows after reap = %+v, want the mismatched row dropped", rows)
	}
}

// TestRegistryRowRemovedOnNormalRunEnd covers a run that completes normally: it
// leaves no row behind in the adapter process registry (SPEC §9.11).
func TestRegistryRowRemovedOnNormalRunEnd(t *testing.T) {
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		pgid:      os.Getpid(), // stands in for the adapter leader's own pid
		startHandler: func(_ context.Context, _ plugin.StartRequest, onEvent func(plugin.Event) error) error {
			return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{
		ID: "run-normal", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
		Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
	}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}, Brief: "review"}},
	}
	stateDir := t.TempDir()
	ag := New(Config{
		NodeID:   "node-1",
		StateDir: stateDir,
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
	}, client, host, nil, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v", client.receipts)
	}

	rows, err := newProcessRegistry(stateDir).load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("registry rows after a normal run end = %+v, want none", rows)
	}
}

// TestStartupReapSparesLiveNode covers SPEC §8.1: startup reaping skips adapter
// process rows whose owning node process is still alive (preserving both the adapter
// process group and its registry row), while still reaping rows whose owning node
// process has exited.
func TestStartupReapSparesLiveNode(t *testing.T) {
	prevGrace, prevPoll := reapGrace, reapPollInterval
	reapGrace, reapPollInterval = time.Second, 5*time.Millisecond
	t.Cleanup(func() { reapGrace, reapPollInterval = prevGrace, prevPoll })

	liveAdapterPID, liveAdapterStart := spawnOrphanGroup(t)
	deadAdapterPID, deadAdapterStart := spawnOrphanGroup(t)

	// Spawn a short-lived stand-in for an old node process that has already exited.
	exitedNode := exec.Command("true")
	if err := exitedNode.Start(); err != nil {
		t.Fatalf("start exited node stand-in: %v", err)
	}
	deadNodePID := exitedNode.Process.Pid
	deadNodeStart, _ := processStartTime(deadNodePID)
	_ = exitedNode.Wait()

	liveNodePID := os.Getpid()
	liveNodeStart, ok := processStartTime(liveNodePID)
	if !ok {
		t.Fatal("could not read current process start time")
	}

	stateDir := t.TempDir()
	reg := newProcessRegistry(stateDir)
	if err := reg.record(registryRow{
		RunID: "run-alice", LeaseEpoch: 1,
		PGID: liveAdapterPID, PID: liveAdapterPID, StartTime: liveAdapterStart,
		NodePID: liveNodePID, NodeStartTime: liveNodeStart,
	}); err != nil {
		t.Fatalf("record live row: %v", err)
	}
	if err := reg.record(registryRow{
		RunID: "run-bob", LeaseEpoch: 2,
		PGID: deadAdapterPID, PID: deadAdapterPID, StartTime: deadAdapterStart,
		NodePID: deadNodePID, NodeStartTime: deadNodeStart,
	}); err != nil {
		t.Fatalf("record dead row: %v", err)
	}

	ag := New(Config{NodeID: "node-alice", StateDir: stateDir}, &fakeKernelClient{}, &fakeHost{}, nil, nil, nil, fixedClock{baseTime})
	if _, err := ag.RunOnce(t.Context()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	waitForGroupGone(t, deadAdapterPID)
	if !processGroupAlive(liveAdapterPID) {
		t.Fatal("startup reap killed an adapter owned by a live node process")
	}

	rows, err := reg.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 1 || rows[0].RunID != "run-alice" {
		t.Fatalf("registry rows after reap = %+v, want only run-alice", rows)
	}
}
