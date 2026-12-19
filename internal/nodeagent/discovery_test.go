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
		{Name: "last", Command: "pass", PoolID: "pool", Args: []string{"probe"}},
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
	if !pass.closed || !partial.closed || !broken.closed || len(host.qualifyEnvs) != 3 {
		t.Fatal("discovery did not close each started adapter")
	}
	for _, env := range host.qualifyEnvs {
		if len(env) != 0 {
			t.Fatalf("discovery supplied probe credentials: %v", env)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := DiscoverRuntimes(ctx, host, candidates); len(got) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled discovery = %+v, %v", got, err)
	}
}
