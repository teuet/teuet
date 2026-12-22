package kernel

import (
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// coverageGaps aggregates the readings already computed in the Now view that are unavailable or
// stale, grouped by area (K7). It only reads them: nothing is re-measured, defaulted, or filled in.
func coverageGaps(v domain.NowView) []domain.CoverageGap {
	gaps := []domain.CoverageGap{}
	add := func(area, item, where string, value, stale bool, reason string) {
		if !value || stale {
			gaps = append(gaps, domain.CoverageGap{Area: area, Item: item, Where: where, Reason: reason, Stale: stale && value})
		}
	}
	add("cost", "budget_remaining_usd", "", v.Budget.Value != nil, v.Budget.Stale, v.Budget.Unavailable)
	add("quota", "quota", "", v.Quota.Value != nil, v.Quota.Stale, v.Quota.Unavailable)
	add("nodes", "node_health", "", v.NodeHealth.Value != nil, v.NodeHealth.Stale, v.NodeHealth.Unavailable)
	add("alerts", "detector_alerts", "", v.DetectorAlerts.Value != nil, v.DetectorAlerts.Stale, v.DetectorAlerts.Unavailable)
	if pools := v.Pools.Value; pools != nil {
		for _, p := range *pools {
			add("quota", "remaining_units", string(p.ID), p.RemainingUnits.Value != nil, p.RemainingUnits.Stale, p.RemainingUnits.Unavailable)
			add("quota", "remaining_fraction", string(p.ID), p.RemainingFraction.Value != nil, p.RemainingFraction.Stale, p.RemainingFraction.Unavailable)
		}
	}
	if nodes := v.Nodes.Value; nodes != nil {
		for _, n := range *nodes {
			add("nodes", "last_heartbeat", string(n.ID), n.LastHeartbeat.Value != nil, n.LastHeartbeat.Stale, n.LastHeartbeat.Unavailable)
		}
	}
	if repos := v.Repositories.Value; repos != nil {
		for _, r := range *repos {
			if strings.HasPrefix(r.Name, domain.ExternalRootPrefix) {
				continue // nothing to scan
			}
			add("repositories", "last_scan", string(r.RepoID), r.LastSuccess.Value != nil, r.LastSuccess.Stale, r.LastSuccess.Unavailable)
		}
	}
	return gaps
}
