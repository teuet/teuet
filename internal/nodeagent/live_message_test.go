package nodeagent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
)

func TestInterruptedRunKeepsUsage(t *testing.T) {
	t.Run("message ends the lease", func(t *testing.T) {
		x := newExternalDrill(t, "", t.TempDir())
		d := x.create("Update the guide")
		first := x.pull(domain.RunWorker)
		x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			x.ok(emit(plugin.Event{SessionID: "session"}))
			x.ok(emit(plugin.Event{Usage: &plugin.Usage{Tokens: new(int64(42)), TokenParts: domain.TokenParts{Output: new(int64(12))}}}))
			_, err := x.l0.ApplySteer(x.ctx, x.owner, steer.Request{
				DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
				Payload: domain.SteerPayload{Note: ptr("Check the index")}, ActionToken: "index",
			})
			x.ok(err)
			x.ok(x.node.deliverLiveMessages(x.ctx))
			return ctx.Err()
		}}
		x.ok(x.node.runClaimedLease(x.ctx, first))
		view, err := x.l0.DossierView(x.ctx, d.ID)
		x.ok(err)
		run := view.Runs[0]
		if run.ID != first.Run.ID || run.Outcome == nil || *run.Outcome != domain.RunCancelled ||
			run.Tokens == nil || *run.Tokens != 42 || run.Output == nil || *run.Output != 12 || run.TokensUnavailable != "" {
			t.Fatalf("interrupted run: %+v", run)
		}
	})
	t.Run("second repository interrupted before usage", func(t *testing.T) {
		casRoot := t.TempDir()
		x := newExternalDrill(t, "", casRoot)
		x.node = x.restart(x.node.cfg.NodeID, casRoot)
		x.node.worktrees = NewGitWorktreeManager(t.TempDir())
		x.node.cfg.RepoRoots["other"] = testRepository(t)
		d := x.create("Update the guide")
		pull := x.pull(domain.RunWorker)
		pull.PathClaims = append(pull.PathClaims, domain.PathClaim{RepoID: "other"})
		pull.BaseRefs["other"] = "refs/heads/main"
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		rt := &fakeRuntime{}
		rt.startHandler = func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if len(rt.startReqs) == 2 {
				cancel(ErrInterrupted)
				return ctx.Err()
			}
			x.ok(os.WriteFile(filepath.Join(req.CWD, "guide.md"), []byte("guide"), 0o600))
			testGit(t, req.CWD, "add", "guide.md")
			testGit(t, req.CWD, "commit", "-m", "Update guide")
			x.ok(emit(plugin.Event{Usage: &plugin.Usage{Tokens: new(int64(42)), TokenParts: domain.TokenParts{Output: new(int64(12))}}}))
			return finish(emit)
		}
		x.node.runtimes["fake"] = rt
		x.ok(x.node.runClaimedLease(ctx, pull))
		view, err := x.l0.DossierView(x.ctx, d.ID)
		x.ok(err)
		run := view.Runs[0]
		if run.Outcome == nil || *run.Outcome != domain.RunCancelled || run.Tokens == nil || *run.Tokens != 42 || run.Output == nil || *run.Output != 12 {
			t.Fatalf("interrupted run: %+v", run)
		}
	})
}

