package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestDiscoverRuntimes(t *testing.T) {
	pass, partial, broken := &fakeRuntime{}, &fakeRuntime{}, &fakeRuntime{}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"pass": pass, "partial": partial, "broken": broken},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"pass":    {Passed: true, ReceiptDelivery: true},
			"partial": {WorkspaceWrite: true, FailureReason: "missing session"},
		},
		qualifyErr: map[string]error{"broken": errors.New("probe disconnected")},
	}
	candidates := []RuntimeSpec{
		{Name: "first", Command: "missing"},
		{Name: "second", Command: "partial"},
		{Name: "third", Command: "broken"},
		{Name: "last", Command: "pass", PoolID: "pool", Args: []string{"probe"}, Models: []string{"family-b", "family-a"}},
	}
	results, err := DiscoverRuntimes(t.Context(), host, candidates)
	if err != nil || len(results) != len(candidates) {
		t.Fatalf("DiscoverRuntimes = %+v, %v", results, err)
	}
	for i, wantErr := range []string{"start adapter", "missing session", "probe disconnected", ""} {
		got := results[i]
		if !reflect.DeepEqual(got.Spec, candidates[i]) || got.Qualified != (wantErr == "") || !strings.Contains(got.Error, wantErr) {
			t.Errorf("candidate %d = %+v, want diagnosis %q", i, got, wantErr)
		}
	}
	if !results[1].ProbeResult.WorkspaceWrite || !results[3].ProbeResult.ReceiptDelivery || results[3].Error != "" {
		t.Fatalf("probe results lost: %+v", results)
	}
	if !pass.closed || !partial.closed || !broken.closed || len(host.qualifyReqs) != 3 {
		t.Fatal("discovery did not close each started adapter")
	}
	for i, wantModel := range []string{"", "", "family-b"} {
		req := host.qualifyReqs[i]
		if req.Model != wantModel || len(req.Env) != 0 {
			t.Fatalf("discovery request %d used model %q and %d environment entries, want %q and no environment entries", i, req.Model, len(req.Env), wantModel)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := DiscoverRuntimes(ctx, host, candidates); len(got) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled discovery = %+v, %v", got, err)
	}
}

type modelQuotaHost struct{ fakeHost }

func (*modelQuotaHost) QualifyRuntime(_ context.Context, _ plugin.Runtime, req plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	if req.Model != "family-a" {
		return plugin.ProbeSuiteResult{FailureReason: "CLI default quota exhausted"}, nil
	}
	return plugin.ProbeSuiteResult{Passed: true}, nil
}

func TestNodeQualifiesConfiguredModel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		models []string
		wantOK bool
	}{
		{name: "exhausted default"},
		{name: "configured model", models: []string{"family-a"}, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := RuntimeSpec{Name: "fake", Command: "fake", Models: tc.models}
			host := &modelQuotaHost{fakeHost{runtimes: map[string]*fakeRuntime{"fake": {}}}}
			ag := New(Config{NodeID: "node-a", Runtimes: []RuntimeSpec{spec}}, nil, host, nil, nil, nil, fixedClock{baseTime})
			err := ag.Qualify(t.Context())
			got := ag.QualifiedRuntimes()
			if tc.wantOK {
				if err != nil || !reflect.DeepEqual(got, []string{"fake"}) {
					t.Fatalf("Qualify = %v, qualified runtimes = %v, want success for fake", err, got)
				}
			} else if !errors.Is(err, plugin.ErrProbeFailed) || !strings.Contains(err.Error(), "CLI default quota exhausted") || len(got) != 0 {
				t.Fatalf("Qualify = %v, qualified runtimes = %v, want CLI default quota failure", err, got)
			}
		})
	}
}

