package nodeagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// DiscoverRuntimes probes each candidate without injecting credentials (SPEC §7.7, §12.2).
// Individual adapter failures are reported in their discovery entries.
func DiscoverRuntimes(ctx context.Context, host plugin.Host, candidates []RuntimeSpec) ([]DiscoveredRuntime, error) {
	results := make([]DiscoveredRuntime, 0, len(candidates))
	if len(candidates) > 0 && host == nil {
		return results, errors.New("plugin host is required to discover runtimes")
	}
	for _, spec := range candidates {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		entry := DiscoveredRuntime{Spec: spec}
		if spec.fullyReserved() { // nothing to qualify, and the vendor must not be called
			entry.Qualified = true
			results = append(results, entry)
			continue
		}
		rt, err := host.StartRuntime(ctx, spec.Command, spec.Args...)
		if err != nil {
			entry.Error = fmt.Sprintf("start adapter: %v", err)
		} else {
			if model := rt.Handshake().DefaultModel; len(spec.Models) == 0 && model != nil {
				entry.Spec.Models = []string{model.Name}
				entry.Spec.ModelCapabilities = []domain.ModelCapability{*model}
			}
			entry.ProbeResult, err = qualifyRuntime(ctx, host, rt, entry.Spec.probeRequest(nil))
			_ = rt.Close()
			entry.Qualified = err == nil
			if err != nil {
				entry.Error = err.Error()
			}
		}
		results = append(results, entry)
	}
	return results, ctx.Err()
}

func (spec RuntimeSpec) probeRequest(env map[string]string) plugin.ProbeRequest {
	req := plugin.ProbeRequest{Env: env}
	if len(spec.Models) > 0 {
		req.Model = spec.Models[0]
	}
	return req
}

func qualifyRuntime(ctx context.Context, host plugin.Host, rt plugin.Runtime, req plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	res, err := host.QualifyRuntime(ctx, rt, req)
	if err == nil && !res.Passed {
		err = fmt.Errorf("%w: %s", plugin.ErrProbeFailed, cmp.Or(strings.TrimSpace(res.FailureReason), "qualification checks did not pass"))
	}
	return res, err
}