func TestSayContinuesRunningWriter(t *testing.T) {
	x := newExternalDrill(t, "", t.TempDir())
	x.node.worktrees = NewGitWorktreeManager(t.TempDir())
	d := x.create("Update the guide")
	first := x.pull(domain.RunWorker)
	say := func(note string) steer.Result {
		res, err := x.l0.ApplySteer(x.ctx, x.owner, steer.Request{
			DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
			Payload: domain.SteerPayload{Note: &note}, ActionToken: note,
		})
		x.ok(err)
		return res
	}
	rt := &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		x.equal("message after lease", strings.Count(req.Prompt, "Check the title"), 1)
		x.ok(os.WriteFile(filepath.Join(req.CWD, "draft"), []byte("unfinished"), 0o644))
		x.ok(emit(plugin.Event{SessionID: "session"}))
		for _, decision := range []bool{false, true} {
			res, err := x.l0.ApplySteer(x.ctx, x.owner, steer.Request{
				DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly,
				Payload: domain.SteerPayload{Note: ptr("Use short headings"), Decision: decision},
			})
			x.ok(err)
			x.equal("info stays out of the running round", res.Steer.TargetRunID == nil, true)
		}
		for _, note := range []string{"Check the index", "Check the links"} {
			res := say(note)
			x.equal("worker ended", x.live(*first.Run), false)
			x.equal("reported stop", slices.Contains(res.EndedRuns, first.Run.ID), note == "Check the index")
		}
		x.ok(x.node.deliverLiveMessages(x.ctx))
		return ctx.Err()
	}}
	x.node.runtimes["fake"] = rt
	x.equal("before startup", len(say("Check the title").EndedRuns), 0)
	x.equal("original lease", x.live(*first.Run), true)
	x.ok(x.node.runClaimedLease(x.ctx, first))
	next := x.pull(domain.RunWorker)
	x.equal("session", next.Run.SessionID, "session")
	x.equal("cause", next.Run.Cause, first.Run.Cause)
	x.equal("predecessor", next.Run.ResumeRunID, first.Run.ID)
	x.equal("attempts", len(x.dossier(d).Attempts), 0)
	x.equal("replayed stop", slices.Contains(say("Check the index").EndedRuns, first.Run.ID), true)
	x.equal("leased worker stays", x.live(*next.Run), true)
	rt.startHandler = func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		x.equal("directory", req.CWD, rt.startReqs[0].CWD)
		data, err := os.ReadFile(filepath.Join(req.CWD, "draft"))
		x.ok(err)
		x.equal("uncommitted work", string(data), "unfinished")
		for _, note := range []string{"Check the index", "Check the links"} {
			x.equal(note, strings.Count(req.Prompt, note), 1)
		}
		return finish(emit)
	}
	x.node.executeRun(x.ctx, *next.Run, next)
	x.equal("resumes", len(rt.resumeReqs), 1)
}

func TestCancelledRunStopsRuntime(t *testing.T) {
	alice := domain.Run{ID: "alice", Role: domain.RunWorker, Runtime: "alice", LeaseEpoch: 1}
	bob := domain.Run{ID: "bob", Role: domain.RunWorker, Runtime: "bob", LeaseEpoch: 1}
	client := &fakeKernelClient{
		pulls:      []kernel.PullLeaseResult{{Leased: true, Run: &alice, RepoIDs: []domain.ID{"repo"}}, {Leased: true, Run: &bob, RepoIDs: []domain.ID{"repo"}}},
		liveResult: kernel.LiveMessagesResult{EndedRunIDs: []domain.ID{alice.ID}},
	}
	aliceStarted, bobStarted := make(chan context.Context, 1), make(chan context.Context, 1)
	bobFinish := make(chan struct{})
	aliceRuntime := &fakeRuntime{
		hs: plugin.Handshake{Capabilities: []string{plugin.CapabilityLogin}},
		loginResp: plugin.LoginResponse{
			DeviceURL: "https://login.example.invalid/device", ExpiresAt: ptr(baseTime),
		},
		startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			aliceStarted <- ctx
			<-ctx.Done()
			_ = emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorAuth}})
			return ctx.Err()
		},
	}
	a := &agent{
		client:       client,
		activeLeases: make(map[domain.ID]int64),
		runtimes: map[string]plugin.Runtime{
			"alice": aliceRuntime,
			"bob": &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
				bobStarted <- ctx
				select {
				case <-bobFinish:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}},
		},
	}
	runOnce := func() <-chan error {
		done := make(chan error, 1)
		go func() { _, err := a.RunOnce(t.Context()); done <- err }()
		return done
	}
	aliceDone := runOnce()
	aliceCtx := <-aliceStarted
	bobDone := runOnce()
	bobCtx := <-bobStarted

	if err := a.deliverLiveMessages(t.Context()); err != nil {
		t.Fatal(err)
	}
	if aliceCtx.Err() != context.Canceled || bobCtx.Err() != nil {
		t.Fatalf("alice runtime = %v, bob runtime = %v, want only alice cancelled", aliceCtx.Err(), bobCtx.Err())
	}
	if err := <-aliceDone; err != nil {
		t.Fatalf("revoked run returned an error: %v", err)
	}
	close(bobFinish)
	if err := <-bobDone; err != nil {
		t.Fatal(err)
	}
	// The revoked run reports only what it used.
	if len(client.receipts) != 2 || client.receipts[0].RunID != alice.ID || client.receipts[0].Outcome != domain.RunCancelled || client.receipts[0].ProcessUsage == nil ||
		client.receipts[1].RunID != bob.ID || client.receipts[1].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v, want alice's usage and bob's success", client.receipts)
	}
	if len(aliceRuntime.loginReqs) != 0 || len(client.loginChallenges) != 0 {
		t.Fatalf("unexpected login challenges: %+v", client.loginChallenges)
	}
}