func TestDiscoverRuntimesDefaultModels(t *testing.T) {
	defaults := []plugin.DefaultModel{
		{Model: "m-shared", Effort: "low", Tier: domain.TierLow, Cost: new(45.0)},
		{Model: "m-shared", Effort: "medium", Tier: domain.TierMid, Cost: new(45.0)},
		{Model: "m-strong", Effort: "high", Tier: domain.TierStrong},
	}
	rtDefault := &fakeRuntime{hs: plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion, DefaultModels: defaults}}
	rtConfigured := &fakeRuntime{hs: plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion, DefaultModels: defaults}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"def": rtDefault, "cfg": rtConfigured},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"def": {Passed: true},
			"cfg": {Passed: true},
		},
	}
	candidates := []RuntimeSpec{
		{Name: "def", Command: "def"},
		{Name: "cfg", Command: "cfg", Models: []string{"custom-only"}},
	}
	results, err := DiscoverRuntimes(t.Context(), host, candidates)
	if err != nil || len(results) != 2 || !results[0].Qualified || !results[1].Qualified {
		t.Fatalf("DiscoverRuntimes = %+v, %v", results, err)
	}
	if !slices.Equal(results[0].Spec.Models, []string{"m-shared", "m-strong"}) {
		t.Fatalf("default models = %v, want [m-shared m-strong]", results[0].Spec.Models)
	}
	wantCaps := []domain.ModelCapability{
		{
			Name: "m-shared", Tier: domain.TierMid, Cost: new(45.0),
			Efforts: []domain.EffortProfile{
				{Name: "low", Tier: domain.TierLow, Cost: new(45.0)},
				{Name: "medium", Tier: domain.TierMid, Cost: new(45.0)},
			},
		},
		{
			Name: "m-strong", Tier: domain.TierStrong,
			Efforts: []domain.EffortProfile{
				{Name: "high", Tier: domain.TierStrong},
			},
		},
	}
	if !reflect.DeepEqual(results[0].Spec.ModelCapabilities, wantCaps) {
		t.Fatalf("default capabilities = %+v, want %+v", results[0].Spec.ModelCapabilities, wantCaps)
	}
	if !slices.Equal(results[1].Spec.Models, []string{"custom-only"}) || len(results[1].Spec.ModelCapabilities) != 0 {
		t.Fatalf("configured spec mixed with defaults: %+v", results[1].Spec)
	}
	wantReqs := []plugin.ProbeRequest{
		{Model: "m-shared", Effort: "low"},
		{Model: "m-shared", Effort: "medium"},
		{Model: "m-strong", Effort: "high"},
		{Model: "custom-only"},
	}
	if !reflect.DeepEqual(host.qualifyReqs, wantReqs) {
		t.Fatalf("qualify requests = %+v, want %+v", host.qualifyReqs, wantReqs)
	}
}

type unknownModelQualifyHost struct {
	fakeHost
	blocked map[modelProfile]bool
}

func (h *unknownModelQualifyHost) QualifyRuntime(_ context.Context, _ plugin.Runtime, req plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	h.qualifyReqs = append(h.qualifyReqs, req)
	p := normalizeProfile(req.Model, req.Effort)
	if h.blocked[p] || h.blocked[modelProfile{model: p.model}] {
		rtErr := &plugin.RuntimeError{Class: plugin.ErrorUnknownModel, Message: "model not available: " + req.Model}
		return plugin.ProbeSuiteResult{FailureReason: rtErr.Message, RuntimeError: rtErr}, errors.New(rtErr.Message)
	}
	return plugin.ProbeSuiteResult{Passed: true}, nil
}

func TestDiscoverRuntimesSkipsUnusableModel(t *testing.T) {
	rt := &fakeRuntime{hs: plugin.Handshake{
		Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion,
		DefaultModels: []plugin.DefaultModel{
			{Model: "m-shared", Effort: "low", Tier: domain.TierLow},
			{Model: "m-shared", Effort: "medium", Tier: domain.TierMid},
			{Model: "m-strong", Effort: "high", Tier: domain.TierStrong},
		},
	}}
	host := &unknownModelQualifyHost{
		fakeHost: fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}},
		blocked:  map[modelProfile]bool{{model: "m-shared", effort: "low"}: true},
	}
	results, err := DiscoverRuntimes(t.Context(), host, []RuntimeSpec{{Name: "rt", Command: "cmd"}})
	if err != nil || len(results) != 1 || !results[0].Qualified {
		t.Fatalf("DiscoverRuntimes = %+v, %v", results, err)
	}
	if !slices.Equal(results[0].Spec.Models, []string{"m-shared", "m-strong"}) {
		t.Fatalf("remaining models = %v, want [m-shared m-strong]", results[0].Spec.Models)
	}
	wantCaps := []domain.ModelCapability{
		{
			Name:    "m-shared",
			Tier:    domain.TierMid,
			Efforts: []domain.EffortProfile{{Name: "medium", Tier: domain.TierMid}},
		},
		{
			Name:    "m-strong",
			Tier:    domain.TierStrong,
			Efforts: []domain.EffortProfile{{Name: "high", Tier: domain.TierStrong}},
		},
	}
	if !reflect.DeepEqual(results[0].Spec.ModelCapabilities, wantCaps) {
		t.Fatalf("remaining capabilities = %+v, want %+v", results[0].Spec.ModelCapabilities, wantCaps)
	}
	wantReqs := []plugin.ProbeRequest{
		{Model: "m-shared", Effort: "low"},
		{Model: "m-shared", Effort: "medium"},
		{Model: "m-strong", Effort: "high"},
	}
	if !reflect.DeepEqual(host.qualifyReqs, wantReqs) {
		t.Fatalf("qualify requests = %+v, want %+v", host.qualifyReqs, wantReqs)
	}
}

