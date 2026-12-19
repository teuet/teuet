package nodeagent

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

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
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})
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
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})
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
