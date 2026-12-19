package plugin

import (
	"context"
	"slices"
	"testing"
)

type modelRecordingRuntime struct {
	Runtime
	probeModels []string
	startModels []string
}

func (r *modelRecordingRuntime) Probe(ctx context.Context, req ProbeRequest) (ProbeResponse, error) {
	r.probeModels = append(r.probeModels, req.Model)
	return r.Runtime.Probe(ctx, req)
}

func (r *modelRecordingRuntime) Start(ctx context.Context, req StartRequest, emit func(Event) error) error {
	r.startModels = append(r.startModels, req.Model)
	return r.Runtime.Start(ctx, req, emit)
}

func TestQualifyDeclaredModel(t *testing.T) {
	bin := buildFakeAdapterBinary(t)
	h := NewHost()
	for _, tc := range []struct{ name, model string }{
		{name: "declared", model: "family-a"},
		{name: "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := h.StartRuntime(t.Context(), bin)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			recorder := &modelRecordingRuntime{Runtime: rt}
			result, err := h.QualifyRuntime(t.Context(), recorder, ProbeRequest{Model: tc.model})
			if err != nil || !result.Passed {
				t.Fatalf("qualification = %+v, %v", result, err)
			}
			want := []string{tc.model}
			if !slices.Equal(recorder.probeModels, want) || !slices.Equal(recorder.startModels, want) {
				t.Fatalf("probe models = %q, start models = %q, want %q for both", recorder.probeModels, recorder.startModels, want)
			}
		})
	}
}