type delayedLiveMessagesClient struct {
	*fakeKernelClient
	polled        chan kernel.LiveMessagesRequest
	deliver       chan struct{}
	submitting    chan context.Context
	finishReceipt chan struct{}
	sendErr       error
}

func (c *delayedLiveMessagesClient) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	c.polled <- req
	<-c.deliver
	return c.fakeKernelClient.LiveMessages(ctx, req)
}

func (c *delayedLiveMessagesClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	if len(c.receipts) == 0 {
		c.submitting <- ctx
		<-c.finishReceipt
		_, _ = c.fakeKernelClient.RecordReceipt(ctx, req)
		return domain.Run{}, c.sendErr
	}
	if ctx.Err() != nil {
		return domain.Run{}, ctx.Err()
	}
	return c.fakeKernelClient.RecordReceipt(ctx, req)
}

func TestResumeWaitsForEndedPredecessorCleanup(t *testing.T) {
	repo := testRepository(t)
	worktrees := NewGitWorktreeManager(t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		dossier := domain.ID("dossier")
		alice := domain.Run{ID: "alice", DossierID: &dossier, Role: domain.RunWorker, Runtime: "alice", LeaseEpoch: 1}
		bob := domain.Run{
			ID: "bob", DossierID: &dossier, Role: domain.RunWorker, Runtime: "bob", LeaseEpoch: 1,
			ResumeRunID: alice.ID, ResumeNodeID: "node", SessionID: "session",
		}
		started := make(chan plugin.StartRequest, 1)
		resumed := make(chan plugin.StartRequest, 1)
		finish := make(chan struct{})
		var stopCause error
		a := &agent{
			client:       &fakeKernelClient{},
			cfg:          Config{NodeID: "node", RepoRoots: map[domain.ID]string{"repo": repo}},
			worktrees:    worktrees,
			activeLeases: make(map[domain.ID]int64),
			runtimes: map[string]plugin.Runtime{
				"alice": &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
					started <- req
					<-ctx.Done()
					stopCause = context.Cause(ctx)
					<-finish
					return ctx.Err()
				}},
				"bob": &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
					resumed <- req
					return nil
				}},
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		aliceDone, bobDone := make(chan error, 1), make(chan error, 1)
		go func() {
			err := a.runClaimedLease(ctx, kernel.PullLeaseResult{Run: &alice, RepoIDs: []domain.ID{"repo"}})
			aliceDone <- err
		}()
		synctest.Wait()
		if len(started) == 0 {
			t.Fatal("predecessor did not start")
		}
		original := <-started
		go func() {
			err := a.runClaimedLease(ctx, kernel.PullLeaseResult{Run: &bob, RepoIDs: []domain.ID{"repo"}})
			bobDone <- err
		}()
		synctest.Wait()
		if stopCause != errRunEnded {
			t.Errorf("predecessor cancellation cause = %v, want %v", stopCause, errRunEnded)
		}
		if len(resumed) != 0 {
			t.Error("replacement entered the worktree before predecessor cleanup")
		}
		close(finish)
		if err := <-aliceDone; err != nil {
			t.Errorf("predecessor ended with %v", err)
		}
		if err := <-bobDone; err != nil {
			t.Fatal(err)
		}
		select {
		case req := <-resumed:
			if req.CWD != original.CWD || req.SessionID != bob.SessionID {
				t.Errorf("replacement started in %q with session %q, want %q and %q", req.CWD, req.SessionID, original.CWD, bob.SessionID)
			}
		default:
			t.Error("replacement did not resume after predecessor cleanup")
		}
	})
}

