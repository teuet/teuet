package nodeagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
			entry.Spec, _, entry.ProbeResult, err = qualifyWithFallback(ctx, host, rt, spec, nil)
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

func applyDefaultModels(spec RuntimeSpec, defaults []plugin.DefaultModel) RuntimeSpec {
	if len(spec.Models) > 0 || len(defaults) == 0 {
		return spec
	}
	tiers := domain.RoutingTiers()
	index := make(map[string]int, len(defaults))
	var models []string
	var caps []domain.ModelCapability
	for _, d := range defaults {
		name := strings.TrimSpace(d.Model)
		if name == "" {
			continue
		}
		var cost *float64
		if d.Cost != nil {
			v := *d.Cost
			cost = &v
		}
		i, exists := index[name]
		if !exists {
			i = len(caps)
			index[name] = i
			models = append(models, name)
			caps = append(caps, domain.ModelCapability{Name: name, Tier: d.Tier, Cost: cost})
		}
		if effort := strings.ToLower(strings.TrimSpace(d.Effort)); effort != "" {
			caps[i].Efforts = append(caps[i].Efforts, domain.EffortProfile{Name: effort, Tier: d.Tier, Cost: cost})
		}
		if slices.Index(tiers[:], d.Tier) > slices.Index(tiers[:], caps[i].Tier) {
			caps[i].Tier = d.Tier
		}
	}
	spec.Models = models
	spec.ModelCapabilities = caps
	return spec
}

type modelProfile struct {
	model  string
	effort string
}

func normalizeProfile(model, effort string) modelProfile {
	return modelProfile{
		model:  strings.TrimSpace(model),
		effort: strings.ToLower(strings.TrimSpace(effort)),
	}
}

func (spec RuntimeSpec) modelProfiles() []modelProfile {
	capByName := make(map[string]domain.ModelCapability, len(spec.ModelCapabilities))
	for _, c := range spec.ModelCapabilities {
		capByName[strings.TrimSpace(c.Name)] = c
	}
	var out []modelProfile
	for _, raw := range spec.Models {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if c, ok := capByName[name]; ok && len(c.Efforts) > 0 {
			for _, e := range c.Efforts {
				out = append(out, normalizeProfile(name, e.Name))
			}
			continue
		}
		out = append(out, modelProfile{model: name})
	}
	return out
}

func dropProfile(spec RuntimeSpec, p modelProfile) RuntimeSpec {
	p = normalizeProfile(p.model, p.effort)
	if p.model == "" {
		return spec
	}
	caps := domain.CloneModelCapabilities(spec.ModelCapabilities)
	keepModel := false
	if p.effort != "" {
		tiers := domain.RoutingTiers()
		for i := range caps {
			if strings.TrimSpace(caps[i].Name) != p.model {
				continue
			}
			if len(caps[i].Efforts) == 0 {
				break
			}
			caps[i].Efforts = slices.DeleteFunc(caps[i].Efforts, func(e domain.EffortProfile) bool {
				return strings.ToLower(strings.TrimSpace(e.Name)) == p.effort
			})
			if len(caps[i].Efforts) > 0 {
				keepModel = true
				best := caps[i].Efforts[0].Tier
				for _, e := range caps[i].Efforts[1:] {
					if slices.Index(tiers[:], e.Tier) > slices.Index(tiers[:], best) {
						best = e.Tier
					}
				}
				caps[i].Tier = best
			}
			break
		}
	}
	if keepModel {
		spec.ModelCapabilities = caps
		return spec
	}
	spec.Models = slices.DeleteFunc(slices.Clone(spec.Models), func(m string) bool {
		return strings.TrimSpace(m) == p.model
	})
	spec.ModelCapabilities = slices.DeleteFunc(caps, func(c domain.ModelCapability) bool {
		return strings.TrimSpace(c.Name) == p.model
	})
	return spec
}

func qualifyWithFallback(ctx context.Context, host plugin.Host, rt plugin.Runtime, spec RuntimeSpec, unusable map[modelProfile]bool) (RuntimeSpec, []modelProfile, plugin.ProbeSuiteResult, error) {
	fromDefaults := len(spec.Models) == 0 && len(rt.Handshake().DefaultModels) > 0
	spec = applyDefaultModels(spec, rt.Handshake().DefaultModels)
	for p := range unusable {
		spec = dropProfile(spec, p)
	}
	var dropped []modelProfile
	if fromDefaults {
		profiles := spec.modelProfiles()
		if len(profiles) == 0 {
			res, err := qualifyRuntime(ctx, host, rt, plugin.ProbeRequest{})
			return spec, dropped, res, err
		}
		var lastOK, lastErrRes plugin.ProbeSuiteResult
		var lastErr error
		anyOK := false
		for _, p := range profiles {
			res, err := qualifyRuntime(ctx, host, rt, plugin.ProbeRequest{Model: p.model, Effort: p.effort})
			if err == nil {
				lastOK, anyOK = res, true
				continue
			}
			if res.RuntimeError != nil && res.RuntimeError.Class == plugin.ErrorUnknownModel {
				dropped = append(dropped, p)
				spec = dropProfile(spec, p)
				lastErrRes, lastErr = res, err
				continue
			}
			return spec, dropped, res, err
		}
		if anyOK && len(spec.Models) > 0 {
			return spec, dropped, lastOK, nil
		}
		return spec, dropped, lastErrRes, lastErr
	}
	for {
		req := spec.probeRequest()
		res, err := qualifyRuntime(ctx, host, rt, req)
		if err == nil || req.Model == "" || res.RuntimeError == nil || res.RuntimeError.Class != plugin.ErrorUnknownModel {
			return spec, dropped, res, err
		}
		p := normalizeProfile(req.Model, req.Effort)
		dropped = append(dropped, p)
		spec = dropProfile(spec, p)
		if len(spec.Models) == 0 {
			return spec, dropped, res, err
		}
	}
}

func (spec RuntimeSpec) probeRequest() plugin.ProbeRequest {
	if profiles := spec.modelProfiles(); len(profiles) > 0 {
		return plugin.ProbeRequest{Model: profiles[0].model, Effort: profiles[0].effort}
	}
	return plugin.ProbeRequest{}
}

func qualifyRuntime(ctx context.Context, host plugin.Host, rt plugin.Runtime, req plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	res, err := host.QualifyRuntime(ctx, rt, req)
	if err == nil && !res.Passed {
		err = fmt.Errorf("%w: %s", plugin.ErrProbeFailed, cmp.Or(strings.TrimSpace(res.FailureReason), "qualification checks did not pass"))
	}
	return res, err
}