type probeRecordingClient struct {
	fakeKernelClient
	reports []kernel.ReportProbeRequest
}

func (c *probeRecordingClient) ReportProbe(_ context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	c.reports = append(c.reports, req)
	return domain.PoolSnapshot{ID: req.PoolID, NodeID: req.NodeID, Runtime: req.Runtime, Models: req.Models, ModelCapabilities: req.ModelCapabilities}, nil
}

func TestUnusableModelDoesNotDisableOtherModels(t *testing.T) {
	rt := &fakeRuntime{
		hs: plugin.Handshake{
			Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion,
			DefaultModels: []plugin.DefaultModel{
				{Model: "m-low", Effort: "low", Tier: domain.TierLow, Cost: new(1.0)},
				{Model: "m-mid", Effort: "medium", Tier: domain.TierMid, Cost: new(10.0)},
				{Model: "m-strong", Effort: "high", Tier: domain.TierStrong, Cost: new(50.0)},
			},
		},
		probeResp: plugin.ProbeResponse{OK: true},
	}
	host := &unknownModelQualifyHost{
		fakeHost: fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}},
		blocked:  map[modelProfile]bool{{model: "m-low"}: true},
	}
	client := &probeRecordingClient{}
	ag := New(Config{
		NodeID:   "node-a",
		Runtimes: []RuntimeSpec{{Name: "rt", Command: "cmd", PoolID: "pool-a"}},
	}, client, host, nil, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	if len(client.reports) != 1 || !client.reports[0].OK {
		t.Fatalf("initial probe reports = %+v, want one OK report", client.reports)
	}
	if !slices.Equal(client.reports[0].Models, []string{"m-mid", "m-strong"}) {
		t.Fatalf("initial models = %v, want [m-mid m-strong]", client.reports[0].Models)
	}

	// Simulate a runtime run failing with unknown_model on m-strong; m-mid stays in service.
	ag.(*agent).dropUnusableModel(t.Context(), "rt", modelProfile{model: "m-strong", effort: "high"}, rt)
	if len(client.reports) != 2 || !client.reports[1].OK {
		t.Fatalf("post-drop probe reports = %+v, want second OK report", client.reports)
	}
	if !slices.Equal(client.reports[1].Models, []string{"m-mid"}) {
		t.Fatalf("models after dropping m-strong = %v, want [m-mid]", client.reports[1].Models)
	}
}

func TestProbeCarriesDeclaredModelPrice(t *testing.T) {
	var spec RuntimeSpec
	config := []byte(`{"name":"local","command":"example-adapter","models":[{"name":"example-model","cost":4,"price":{"input":2,"cache_write":2.5,"cache_read":0.2,"output":10}}]}`)
	if err := json.Unmarshal(config, &spec); err != nil {
		t.Fatal(err)
	}
	a := agent{cfg: Config{NodeID: "node-a"}}
	report := a.probeReport(spec)
	cap := report.ModelCapabilities[0]
	if cap.Price == nil || !cap.Price.Equal(domain.ModelPrice{Input: 2, CacheWrite: new(2.5), CacheRead: .2, Output: 10}) || *cap.Cost != 4 {
		t.Fatalf("probe declaration = %+v, want list prices and relative cost", cap)
	}
	cap.Price.Input, *cap.Price.CacheWrite = 3, 3
	if source := spec.ModelCapabilities[0].Price; source.Input != 2 || *source.CacheWrite != 2.5 {
		t.Fatal("probe shares the configuration's price pointer")
	}
	for _, price := range []string{`{"input":2,"output":10}`, `{"input":-2,"cache_read":0.2,"output":10}`, `{"input":2,"cache_write":-1,"cache_read":0.2,"output":10}`} {
		data := strings.Replace(string(config), `{"input":2,"cache_write":2.5,"cache_read":0.2,"output":10}`, price, 1)
		if err := json.Unmarshal([]byte(data), &RuntimeSpec{}); err == nil {
			t.Errorf("accepted invalid price %s", price)
		}
	}
}