func TestEndedRunStopsReceiptRetry(t *testing.T) {
	testEndedRunReceipt(t, nil)
}

func TestLostRunUsageAlwaysReported(t *testing.T) {
	t.Run("cancelled send", func(t *testing.T) { testEndedRunReceipt(t, context.Canceled) })
	t.Run("stale epoch", func(t *testing.T) { testEndedRunReceipt(t, kernel.ErrStaleEpoch) })
	t.Run("lost reply", func(t *testing.T) { testEndedRunReceipt(t, io.ErrUnexpectedEOF) })
}

func testEndedRunReceipt(t *testing.T, sendErr error) {
	t.Helper()
	run := domain.Run{ID: "alice", Role: domain.RunWorker, Runtime: "alice", LeaseEpoch: 1}
	client := &delayedLiveMessagesClient{
		fakeKernelClient: &fakeKernelClient{
			pulls:      []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}}},
			liveResult: kernel.LiveMessagesResult{EndedRunIDs: []domain.ID{run.ID}},
		},
		polled: make(chan kernel.LiveMessagesRequest), deliver: make(chan struct{}),
		submitting: make(chan context.Context), finishReceipt: make(chan struct{}), sendErr: sendErr,
	}
	started, finish := make(chan struct{}), make(chan struct{})
	a := &agent{
		client:       client,
		activeLeases: make(map[domain.ID]int64),
		runtimes: map[string]plugin.Runtime{
			"alice": &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				if err := emit(plugin.Event{Usage: &plugin.Usage{Tokens: ptr(int64(42)), Cost: ptr(0.5), Basis: ptr(domain.BasisMeasured)}}); err != nil {
					return err
				}
				close(started)
				select {
				case <-finish:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}},
		},
	}
	done := make(chan error, 1)
	go func() { _, err := a.RunOnce(t.Context()); done <- err }()
	<-started
	pollDone := make(chan error, 1)
	go func() { pollDone <- a.deliverLiveMessages(t.Context()) }()
	req := <-client.polled
	close(finish)
	var receiptCtx context.Context
	select {
	case receiptCtx = <-client.submitting:
	case err := <-done:
		close(client.deliver)
		<-pollDone
		t.Fatalf("run returned before submitting its receipt: %v", err)
	}
	close(client.deliver)
	pollErr := <-pollDone
	receiptErr := receiptCtx.Err()
	close(client.finishReceipt)
	runErr := <-done
	if !slices.Equal(req.RunIDs, []domain.ID{run.ID}) || pollErr != nil {
		t.Fatalf("poll of %v failed: %v", req.RunIDs, pollErr)
	}
	want := 1
	if sendErr != nil {
		want++
	}
	if receiptErr != context.Canceled || runErr != nil || len(client.receipts) != want || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipt context = %v, run error = %v, receipts = %+v", receiptErr, runErr, client.receipts)
	}
	if sendErr == nil {
		return
	}
	usage := client.receipts[1]
	if usage.Outcome != domain.RunCancelled || usage.RunID != run.ID || usage.LeaseEpoch != run.LeaseEpoch ||
		usage.Tokens == nil || *usage.Tokens != 42 || usage.Cost == nil || *usage.Cost != 0.5 || usage.ProcessUsage == nil ||
		len(usage.Artifacts) != 0 || usage.DeliverySHA256 != nil {
		t.Fatalf("late usage = %+v", usage)
	}
}

