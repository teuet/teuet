package nodeagent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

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
			ag := New(Config{NodeID: "node-a", Runtimes: []RuntimeSpec{spec}}, nil, host, nil, nil, nil, nil, fixedClock{baseTime})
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