// TestNodeInjectsLiveMessageIntoSupportingRuntime covers requirement 2 of SPEC §2.7 (`teuet say`): a node whose runtime adapter declared
// CapabilityInject hands a pending live message straight to the adapter's active run
// via Inject, and only reports the message delivered (acknowledged) to L0 on its next
// LiveMessages call, never the one that fetched it.
func TestNodeInjectsLiveMessageIntoSupportingRuntime(t *testing.T) {
	rt := &fakeRuntime{hs: plugin.Handshake{Capabilities: []string{"fake", plugin.CapabilityInject}}}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{}
	ag := New(Config{
		NodeID:   "node-1",
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-a"}},
	}, client, host, nil, nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	a := ag.(*agent)

	run := domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 7}
	stop := a.trackLease(run)
	defer stop()

	const note = "focus on the edge case"
	client.liveResult = kernel.LiveMessagesResult{Messages: map[domain.ID][]domain.Steer{
		run.ID: {{ID: "msg-1", Live: true, Payload: domain.SteerPayload{Note: ptr(note)}}},
	}}

	if err := a.deliverLiveMessages(t.Context()); err != nil {
		t.Fatalf("deliverLiveMessages: %v", err)
	}
	if len(rt.injectReqs) != 1 {
		t.Fatalf("injectReqs = %+v, want one injected message", rt.injectReqs)
	}
	got := rt.injectReqs[0]
	if got.RunID != run.ID || got.LeaseEpoch != run.LeaseEpoch || got.Text != note {
		t.Fatalf("injected request = %+v, want run %q epoch %d text %q", got, run.ID, run.LeaseEpoch, note)
	}
	if len(client.liveReqs) != 1 || len(client.liveReqs[0].Ack) != 0 {
		t.Fatalf("first LiveMessages call = %+v, want an empty ack (nothing delivered yet)", client.liveReqs)
	}

	// The node reports delivery only on its NEXT call, not the one that handed it over.
	client.liveResult = kernel.LiveMessagesResult{}
	if err := a.deliverLiveMessages(t.Context()); err != nil {
		t.Fatalf("deliverLiveMessages (ack round): %v", err)
	}
	if len(client.liveReqs) != 2 || !slices.Contains(client.liveReqs[1].Ack, domain.ID("msg-1")) {
		t.Fatalf("second LiveMessages call = %+v, want ack of msg-1", client.liveReqs)
	}
}

// TestLiveMessageSkipsRuntimeWithoutInjectCapability covers the "otherwise declare
// unsupported" half of SPEC §2.7: a runtime whose handshake omits
// CapabilityInject is never asked, and the message is left pending for L0 to fold into
// the dossier's next run brief instead (SPEC §2.7).
func TestLiveMessageSkipsRuntimeWithoutInjectCapability(t *testing.T) {
	rt := &fakeRuntime{hs: plugin.Handshake{Capabilities: []string{"fake"}}}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{}
	ag := New(Config{
		NodeID:   "node-1",
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-a"}},
	}, client, host, nil, nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	a := ag.(*agent)

	run := domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 7}
	stop := a.trackLease(run)
	defer stop()

	client.liveResult = kernel.LiveMessagesResult{Messages: map[domain.ID][]domain.Steer{
		run.ID: {{ID: "msg-1", Live: true, Payload: domain.SteerPayload{Note: ptr("note")}}},
	}}
	if err := a.deliverLiveMessages(t.Context()); err != nil {
		t.Fatalf("deliverLiveMessages: %v", err)
	}
	if len(rt.injectReqs) != 0 {
		t.Fatalf("injectReqs = %+v, want none: this runtime never declared CapabilityInject", rt.injectReqs)
	}
	if err := a.deliverLiveMessages(t.Context()); err != nil {
		t.Fatalf("deliverLiveMessages (second): %v", err)
	}
	if len(client.liveReqs) != 2 || len(client.liveReqs[1].Ack) != 0 {
		t.Fatalf("second LiveMessages call = %+v, want no ack: nothing was ever delivered", client.liveReqs)
	}
}
